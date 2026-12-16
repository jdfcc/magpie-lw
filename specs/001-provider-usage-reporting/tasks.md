# Tasks: Provider-Scoped Usage Reporting

**Input**: Design documents from `/specs/001-provider-usage-reporting/`

**Prerequisites**: `plan.md` (required), `spec.md` (required for user stories), `research.md`, `data-model.md`, `contracts/wellcode-usage-batch.md`, `quickstart.md`

**Tests**: None. This feature adds no new unit tests, following the user's instruction. Verification uses the existing Go harness and the manual acceptance walkthrough in `quickstart.md`.

**Organization**: Tasks are grouped by user story so each story can be implemented and validated as an independent increment.

## Format: `[ID] [P?] [Story] Description`

- **[P]**: Can run in parallel (different files, no incomplete dependency)
- **[Story]**: Which user story this task belongs to (`US1`, `US2`, `US3`)
- Every task names the exact file path or files it changes or validates

## Path Conventions

- Built-in plugin: `plugins/usage-reporting/`
- Shared observer API: `internal/usage/`
- Gateway integration: `internal/gateway/`
- Plugin registration: `plugins/all/`
- Subsystem documentation: `docs/subsystems/`

---

## Phase 1: Setup (Shared Infrastructure)

**Purpose**: Create the plugin package and register it as a built-in plugin.

- [x] T001 Create `plugins/usage-reporting/usage.go` with package `usagereporting`, `pluginrt.Manifest{ID: "usage-reporting", API: "^1", Requires: []string{"window", "settings", "gateway"}}`, Name/Sub text, no `InUse`, and a `Settings` struct whose fields are `enabled: false`, `endpoint: ""`, `batchPath: "/api/runtime/usage/batches"`, `runtimeId: ""`, `runtimeCredential: ""`, `ownerBinding: ""`, and `providers: ""`, each with a title for `pluginrt.SchemaOf`.
- [x] T002 Add the blank import `_ "github.com/yetone/magpie/plugins/usage-reporting"` to `plugins/all/all.go`, keeping the existing import order.
- [x] T003 [P] Confirm `go.mod` already pins Go `1.26.8`, `modernc.org/sqlite v1.61.0` and `github.com/google/uuid v1.6.0`; add no new module and keep every SQLite import behind `internal/sqlitedb`.

**Checkpoint**: The empty plugin builds and is visible to the built-in plugin runtime.

---

## Phase 2: Foundational (Blocking Prerequisites)

**Purpose**: Add the optional attempt-observation contract, the candidate-scoped gateway plumbing, and the plugin's configuration/store skeleton. No user story work can begin until this phase is complete.

