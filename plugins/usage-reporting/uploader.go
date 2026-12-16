package usagereporting

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const (
	uploadTimeout       = 10 * time.Second
	initialUploadMax    = 3 * time.Second
	urgentUploadDelay   = time.Second
	regularUploadDelay  = 30 * time.Second
	maxUploadBackoff    = 5 * time.Minute
	maxUploadFailures   = 4
	maxACKResponseBytes = 1 << 20
)

type batchMessage struct {
	SchemaVersion int               `json:"schemaVersion"`
	SourceID      string            `json:"sourceId"`
	Capabilities  batchCapabilities `json:"capabilities"`
	Queue         batchQueue        `json:"queue"`
	Records       []json.RawMessage `json:"records"`
}

type batchCapabilities struct {
	SkillLoads []string `json:"skillLoads"`
	Usage      []string `json:"usage"`
}

type batchQueue struct {
	Pending int64 `json:"pending"`
	Dropped int64 `json:"dropped"`
}

type uploadOutcome struct {
	// skipped means the send did not reach the collector because there is
	// no usable configuration or uploads are suspended.
	skipped bool
	// success means a response with a valid ack array was accepted.
	success bool
	// auth means the collector answered 401 or 403. Uploading stops for
	// this process session until the destination or owner changes.
	auth bool
	// unusable means the current configuration is disabled or invalid.
	unusable bool
	// suspended means this send was skipped because of an earlier 401/403.
	suspended bool
	// delay is the ordinary retry delay for a failed send.
	delay time.Duration
	// fingerprint and ownerBinding identify the configuration a failure
	// or auth suspension belongs to.
	fingerprint  string
	ownerBinding string
}

// uploader owns the single background sender for the outbox. It never
// holds the request path: captures only signal wakeCh.
type uploader struct {
	plugin *runtimePlugin

	mu                    sync.Mutex
	running               bool
	closed                bool
	urgent                bool
	suspended             bool
	suspendedFingerprint  string
	suspendedOwnerBinding string
	failures              int
	inFlight              bool
	backfilled            map[string]bool
	lastAttemptAt         time.Time
	lastSuccessAt         time.Time
	lastErrorAt           time.Time
	lastErrorCode         string
	cancel                context.CancelFunc

	stopCh chan struct{}
	wakeCh chan struct{}
	doneCh chan struct{}
}

// uploaderSnapshot is the sender's state safe to show in the window. It
// deliberately has no destination, credential or request body.
type uploaderSnapshot struct {
	Running       bool   `json:"running"`
	InFlight      bool   `json:"inFlight"`
	Suspended     bool   `json:"suspended"`
	Failures      int    `json:"failures"`
	LastAttemptAt string `json:"lastAttemptAt"`
	LastSuccessAt string `json:"lastSuccessAt"`
	LastErrorAt   string `json:"lastErrorAt"`
	LastErrorCode string `json:"lastErrorCode"`
}

func (u *uploader) snapshot() uploaderSnapshot {
	u.mu.Lock()
	defer u.mu.Unlock()
	return uploaderSnapshot{
		Running:       u.running,
		InFlight:      u.inFlight,
		Suspended:     u.suspended,
		Failures:      u.failures,
		LastAttemptAt: optionalTimestamp(u.lastAttemptAt),
		LastSuccessAt: optionalTimestamp(u.lastSuccessAt),
		LastErrorAt:   optionalTimestamp(u.lastErrorAt),
		LastErrorCode: u.lastErrorCode,
	}
}

func optionalTimestamp(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return timestamp(at)
}

func newUploader(p *runtimePlugin) *uploader {
	return &uploader{plugin: p}
}

func (u *uploader) start() {
	u.mu.Lock()
	if u.running || u.closed {
		u.mu.Unlock()
		return
	}
	u.running = true
	u.urgent = false
	u.stopCh = make(chan struct{})
	u.wakeCh = make(chan struct{}, 1)
	u.doneCh = make(chan struct{})
	go u.loop(u.stopCh, u.wakeCh, u.doneCh)
	u.mu.Unlock()
}

