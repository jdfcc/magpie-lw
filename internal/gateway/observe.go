package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yetone/magpie/internal/access"
	"github.com/yetone/magpie/internal/provider"
	"github.com/yetone/magpie/internal/usage"
)

// observed is a request the registered observers watch (usage.Observer,
// the gateway's observer point): what each one's Begin answered.
type observed struct {
	watches []usage.Watch
	routeID int64
	// keyName is the gateway key the request came with, by the name the
	// user gave it (access.Identity.KeyName), never its secret; "" without
	// one. Each span carries it as the ledger's row does (CallerKeyName).
	keyName string
}

type observedKey struct{}

type candidateAttemptKey struct{}

// observedAttemptStart derives the stable conversation and user-turn
// identity a model-request report carries. It runs only when an attempt
// observer is registered. affinityID already prefers the agent's native
// session header, then X-Magpie-Session, then the opening's hash; turnOf is
// the same user-turn ordinal routing uses for session affinity.
func observedAttemptStart(callerAgent, agent string, from provider.Protocol, header http.Header, body []byte) usage.AttemptStart {
	conversationID := observedEntityID(affinityID(header, body))
	agentID := strings.TrimSpace(callerAgent)
	if agentID == "" {
		agentID = strings.TrimSpace(agent)
	}
	if agentID == "" {
		agentID = "unknown"
	}
	turn, within := turnOf(from, body)
	purpose := "unassociated"
	if conversationID != "" {
		purpose = "conversation"
	}
	return usage.AttemptStart{
		Agent:          observedEntityID(agentID),
		ConversationID: conversationID,
		Turn:           turn,
		WithinTurn:     within,
		Purpose:        purpose,
	}
}

// observedEntityID keeps an id inside the collector's 1..200 character
// limit. A long header value is replaced by a stable hash rather than cut,
// so two conversations that differ only after the cut stay distinct.
func observedEntityID(id string) string {
	if id == "" || utf8.RuneCountInString(id) <= 200 {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	return "magpie-id-" + hex.EncodeToString(sum[:16])
}

// candidateTraces asks the optional attempt observers about one routing
// candidate. They are asked once per candidate, even if routing moves the
// candidate back into the loop for another try.
func candidateTraces(start usage.AttemptStart) []usage.AttemptTrace {
	observers := usage.Observers()
	if len(observers) == 0 {
		return nil
	}
	var traces []usage.AttemptTrace
	for _, ob := range observers {
		aob, ok := ob.(usage.AttemptObserver)
		if !ok {
			continue
		}
		if tr := aob.BeginAttempt(start); tr != nil {
			traces = append(traces, tr)
		}
	}
	return traces
}

// attemptsObserved says whether any registered observer wants the upstream
// attempt metadata. It keeps the conversation hash and turn parse off the
// gateway's request path when no such observer is active.
func attemptsObserved() bool {
	for _, ob := range usage.Observers() {
		if _, ok := ob.(usage.AttemptObserver); ok {
			return true
		}
	}
	return false
}

// withCandidateTraces marks the context only for the call that may reach
// the upstream. It always replaces an earlier candidate handle, so a
// nested serve cannot inherit the outer request's candidate. Direct p.Do
// paths outside the candidate loop never carry these traces.
func withCandidateTraces(ctx context.Context, a *candidateAttempt) context.Context {
	return context.WithValue(ctx, candidateAttemptKey{}, a)
}

// candidateAttempt is the request's handle on one routing candidate. Its
// traces are shared by every retry of that candidate and finished once.
type candidateAttempt struct {
	providerID string
	mu         sync.Mutex
	traces     []usage.AttemptTrace
	attempted  bool
	settled    bool
	status     int
	err        string
	errType    string
	done       bool
}

// beginCandidateAttempt always returns a handle, even when no observer
// watches the candidate: an empty handle still shadows an outer request's
// candidate context and remembers that this candidate's configuration was
// already checked.
func beginCandidateAttempt(start usage.AttemptStart) *candidateAttempt {
	return &candidateAttempt{providerID: start.ProviderID, traces: candidateTraces(start)}
}

// markAttempted records that routing reached s.attempt for this candidate.
// A candidate can be moved aside before this happens and put back later;
// only a candidate that was actually attempted is settled when routing
// moves off it.
func (a *candidateAttempt) markAttempted() {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.attempted = true
	a.mu.Unlock()
}

// wasAttempted says whether routing reached s.attempt for this candidate.
func (a *candidateAttempt) wasAttempted() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.attempted
}

