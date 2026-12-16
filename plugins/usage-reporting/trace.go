package usagereporting

import (
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yetone/magpie/internal/usage"
)

// attemptTrace is one routing candidate. Start is called only once the
// candidate has passed signing, endpoint construction and local
// adaptation, immediately before its first real upstream request. Every
// upstream retry of the same candidate shares this record, and only the
// last valid usage snapshot is reported.
type attemptTrace struct {
	plugin         *runtimePlugin
	cfg            configSnapshot
	providerID     string
	connectionID   string
	modelID        string
	entityID       string
	conversationID string
	turnID         string
	agentID        string
	purpose        string
	turn           int
	withinTurn     bool

	mu              sync.Mutex
	started         bool
	finished        bool
	released        bool
	runningCaptured bool
	runningDropped  bool
	protocol        string
	startAt         time.Time
	sourceID        string
	responses       []*responseObservation
}

func (t *attemptTrace) modelContext() modelRequestContext {
	return modelRequestContext{
		conversationID: t.conversationID,
		turnID:         t.turnID,
		agentID:        t.agentID,
		purpose:        t.purpose,
	}
}

type responseObservation struct {
	status    int
	streaming bool
	hasBody   bool

	mu          sync.Mutex
	parser      *modelUsageParser
	eof         bool
	closedEarly bool
	readErr     bool
}

func (r *responseObservation) push(data []byte) {
	r.mu.Lock()
	r.parser.push(data)
	r.mu.Unlock()
}

func (r *responseObservation) reachedEOF() {
	r.mu.Lock()
	r.eof = true
	r.parser.finish()
	r.mu.Unlock()
}

func (r *responseObservation) closedWithoutEOF() {
	r.mu.Lock()
	if !r.eof && !r.readErr {
		r.closedEarly = true
	}
	r.mu.Unlock()
}

func (r *responseObservation) failedRead() {
	r.mu.Lock()
	r.readErr = true
	r.mu.Unlock()
}

func (r *responseObservation) terminal() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.parser.terminal
}

func (r *responseObservation) failed() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.readErr
}

func (r *responseObservation) earlyClose() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closedEarly
}

func (r *responseObservation) snapshot() (usageSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.parser.snapshot, r.parser.haveUsage
}

func (t *attemptTrace) Start(protocol string) {
	if protocol != protocolChat && protocol != protocolResponses {
		return
	}
	t.mu.Lock()
	if t.released || t.finished {
		t.mu.Unlock()
		return
	}
	// A candidate can change protocol between in-candidate retries
	// (forwardTranslated's endpoint fallback). The last one actually sent
	// is the record's protocol.
	t.protocol = protocol
	if t.started {
		t.mu.Unlock()
		return
	}
	t.started = true
	t.startAt = time.Now()
	at, sourceID := t.startAt, t.sourceID
	t.mu.Unlock()

	if sourceID == "" {
		id, err := t.plugin.ensureSource(t.cfg)
		if err != nil {
			logf("starting source for provider %s: %v", t.providerID, err)
		} else {
			sourceID = id
			t.mu.Lock()
			t.sourceID = id
			t.mu.Unlock()
		}
	}
	if sourceID == "" {
		return
	}
	ctx := t.modelContext()
	if t.conversationID != "" {
		if t.turn > 0 {
			written, err := t.plugin.store.completeTurnsBefore(
				sourceID,
				t.cfg.destinationFingerprint,
				t.conversationID,
				t.turnID,
				at,
			)
			if err != nil {
				logf("completing earlier turns for provider %s: %v", t.providerID, err)
			} else if written {
				t.plugin.uploader.notify()
			}
		}
		result, err := t.plugin.store.captureIfAbsent(
			sourceID,
			t.cfg.destinationFingerprint,
			recordEnvelope{
				EntityType: entityConversation,
				EntityID:   t.conversationID,
				Revision:   1,
				MetricAt:   timestamp(at),
				OccurredAt: timestamp(at),
				Payload:    conversationCreatedPayload(t.conversationID, at),
			},
		)
		if err != nil {
			logf("capturing conversation for provider %s: %v", t.providerID, err)
		} else if result.written {
			t.plugin.uploader.notify()
		}
	}
	if t.turnID != "" && t.conversationID != "" && t.turn > 0 {
		result, err := t.plugin.store.captureIfAbsent(
			sourceID,
			t.cfg.destinationFingerprint,
			recordEnvelope{
				EntityType: entityMessage,
				EntityID:   messageUserEntityID(t.turnID),
				Revision:   1,
				MetricAt:   timestamp(at),
				OccurredAt: timestamp(at),
				Payload:    messageUserPayload(t.conversationID, t.turnID, at),
			},
		)
		if err != nil {
			logf("capturing user message for provider %s: %v", t.providerID, err)
		} else if result.written {
			t.plugin.uploader.notify()
		}
	}
	if t.turnID != "" {
		result, err := t.plugin.store.captureIfAbsent(
			sourceID,
			t.cfg.destinationFingerprint,
			recordEnvelope{
				EntityType:  entityTurn,
				EntityID:    t.turnID,
				Revision:    1,
				MetricAt:    timestamp(at),
				OccurredAt:  timestamp(at),
				Payload:     turnRunningPayload(t.conversationID, t.turnID, t.agentID, at),
				TurnOrdinal: int64(t.turn),
			},
		)
		if err != nil {
			logf("capturing turn for provider %s: %v", t.providerID, err)
		} else if result.written {
			t.plugin.uploader.notify()
		}
	}
	result, err := t.plugin.store.capture(
		sourceID,
		t.cfg.destinationFingerprint,
		recordEnvelope{
			EntityType: entityModelRequest,
			EntityID:   t.entityID,
			Revision:   1,
			MetricAt:   timestamp(at),
			OccurredAt: timestamp(at),
			Payload:    runningPayload(t.connectionID, t.modelID, protocol, at, ctx),
		},
	)
	if err != nil {
		logf("capturing running record for provider %s: %v", t.providerID, err)
		return
	}
	if result.dropped {
		logf("dropping running record for provider %s: queue capacity reached", t.providerID)
		t.mu.Lock()
		t.runningDropped = true
		t.mu.Unlock()
		return
	}
	if result.written || result.duplicate {
		t.mu.Lock()
		t.runningCaptured = true
		t.mu.Unlock()
	}
	if result.written {
		t.plugin.uploader.notify()
	}
}

