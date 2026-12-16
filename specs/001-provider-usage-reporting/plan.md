# Implementation Plan: Provider-Scoped Usage Reporting

**Branch**: `001-provider-usage-reporting` | **Date**: 2026-12-02 | **Spec**: [spec.md](./spec.md)

**Input**: Feature specification from `/specs/001-provider-usage-reporting/spec.md`

## Summary

Add a built-in `usage-reporting` plugin that records `model_request` usage for
exactly the stable provider IDs the user selected, persists each record in a
durable outbox, and uploads batches to a WellCode-compatible endpoint.

The gateway integration is candidate-scoped: a record is created only when a
routing candidate actually reaches a supported upstream request for a selected
provider. Every upstream request made inside that candidate is merged into one
record, while each selected-provider candidate reached during fallback gets its
own record. Unselected providers and local failures before `p.Do` leave no
record.

Delivery follows WellCode 0.1.18: JSON batches, the documented runtime headers,
top-level ACK processing, a single in-flight upload, bounded batching, retry
backoff, authentication suspension, quarantine, and restart recovery. The
request path only observes and performs small local writes; uploads and parsing
of response usage never block the proxied response.

## Technical Context

| Area | Decision |
| --- | --- |
| Language | Go `1.26.8` |
| Primary dependencies | Go standard library; `modernc.org/sqlite v1.61.0`; `github.com/google/uuid v1.6.0` |
| Existing packages | `internal/pluginrt`, `internal/usage`, `internal/gateway`, `internal/appdir`, `internal/sqlitedb` |
| Storage | SQLite at `appdir.Config()/usage-reporting.sqlite`, one open connection |
| Configuration | Built-in plugin settings in `plugins.yml`; secret-bearing file already written `0600` |
| Testing | Existing `go vet` / `go test` harness plus the manual contract walkthrough in [quickstart.md](./quickstart.md); no new unit tests per the user's instruction |
| Target | Desktop local gateway on Windows, macOS and Linux |
| Request-path budget | Small local writes only; no complete response-body buffering; at most 2 MiB of usage-parser input per candidate |
| Delivery | Asynchronous batches from a durable outbox; at most one upload in flight; reporting network never waits on a proxied request |
| Compatibility | WellCode `0.1.18` batch shape and ACK semantics |
| Scope identity | Stable `p.ID` / `c.p.ID` provider identifiers, never display names |
| Security | Do not log the runtime credential, authorization header or response bodies |

No unresolved technical choices remain. The specification contains no
`NEEDS CLARIFICATION` markers.

## Constitution Check

### Gate sources

`.specify/memory/constitution.md` is an unapproved project-template artifact and
is not a valid gate. The design is checked against the repository's effective
project rules instead:

- [LESSONS.md](../../LESSONS.md)
- [docs/code-standards.md](../../docs/code-standards.md)
- [docs/subsystems/README.md](../../docs/subsystems/README.md)
- [docs/subsystems/plugin-runtime.md](../../docs/subsystems/plugin-runtime.md)

### Pre-Phase 0 check

| Gate | Result |
| --- | --- |
| Preserve documented subsystem behavior | Pass. The existing `usage.Observer` and `usage.Watch` remain unchanged; attempt-level observation is an optional extension. |
| Keep request behavior and response bytes intact | Pass. The response body is transparently wrapped for observation, never replaced or buffered whole, and observer failures cannot fail a request. |
| Avoid unnecessary complexity | Pass. The feature reuses the plugin runtime, app directory, SQLite driver and gateway routing structures. |
| Prefer configuration over hardcoded API paths | Pass. `batchPath` is a plugin setting. |
| Reuse existing authentication only | Pass. The batch request sends only the WellCode headers `x-code-runtime-id` and `Authorization: Bearer <runtimeCredential>`. |
| Protect secrets and user data | Pass. Credentials are not logged, `plugins.yml` keeps restrictive permissions, and request/response bodies are not persisted. |
| Follow documentation-update rules | Pass. The implementation PR will update the observer and built-in-plugin sections of `docs/subsystems/plugin-runtime.md`. |

### Post-Phase 1 check

The Phase 1 artifacts resolve configuration, provider filtering, record
construction, persistence, delivery and recovery without violating the gates
above. The design keeps the current observer API backward compatible, confines
collection to actual candidate upstream requests, and makes destination
isolation part of the durable schema. The conclusion remains **PASS**.

## Project Structure

