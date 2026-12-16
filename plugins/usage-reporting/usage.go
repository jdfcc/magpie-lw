// Package usagereporting sends model-request usage for selected providers
// to a WellCode-compatible runtime collector. It observes only requests
// that actually reach a routing candidate's upstream exchange; it never
// captures request bodies, response bodies, or provider credentials.
package usagereporting

import (
	"log"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/yetone/magpie/internal/pluginrt"
	"github.com/yetone/magpie/internal/usage"
)

// Settings are the plugin's settings. Every field needs a title for the
// window's generated form.
type Settings struct {
	Enabled           bool   `json:"enabled" title:"Send model-request usage" description:"Report usage only for the selected stable provider IDs."`
	Endpoint          string `json:"endpoint" title:"Collector endpoint" description:"Absolute HTTP(S) origin of the runtime usage service."`
	BatchPath         string `json:"batchPath" title:"Batch path" description:"Path appended to the collector endpoint."`
	RuntimeID         string `json:"runtimeId" title:"Runtime ID" description:"Value sent as x-code-runtime-id."`
	RuntimeCredential string `json:"runtimeCredential" title:"Runtime credential" description:"Bearer credential used only for usage uploads."`
	OwnerBinding      string `json:"ownerBinding" title:"Owner binding" description:"Stable local identity partition for this runtime."`
	SourceID          string `json:"sourceId" title:"Usage source ID" description:"Stable usage source ID from the WellCode client; leave empty to create one locally."`
	AgentID           string `json:"agentId" title:"Agent ID" description:"Agent ID written to turn and model-request records."`
	ConnectionID      string `json:"connectionId" title:"Connection ID" description:"Connection ID written to model-request records."`
	Providers         string `json:"providers" title:"Selected providers" description:"Comma-separated stable provider IDs."`
}

func init() {
	pluginrt.Register(pluginrt.Manifest{
		ID:       "usage-reporting",
		API:      "^1",
		Requires: []string{"window", "settings", "gateway"},
		Name:     "Usage reporting",
		Sub:      "Send model-request usage for selected providers to a WellCode-compatible runtime collector",
		One:      "Reporting selected providers",
		Many:     "Reporting selected providers",
		Parts: []pluginrt.Part{
			{Slot: "nav.page", Key: "usage-reporting"},
		},
		Client: []string{"i18n.js", "client.js", "page.css", "page.js"},
		Settings: Settings{
			BatchPath:    "/api/runtime/usage/batches",
			AgentID:      "wellcode",
			ConnectionID: "builtin",
		},
		Apply: func(c *pluginrt.Ctx) error {
			p := newRuntime()
			c.Provide("usage.reporting", p)
			c.OnDispose(p.close)
			c.OnDispose(usage.Observe(p))
			return nil
		},
	})
}

type runtimePlugin struct {
	cfg      *configManager
	store    *storeSlot
	uploader *uploader

	mu          sync.Mutex
	closed      bool
	active      int
	recovery    sync.Mutex
	recovered   bool
	recoveryErr error

	sourceMu        sync.Mutex
	sourceByRuntime map[string]string
	sourceLookedUp  map[string]bool
}

func newRuntime() *runtimePlugin {
	p := &runtimePlugin{
		cfg:   newConfigManager(),
		store: &storeSlot{},
	}
	p.uploader = newUploader(p)
	return p
}

// Serve starts the uploader while the gateway serves. The observer stays
// registered for the whole life of the active plugin, even when reporting
// is disabled.
func (p *runtimePlugin) Serve() (stop func()) {
	if err := p.ensureRecovered(); err != nil {
		logf("recovering unfinished records: %v", err)
	}
	p.uploader.start()
	return p.uploader.stop
}

// Bodies is NoBodies: reporting reads response chunks as they stream but
// never asks the gateway to capture or retain either side whole.
func (p *runtimePlugin) Bodies() usage.Bodies { return usage.NoBodies }

// Begin is not part of this plugin's request-level contract.
func (p *runtimePlugin) Begin(usage.Request) usage.Watch { return nil }

// Ledger is not part of this plugin's request-level contract.
func (p *runtimePlugin) Ledger(usage.Record) {}