func (t *attemptTrace) Response(res *http.Response, protocol string) {
	if res == nil {
		return
	}
	if protocol != protocolChat && protocol != protocolResponses {
		return
	}
	t.mu.Lock()
	if !t.started || t.finished {
		t.mu.Unlock()
		return
	}
	t.protocol = protocol
	streaming := strings.Contains(strings.ToLower(res.Header.Get("Content-Type")), "text/event-stream")
	observation := &responseObservation{
		status:    res.StatusCode,
		streaming: streaming,
		hasBody:   res.Body != nil && res.Body != http.NoBody,
		parser:    newModelUsageParser(protocol, streaming),
	}
	t.responses = append(t.responses, observation)
	t.mu.Unlock()

	if observation.hasBody {
		res.Body = &observedBody{
			body:     res.Body,
			response: observation,
		}
	}
}

func (t *attemptTrace) Finish(finish usage.AttemptFinish) {
	t.mu.Lock()
	if t.released {
		t.mu.Unlock()
		return
	}
	t.released = true
	if !t.started || t.finished {
		t.mu.Unlock()
		// BeginAttempt counted this candidate as active even when it
		// never reached an upstream request. Finish is its only release.
		t.plugin.endAttempt()
		return
	}
	t.finished = true
	at := time.Now()
	protocol := t.protocol
	startAt := t.startAt
	sourceID := t.sourceID
	responses := append([]*responseObservation(nil), t.responses...)
	runningCaptured := t.runningCaptured
	runningDropped := t.runningDropped
	t.mu.Unlock()
	// The terminal write must land before the plugin may close its store
	// from closeIdle.
	defer t.plugin.endAttempt()
	if runningDropped {
		// The running capture was already counted as one dropped record.
		// Retrying the terminal revision here would count the same
		// capacity rejection again while still having nothing to upload.
		return
	}

	var last *responseObservation
	if len(responses) > 0 {
		last = responses[len(responses)-1]
	}
	snapshot, haveUsage, resolvedModel := candidateUsage(responses)
	status := candidateStatus(finish, last)

	if sourceID == "" {
		id, err := t.plugin.ensureSource(t.cfg)
		if err != nil {
			logf("finishing source for provider %s: %v", t.providerID, err)
			return
		}
		sourceID = id
		t.mu.Lock()
		t.sourceID = id
		t.mu.Unlock()
	}
	if !runningCaptured {
		// A running revision that never made it into the store (Start's
		// write failed or was dropped) is retried once here. Without it a
		// terminal revision would be an orphan, recovering as interrupted.
		result, err := t.plugin.store.capture(
			sourceID,
			t.cfg.destinationFingerprint,
			recordEnvelope{
				EntityType: entityModelRequest,
				EntityID:   t.entityID,
				Revision:   1,
				MetricAt:   timestamp(startAt),
				OccurredAt: timestamp(startAt),
				Payload:    runningPayload(t.connectionID, t.modelID, protocol, startAt, t.modelContext()),
			},
		)
		if err != nil {
			logf("capturing running record for provider %s: %v", t.providerID, err)
			return
		}
		if result.dropped {
			logf("dropping terminal record for provider %s: queue capacity reached", t.providerID)
			return
		}
		if result.written {
			t.plugin.uploader.notify()
		}
	}
	result, err := t.plugin.store.capture(
		sourceID,
		t.cfg.destinationFingerprint,
		recordEnvelope{
			EntityType: entityModelRequest,
			EntityID:   t.entityID,
			Revision:   2,
			MetricAt:   timestamp(at),
			OccurredAt: timestamp(at),
			Payload: terminalPayload(
				runningPayload(t.connectionID, t.modelID, protocol, startAt, t.modelContext()),
				status,
				at,
				snapshot,
				haveUsage,
				resolvedModel,
			),
		},
	)
	if err != nil {
		logf("capturing terminal record for provider %s: %v", t.providerID, err)
		return
	}
	if result.dropped {
		logf("dropping terminal record for provider %s: queue capacity reached", t.providerID)
		return
	}
	if result.written {
		t.plugin.uploader.notify()
	}
	if t.turnID == "" || t.conversationID == "" || t.turn <= 0 {
		return
	}
	turnStatus := status
	if turnStatus == "" {
		turnStatus = "failed"
	}
	turnResult, err := t.plugin.store.capture(
		sourceID,
		t.cfg.destinationFingerprint,
		recordEnvelope{
			EntityType: entityTurn,
			EntityID:   t.turnID,
			Revision:   2,
			MetricAt:   timestamp(at),
			OccurredAt: timestamp(at),
			Payload:    turnTerminalPayload(nil, turnStatus, at),
		},
	)
	if err != nil {
		logf("capturing terminal turn for provider %s: %v", t.providerID, err)
		return
	}
	if turnResult.written {
		t.plugin.uploader.notify()
	}
	if t.turnID == "" || t.conversationID == "" {
		return
	}
	assistantID := messageAssistantEntityID(t.turnID, t.entityID)
	if assistantID == "" {
		return
	}
	assistantStatus := status
	if assistantStatus == "" {
		assistantStatus = "failed"
	}
	assistantResult, err := t.plugin.store.captureIfAbsent(
		sourceID,
		t.cfg.destinationFingerprint,
		recordEnvelope{
			EntityType: entityMessage,
			EntityID:   assistantID,
			Revision:   1,
			MetricAt:   timestamp(at),
			OccurredAt: timestamp(at),
			Payload:    messageAssistantPayload(t.conversationID, t.turnID, assistantStatus, at),
		},
	)
	if err != nil {
		logf("capturing assistant message for provider %s: %v", t.providerID, err)
		return
	}
	if assistantResult.written {
		t.plugin.uploader.notify()
	}
}