### Documentation for this feature

```text
specs/001-provider-usage-reporting/
├── plan.md
├── research.md
├── data-model.md
├── quickstart.md
├── tasks.md
├── contracts/
│   └── wellcode-usage-batch.md
└── checklists/
    └── requirements.md
```

### Source code

```text
plugins/usage-reporting/
├── usage.go       # Manifest, Apply, lifecycle, observer registration
├── config.go      # Settings parsing, provider set, destination fingerprint
├── trace.go       # candidate-scoped AttemptTrace and record assembly
├── parser.go      # Chat/Responses usage extraction, SSE state and 2 MiB budget
├── record.go      # model_request payload, token validation/completeness, revision
├── store.go       # SQLite schema, capture/merge, outbox selection and recovery
├── uploader.go    # scheduler, HTTP batch upload, ACK processing, backoff/suspension
└── (supporting files as needed)

internal/usage/
└── observe.go     # optional AttemptObserver / AttemptTrace interfaces

internal/gateway/
├── gateway.go     # candidate-loop integration and trace lifecycle
└── observe.go     # observer registration/mux support where appropriate

plugins/all/all.go                 # blank import of the new built-in plugin
docs/subsystems/plugin-runtime.md  # observer and built-in-plugin documentation, in the implementation PR
```

### Structure decision

Use one built-in plugin package under `plugins/usage-reporting/`. It requires
`window`, `settings` and `gateway`, matching the existing observer-plugin
pattern. No separate service or process is introduced.

The plugin owns its configuration, SQLite store, parser and uploader. The
gateway owns only the candidate lifecycle and calls the optional attempt
observer at the points where an actual supported upstream request begins,
returns a response, or finishes. This keeps provider routing knowledge in the
gateway and reporting policy in the plugin.

## Phase 0: Research Conclusions

The decisions and evidence are recorded in [research.md](./research.md). The
implementation depends on these conclusions:

- Use the shipped WellCode `0.1.18` behavior as the compatibility baseline.
  Version `0.1.18` has no persistent `sending` state and does not recover
  sending rows on startup.
- Accept the ACK array at the response top level: `{ "ack": [...] }`. An empty
  ACK array is valid.
- Limit this release to HTTP `openai-chat` and `openai-responses`, including
  compact Responses requests. WebSocket, Anthropic Messages, `count_tokens`
  and non-candidate direct upstream paths are out of scope.
- Match providers by stable ID, at candidate granularity. Snapshot the
  reporting configuration when the candidate starts so later settings changes
  do not alter an in-flight candidate.
- Extend `internal/usage` with optional attempt-level interfaces instead of
  changing the existing observer contract.
- Capture only after signing, revocation checks, endpoint/request creation and
  local adaptation have succeeded, immediately before the real `p.Do`.
- Treat one routing candidate as one record. Multiple `forwardOnce`, `again` or
  `p.Do` calls inside that candidate replace the usage snapshot; they never
  add token counts.
- Preserve streaming behavior with a transparent reader, SSE parsing without
  full-body retention, last-valid-snapshot semantics and a 2 MiB parsing
  budget.
- Persist a destination fingerprint with entity and outbox rows so an old
  record is never uploaded with a newer destination's credential.
- Keep the plugin active independently of the `enabled` setting so a settings
  change does not require re-applying the plugin.
- Make the batch path configurable and reuse only the WellCode runtime
  authentication headers.
- Verify through the existing build/test harness and the manual scenarios in
  `quickstart.md`; do not add a new unit-test suite.

## Phase 1: Design

The complete entities and state transitions are in
[data-model.md](./data-model.md), and the wire contract is in
[contracts/wellcode-usage-batch.md](./contracts/wellcode-usage-batch.md).

### Plugin lifecycle and configuration

Manifest:

```go
pluginrt.Manifest{
    ID:       "usage-reporting",
    API:      "^1",
    Requires: []string{"window", "settings", "gateway"},
}
```

The plugin does not set `InUse`; the user can explicitly turn it off and it
stays off. `Apply` registers the observer and starts the uploader/store
lifecycle, then registers disposal through `c.OnDispose`. While active, the
observer remains registered even when reporting is disabled; each candidate
decides from the current configuration whether to create a trace.

Settings are generated by `pluginrt.SchemaOf` from a settings struct with:

```yaml
usage-reporting:
  enabled: false
  endpoint: ""
  batchPath: "/api/runtime/usage/batches"
  runtimeId: ""
  runtimeCredential: ""
  ownerBinding: ""
  providers: ""
```

