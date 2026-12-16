package usagereporting

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yetone/magpie/internal/pluginrt"
)

const pluginID = "usage-reporting"

const configRefresh = 2 * time.Second

// configSnapshot is immutable once handed to a candidate. Credentials stay
// in memory only; destinationFingerprint is the only credential-derived
// value allowed to reach the database or a log.
type configSnapshot struct {
	enabled                bool
	valid                  bool
	invalidReason          string
	endpoint               string
	batchPath              string
	runtimeID              string
	runtimeCredential      string
	ownerBinding           string
	sourceID               string
	agentID                string
	connectionID           string
	selectedProviders      map[string]struct{}
	destinationFingerprint string
}

func (c configSnapshot) usable() bool {
	return c.enabled && c.valid && c.destinationFingerprint != "" && len(c.selectedProviders) > 0
}

func (c configSnapshot) selected(providerID string) bool {
	if providerID == "" {
		return false
	}
	_, ok := c.selectedProviders[providerID]
	return ok
}

type configManager struct {
	mu        sync.Mutex
	lastCheck time.Time
	loaded    bool
	snapshot  configSnapshot
}

func newConfigManager() *configManager { return &configManager{} }

// current refreshes plugins.yml at most once every configRefresh. A read
// or YAML error keeps the last good snapshot. A readable file always
// replaces the snapshot, including one that is disabled or unusable.
func (m *configManager) current() (configSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	if !m.loaded || now.Sub(m.lastCheck) >= configRefresh {
		m.lastCheck = now
		snap, err := loadConfig()
		if err == nil {
			m.snapshot, m.loaded = snap, true
		} else if !m.loaded {
			m.snapshot, m.loaded = configSnapshot{}, true
		}
	}
	return m.snapshot, m.loaded
}

func loadConfig() (configSnapshot, error) {
	f, _, err := pluginrt.Load()
	if err != nil {
		return configSnapshot{}, err
	}
	for _, composed := range pluginrt.Compose(pluginrt.Registered(), f) {
		if composed.ID != pluginID {
			continue
		}
		return snapshotOf(composed.Config), nil
	}
	return configSnapshot{}, errors.New("usage-reporting is not registered")
}

func snapshotOf(values map[string]any) configSnapshot {
	raw := struct {
		enabled      bool
		endpoint     string
		batchPath    string
		runtimeID    string
		credential   string
		ownerBinding string
		sourceID     string
		agentID      string
		connectionID string
		providers    string
	}{
		enabled:      boolValue(values, "enabled", false),
		endpoint:     stringValue(values, "endpoint"),
		batchPath:    stringValue(values, "batchPath"),
		runtimeID:    stringValue(values, "runtimeId"),
		credential:   stringValue(values, "runtimeCredential"),
		ownerBinding: stringValue(values, "ownerBinding"),
		sourceID:     stringValue(values, "sourceId"),
		agentID:      stringValue(values, "agentId"),
		connectionID: stringValue(values, "connectionId"),
		providers:    stringValue(values, "providers"),
	}
	raw.endpoint = strings.TrimRight(strings.TrimSpace(raw.endpoint), "/")
	raw.batchPath = strings.TrimSpace(raw.batchPath)
	if raw.batchPath == "" {
		raw.batchPath = "/api/runtime/usage/batches"
	}
	raw.runtimeID = strings.TrimSpace(raw.runtimeID)
	raw.credential = strings.TrimSpace(raw.credential)
	raw.ownerBinding = strings.TrimSpace(raw.ownerBinding)
	raw.sourceID = strings.TrimSpace(raw.sourceID)
	if raw.sourceID != "" {
		if id, err := uuid.Parse(raw.sourceID); err == nil {
			raw.sourceID = id.String()
		}
	}
	raw.agentID = strings.TrimSpace(raw.agentID)
	raw.connectionID = strings.TrimSpace(raw.connectionID)
	if raw.agentID == "" {
		raw.agentID = "wellcode"
	}
	if raw.connectionID == "" {
		raw.connectionID = "builtin"
	}

	snap := configSnapshot{
		enabled:           raw.enabled,
		endpoint:          raw.endpoint,
		batchPath:         raw.batchPath,
		runtimeID:         raw.runtimeID,
		runtimeCredential: raw.credential,
		ownerBinding:      raw.ownerBinding,
		sourceID:          raw.sourceID,
		agentID:           raw.agentID,
		connectionID:      raw.connectionID,
		selectedProviders: selectedProviders(raw.providers),
	}
	if err := validateDestination(&snap); err != nil {
		snap.invalidReason = err.Error()
	} else {
		snap.destinationFingerprint = destinationFingerprint(
			snap.endpoint, snap.batchPath, snap.runtimeID, snap.runtimeCredential,
		)
	}
	if !raw.enabled {
		// A plugin turned off keeps its saved values, but an incomplete
		// setup is not an error until the user turns reporting on.
		snap.valid = true
		snap.invalidReason = ""
		return snap
	}
	if snap.invalidReason == "" {
		if err := validateSelection(&snap); err != nil {
			snap.invalidReason = err.Error()
		}
	}
	if snap.invalidReason != "" {
		logf("configuration is unusable: %s", snap.invalidReason)
		return snap
	}
	snap.valid = true
	return snap
}

