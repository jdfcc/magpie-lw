# Research: Provider-Scoped Usage Reporting

**Feature**: `001-provider-usage-reporting`

**Date**: 2026-12-02

This document records the decisions that turn the feature specification into a
design. Each decision is grounded in the WellCode 0.1.18 artifacts, the
current magpie source, or both. The plan does not treat comments, product
descriptions, or an older protocol revision as evidence when the shipped
artifacts disagree.

## R-001: Use WellCode 0.1.18's shipped behavior as the compatibility baseline

**Decision**: Implement the batch protocol, record shape, scheduler, queue
semantics, and acknowledgement behavior observed in the WellCode 0.1.18
server artifacts, especially `usage-collector.js`, `model-usage.js`, and the
usage schema in `index.js`.

**Rationale**: The feature is explicitly a compatibility feature. The shipped
runtime is the only authority for field names, terminal states, retry timing,
and wire-level acknowledgement behavior. It also exposes details that a prose
summary can miss, such as the exact token completeness rule and the fact that
an empty acknowledgement array is valid.

**Alternatives considered**:

- Implement from the existing `WellCode-上报逻辑梳理.md` alone. Rejected
  because it is a useful map, not the executable contract, and it has already
  required corrections against the shipped code.
- Use a new magpie-specific protocol. Rejected because the existing remote
  service is required to accept the result without a second integration.

## R-002: 0.1.18 has no `sending` outbox state

**Decision**: Persist outbox states as `pending` and `quarantined` only.
Do not add a `sending` state or a startup recovery step for an interrupted
send.

**Rationale**: A batch is selected from `pending` rows while the uploader
holds the batch in memory. If the process exits after the HTTP request leaves
but before the acknowledgement is committed, the rows remain pending. On the
next run the service may answer `duplicate` or `obsolete`, which the client
can process idempotently. Adding a local `sending` state would invent a state
the service does not know and would require recovery logic that 0.1.18 does
not have.

**Alternatives considered**:

- Add `sending` as an implementation convenience. Rejected because it makes
  crash recovery and ACK matching diverge from the reference.
- Hold a long-lived in-memory lease for a batch. Rejected because a crash
  would lose the lease and change retry behavior.

## R-003: Limit the first release to HTTP Chat and Responses

**Decision**: Report only actual outbound protocols `openai-chat` and
`openai-responses`. `/v1/responses/compact` and `/responses/compact` are
Responses requests and use `openai-responses`. Anthropic Messages,
`count_tokens`, WebSocket traffic, and every other protocol produce no
usage-reporting record.

**Rationale**: These are the two protocols the WellCode parser can map
without inventing semantics. The gateway has many protocol converters and
transport paths; limiting the contract keeps the implementation honest and
prevents malformed records from reaching a schema that only accepts the
declared capabilities.

**Alternatives considered**:

- Include Anthropic now because the schema can represent it. Rejected
  because the capability set and token-field mapping in this feature are
  intentionally scoped to the two OpenAI wire protocols.
- Include WebSocket because the gateway observes it elsewhere. Rejected
  because WebSocket does not have the same HTTP response-body lifecycle and
  would require a separate frame-level design.

## R-004: Select providers by stable ID, at candidate granularity

**Decision**: Store the selected providers as a set of stable provider IDs.
Trim and split the configured comma-separated list, drop empty entries, and
compare IDs exactly. A candidate is eligible only when its `provider.Provider`
ID is in the set. Do not match display names, model aliases, routing-group
names, or the final response.

**Rationale**: Stable IDs survive renames and are already the identity used
by the routing layer. Candidate granularity is the only point where the
gateway knows both which provider will actually be asked and whether a real
upstream HTTP request will occur.

**Alternatives considered**:

- Filter by provider name. Rejected because names are presentation data and
  may collide or change.
- Filter by the client's requested model. Rejected because a model can be
  served by multiple providers and a routing group can select a different
  member.
- Filter at the end of the request and undo failed attempts. Rejected because
  it would create transient records and make outbox accounting incorrect.

## R-005: Snapshot configuration when a candidate starts