`providers` is a comma-separated list of stable provider IDs. Empty entries
are ignored; there is no name matching and no wildcard. `batchPath` must be
configurable rather than a code constant.

`pluginrt.Reconcile` does not re-run `Apply` for settings changes on an
already-active plugin. The plugin therefore reads `plugins.yml` itself at a
low frequency and also caches the last valid configuration when a read or
parse fails. When reporting is disabled or the configuration is incomplete,
the candidate observer returns no trace and leaves no record.

`Bodies()` always returns `usage.NoBodies`. The plugin never asks the gateway
to capture or retain a complete request or response body.

### Provider selection and attempt lifecycle

Add these optional interfaces in `internal/usage/observe.go` while preserving
the current interface:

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

The gateway obtains a trace only for a routing candidate whose `p.ID` is in the
candidate-start configuration snapshot. The trace lifecycle is:

1. `Start` is called exactly at the first real supported upstream request,
   after `p.Sign`, revoked sign-in checks, endpoint/request creation and local
   adaptation have all succeeded, immediately before `p.Do`.
2. `Start` is record-creation idempotent. Repeated calls in the same candidate
   do not create a second record or reset accumulated state, but each supported
   call updates the last protocol the candidate used. `Response` also updates
   that protocol.
3. Every actual `gotDown` response is passed to `Response`, including a failure
   response from a later retry in the same candidate.
4. `Finish` is called once when the candidate ends, including failure,
   cancellation and fallback.
5. A candidate that never reaches a supported `p.Do` gets no trace and no
   record.

The candidate handle is attached only around `s.attempt`, and
`withCandidateTraces` always replaces an outer handle. A nested `s.serve`
therefore installs its own candidate handles. A helper request carrying the
context is observed only when it matches the candidate's provider ID and uses
a supported protocol; a helper for another provider leaves the outer record
unchanged.

The gateway integration must not observe direct non-candidate upstream calls in
`decide.go`, `codex_backend.go`, `deepseek_files.go`, `draw*.go`,
`embeddings.go`, `native.go`, `search*.go` or `video.go`. It also must not
record signing failures, revoked sign-ins, missing endpoints, request-creation
failures, local adaptation failures, held responses that never reach upstream,
queue waits/rejections, WebSocket traffic, Anthropic Messages or
`count_tokens`.

Fallback remains per candidate: if provider B is unselected and provider A is
selected, a fallback to A produces one A record and no B record. If two
selected candidates are actually reached, each gets its own record.

### Response observation and parsing

Wrap the response body with a reader that passes every byte through unchanged
and preserves streaming backpressure. Do not replace `res.Body`, tee the
stream, or retain the full body. Parser state may retain only bounded partial
frames and the latest valid usage snapshot.

For Chat, map `prompt_tokens`, `completion_tokens`,
`prompt_tokens_details.cached_tokens` and
`completion_tokens_details.reasoning_tokens`. For Responses, map
`input_tokens`, `output_tokens`, `input_tokens_details.cached_tokens` and
`output_tokens_details.reasoning_tokens`.

The parser follows these rules:

- Replace the previous usage snapshot with each valid later snapshot; never
  sum token fields across frames or retries.
- Normalize values to non-negative safe integers. Reject negative, fractional,
  overflowing or wrongly typed values.
- Use only input plus output for `complete`; input, output or total is enough
  for `partial`; otherwise the result is `unknown`. Cache-read and reasoning
  values alone cannot make a result complete.
- Set every numeric token field to `null` for `unknown`, including values that
  would otherwise be zero.
- Apply terminal markers in event order with the parser's fixed within-event
  order: explicit errors assign `failed`; incomplete assigns `partial`,
  replacing an earlier assignment; completed and `[DONE]` assign `completed`
  only while no state is set. Failure followed by incomplete is `partial`;
  incomplete followed by failure is `failed`; a completed marker never
  overwrites an existing state.
- Flush decoder state and an unfinished SSE frame in `finish()`.
- For streams, reset the 2 MiB budget only after at least one complete frame has
  been decoded. For non-stream bodies, stop parsing once the budget is
  exceeded. Budget exhaustion never changes a terminal state and never discards
  the last valid usage snapshot.