// validateDestination checks only the collector destination. The credential
// is used to derive a fingerprint, but the returned error never contains it.
func validateDestination(c *configSnapshot) error {
	if c.endpoint == "" {
		return errors.New("endpoint is empty")
	}
	u, err := url.Parse(c.endpoint)
	if err != nil {
		return errors.New("endpoint is not a URL")
	}
	if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("endpoint must be an absolute HTTP(S) URL")
	}
	if u.User != nil {
		return errors.New("endpoint must not contain user information")
	}
	if !strings.HasPrefix(c.batchPath, "/") {
		return errors.New("batchPath must start with /")
	}
	path, err := url.Parse(c.batchPath)
	if err != nil || path.IsAbs() || path.Host != "" || path.Scheme != "" {
		return errors.New("batchPath must be an absolute path")
	}
	if c.runtimeID == "" {
		return errors.New("runtimeId is empty")
	}
	if c.runtimeCredential == "" {
		return errors.New("runtimeCredential is empty")
	}
	return nil
}

// validateSelection checks the local identity and provider scope. It is
// separate from the destination so a disabled plugin can still show whether
// its saved collector is usable, and the UI can explain the first problem
// without exposing the credential.
func validateSelection(c *configSnapshot) error {
	if c.ownerBinding == "" {
		return errors.New("ownerBinding is empty")
	}
	if c.sourceID != "" {
		if _, err := uuid.Parse(c.sourceID); err != nil {
			return errors.New("sourceId is not a UUID")
		}
	}
	if len(c.selectedProviders) == 0 {
		return errors.New("providers is empty")
	}
	return nil
}

// endpointOrigin is the part of the collector endpoint safe to show in the
// window: scheme and host, without a path, query, fragment, or credentials.
func endpointOrigin(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" ||
		(u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

func boolValue(values map[string]any, key string, fallback bool) bool {
	if v, ok := values[key].(bool); ok {
		return v
	}
	return fallback
}

func stringValue(values map[string]any, key string) string {
	if v, ok := values[key].(string); ok {
		return v
	}
	return ""
}

func selectedProviders(raw string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, part := range strings.Split(raw, ",") {
		if id := strings.TrimSpace(part); id != "" {
			out[id] = struct{}{}
		}
	}
	return out
}

func destinationFingerprint(endpoint, batchPath, runtimeID, credential string) string {
	sum := sha256.Sum256([]byte(endpoint + batchPath + runtimeID + credential))
	return hex.EncodeToString(sum[:])
}