// BeginAttempt freezes the current configuration for one routing
// candidate. A candidate for an unselected provider is not observed even
// if the selection changes while it is in flight.
func (p *runtimePlugin) BeginAttempt(start usage.AttemptStart) usage.AttemptTrace {
	cfg, ok := p.cfg.current()
	if !ok || !cfg.usable() || !cfg.selected(start.ProviderID) {
		return nil
	}
	if err := p.ensureRecovered(); err != nil {
		logf("recovering unfinished records before a new request: %v", err)
		return nil
	}
	model := strings.TrimSpace(start.Model)
	if model == "" {
		model = "unknown"
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.active++
	p.mu.Unlock()
	return &attemptTrace{
		plugin:         p,
		cfg:            cfg,
		providerID:     start.ProviderID,
		connectionID:   cfg.connectionID,
		modelID:        limitText(model, 200),
		entityID:       uuid.NewString(),
		conversationID: start.ConversationID,
		turnID:         turnEntityID(start.ConversationID, start.Turn),
		agentID:        cfg.agentID,
		purpose:        start.Purpose,
		turn:           start.Turn,
		withinTurn:     start.WithinTurn,
	}
}

func (p *runtimePlugin) close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	p.uploader.shutdown()
	p.finishCloseIfIdle()
}

func (p *runtimePlugin) endAttempt() {
	p.mu.Lock()
	if p.active > 0 {
		p.active--
	}
	p.mu.Unlock()
	p.finishCloseIfIdle()
}

// finishCloseIfIdle keeps the store open for candidates already streaming
// when the plugin is turned off. Their terminal write must not fail just
// because the plugin's observer was removed first; the last one to finish
// closes the store. If the process exits earlier, the persisted running
// revision is recovered as interrupted on the next start.
func (p *runtimePlugin) finishCloseIfIdle() {
	p.mu.Lock()
	closeNow := p.closed && p.active == 0
	p.mu.Unlock()
	if closeNow {
		p.store.close()
	}
}

func (p *runtimePlugin) ensureSource(cfg configSnapshot) (string, error) {
	p.recovery.Lock()
	defer p.recovery.Unlock()
	if !p.recovered {
		if err := p.store.recoverRunningAll(time.Now()); err != nil {
			p.recoveryErr = err
			return "", err
		}
		p.recovered = true
		p.recoveryErr = nil
	}
	return p.store.ensureSource(
		cfg.runtimeID, cfg.ownerBinding, p.sourceIDFor(cfg), cfg.destinationFingerprint,
	)
}

// sourceIDFor uses the configured source id when present. Otherwise it
// reuses the source id the WellCode desktop client already registered for
// this runtime id. The collector's admin views group usage by source, so a
// freshly generated id can leave otherwise accepted records unattributed.
// A missing or unreadable client database simply falls back to the local
// generator in store.ensureSource.
func (p *runtimePlugin) sourceIDFor(cfg configSnapshot) string {
	if cfg.sourceID != "" {
		return cfg.sourceID
	}
	p.sourceMu.Lock()
	defer p.sourceMu.Unlock()
	if p.sourceLookedUp == nil {
		p.sourceLookedUp = map[string]bool{}
		p.sourceByRuntime = map[string]string{}
	}
	if p.sourceLookedUp[cfg.runtimeID] {
		return p.sourceByRuntime[cfg.runtimeID]
	}
	p.sourceLookedUp[cfg.runtimeID] = true
	id := discoverWellCodeSourceID(cfg.runtimeID)
	p.sourceByRuntime[cfg.runtimeID] = id
	return id
}

func (p *runtimePlugin) ensureRecovered() error {
	p.recovery.Lock()
	defer p.recovery.Unlock()
	if p.recovered {
		return p.recoveryErr
	}
	if err := p.store.recoverRunningAll(time.Now()); err != nil {
		p.recoveryErr = err
		return err
	}
	p.recovered = true
	p.recoveryErr = nil
	return nil
}

func (p *runtimePlugin) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// logf never receives a credential, authorization header, request body or
// response body. Callers pass only structural diagnostics.
func logf(format string, args ...any) {
	log.Printf("usage-reporting: "+format, args...)
}