// settle remembers the outcome routing had for this candidate when it moved
// away. A candidate can be put back for another attempt, so this is not yet
// its final outcome; the next boundary, or serve's final defer, replaces it.
func (a *candidateAttempt) settle(status int, err, errType string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.attempted && !a.done {
		a.settled = true
		a.status = status
		a.err = err
		a.errType = errType
	}
	a.mu.Unlock()
}

// finish ends the candidate with the outcome routing settled on. During
// the walk it is called when routing moves off a candidate that was
// attempted and is not queued for another try; the final defer calls it for
// every handle created, including candidates that never reached the
// upstream, so observer state is always released. A stored outcome from an
// earlier boundary wins over the request's final outcome. Repeated calls do
// nothing.
func (a *candidateAttempt) finish(status int, err, errType string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.done {
		a.mu.Unlock()
		return
	}
	a.done = true
	if a.settled {
		status, err, errType = a.status, a.err, a.errType
	}
	traces := a.traces
	a.mu.Unlock()
	finish := usage.AttemptFinish{Status: status, Error: err, ErrType: errType}
	for _, tr := range traces {
		tr.Finish(finish)
	}
}

// upstreamTrace returns the candidate's traces when protocol is one this
// feature reports and the request is for the candidate's own provider. No
// trace is returned for a non-candidate request, a helper request another
// provider serves, an unsupported wire protocol or a token-counting
// request.
func upstreamTrace(ctx context.Context, providerID, protocol, path string) *candidateAttempt {
	if protocol != "openai-chat" && protocol != "openai-responses" {
		return nil
	}
	if countsTokens(path) {
		return nil
	}
	a, _ := ctx.Value(candidateAttemptKey{}).(*candidateAttempt)
	if a == nil || a.providerID != providerID {
		return nil
	}
	return a
}

func startAttempt(ctx context.Context, providerID, protocol, path string) {
	if a := upstreamTrace(ctx, providerID, protocol, path); a != nil {
		for _, tr := range a.traces {
			tr.Start(protocol)
		}
	}
}

// downAttempt hands every real upstream response to the candidate's
// traces. It runs after gotDown, so the observer's reader sits outside the
// gateway's byte counter and sees the same bytes the gateway reads.
func downAttempt(ctx context.Context, providerID string, res *http.Response, protocol, path string) *http.Response {
	if a := upstreamTrace(ctx, providerID, protocol, path); a != nil && res != nil {
		for _, tr := range a.traces {
			tr.Response(res, protocol)
		}
	}
	return res
}

func observedProtocol(to provider.Protocol) string {
	switch to {
	case provider.Chat:
		return "openai-chat"
	case provider.Responses:
		return "openai-responses"
	}
	return ""
}

// observeRequest asks each observer whether it watches the request. With
// none watching it is nil, and its calls do nothing.
func observeRequest(r *http.Request, kind string, body []byte) (*http.Request, *observed) {
	observers := usage.Observers()
	if len(observers) == 0 {
		return r, nil
	}
	// the agent it is recorded as, another magpie's own (callerFrom)
	agent := callerOf(r).agent
	who := access.Caller(r.Context())
	q := usage.Request{Header: r.Header, Agent: agent, Session: observedSession(r.Header), Kind: observedKind(claudeCodeAs(r, agent), kind, body),
		Plain: local(r) && who.KeyID == "" && callerOf(r).via == ""}
	o := &observed{keyName: who.KeyName}
	for _, ob := range observers {
		if w := ob.Begin(q); w != nil {
			o.watches = append(o.watches, w)
		}
	}
	if len(o.watches) == 0 {
		return r, nil
	}
	return r.WithContext(context.WithValue(r.Context(), observedKey{}, o)), o
}

// Prefer the native client session: routing overrides need not name its store.
func observedSession(h http.Header) string {
	if id := nativeSessionOf(h); id != "" {
		return id
	}
	return sessionOf(h)
}

// claudeCodeAs is agent, or "claude" for Claude Code an app runs under its
// own key (claudeCodeInside).
func claudeCodeAs(r *http.Request, agent string) string {
	if claudeCodeInside(r, agent) {
		return "claude"
	}
	return agent
}