The record builder creates one `model_request` per reached candidate with the
routing model as `modelId`, the selected stable provider ID as
`connectionId`, the protocol, `usageSource: "upstream_proxy"`,
`mappingVersion: 1`, and `cacheWriteTokens: null`. A non-empty upstream
`model` may populate `resolvedModel` (at most 200 characters); it never
replaces `modelId`.

### Record completion and cancellation

A non-success HTTP response, connection failure or body-read failure finishes
the record as `failed`. A successful non-stream response with a complete body
is `completed`; a successful stream without an explicit terminal marker is
`partial`; a successful response with no body is `completed` with `unknown`
usage.

Only the exact `usage.AgentCanceled` error with HTTP status `499` is
`cancelled`. A magpie-owned timeout that also uses status `499` is `failed`.
Rows still `running` at process shutdown become `interrupted` on the next
start, with `finishedAt` written.

### Persistence and recovery

Open `appdir.Config()/usage-reporting.sqlite` after importing
`internal/sqlitedb`, set `db.SetMaxOpenConns(1)`, and use the repository's
SQLite DSN pattern:

```text
_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate
```

Use the WellCode table shape:

- `usage_source`
- `usage_entity_state`
- `usage_outbox`

Add `destination_fingerprint` to entity-state and outbox identity. The
fingerprint is lowercase hexadecimal SHA-256 over the UTF-8 concatenation of
`endpoint + batchPath + runtimeId + runtimeCredential` with no inserted
separator. Source identity remains stable per `runtimeId` plus
`ownerBinding`.

Capture runs in a `SAVEPOINT usage_capture` transaction. Payloads merge with
new values taking precedence. A normalized hash that has not changed does not
increment `revision`. The first capture sets both `metricAt` and `occurredAt`
to the capture time; later captures preserve the first `metricAt` and update
`occurredAt`.

An outbox row is limited to 8192 bytes. Capacity accounting counts every
outbox row, including `quarantined`: 100 MiB or 100,000 rows. The
`queue.pending` value in a batch counts current-source rows with
`state='pending'` across all destination fingerprints; it is not the capacity
count.

Records for a destination fingerprint that is no longer current must never be
sent with the replacement credentials. They remain until that destination is
configured again or the normal expiry cleanup removes them.

Before serving, restart recovery scans every persisted `running` entity across
all sources and writes its `interrupted` revision under the row's original
destination fingerprint. Retention is scoped to the current source: each pass
removes at most 1000 seven-day-old outbox rows and 1000 thirty-day-old terminal
entity states belonging to that source only.

### Batch selection, upload and ACK

Each upload uses:

```http
POST {endpoint}{batchPath}
content-type: application/json
x-code-runtime-id: <runtimeId>
authorization: Bearer <runtimeCredential>
```

The body is the schema-versioned JSON document defined by the contract,
including `sourceId`, capabilities, queue health and records. Sending an empty
records array on a periodic flush is allowed.

Selection first queries current-fingerprint rows with
`state='pending' AND next_attempt_at <= now ORDER BY id LIMIT 100`, then keeps
records in order until the 240 KiB batch limit would be exceeded. Unknown or
malformed ACK entries are ignored. The accepted results are `accepted`,
`duplicate`, `obsolete` and `rejected`; the first three delete the matching
outbox row, while `rejected` moves it to `quarantined` with a reason of at most
100 characters. An empty ACK array still updates `last_ack_at`. Partial ACKs
leave unacknowledged rows pending.

Scheduling rules:

- Ten-second HTTP timeout and no redirects.
- At most one upload in flight.
- First upload after a random delay of up to 3000 ms.
- A queue reaching 100 records schedules a flush after about 1000 ms.
- Normal and failure delays use
  `min(300000, 30000 * 2^failures) + random() * 1000` ms.
- Failure count is capped at 4 and reset on success; there is no total-attempt
  limit.
- A 401 or 403 suspends uploads for the session without entering normal
  backoff; capture and persistence continue.
- Other non-success responses, timeouts and unparseable ACKs retain the batch,
  increment attempts and set `next_attempt_at`.

For the current source, cleanup removes at most 1000 outbox rows older than
seven days per pass and increments `dropped_count`; it also removes at most
1000 terminal entity-state rows older than 30 days per pass.

### Destination and credential safety

The endpoint fields are configuration, not discoverable runtime constants.
The runtime credential is never written to logs, error messages or the usage
payload. Diagnostics may include the destination fingerprint, status code and
record IDs, but never the credential or authorization header.