- [x] T004 Add `AttemptStart`, `AttemptFinish`, `AttemptObserver` and `AttemptTrace` to `internal/usage/observe.go` without changing the existing `Observer`, `Watch`, `Observe`, `ServeObservers` or body-capture contracts; `AttemptObserver.BeginAttempt(AttemptStart) AttemptTrace` and `AttemptTrace` must expose `Start(protocol string)`, `Response(res *http.Response, protocol string)` and `Finish(AttemptFinish)`.
- [x] T005 Add a gateway helper in `internal/gateway/observe.go` that asks each registered `usage.Observer` for a non-nil `usage.AttemptTrace` and returns the collected traces, while leaving `observeRequest` and `observed.attempt` unchanged for existing observers.
- [x] T006 [P] Add the configuration snapshot and refresh skeleton to `plugins/usage-reporting/config.go`: read `pluginrt.Path()` through `pluginrt.Load()` and `pluginrt.Compose()` at low frequency, keep the last valid snapshot when a read or parse fails, and expose the fields `enabled`, `endpoint`, `batchPath`, `runtimeId`, `runtimeCredential`, `ownerBinding`, `selectedProviders` and `destinationFingerprint`.
- [x] T007 [P] Add the SQLite bootstrap to `plugins/usage-reporting/store.go`: import `_ "github.com/yetone/magpie/internal/sqlitedb"`, open `appdir.Config()/usage-reporting.sqlite`, set `SetMaxOpenConns(1)`, use the DSN `_pragma=busy_timeout(10000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_txlock=immediate`, and create the `usage_source`, `usage_entity_state` and `usage_outbox` tables with `destination_fingerprint` columns and indexes.
- [x] T008 [P] Add the shared record envelope skeleton to `plugins/usage-reporting/record.go`: `entityType`, `entityId`, `revision`, `metricAt`, `occurredAt` and a payload object, with constructors kept free of parser policy so later stories can fill in the exact fields.
- [x] T009 Add the `AttemptObserver` implementation skeleton to `plugins/usage-reporting/trace.go` with `BeginAttempt`, `Start`, `Response` and `Finish` entry points that are safe to call when reporting is disabled, no provider is selected or no useable configuration exists.
- [x] T010 Wire `plugins/usage-reporting/usage.go` so `Apply` constructs the plugin runtime, registers it with `usage.Observe`, registers `c.OnDispose`, and satisfies the existing `usage.Observer` interface with a background `Serve() (stop func())`, `Bodies() usage.Bodies` returning `usage.NoBodies`, `Begin(usage.Request)` returning nil and a no-op `Ledger(usage.Record)`; the observer must stay registered while the plugin is active even when reporting is disabled.
- [x] T011 Add the candidate-scoped trace lifecycle to `internal/gateway/gateway.go`: obtain the candidate's attempt traces once at candidate start, store them in the candidate's request context, and ensure a single `Finish` path runs on every candidate exit.
- [x] T012 Add the upstream boundary calls to `internal/gateway/gateway.go`: call `Trace.Start` only after `p.Sign`, the revoked-sign-in check, endpoint/`NewRequest` creation and local adaptation have succeeded, immediately before the first real upstream `p.Do`; pass every non-nil `gotDown` response, including an in-candidate retry's response, to `Trace.Response`.
- [x] T013 Add a redacting diagnostic helper to `plugins/usage-reporting/usage.go` that may log the destination fingerprint, status code and entity IDs but never the runtime credential, `authorization` header, request body or response body.

**Checkpoint**: The gateway can offer a candidate-scoped trace, the plugin stores and configurations exist, and unselected providers still receive no trace.

---

## Phase 3: User Story 1 - Limit reporting to the actual provider (Priority: P1) MVP

**Goal**: The user selects one or more stable provider IDs; only candidates that actually reach a selected provider and actually send an upstream request create a record.

**Independent Test**: Configure provider A as selected and provider B as unselected. Send a request through each, then force a fallback from B to A. The persisted records must contain A's reached attempts only: B leaves no entity state, no outbox row and no batch change. A local rejection before the upstream `p.Do` must leave nothing.

### Implementation for User Story 1