// Claude's tool-less small tasks (titles, suggestions, haiku helpers) may
// reuse the parent session but aren't recorded in its transcript. Keep their
// gateway spans; a model name alone doesn't identify a helper or a subagent.
func observedKind(agent, kind string, body []byte) string {
	if kind == "" && (agent == "claude" || agent == "claude-desktop") && small(body) && !hasTools(body) {
		return "auxiliary"
	}
	return kind
}

// inferredKind is the kind of Claude Code's helper requests it names
// nowhere in the request: its auto mode classifier and its AgentSummary,
// told by their content. They are recorded as inferred
// (usage.InferredSuffix), never as the client's word; "" for any other.
// Claude Code's is told as claudeCodeAsks tells it, so one another magpie
// passed on is told too: a Remote magpie recorded its helpers unmarked
// (recih, #7852).
func inferredKind(r *http.Request, from provider.Protocol, body []byte) string {
	if from != provider.Anthropic || !claudeCodeAsks(r) {
		return ""
	}
	switch {
	case autoModeClassifierAsk(body):
		return usage.KindAutoMode + usage.InferredSuffix
	case agentSummaryAsk(body):
		return usage.KindAgentSummary + usage.InferredSuffix
	}
	return ""
}

// agentSummaryAsk reports whether body, a Messages API request, is Claude
// Code's AgentSummary: the sub-agent's conversation with a last user
// message that ends in the ask for a few words of progress ("Describe
// your most recent action in 3-5 words."). The bytes are looked at first:
// every request passes here.
func agentSummaryAsk(body []byte) bool {
	if !bodyHas(body, "3-5 words") {
		return false
	}
	req, err := parseAnthropic(body)
	return err == nil && agentSummaryReq(req)
}

func (o *observed) end(call Call, millis int64) {
	if o == nil {
		return
	}
	rec := usage.Record{RouteID: o.routeID, Time: call.Time, Agent: call.Agent, Model: call.Model, Status: call.Status, Millis: millis, CallerKeyName: o.keyName}
	canceledAs(&rec, call.Status, call.Error)
	for _, w := range o.watches {
		w.End(rec)
	}
}

// Called for every routing attempt, including unbilled failures and retries.
// Its timing is the attempt's, not the whole request's ledger duration.
func (o *observed) attempt(call Call, attempt Try, providerID, effort string, held *holdWriter, capture *captureResponseWriter) {
	if o == nil {
		return
	}
	u := call.Usage.billed()
	rec := usage.Record{RouteID: o.routeID, Time: attempt.Start, Agent: call.Agent,
		Provider: providerID, Model: attempt.Model, Requested: call.Model, Served: u.Served, Effort: effort,
		Input: u.Input, Output: u.Output, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite, CacheUnknown: u.cacheNotCounted(), Reasoning: u.Reasoning,
		Millis: time.Since(attempt.Start).Milliseconds(), Status: attempt.Status, TTFT: attempt.TTFT, FirstText: attempt.FirstText, FirstReasoning: attempt.FirstReasoning, ReasoningHidden: attempt.ReasoningHidden, CallerKeyName: o.keyName}
	canceledAs(&rec, attempt.Status, attempt.Error)
	if wanted := usage.ObservedBodies(); wanted != usage.NoBodies {
		bodies := call
		if wanted == usage.WholeBodies {
			if !held.passing {
				bodies.wholeOut = held.held.Bytes()
				bodies.wholeOutCut = false
			} else if capture.whole != nil {
				bodies.wholeOutCut = capture.whole.cut()
				if data, err := capture.whole.read(); err == nil {
					bodies.wholeOut = data
				}
			}
		}
		// The reply's first callBodyLimit bytes, copied once, unless the
		// whole reply goes instead: the capture is held to that limit
		// already, and a held reply is cut to it here. Each went through a
		// capturedBody again too, three more copies of up to 256 KiB an
		// attempt, made for a whole body as well and then not sent.
		if bodies.wholeOut == nil {
			if held.passing {
				bodies.ResponseBody, bodies.ResponseTruncated = capture.body.text(), capture.body.truncated
			} else {
				bodies.ResponseBody, bodies.ResponseTruncated = captureRequestBody(held.held.Bytes())
			}
		}
		withBodies(&rec, &bodies)
	}
	for _, w := range o.watches {
		w.Attempt(rec)
	}
}