The plugin relies on the existing `plugins.yml` file permissions (`0600`, with
parent directories `0700`) and does not create a second secret store. Settings
read failures retain the last valid in-memory configuration; an invalid new
configuration cannot redirect old rows to a new credential.

### Deliberate compatibility difference

WellCode captures before its fetch. magpie records only after its local
preconditions succeed and immediately before the real supported `p.Do`. This
intentional difference prevents records for requests that never left magpie
and is required by the provider-scoped behavior in this specification.

## Implementation Workflow

1. **Contract and model groundwork.** Add the optional attempt interfaces in
   `internal/usage`, wire the gateway candidate lifecycle, and keep the
   existing observer and body-capture behavior backward compatible.
2. **Plugin skeleton and configuration.** Create `plugins/usage-reporting/`,
   register it in `plugins/all/all.go`, implement settings parsing, provider
   selection, destination fingerprinting and low-frequency configuration
   refresh.
3. **Persistence.** Implement schema creation/migration, candidate capture,
   revision merging, outbox selection, recovery, quarantine and cleanup.
4. **Parser and record assembly.** Implement Chat/Responses extraction, the
   transparent streaming wrapper, terminal-state precedence, the 2 MiB budget
   and final `model_request` construction.
5. **Uploader.** Implement the single-flight scheduler, batch builder, HTTP
   client, ACK handling, backoff, authentication suspension and empty periodic
   flushes.
6. **Lifecycle and hardening.** Register/dispose observer and uploader from
   `Apply`, ensure disabled/invalid configuration is a no-op, and audit all
   logging for secret/body leakage.
7. **Documentation and verification.** Update the observer and built-in-plugin
   sections of `docs/subsystems/plugin-runtime.md`, then run formatting,
   `go vet -tags "production" ./...`, the existing test suite and the
   `quickstart.md` scenarios.

## Verification Strategy

The feature has no new unit-test suite by request. Verification uses the
existing repository harness and observable behavior:

```text
go vet -tags "production" ./...
go test -tags "production" ./...
gofmt -l plugins/usage-reporting internal/usage internal/gateway plugins/all
go build ./...
```

The manual acceptance walkthrough in [quickstart.md](./quickstart.md) covers:

- selected provider A versus unselected provider B;
- successful, failed and cancelled candidates;
- retries inside one candidate producing one record;
- unselected-to-selected fallback producing only the selected record;
- Chat, Responses and compact mappings;
- duplicate usage frames, partial and unknown completeness;
- the 2 MiB parser budget;
- restart recovery to `interrupted`;
- batch limits, ACK/partial ACK, 401/403 suspension and normal backoff;
- destination isolation, capacity, retention and secret/body privacy.

No request-path test is considered complete from a build alone. The final
implementation must also demonstrate the contract against a local fake upload
service as described in the quickstart.

## Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| Observer changes alter existing OTel behavior | Add optional interfaces and type assertions; leave `Observer.Begin/Watch` untouched. |
| Streaming wrapper changes bytes or backpressure | Use a pass-through reader, preserve flush/EOF behavior and never tee or fully buffer. |
| Duplicate records from internal retries | One trace per routing candidate; `Start` idempotency; snapshot replacement rather than accumulation. |
| Records sent to the wrong credential | Include the destination fingerprint in entity/outbox identity and selection. |
| Settings changes are missed because `Apply` is not rerun | Read `plugins.yml` at low frequency; retain last valid config; evaluate enablement per candidate. |
| Reporting slows the gateway | Only small local writes on the request path; all network delivery is asynchronous and single-flight. |
| Retry storms or credential lockout | WellCode-compatible capped exponential backoff and a session suspension on 401/403. |
| Unbounded SQLite growth | WellCode-compatible capacity limits and scheduled seven-day/30-day cleanup. |
| Secret leakage through diagnostics | Never log credentials or authorization headers; redact configuration errors. |

## Out of Scope

- WebSocket usage observation.
- Anthropic Messages and Claude Subscription Anthropic paths.
- `count_tokens`, embeddings, image, video, search and other direct upstream
  paths that do not pass through the routing candidate loop.
- WellCode entity types other than `model_request`.
- Changes to provider authentication, routing policy or the existing observer
  body-capture contract.
- A new database engine, external queue, or background daemon.

## Complexity Tracking

No constitution or project-rule violations require justification. The feature
uses the existing plugin runtime, optional observer extension and SQLite
driver; no additional project or service is introduced.