**Decision**: At the start of each routing candidate, take an immutable
snapshot of the current reporting configuration and selected-provider set.
The candidate keeps that snapshot through all internal upstream requests.
Configuration changes affect only candidates that begin later.

**Rationale**: A request is long-lived and can span a stream, retries, and a
fallback. Reading the config at every upstream retry would make one record
change destination or provider attribution midway through its life. A
snapshot gives one coherent owner to the record and makes the persisted
destination boundary explicit.

**Alternatives considered**:

- Read the latest configuration before each `p.Do`. Rejected because one
  candidate could then be split across two destinations.
- Read configuration only once per client request. Rejected because a
  fallback is a new candidate and must be judged independently.

## R-006: Add an optional attempt-level observer contract without breaking `Observer`

**Decision**: Keep the existing `usage.Observer` and `usage.Watch`
interfaces unchanged. Add an optional interface in `internal/usage`:

```go
type AttemptObserver interface {
    BeginAttempt(AttemptStart) AttemptTrace
}

type AttemptTrace interface {
    Start(protocol string)
    Response(res *http.Response, protocol string)
    Finish(AttemptFinish)
}
```

The gateway type-asserts observers that implement `AttemptObserver`. Existing
observers continue to receive request-level `Begin`, `Attempt`, `End`, and
`Ledger` callbacks.

**Rationale**: The existing observer stops at the routing-attempt level and
does not expose the actual upstream request, response body, or protocol. A
new interface is less invasive than changing `Watch.Attempt` and avoids
breaking OTel or community observers.

**Alternatives considered**:

- Put body parsing into `usage.Record`. Rejected because that record is
  written after the gateway has already consumed the reply and would create
  a second route-level accounting path.
- Add optional methods directly to `Watch`. Rejected because every existing
  implementer would need to know about a feature it does not use.

## R-007: `Start` marks the first real supported upstream request, and is idempotent

**Decision**: The gateway creates an attempt trace when the routing candidate
begins, but the trace does not create a persistent record until `Start` is
called. `Start` is called after `p.Sign`, the revoked-sign-in check, endpoint
selection, request construction, and the local adaptation checks, immediately
before `p.Do`. Record creation is idempotent: repeated calls never create a
second record, reset `startedAt`, or lose accumulated state. Each supported
call still records the protocol it is about to send, so the terminal payload
uses the last protocol actually sent by the candidate.

**Rationale**: A candidate can be rejected locally after a provider has been
selected. WellCode captures at the boundary of its `fetch`, but magpie must
capture at the boundary of a real upstream request to honor the feature's
"actually reached this provider" rule. Calling `Start` at every `p.Do` call
is safe because the first supported request is the record's origin, while an
in-candidate endpoint or protocol fallback must leave the record describing
the request that actually finished.

**Alternatives considered**:

- Capture at candidate entry. Rejected because no endpoint, a signing
  failure, or a local refusal would create a record for an upstream request
  that never left.
- Capture after `p.Do` returns. Rejected because a connection failure or a
  process crash would lose the fact that a request was attempted.

## R-008: Every actual response is observed; one candidate produces one record

**Decision**: Pass every non-nil response returned from an upstream `p.Do`
to `Trace.Response`, including non-2xx responses and responses later replaced
by an in-candidate retry. Call `Trace.Finish` exactly once when the candidate
ends. Merge all upstream snapshots into the same record; the last valid usage
snapshot wins. Do not add token counts across retries.

Helper rounds that inherit the candidate's context and use the same provider,
including `searchReply`/`searchRounds` and continuation requests, stay in the
outer candidate's record. A nested `s.serve`, such as `advise`, always installs
its own candidate handle; the advisor's routing is therefore evaluated
independently and produces its own record when its actual provider is
selected. A candidate moved aside before `s.attempt` has no record because
`Start` never ran. The gateway finishes an attempted candidate when routing
moves away from it and releases every remaining candidate handle in the
request's final defer.

**Rationale**: `forward` and `forwardOnce` contain many retry paths: auth
retry, missing `/v1`, body/image fitting, token-field retry, and dictionary
retry. They are one routing candidate. Treating each as a separate record
would double count usage, while keeping only the last response would lose a
valid usage snapshot from an earlier response that the final retry did not
repeat.