func candidateUsage(responses []*responseObservation) (usageSnapshot, bool, string) {
	var latest usageSnapshot
	var have bool
	var resolvedModel string
	for _, response := range responses {
		snapshot, ok := response.snapshot()
		if snapshot.resolvedModel != "" {
			resolvedModel = snapshot.resolvedModel
		}
		if ok {
			latest, have = snapshot, true
		}
	}
	if latest.resolvedModel == "" {
		latest.resolvedModel = resolvedModel
	}
	return latest, have, resolvedModel
}

func candidateStatus(finish usage.AttemptFinish, last *responseObservation) string {
	if usage.CanceledBy(finish.Status, finish.Error) {
		return "cancelled"
	}
	if last == nil {
		return "failed"
	}
	if last.status < 200 || last.status >= 300 {
		return "failed"
	}
	if last.failed() {
		return "failed"
	}
	// The candidate's final status is the gateway's outcome, which may be a
	// local failure even when the upstream response itself was 2xx (for
	// example a reply that was not the promised event stream). Do not use a
	// non-empty error string alone: successful replies can carry one.
	if finish.Status == 0 && finish.Error != "" {
		return "failed"
	}
	if finish.Status != 0 && (finish.Status < 200 || finish.Status >= 300) {
		return "failed"
	}
	if !last.hasBody {
		// A successful reply with no body is still a completed request:
		// its usage is unknown, not partial.
		return "completed"
	}
	switch last.terminal() {
	case "failed":
		return "failed"
	case "partial":
		return "partial"
	case "completed":
		return "completed"
	}
	if last.earlyClose() {
		// A stream the consumer closed before its end is the incomplete
		// stream FR-026 names; a non-streaming body closed before EOF was
		// never read, which FR-024 calls a read failure.
		if last.streaming {
			return "partial"
		}
		return "failed"
	}
	if last.streaming {
		return "partial"
	}
	return "completed"
}

type observedBody struct {
	body     io.ReadCloser
	response *responseObservation
}

func (b *observedBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	if n > 0 {
		b.response.push(p[:n])
	}
	switch {
	case err == io.EOF:
		b.response.reachedEOF()
	case err != nil:
		b.response.failedRead()
	}
	return n, err
}

func (b *observedBody) Close() error {
	b.response.closedWithoutEOF()
	return b.body.Close()
}