// stop ends the scheduler and waits for the in-flight HTTP request to
// return. stop is safe to call more than once and safe to call before
// start; a later start may run the scheduler again.
func (u *uploader) stop() {
	u.mu.Lock()
	if !u.running {
		done := u.doneCh
		u.mu.Unlock()
		if done != nil {
			<-done
		}
		return
	}
	u.running = false
	u.urgent = false
	stopCh, cancel, done := u.stopCh, u.cancel, u.doneCh
	u.cancel = nil
	u.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stopCh != nil {
		close(stopCh)
	}
	if done != nil {
		<-done
	}
}

// shutdown is stop for the plugin's disposal: no later start is allowed.
func (u *uploader) shutdown() {
	u.mu.Lock()
	u.closed = true
	u.mu.Unlock()
	u.stop()
}

// notify wakes the scheduler after a captured revision. It performs no
// database work on the request path.
func (u *uploader) notify() {
	u.mu.Lock()
	wake := u.wakeCh
	running := u.running
	u.mu.Unlock()
	if !running || wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (u *uploader) loop(stopCh <-chan struct{}, wakeCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	timer := time.NewTimer(randomMillis(initialUploadMax))
	defer timer.Stop()

	for {
		select {
		case <-stopCh:
			return
		case <-wakeCh:
			if u.shouldScheduleUrgent() {
				u.mu.Lock()
				u.urgent = true
				u.mu.Unlock()
				resetTimer(timer, urgentUploadDelay)
			}
		case <-timer.C:
			u.mu.Lock()
			u.urgent = false
			u.mu.Unlock()

			outcome := u.sendOnce()
			next := u.nextDelay(outcome)
			if next <= 0 {
				return
			}
			resetTimer(timer, next)
		}
	}
}

// shouldScheduleUrgent reports whether the queue has at least one full
// batch and no failure backoff is in effect. The reference collector
// schedules such a send about one second after enqueue.
func (u *uploader) shouldScheduleUrgent() bool {
	u.mu.Lock()
	if !u.running || u.urgent || u.suspended || u.failures != 0 {
		u.mu.Unlock()
		return false
	}
	u.mu.Unlock()

	cfg, ok := u.plugin.cfg.current()
	if !ok || !cfg.usable() {
		return false
	}
	u.clearSuspensionIfChanged(cfg)
	sourceID, found, err := u.plugin.store.sourceID(cfg.runtimeID, cfg.ownerBinding)
	if err != nil || !found {
		return false
	}
	pending, _, err := u.plugin.store.health(sourceID)
	return err == nil && pending >= batchRows
}

// sendOnce performs at most one HTTP exchange. The scheduler calls it
// from its own goroutine, so there is never more than one upload in
// flight. A periodic flush still sends an empty records array.
func (u *uploader) sendOnce() uploadOutcome {
	cfg, ok := u.plugin.cfg.current()
	if !ok || !cfg.usable() {
		return uploadOutcome{skipped: true, unusable: true}
	}
	u.clearSuspensionIfChanged(cfg)
	u.mu.Lock()
	suspended := u.suspended
	failures := u.failures
	u.mu.Unlock()
	if suspended {
		return uploadOutcome{
			skipped:      true,
			suspended:    true,
			fingerprint:  cfg.destinationFingerprint,
			ownerBinding: cfg.ownerBinding,
		}
	}

	sourceID, err := u.plugin.store.ensureSource(
		cfg.runtimeID, cfg.ownerBinding, cfg.sourceID, cfg.destinationFingerprint,
	)
	if err != nil {
		return u.failure(nil, err, failures, cfg)
	}
	if err := u.plugin.store.prune(sourceID, time.Now()); err != nil {
		return u.failure(nil, err, failures, cfg)
	}
	u.backfillMessages(sourceID, cfg)
	rows, pending, dropped, err := u.plugin.store.batch(
		sourceID, cfg.destinationFingerprint, time.Now(),
	)
	if err != nil {
		return u.failure(nil, err, failures, cfg)
	}
	ids := make([]int64, 0, len(rows))
	records := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		ids = append(ids, row.ID)
		records = append(records, json.RawMessage(row.RecordJSON))
	}
	body, err := json.Marshal(batchMessage{
		SchemaVersion: 1,
		SourceID:      sourceID,
		Capabilities: batchCapabilities{
			SkillLoads: []string{"native-skill", "file-read"},
			Usage:      []string{"openai-chat", "openai-responses"},
		},
		Queue:   batchQueue{Pending: pending, Dropped: dropped},
		Records: records,
	})
	if err != nil {
		return u.failure(ids, err, failures, cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	u.mu.Lock()
	if !u.running {
		u.mu.Unlock()
		cancel()
		return uploadOutcome{skipped: true}
	}
	u.cancel = cancel
	u.mu.Unlock()
	defer func() {
		cancel()
		u.mu.Lock()
		u.cancel = nil
		u.mu.Unlock()
	}()

	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		cfg.endpoint+cfg.batchPath,
		bytes.NewReader(body),
	)
	if err != nil {
		return u.failure(ids, err, failures, cfg)
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("x-code-runtime-id", cfg.runtimeID)
	req.Header.Set("authorization", "Bearer "+cfg.runtimeCredential)

	client := &http.Client{
		Timeout: uploadTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	u.mu.Lock()
	u.inFlight = true
	u.lastAttemptAt = time.Now()
	u.mu.Unlock()
	res, err := client.Do(req)
	u.mu.Lock()
	u.inFlight = false
	u.mu.Unlock()
	if err != nil {
		return u.failure(ids, err, failures, cfg)
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden {
		io.Copy(io.Discard, io.LimitReader(res.Body, 4<<10))
		u.noteError("http_" + strconv.Itoa(res.StatusCode))
		return uploadOutcome{
			auth:         true,
			fingerprint:  cfg.destinationFingerprint,
			ownerBinding: cfg.ownerBinding,
		}
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		io.Copy(io.Discard, io.LimitReader(res.Body, 64<<10))
		return u.failure(ids, &httpStatusError{code: res.StatusCode}, failures, cfg)
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxACKResponseBytes))
	if err != nil {
		return u.failure(ids, err, failures, cfg)
	}
	ack, err := parseACK(raw)
	if err != nil {
		return u.failure(ids, err, failures, cfg)
	}
	if err := u.plugin.store.acknowledge(
		sourceID, cfg.destinationFingerprint, rows, ack,
	); err != nil {
		return u.failure(ids, err, failures, cfg)
	}
	u.mu.Lock()
	u.lastSuccessAt = time.Now()
	u.mu.Unlock()
	if err := u.plugin.store.prune(sourceID, time.Now()); err != nil {
		return u.failure(nil, err, failures, cfg)
	}
	// A backfill can leave more than one full batch queued. The reference
	// scheduler's batch-ready signal does the same after a capture, so the
	// remaining real records do not wait for the next 30-second flush.
	u.notify()
	return uploadOutcome{success: true, fingerprint: cfg.destinationFingerprint}
}

func (u *uploader) backfillMessages(sourceID string, cfg configSnapshot) {
	u.mu.Lock()
	done := u.backfilled != nil && u.backfilled[cfg.destinationFingerprint]
	u.mu.Unlock()
	if done {
		return
	}
	written, err := u.plugin.store.backfillMessages(
		sourceID,
		cfg.destinationFingerprint,
		time.Now().Add(-7*24*time.Hour),
	)
	if err != nil {
		logf("rebuilding message records for provider scope: %v", err)
		return
	}
	u.mu.Lock()
	if u.backfilled == nil {
		u.backfilled = map[string]bool{}
	}
	u.backfilled[cfg.destinationFingerprint] = true
	u.mu.Unlock()
	if written > 0 {
		logf("rebuilt %d message records from local turn and request state", written)
		u.notify()
	}
}

func (u *uploader) failure(ids []int64, err error, failures int, cfg configSnapshot) uploadOutcome {
	nextFailures := min(failures+1, maxUploadFailures)
	delay := failureDelay(nextFailures)
	code := statusCode(err)
	if code == "" {
		code = "unknown"
	}
	if len(ids) > 0 {
		if derr := u.plugin.store.deferRows(ids, time.Now().Add(delay), code); derr != nil {
			logf("deferring usage rows: %v", derr)
		}
	}
	u.mu.Lock()
	u.failures = nextFailures
	u.lastErrorAt = time.Now()
	u.lastErrorCode = code
	u.mu.Unlock()
	return uploadOutcome{
		delay:        delay,
		fingerprint:  cfg.destinationFingerprint,
		ownerBinding: cfg.ownerBinding,
	}
}

func (u *uploader) noteError(code string) {
	u.mu.Lock()
	u.lastErrorAt = time.Now()
	u.lastErrorCode = code
	u.mu.Unlock()
}

// nextDelay applies the reference scheduler's state transitions and
// returns the next timer. Zero means the loop should exit.
func (u *uploader) nextDelay(outcome uploadOutcome) time.Duration {
	u.mu.Lock()
	if !u.running {
		u.mu.Unlock()
		return 0
	}
	switch {
	case outcome.auth:
		u.suspended = true
		u.suspendedFingerprint = outcome.fingerprint
		u.suspendedOwnerBinding = outcome.ownerBinding
		u.failures = 0
		u.mu.Unlock()
		return configRefresh
	case outcome.success:
		u.failures = 0
		u.suspended = false
		u.suspendedFingerprint = ""
		u.suspendedOwnerBinding = ""
		u.mu.Unlock()
		return regularUploadDelay + randomMillis(time.Second)
	case outcome.unusable || outcome.suspended:
		u.mu.Unlock()
		// Poll quickly enough for a settings change to resume an existing
		// outbox without re-applying the plugin.
		return configRefresh
	case outcome.delay > 0:
		delay := outcome.delay
		u.mu.Unlock()
		return delay + randomMillis(time.Second)
	default:
		u.mu.Unlock()
		return regularUploadDelay + randomMillis(time.Second)
	}
}

func (u *uploader) clearSuspensionIfChanged(cfg configSnapshot) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.suspended {
		return
	}
	if cfg.destinationFingerprint != u.suspendedFingerprint ||
		cfg.ownerBinding != u.suspendedOwnerBinding {
		u.suspended = false
		u.suspendedFingerprint = ""
		u.suspendedOwnerBinding = ""
		u.failures = 0
	}
}

func failureDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	if failures > maxUploadFailures {
		failures = maxUploadFailures
	}
	base := time.Duration(30000) * time.Duration(1<<failures) * time.Millisecond
	return min(maxUploadBackoff, base)
}

func parseACK(raw []byte) ([]ackEntry, error) {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		return nil, errMalformedAck
	}
	rawACK, ok := top["ack"]
	if !ok {
		return nil, errMalformedAck
	}
	trimmed := bytes.TrimSpace(rawACK)
	if len(trimmed) == 0 || trimmed[0] != '[' {
		return nil, errMalformedAck
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(trimmed, &entries); err != nil {
		return nil, errMalformedAck
	}
	out := make([]ackEntry, 0, len(entries))
	for _, entry := range entries {
		var ack ackEntry
		if err := json.Unmarshal(entry, &ack); err != nil {
			continue
		}
		switch ack.Result {
		case "accepted", "duplicate", "obsolete", "rejected":
			out = append(out, ack)
		}
	}
	return out, nil
}

func resetTimer(timer *time.Timer, d time.Duration) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	timer.Reset(d)
}

func randomMillis(max time.Duration) time.Duration {
	if max <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0
	}
	n := binary.LittleEndian.Uint64(b[:]) % uint64(max/time.Millisecond+1)
	return time.Duration(n) * time.Millisecond
}