**Alternatives considered**:

- One record per `p.Do`. Rejected by the feature specification and by
  WellCode's per-request identity semantics.
- Sum usage across retries. Rejected because usage is a snapshot, not a
  delta, and a retry can repeat the same request.

## R-009: Observe the original response body with a transparent reader

**Decision**: Wrap the existing response body reader in a transparent
observer. Read each chunk once, pass the same bytes to the existing gateway
reader, and preserve stream backpressure. Do not tee into a second stream,
spool the whole reply, replay a response, or replace the body with a stored
copy.

**Rationale**: The gateway's response path already streams bytes to the
agent and may apply compression, protocol translation, and capture logic.
Reading a second copy would change timing, memory use, and possibly the
client's output. A transparent reader can parse the bytes while leaving the
downstream behavior intact.

**Alternatives considered**:

- Use `io.TeeReader` plus a whole-body buffer. Rejected because it has
  unbounded memory and loses streaming.
- Ask the existing body capture for `WholeBodies`. Rejected because the
  plugin must use `NoBodies` and must not keep full request or response
  content.
- Use an HTTP `Response` tee. Rejected because the gateway does not have a
  tee point and a duplicate stream would be observable to the caller.

## R-010: Parse usage with WellCode's snapshot and 2 MiB rules

**Decision**: Use a protocol-aware parser with the same observable rules as
`model-usage.js`:

- Chat maps `prompt_tokens`, `completion_tokens`,
  `prompt_tokens_details.cached_tokens`, and
  `completion_tokens_details.reasoning_tokens`.
- Responses maps `input_tokens`, `output_tokens`,
  `input_tokens_details.cached_tokens`, and
  `output_tokens_details.reasoning_tokens`.
- `total_tokens` is used when valid; otherwise input + output is used only
  when both are valid.
- A usage object replaces the previous snapshot. An empty object is ignored.
- A non-streaming response accumulates at most 2 MiB of body bytes.
- A streaming response counts bytes since the last successful SSE frame
  decode; a frame decode resets the counter to zero. More than 2 MiB between
  frames disables parsing for that response and preserves the last valid
  snapshot.
- `finish` flushes the decoder and any final SSE frame.

**Rationale**: These are the reference parser's exact memory and snapshot
semantics. In particular, resetting on a frame rather than on every chunk is
observable with a large SSE event split across many reads.

**Alternatives considered**:

- Parse only the final JSON response. Rejected because Responses streams
  carry usage in SSE frames.
- Count bytes per read and reset immediately. Rejected because it differs
  from the shipped parser's frame-based budget.
- Treat timeout or parse failure as a fatal record failure. Rejected because
  WellCode preserves the record and falls back to `unknown`.

## R-011: Use the reference terminal-state precedence

**Decision**:

Apply the parser's terminal markers in this order for each decoded event:

1. `value.error`, `type: "error"`, and `type: "response.failed"` set
   `failed` unconditionally.
2. `type: "response.incomplete"` and `status: "incomplete"` set `partial`
   unconditionally. This runs after the failure check, so one event carrying
   both markers ends as `partial`.
3. `type: "response.completed"` and `status: "completed"` set `completed`
   only when no terminal state is already set.
4. `[DONE]` sets `completed` only when no terminal state is already set.

The order across events is therefore observable: failure followed by
incomplete is `partial`, while incomplete followed by failure is `failed`.
Neither `response.completed` nor `[DONE]` overwrites a state already set.

For the candidate outcome:

- For Responses, inspect `value.response` when present; otherwise inspect
  the event object itself.
- A non-2xx HTTP response, transport error, or response read error makes the
  candidate `failed`.
- Only the exact `usage.AgentCanceled` condition together with status 499
  makes the candidate `cancelled`. A magpie-internal timeout that also uses
  499 remains `failed`.
- A successful stream with no explicit terminal marker is `partial`; a
  successful non-streaming body is `completed`; a successful response with
  no body is `completed` with `unknown` usage.