- [x] T014 [P] [US1] Implement configuration parsing and validation in `plugins/usage-reporting/config.go`: trim every string; require an absolute HTTP(S) `endpoint` with no embedded user information; default and require `batchPath` to start with `/`; require non-empty `runtimeId`, `runtimeCredential` and `ownerBinding`; and derive the selected set exactly as split on `,`, trim, drop empty, deduplicate and exact-match stable IDs.
- [x] T015 [US1] Implement destination fingerprinting in `plugins/usage-reporting/config.go`: lowercase hexadecimal SHA-256 over the UTF-8 concatenation `endpoint + batchPath + runtimeId + runtimeCredential` in that order with no separators; equal fingerprints mean the same destination, and any change to endpoint, batch path, runtime ID or credential changes it.
- [x] T016 [US1] Implement `BeginAttempt` in `plugins/usage-reporting/trace.go` with an immutable configuration snapshot per candidate and exact matching only against `c.p.ID` / `p.ID`; return no trace when the configuration is disabled or unusable or when the provider is not selected. `BeginAttempt` has no protocol argument: the gateway's `upstreamTrace`/`startAttempt` boundary filters protocols to `openai-chat` and `openai-responses`. A later provider-selection change must affect new candidates only and must never delete, rewrite or unsend existing entity-state or outbox rows.
- [x] T017 [P] [US1] Implement the revision-1 `model_request` builder in `plugins/usage-reporting/record.go`: `entityType` is `model_request`, `entityId` is a UUID (1..200 characters), `revision` is `1`, timestamps are ISO-8601 UTC with milliseconds, `connectionId` is the selected stable provider ID, `modelId` is the routed model or `unknown`, `protocol` is the actual `openai-chat` or `openai-responses`, `status` is `running`, `startedAt` is set, `usageStatus` is `unknown`, and token numeric fields are absent.
- [x] T018 [US1] Implement the capture transaction in `plugins/usage-reporting/store.go`: use one SQLite `BEGIN IMMEDIATE` transaction (through the `_txlock=immediate` DSN, equivalent to WellCode's single-level `SAVEPOINT usage_capture`), read the previous entity state, merge payloads with new fields replacing old ones, compute the canonical payload hash, skip a revision when the hash is unchanged, keep the first `metricAt`, update `occurredAt`, and insert or update the matching `usage_entity_state` plus `usage_outbox` row atomically; reject a serialized envelope larger than `8192` UTF-8 bytes.
- [x] T019 [US1] Implement `Start` in `plugins/usage-reporting/trace.go` as record-creation idempotent: the first call creates the candidate UUID and captures revision 1 with `running` and `unknown`; repeated calls for the same candidate never create a second record or reset state, but each supported call updates the last protocol.
- [x] T020 [US1] Implement `Response` in `plugins/usage-reporting/trace.go` to record every non-nil upstream response's status and protocol for the current candidate, including a response later replaced by an in-candidate retry; `Response` also updates the last supported protocol.
- [x] T021 [US1] Implement the basic terminal `Finish` in `plugins/usage-reporting/trace.go` exactly once per candidate: non-success HTTP, transport failure or response read failure is `failed`; the exact `usage.AgentCanceled` signal with status `499` is `cancelled`; a successful reached candidate is `completed`; write the terminal revision with `finishedAt`.
- [x] T022 [US1] Harden the candidate boundary in `internal/gateway/gateway.go`: traces exist only in the routing-candidate context, so direct `p.Do` paths (`decide.go`, `codex_backend.go`, `deepseek_files.go`, `draw*.go`, `embeddings.go`, `native.go`, `search*.go`, `video.go`), held responses, queue waits/refusals, missing endpoints, signing failures, revoked sign-ins, WebSocket traffic, Anthropic Messages, Claude Subscription's Anthropic path and `count_tokens` remain unobserved; local pre-`p.Do` failures must call no `Start`.
- [ ] T023 [US1] Validate `specs/001-provider-usage-reporting/quickstart.md` scenarios 1 and 2 against a local fake collector, including A selected/B unselected, B-to-A fallback, and a local rejection before the real upstream request; inspect `usage_entity_state`, `usage_outbox` and the batch body.

**Checkpoint**: User Story 1 is the MVP: selected-provider candidates create a durable `running` then terminal record, while every unselected or local-only path leaves no trace.

---

## Phase 4: User Story 2 - Generate WellCode-compatible model-request records (Priority: P2)

**Goal**: Every selected-provider candidate becomes one WellCode 0.1.18-compatible `model_request` record with the correct protocol, last valid usage snapshot, terminal state and token completeness.

**Independent Test**: Exercise Chat Completions and Responses, streaming and non-streaming, repeated usage frames, missing usage, non-success responses, client cancellation and process interruption. Compare each record's status and every token field with the contract.

### Implementation for User Story 2

- [x] T024 [P] [US2] Complete the strict `model_request` payload in `plugins/usage-reporting/record.go`: `connectionId` and `modelId` are 1..200 characters; `revision` is positive and at most `9,007,199,254,740,991`; status is one of `running`, `completed`, `failed`, `cancelled`, `partial` or `interrupted`; `usageStatus` is `complete`, `partial` or `unknown`; `cacheWriteTokens` is always `null`; `usageSource` is `upstream_proxy`; `mappingVersion` is `1`; `resolvedModel` is optional, 1..200 characters and comes only from a non-empty upstream `model`; and no conversation, prompt, request body, response body or credential field exists.
- [x] T025 [US2] Implement token validation and completeness in `plugins/usage-reporting/record.go`: accept only JSON numbers that are integers, non-negative and at most `9,007,199,254,740,991`; reject negative, fractional, overflowing, string and wrong-type values; use a valid upstream `totalTokens` unchanged; compute total only when input and output are both valid and their sum is safe; `complete` requires valid input and output; `partial` requires at least one valid value among input, output and total; `unknown` sets every numeric token field to `null`; cache-read and reasoning values alone can never make a result complete.
- [x] T026 [US2] Implement protocol field mapping in `plugins/usage-reporting/parser.go`: Chat maps `prompt_tokens`, `completion_tokens`, `prompt_tokens_details.cached_tokens` and `completion_tokens_details.reasoning_tokens`; Responses maps `input_tokens`, `output_tokens`, `input_tokens_details.cached_tokens` and `output_tokens_details.reasoning_tokens`; both accept `resolvedModel` only from a non-empty upstream `model` and never replace the routed `modelId`.
- [x] T027 [US2] Implement the streaming and parsing budget in `plugins/usage-reporting/parser.go`: decode SSE frames, flush the decoder and any final incomplete frame in `finish()`, allow at most `2 MiB` for a non-streaming body, and reset the streaming counter only after at least one complete frame is decoded; more than `2 MiB` between complete frames stops further parsing but retains the last valid usage snapshot and never changes the terminal state.
- [x] T028 [US2] Wrap each observed response body in `plugins/usage-reporting/trace.go` with a reader that passes every byte through unchanged, preserves streaming and backpressure, preserves flush and EOF behavior, never tees or retains the whole body, and feeds only the bounded parser.
- [x] T029 [US2] Implement snapshot replacement in `plugins/usage-reporting/trace.go`: every valid later usage object replaces the earlier snapshot as a whole; an empty usage object is ignored; repeated frames and in-candidate retries never sum token fields; a later valid snapshot may clear a field by omitting it or supplying an invalid value.
- [x] T030 [US2] Implement terminal-state precedence in `plugins/usage-reporting/parser.go`: `value.error`, `type == "error"` and `type == "response.failed"` always produce `failed`; then `type == "response.incomplete"` and `status == "incomplete"` always produce `partial`, even over an earlier `failed`; `type == "response.completed"` and `status == "completed"` produce `completed` only when no terminal state is already set; `[DONE]` completes only an unset state. For Responses, terminal status is read only from the outer event object; `value.response` is used only for `usage` and `model`.
- [x] T031 [US2] Implement completion and cancellation rules in `plugins/usage-reporting/trace.go`: non-success HTTP, connection failure and response-read failure produce `failed`; only the exact `usage.AgentCanceled` error with status `499` produces `cancelled`; a magpie-owned timeout that also surfaces as `499` produces `failed`; a successful non-streaming body read completely produces `completed`; a successful stream with no terminal marker produces `partial`; a successful response with no body produces `completed` with `usageStatus: unknown`.
- [x] T032 [US2] Implement compact-route handling in `plugins/usage-reporting/trace.go`: both `/v1/responses/compact` and `/responses/compact` map to `openai-responses`, use the ordinary Responses lifecycle and token rules, and produce one record for the candidate rather than a second record.
- [x] T033 [US2] Extend `plugins/usage-reporting/store.go` to capture the terminal revision: merge `finishedAt`, `resolvedModel`, token fields, `usageStatus`, `usageSource` and `mappingVersion` over revision 1; use the last valid usage snapshot; keep the original `metricAt`; write revision 2 exactly once and insert its outbox row atomically.
- [x] T034 [US2] Implement restart recovery in `plugins/usage-reporting/store.go`: before serving, find every persisted source's `running` `model_request` entity states, change each to `interrupted`, write `finishedAt`, preserve `startedAt`, any known usage snapshot and the entity state's original `destination_fingerprint`, and enqueue the terminal revision under that same fingerprint without creating a second entity or using the current configuration's credential; no local `sending` state exists.
- [ ] T035 [US2] Validate `specs/001-provider-usage-reporting/quickstart.md` scenarios 3 through 9: Chat and Responses mapping, compact, in-candidate retries, terminal precedence, failure/cancellation/partial/unknown, 2 MiB budget and restart-to-`interrupted`.

**Checkpoint**: User Story 2 records match the WellCode `model_request` contract and never double-count an in-candidate retry.

---

## Phase 5: User Story 3 - Persist, batch and deliver recoverably (Priority: P3)

**Goal**: Persist every record in a durable outbox, send bounded batches with WellCode-compatible scheduling and ACK handling, survive restarts, and stop cleanly on 401/403.

**Independent Test**: Restart before sending; simulate transport failure, timeout, 429, 5xx, 401/403, partial ACK, rejected ACK, malformed ACK and 100-record queue pressure. Verify the stable source ID, batch limits, backoff, suspension and final queue state.

### Implementation for User Story 3

- [x] T036 [P] [US3] Implement reporting-source identity in `plugins/usage-reporting/store.go`: one stable UUID `source_id` per `(runtime_id, owner_binding)` with `UNIQUE(runtime_id, owner_binding)`, created once and reused across restarts and destination changes; persist `last_ack_at` and a non-negative `dropped_count`.
- [x] T037 [US3] Implement the full outbox contract in `plugins/usage-reporting/store.go`: `UNIQUE(source_id, destination_fingerprint, entity_type, entity_id, revision)`, the `usage_due(source_id, destination_fingerprint, state, next_attempt_at, id)` index, `state` limited to `pending` or `quarantined`, `attempts`, `next_attempt_at`, `last_error_code` and `payload_bytes`; do not add a local `sending` state.
- [x] T038 [US3] Extend the atomic capture path in `plugins/usage-reporting/store.go` to enforce the database-wide outbox limits of `100 MiB` of `payload_bytes` or `100,000` rows, counting every state including `quarantined`; reject an oversized or over-capacity revision without writing either entity state or outbox row, increment the current source's `dropped_count` once, and keep destination fingerprint isolation in the same transaction.
- [x] T039 [US3] Implement transactional retention in `plugins/usage-reporting/store.go`: for the current source only, delete at most `1,000` outbox rows older than seven days per pass regardless of state, add the deleted count to that source's `dropped_count`, and delete at most `1,000` terminal entity-state rows older than 30 days per pass; run before and after sends.
- [x] T040 [US3] Implement batch selection in `plugins/usage-reporting/uploader.go`: select only current-source, current-destination rows with `state='pending' AND next_attempt_at <= now ORDER BY id LIMIT 100`; rows bound to another destination fingerprint stay untouched and pending until the original configuration returns or the seven-day retention pass removes them; add rows in order while cumulative `payload_bytes` remains at most `240 * 1024` and stop before the first overflowing row; set `queue.pending` to every pending row for the source across all destination fingerprints and `queue.dropped` to the source's `dropped_count`.
- [x] T041 [P] [US3] Implement the HTTP upload client in `plugins/usage-reporting/uploader.go`: `POST {endpoint}{batchPath}` with `content-type: application/json`, `x-code-runtime-id: {runtimeId}` and `authorization: Bearer {runtimeCredential}` only; 10-second timeout; no redirects; request body with `schemaVersion: 1`, `sourceId`, `capabilities.skillLoads` exactly `["native-skill", "file-read"]`, `capabilities.usage` exactly `["openai-chat", "openai-responses"]`, `queue` and `records`; an empty `records` array is valid.
- [x] T042 [US3] Implement ACK handling in `plugins/usage-reporting/uploader.go`: read only the response top-level `ack` array (not `data.ack`); accept `accepted`, `duplicate`, `obsolete` and `rejected` only for the current batch's `entityType + entityId + revision`; delete the first three, move `rejected` to `quarantined` with a reason of at most 100 characters defaulting to `rejected`, ignore unknown results, unknown entities, malformed entries and other batches, update `last_ack_at` for any valid array including `[]`, leave unacknowledged rows `pending`, and treat a missing, non-array or unparseable `ack` as a send failure.
- [x] T043 [US3] Implement the scheduler in `plugins/usage-reporting/uploader.go`: at most one upload in flight; first send after `random() * 3000 ms`; a queue reaching 100 records schedules a send after about `1000 ms` unless in flight, stopped or in failure backoff; regular and post-failure delay is `min(300000, 30000 * 2^failures) + random() * 1000 ms`; `failures` is capped at `4`, resets on a successful valid ACK, has no total-attempt limit, and a periodic flush sends an empty `records` array when nothing is pending.
- [x] T044 [US3] Implement 401/403 handling in `plugins/usage-reporting/uploader.go`: suspend uploads for the rest of the process session without entering normal exponential backoff, keep capturing and persisting new selected-provider records, leave them `pending`, and allow a restart or a configuration change to try again.
- [x] T045 [US3] Implement ordinary transport failure handling in `plugins/usage-reporting/uploader.go`: 408, 429, any 5xx, other non-2xx, 3xx, timeout, transport error and malformed ACK keep the batch pending, increment `attempts` for that row, and set `next_attempt_at` to the backoff time; never delete a row because a send failed.
- [x] T046 [US3] Wire the uploader into `plugins/usage-reporting/usage.go`: start it with the active plugin, stop it through `c.OnDispose`, and keep the scheduler alive while the plugin is active but gate every capture and send on the latest configuration snapshot; `enabled: false` must stop new records and new batches without deleting queued rows, while re-enabling must resume the existing outbox without re-applying the plugin, and an authentication suspension must keep capture and persistence alive without sending.
- [ ] T047 [US3] Validate `specs/001-provider-usage-reporting/quickstart.md` scenarios 10 through 14: 100-record/240 KiB batches, empty periodic flush, all ACK outcomes, partial ACK, 401/403 suspension, backoff, destination isolation, capacity, seven-day/30-day retention and privacy.

**Checkpoint**: User Story 3 delivers every persisted record without silent loss, duplicate cleanup or credential misdirection.

---

## Final Phase: Polish & Cross-Cutting Concerns

**Purpose**: Documentation, secret safety, formatting and final verification across all stories.

- [x] T048 [P] Update `docs/subsystems/plugin-runtime.md` with the new optional attempt-observation contract, the candidate-scoped lifecycle, the `usage-reporting` built-in plugin and its `usage.NoBodies` behavior, including the source references required by the subsystem documentation rules.
- [x] T049 [P] Audit every diagnostic in `plugins/usage-reporting/usage.go` and confirm that no log, error, SQLite value or batch contains the runtime credential, `authorization` header, request body, response body, prompt or provider key; only the destination fingerprint may represent the credential.
- [x] T050 [P] Verify in `plugins/usage-reporting/config.go` that the plugin relies only on the existing `plugins.yml` permissions (`0600`, parent directories `0700`), never writes a second credential store, retains the last valid configuration on read/parse failure, and stops new captures and sends for an unusable configuration without deleting queued records.
- [x] T051 Run `gofmt -l plugins/usage-reporting internal/usage internal/gateway plugins/all`; every listed file must be formatted and the final command must print nothing.
- [x] T052 Run `go vet -tags "production" ./...` from the repository root `D:\magpie-lw` (`go.mod`) and fix only issues introduced by this feature.
- [ ] T053 Run `go test -tags "production" ./...` from the repository root `D:\magpie-lw` (`go.mod`) as the existing harness; do not add a new unit-test suite, and record any pre-existing failure separately.
- [x] T054 Run `go build ./...` from the repository root `D:\magpie-lw` (`go.mod`) and confirm the built-in plugin is linked through `plugins/all/all.go`.
- [ ] T055 Execute the complete acceptance checklist in `specs/001-provider-usage-reporting/quickstart.md` against the local fake collector and inspect the final SQLite outbox, entity state, batch bodies and collector captures.

**Checkpoint**: The feature is documented, secret-safe, formatted, vetted, built and validated end to end.

---

## Dependencies & Execution Order

### Phase Dependencies

- **Setup (Phase 1)**: Starts immediately and creates the package and registration.
- **Foundational (Phase 2)**: Depends on Setup and blocks every user story.
- **User Story 1 (Phase 3)**: Starts after Foundational; it is the MVP and establishes the trace, record and outbox pipeline.
- **User Story 2 (Phase 4)**: Starts after Foundational and uses US1's trace/store pipeline; its parser, record and recovery work can overlap US1 only where files do not conflict.
- **User Story 3 (Phase 5)**: Starts after Foundational and uses US1's outbox plus US2's terminal records; its uploader work can overlap US2 until the store integration points are touched.
- **Polish (Final Phase)**: Depends on all three user stories.

### User Story Dependencies

- **User Story 1 (P1)**: No dependency on US2 or US3; it must be independently validatable as the MVP.
- **User Story 2 (P2)**: Extends US1's candidate records with exact payload, parser, terminal and recovery semantics; independently testable once US1 exists.
- **User Story 3 (P3)**: Extends US1/US2's persisted records with durable delivery, ACK, backoff and suspension; independently testable once US1 and US2 exist.

### Within Each User Story

- Configuration and record types before trace integration.
- Capture and storage before uploader selection.
- Parser mapping before terminal-state evaluation.
- Terminal revision before restart recovery.
- Store schema before batch selection.
- Batch selection and HTTP client before ACK handling and scheduling.
- Every story ends with its quickstart validation before the next priority’s integration checkpoint.

### Parallel Opportunities

- Setup: T003 can run beside T001/T002.
- Foundational: T006, T007 and T008 touch different files and can run together after T001.
- US1: T014 (`config.go`) and T017 (`record.go`) can run together.
- US2: T024 (`record.go`) is the only parallel-ready task; `record.go` token rules, `parser.go`, `trace.go` and `store.go` terminal/recovery edits stay serialized by their shared contracts.
- US3: T036 (`store.go` source identity) and T041 (`uploader.go` HTTP client) can run together.
- Polish: T048, T049 and T050 touch different files and can run together after the implementation tasks they audit.

---

## Parallel Example: User Story 1

```bash
# Different files, both ready after Foundational:
Task: "Implement configuration parsing and validation in plugins/usage-reporting/config.go"
Task: "Implement the revision-1 model_request builder in plugins/usage-reporting/record.go"
```

---

## Parallel Example: User Story 2

```bash
# US2 is deliberately mostly serialized; only the payload builder is independent:
Task: "Complete the strict model_request payload in plugins/usage-reporting/record.go"
```

---

## Parallel Example: User Story 3

```bash
# Different files, both ready after US2's record contract:
Task: "Implement reporting-source identity in plugins/usage-reporting/store.go"
Task: "Implement the HTTP upload client in plugins/usage-reporting/uploader.go"
```

---

## Implementation Strategy

### MVP First (User Story 1 Only)

1. Complete Phase 1: Setup.
2. Complete Phase 2: Foundational.
3. Complete Phase 3: User Story 1.
4. Stop and validate `quickstart.md` scenarios 1 and 2.
5. The MVP is a selected-provider-only durable record pipeline.

### Incremental Delivery

1. Setup plus Foundational gives the plugin and gateway extension point.
2. Add US1, validate A/B filtering and local-rejection behavior, and deploy the MVP.
3. Add US2, validate record content and recovery, and deploy compatible model-request records.
4. Add US3, validate delivery and failure behavior, and deploy durable reporting.
5. Each story keeps the previous story's observable behavior without adding a cross-story test suite.

### Parallel Team Strategy

1. One developer completes Setup and Foundational.
2. After Foundational, US1 owns `config.go`, `record.go` and the first `trace.go`/`store.go` integration.
3. US2 and US3 can then proceed on separate files where possible: `parser.go` and terminal `trace.go` work vs `uploader.go` and outbox `store.go` work.
4. Do not run parallel edits on the same file; serialize `trace.go`, `store.go` and `gateway.go` changes.

---

## Notes

- `[P]` means different files and no incomplete dependency; it is not permission to edit the same file twice.
- No task adds a new unit test. Manual acceptance uses `quickstart.md` and the existing Go harness.
- Every record is candidate-scoped: one record per reached selected-provider candidate, never one per upstream retry.
- The runtime credential and captured bodies must never appear in logs, SQLite rows or batches.
- Stop at each checkpoint and validate the story before starting the next priority.