**Rationale**: This mirrors the reference parser and the gateway's existing
canceled distinction. In particular, the reference assigns failure and
incomplete markers sequentially rather than giving failure a permanent
priority. It avoids charging a failed upstream response as a successful
completed request and avoids labeling an internal deadline as a user
cancellation.

**Alternatives considered**:

- Treat every 499 as cancelled. Rejected because the gateway already has a
  deliberate distinction between an agent's cancel and its own deadline.
- Treat failure as permanently dominant or let a later `response.completed`
  overwrite it. Rejected because the reference applies incomplete and failure
  in source order, and only completion and `[DONE]` are conditional.

## R-012: Build records as `model_request` and merge snapshots by revision

**Decision**: Each candidate has one UUID `entityId`. The first supported
`Start` writes revision 1 with:

```json
{
  "identity": {
    "connectionId": "<stable provider ID>",
    "modelId": "<routed model or unknown>"
  },
  "status": "running",
  "startedAt": "<UTC>",
  "usageStatus": "unknown"
}
```

`Finish` writes revision 2 with the final status, `finishedAt`, the last
valid usage snapshot, `usageSource: "upstream_proxy"`, and
`mappingVersion: 1`. The payload is merged, not replaced. `metricAt` stays
the first capture time; `occurredAt` moves to the latest capture time. A
canonicalized identical payload does not create another revision. The
record, including its JSON envelope, must serialize to at most 8192 bytes.

**Rationale**: This is the reference capture model and makes duplicate
finish signals harmless. A stable-format hash allows a repeated completion
event to be ignored without relying on object identity.

**Alternatives considered**:

- Append a new record for each event. Rejected because the service expects
  revisions of one entity and would have to infer which one is current.
- Use a random ID per request attempt. Rejected because candidate-internal
  retries must merge into one record.

## R-013: Bind records to a destination fingerprint

**Decision**: Compute a destination fingerprint as the SHA-256 of the UTF-8
concatenation of `endpoint`, `batchPath`, `runtimeId`, and credential, in
that order. Store the fingerprint on `usage_entity_state` and
`usage_outbox`. Select and acknowledge batches only for the active
fingerprint. Keep records for other fingerprints until the original
destination is configured again or the seven-day retention rule removes
them.

**Rationale**: A source is stable per runtime/owner, but a different
endpoint or credential must not receive old payloads. A hash provides a
non-secret local partition key while keeping the source ID stable across
normal restarts.

**Alternatives considered**:

- Store the plaintext credential next to every row. Rejected because it
  expands secret exposure.
- Construct a new source for every destination. Rejected because the
  reference source ID is tied to runtime and owner, and changing it would
  break stable idempotency across destination restores.
- Drop old records immediately on a destination change. Rejected because
  the spec requires them to survive until the original configuration returns
  or retention expires.

## R-014: Reuse WellCode's SQLite shape, with destination isolation

**Decision**: Keep the reference tables:

- `usage_source`
- `usage_entity_state`
- `usage_outbox`

Add `destination_fingerprint` to entity state and outbox, and include it in
their keys. Use `appdir.Config()/usage-reporting.sqlite`, one SQLite
connection, WAL, `busy_timeout(10000)`, `synchronous(NORMAL)`, and immediate
transactions. Use the same payload merge, canonical hash, revision,
terminal-state, outbox, saved-point, and retention rules.

**Rationale**: Reusing the reference structure makes the persisted state
easy to compare with WellCode and supports restart-safe delivery. The
fingerprint column is the minimum change needed to prevent cross-destination
delivery, which the original single-destination model does not need.

**Alternatives considered**:

- A new normalized relational schema. Rejected because it adds mapping work
  and makes record-to-reference comparisons harder.
- One database per destination. Rejected because source identity and
  `sourceId` would fragment across configuration changes.

## R-015: Load plugin configuration independently of `Apply`

**Decision**: The plugin registers a lightweight observer while active and
reads the current `usage-reporting` row from `plugins.yml` through the
plugin-runtime APIs on a low-frequency basis. A successful read refreshes
the configuration cache. A read or parse failure keeps the last valid
configuration. If no valid configuration has ever been read, reporting is
disabled.

**Rationale**: `pluginrt.Reconcile` does not re-run `Apply` for a plugin that
stays Active when its settings change. Reading the file is the supported way
to make the Settings form effective without changing the runtime's lifecycle
semantics.

**Alternatives considered**:

- Require the user to toggle the plugin off and on after changing settings.
  Rejected because it is surprising and breaks the expected Settings flow.
- Read `plugins.yml` on every request. Rejected because it adds avoidable
  disk I/O to the request path.
- Cache only in memory and never reload. Rejected because the Settings form
  would not take effect.

## R-016: Keep the observer active while the plugin is active and make disabled reporting a no-op

**Decision**: `Apply` registers the observer whenever the plugin is active.
`BeginAttempt` returns nil when reporting is disabled, required settings are
invalid, or the selected-provider set is empty. Do not depend on re-applying
the plugin to pick up an enable/disable change. `Bodies()` returns
`usage.NoBodies` unconditionally.

**Rationale**: This preserves the plugin-runtime lifecycle and allows the
Settings switch to work without a restart. Returning nil from the attempt
hook is cheaper than creating a trace that can never produce a record.

**Alternatives considered**:

- Register/unregister the observer on every settings change. Rejected
  because the runtime does not call `Apply` on an active plugin's config
  change and an unregister/register race could drop in-flight attempts.
- Capture bodies because they might be useful later. Rejected because the
  feature does not need them and `NoBodies` is the privacy-preserving
  default.

## R-017: Make the batch path configurable and protect secrets

**Decision**: Expose `batchPath` as a settings field with
`/api/runtime/usage/batches` as its default. Treat it as a path appended to
the validated base endpoint, not as a hard-coded API constant. Never log the
runtime credential or provider secrets. Rely on the existing plugin config
writer's `0600` file and `0700` parent-directory permissions, and do not put
the credential in SQLite records or batch metadata.

**Rationale**: The repository's backend rules ask for configurable API
paths, and deployments may put the runtime service behind a different
prefix. The credential is already stored in `plugins.yml`; repeating it in
logs or payloads would increase exposure without benefit.

**Alternatives considered**:

- Hard-code the path. Rejected by the project's configuration rule and by
  deployment reality.
- Store the credential in the SQLite database for uploader reuse. Rejected
  because the config file is the single secret source and the database need
  not hold it.

## R-018: Exclude non-candidate direct upstream paths

**Decision**: Do not attach attempt traces to direct `p.Do` paths outside
the candidate loop, including `decide.go`, `codex_backend.go`,
`deepseek_files.go`, `draw*.go`, `embeddings.go`, `native.go`, `search*.go`,
and `video.go`. Also exclude held responses that never reached upstream,
queue waits and refusals, local endpoint failures, signing failures, revoked
sign-ins, Claude Subscription's Anthropic path, `count_tokens`, WebSockets,
and all unsupported protocols.

**Rationale**: These paths do not have the same routing-candidate semantics
and often have no stable selected provider. Observing them would either
misattribute traffic or create records for requests that never left the
gateway. The candidate loop plus `Start` immediately before `p.Do` gives a
narrow and explainable boundary.

**Alternatives considered**:

- Instrument all `p.Do` calls and filter later. Rejected because filtering
  after side effects still risks records for local-only paths and complicates
  provider attribution.
- Add a provider ID to every direct path. Rejected because those paths may be
  internal helpers or subscription clients with no stable provider ID.

## R-019: Verify with the existing harness and a manual contract walkthrough

**Decision**: Do not add new unit tests for this feature, following the
user's stated preference. Verification will use the existing Go build, vet,
formatter, and test commands plus the quickstart's manual scenarios against
a disposable local collector and SQLite database.

**Rationale**: The feature crosses a large existing gateway and plugin
runtime; the user explicitly asked not to add tests. Existing tests still
need to pass, and the quickstart exercises the externally observable
behaviors that the new code must not break.

**Alternatives considered**:

- Add a new unit-test suite for every retry and parser branch. Rejected by
  the explicit preference and because it would enlarge the change beyond the
  requested implementation.
- Ship without any verification. Rejected because the feature changes
  request-path behavior and persistence.
