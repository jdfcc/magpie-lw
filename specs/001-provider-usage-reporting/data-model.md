# Data Model: Provider-Scoped Usage Reporting

**Feature**: `001-provider-usage-reporting`

**Date**: 2026-12-02

This model describes the state behind provider-scoped reporting. The wire
representation of a batch and its acknowledgements is defined in
[contracts/wellcode-usage-batch.md](./contracts/wellcode-usage-batch.md).
WellCode 0.1.18 is the compatibility baseline for record names, timestamps,
queue behavior, and acknowledgement semantics.

## Overview

```text
ReportingConfiguration ──defines──> DestinationFingerprint
          │                                  │
          └──selects──> ProviderSelection     │
                                             │
RouteCandidateAttempt ──captures──> ModelRequestRecord ──contains──> UsageSnapshot
                                             │
                                             ▼
                                      UsageEntityState
                                             │
                                             ▼
ReportingSource <────────────────────── UsageOutbox
                                             │
                              selected into    │
                                             ▼
                                          Batch
                                             │
                                             ▼
                                         AckEntry

```

The configuration and routing objects are in-memory request-time concepts.
`ReportingSource`, `UsageEntityState`, and `UsageOutbox` are persistent
SQLite entities. `ModelRequestRecord` is the JSON value stored both in the
entity snapshot and in the outbox.

## Common Conventions

- **IDs**: A stable provider ID, runtime ID, owner binding, entity ID, and
  source ID are non-empty strings. Entity IDs are UUIDs for this feature.
- **JSON field names**: Names are the exact camelCase names in the WellCode
  schema. Unknown fields are not emitted.
- **Timestamps**: Timestamps are ISO-8601 UTC with milliseconds, for example
  `2026-12-02T08:15:04.123Z`. They are normalized to UTC before storage.
- **Token counts**: A token count is either `null` or a non-negative JSON
  integer no greater than `9,007,199,254,740,991` (`Number.MAX_SAFE_INTEGER`).
- **Record size**: The serialized record envelope, including `metricAt`,
  `occurredAt`, and `payload`, is at most 8,192 UTF-8 bytes.
- **Secrets**: The runtime credential and provider credentials never appear
  in a record, entity snapshot, outbox row, batch, or diagnostic log. Only
  the destination fingerprint derived from the credential is persisted.
- **Provider identity**: A provider is always represented by its stable
  provider ID. Display names, aliases, model names, and routing-group names
  are not identities.

## ReportingConfiguration

The effective configuration is loaded from the `usage-reporting` plugin row.
It is an in-memory value and may be cached between reads of `plugins.yml`.

| Field | Type | Required | Constraint |
| --- | --- | --- | --- |
| `enabled` | boolean | yes | Default `false`. Reporting is disabled when false. |
| `endpoint` | string | when enabled | Trimmed absolute HTTP or HTTPS base URL. |
| `batchPath` | string | when enabled | Default `/api/runtime/usage/batches`; configurable path appended to `endpoint`. |
| `runtimeId` | string | when enabled | Trimmed, non-empty runtime header value. |
| `runtimeCredential` | string | when enabled | Non-empty secret. Never logged or stored in SQLite. |
| `ownerBinding` | string | when enabled | Trimmed, non-empty identity partition. |
| `providers` | string | when enabled | Comma-separated stable provider IDs; trimmed, empty entries removed, duplicates collapsed. |

### Validation

A configuration is **usable for new reporting** only when:

1. `enabled` is true;
2. `endpoint`, `batchPath`, `runtimeId`, `runtimeCredential`, and
   `ownerBinding` are valid and non-empty after trimming;
3. `endpoint` plus `batchPath` forms a valid absolute HTTP(S) destination;
4. the selected-provider set is non-empty.

The destination must not contain embedded user information. Redirects are
never followed at send time, even when the configured destination returns a
redirect.

A successful read of `plugins.yml` replaces the cached configuration,
including an unusable one. A failed read or parse keeps the last valid
configuration; if no valid configuration has ever been read, reporting is
disabled. An unusable configuration stops new captures and sends but does
not delete records already held for a destination that may become usable
again.

The selected-provider set is derived exactly:

```text
split(providers, ",") → trim each entry → drop empty → deduplicate → exact-match set
```

### DestinationFingerprint

`DestinationFingerprint` partitions persisted records by delivery target. It
is a lowercase hexadecimal SHA-256 digest of the following UTF-8 values
concatenated in this order, with no separators:

```text
endpoint + batchPath + runtimeId + runtimeCredential
```

The fingerprint is not a secret and may be stored and logged. It must not be
reversible to the credential. Equal fingerprints mean the same destination
settings; any change to endpoint, batch path, runtime ID, or credential
produces a different fingerprint. Records with another fingerprint are not
sent using the current configuration.

The configuration snapshot taken by a route candidate includes:

```text
enabled, endpoint, batchPath, runtimeId, runtimeCredential,
ownerBinding, selectedProviders, destinationFingerprint
```

The snapshot is immutable for that candidate.

## ProviderSelection

`ProviderSelection` is the allowed set for one candidate.

| Field | Type | Constraint |
| --- | --- | --- |
| `providerId` | string | Exact stable provider ID from `c.p.ID` / `p.ID`. |
| `selected` | boolean | True only when the ID is in the configuration snapshot's set. |

The selection is evaluated at candidate start and again made effective when
the first supported upstream request is about to be sent. A candidate that
never reaches that point produces no record. A fallback to another provider
is a new candidate and therefore a new selection decision.

## RouteCandidateAttempt

This in-memory object represents the unit that can become one `model_request`
record.

| Field | Type | Required | Notes |
| --- | --- | --- | --- |
| `entityId` | UUID string | yes | Generated once when the candidate first becomes reportable. |
| `providerId` | string | yes | Stable ID of the actually selected provider. |
| `modelId` | string | yes | Routed model requested for this candidate; `unknown` when absent. |
| `protocol` | enum | yes | The last `openai-chat` or `openai-responses` value observed by `Start` or `Response`; a later in-candidate request may replace it. |
| `config` | ReportingConfiguration snapshot | yes | Frozen at candidate start. |
| `transportAttempts` | integer | no | In-memory count of upstream `p.Do` calls; never emitted. |
| `responsibleBytes` | integer | no | In-memory parse budget counter. |
| `lastUsage` | UsageSnapshot or empty | no | Last valid upstream snapshot. |
| `terminalHint` | enum or empty | no | The latest terminal assignment for the current response, after applying terminal markers in event order. |
| `started` | boolean | yes | `Start` has created revision 1. |
| `finished` | boolean | yes | `Finish` has created the terminal revision at most once. |

### Lifecycle

```text
candidate created
    │
    ├─ no usable config / provider not selected / unsupported protocol
    │      └─ no trace record
    │
    └─ local signing, endpoint, request, and adaptation checks pass
           │
           ├─ Start(protocol) ──> revision 1: running + unknown
           │
           ├─ Response(...) for every returned upstream response
           │       └─ parse bytes; merge the last valid usage snapshot
           │
           └─ Finish(...) once ──> revision 2: one terminal state
```

`Start` is called only after signing, the revoked-sign-in check, endpoint
selection, request construction, and local adaptation checks have succeeded,
immediately before a real upstream `p.Do`. Its record creation is idempotent:
the first call creates revision 1 and later calls do not create another record
or reset accumulated state. Every supported `Start` and `Response` updates the
candidate's protocol, so the terminal payload carries the last protocol the
candidate actually used.

Every non-nil response returned by an upstream `p.Do` is passed to
`Response`, including a non-2xx response that is later replaced by an
in-candidate retry. Each response may contribute a later usage snapshot, but
an in-candidate retry never starts a second record.

`Finish` is called exactly once when the candidate ends. It uses the last
valid usage snapshot and never sums tokens or transport attempts across
retries.

If the process exits after `Start` but before `Finish`, the persisted
`running` entity is recovered on the next startup as `interrupted`, for every
source and under its original destination fingerprint.

The gateway stores the candidate handle in the request context only around
`s.attempt`. `withCandidateTraces` always replaces an outer candidate handle,
so a nested `s.serve` cannot inherit the outer record. A direct `p.Do` path
outside the candidate loop has no handle. A helper request that carries the
context is observed only when its provider ID matches the candidate and its
protocol is supported; a helper for another provider leaves the outer record
untouched.

## ModelRequestRecord

This is the only persisted reporting entity type in scope.

### Envelope

| Field | Type | Constraint |
| --- | --- | --- |
| `entityType` | string | Literal `model_request`. |
| `entityId` | string | Candidate UUID, 1..200 characters. |
| `revision` | integer | Positive, at most `Number.MAX_SAFE_INTEGER`. |
| `metricAt` | timestamp | First capture time; remains fixed for later revisions. |
| `occurredAt` | timestamp | Capture time of this revision. |
| `payload` | object | Strict `model_request` payload described below. |

### Payload

| Field | Type | Running revision 1 | Terminal revision 2 |
| --- | --- | --- | --- |
| `connectionId` | string | required | required |
| `modelId` | string | required | required |
| `protocol` | enum | required | required |
| `status` | enum | `running` | `completed`, `failed`, `cancelled`, `partial`, or `interrupted` |
| `startedAt` | timestamp | required | required; same value as revision 1 |
| `finishedAt` | timestamp | absent | required |
| `resolvedModel` | string | absent | optional; only from a non-empty upstream `model`, at most 200 characters |
| `inputTokens` | integer or null | absent | required representation; `null` when unknown |
| `outputTokens` | integer or null | absent | required representation; `null` when unknown |
| `totalTokens` | integer or null | absent | required representation; `null` when unknown |
| `cacheReadTokens` | integer or null | absent | required representation; `null` when unknown |
| `cacheWriteTokens` | null | absent | always `null` |
| `reasoningTokens` | integer or null | absent | required representation; `null` when unknown |
| `usageStatus` | enum | `unknown` | `complete`, `partial`, or `unknown` |
| `usageSource` | string | absent | literal `upstream_proxy` |
| `mappingVersion` | integer | absent | literal `1` |

`modelId` is the routed model and falls back to `unknown`. `connectionId` is
the stable ID of the provider that actually received the request. A
`resolvedModel` from the upstream response never replaces `modelId`.

No conversation, message, turn, prompt, response body, request body,
authorization header, runtime credential, provider key, or free-form content
field is part of this record.

### Example: revision 1

```json
{
  "entityType": "model_request",
  "entityId": "4b8b64da-7e21-4f54-88d9-572e6bb806f7",
  "revision": 1,
  "metricAt": "2026-12-02T08:15:04.123Z",
  "occurredAt": "2026-12-02T08:15:04.123Z",
  "payload": {
    "connectionId": "provider-a",
    "modelId": "gpt-5",
    "protocol": "openai-chat",
    "status": "running",
    "startedAt": "2026-12-02T08:15:04.123Z",
    "usageStatus": "unknown"
  }
}
```

### Example: revision 2

```json
{
  "entityType": "model_request",
  "entityId": "4b8b64da-7e21-4f54-88d9-572e6bb806f7",
  "revision": 2,
  "metricAt": "2026-12-02T08:15:04.123Z",
  "occurredAt": "2026-12-02T08:15:06.981Z",
  "payload": {
    "connectionId": "provider-a",
    "modelId": "gpt-5",
    "protocol": "openai-chat",
    "status": "completed",
    "startedAt": "2026-12-02T08:15:04.123Z",
    "finishedAt": "2026-12-02T08:15:06.981Z",
    "resolvedModel": "gpt-5-2026-11-01",
    "inputTokens": 120,
    "outputTokens": 48,
    "totalTokens": 168,
    "cacheReadTokens": 32,
    "cacheWriteTokens": null,
    "reasoningTokens": 12,
    "usageStatus": "complete",
    "usageSource": "upstream_proxy",
    "mappingVersion": 1
  }
}
```

### Revision and merge rules

1. The candidate's first accepted capture is revision 1.
2. Each later accepted capture has `revision = previous revision + 1`; this
   feature's normal lifecycle produces revision 1 and revision 2.
3. Payload merge is shallow at the payload-field level: new non-undefined
   fields replace old fields, while omitted fields remain.
4. A canonical hash is computed over the merged payload. The canonical form
   sorts object keys lexicographically, preserves array order, omits
   undefined values, and uses JSON encoding without insignificant
   whitespace. If the hash equals the previous hash, no revision or outbox
   row is created.
5. `metricAt` is copied from the first stored revision. `occurredAt` moves to
   the time of each accepted revision.
6. `Finish` is idempotent: a repeated finish signal in the same process
   cannot create another terminal payload.

### Terminal-state precedence

For each decoded event, the parser applies markers in the code's fixed
within-event order:

| Marker | Assignment |
| --- | --- |
| `value.error`, `type == "error"`, or `type == "response.failed"` | Set `failed`. |
| `type == "response.incomplete"` or `status == "incomplete"` | Set `partial`, replacing any earlier assignment. |
| `type == "response.completed"` or `status == "completed"` | Set `completed` only if the state is still empty. |
| `[DONE]` | Set `completed` only if the state is still empty. |

Markers are evaluated across events in arrival order. A failure followed by
`response.incomplete` becomes `partial`; `response.incomplete` followed by a
failure becomes `failed`; an event containing both failure and incomplete
markers becomes `partial` because incomplete is checked after failure. A later
completed marker or `[DONE]` never overwrites an existing state.

The parser inspects `value.response` for Responses when present, otherwise the
event object itself. Candidate completion then applies these non-event rules:

| Condition | Resulting state |
| --- | --- |
| Non-2xx HTTP response, transport error, or response read error | `failed` |
| Exact `usage.AgentCanceled` condition with status 499 | `cancelled` |
| Magpie's own timeout that also uses status 499 | `failed` |
| Successful stream closes with no terminal marker | `partial` |
| Successful non-streaming response is read completely | `completed` |
| Successful response has no body | `completed` with `usageStatus: unknown` |
| Process exits while still `running` | recovered as `interrupted` |

## UsageSnapshot

`UsageSnapshot` is the last valid usage object observed in one candidate. It
is a snapshot, never a delta.

| Field | Chat field | Responses field |
| --- | --- | --- |
| `inputTokens` | `prompt_tokens` | `input_tokens` |
| `outputTokens` | `completion_tokens` | `output_tokens` |
| `totalTokens` | `total_tokens`, otherwise input + output when both are valid | same |
| `cacheReadTokens` | `prompt_tokens_details.cached_tokens` | `input_tokens_details.cached_tokens` |
| `reasoningTokens` | `completion_tokens_details.reasoning_tokens` | `output_tokens_details.reasoning_tokens` |
| `cacheWriteTokens` | always `null` | always `null` |
| `resolvedModel` | non-empty string `model`, at most 200 characters | non-empty string `model`, at most 200 characters |

### Numeric validation

A candidate count is accepted only when it is:

- a JSON number, not a string;
- an integer;
- non-negative;
- no greater than `Number.MAX_SAFE_INTEGER`.

Negative, fractional, overflowing, or wrongly typed values become `null`.
`totalTokens` uses the upstream value when valid. It is computed as
`inputTokens + outputTokens` only when both are valid and their sum is a safe
integer.

### Completeness

| Condition | `usageStatus` |
| --- | --- |
| Input and output are both valid | `complete` |
| At least one of input, output, or total is valid | `partial` |
| None of input, output, or total is valid | `unknown` |

`cacheReadTokens` and `reasoningTokens` never make an otherwise unknown or
partial snapshot complete. When the status is `unknown`, every token field is
`null`; zero is not a substitute for unknown.

### Snapshot replacement

Each parsed usage object replaces the earlier snapshot as a whole. A later
valid object can clear a field by supplying an invalid or absent value for
it. Empty usage objects are ignored. Repeated usage frames are never added.

### Response parsing budget

- A non-streaming response parses at most 2 MiB of response body. Once more
  than 2 MiB has accumulated, parsing stops and the last valid snapshot is
  retained.
- A streaming response counts bytes since the last successful SSE frame
  decode. When one or more frames are decoded, the counter resets to zero.
  More than 2 MiB between successful frame decodes stops parsing and retains
  the last valid snapshot.
- Parsing exhaustion does not change the request's terminal status. It only
  prevents further usage updates.
- At end of body, the parser flushes its decoder and any final incomplete SSE
  frame.

## ReportingSource

One stable source exists per `(runtimeId, ownerBinding)` pair.

| Field | Type | Constraint |
| --- | --- | --- |
| `source_id` | UUID string | Primary key; generated once and reused. |
| `runtime_id` | string | Required. |
| `owner_binding` | string | Required. |
| `created_at` | timestamp | Required. |
| `last_ack_at` | timestamp or null | Updated after every valid acknowledgement array, including an empty array. |
| `dropped_count` | integer | Non-negative; monotonically increased by drops. |

Constraint: `UNIQUE(runtime_id, owner_binding)`.

The source ID is stable across restarts and across destination changes. A
destination change does not create a new source. Records are isolated from
other destinations by `destination_fingerprint`.

## UsageEntityState

This table stores the latest merged snapshot for one entity and destination.

| Field | Type | Constraint |
| --- | --- | --- |
| `source_id` | string | References the reporting source. |
| `destination_fingerprint` | string | Lowercase SHA-256 hex. |
| `entity_type` | string | `model_request`. |
| `entity_id` | string | Candidate UUID. |
| `revision` | integer | Latest accepted revision. |
| `payload_hash` | string | Canonical payload SHA-256 hex. |
| `snapshot_json` | text | Complete serialized record envelope. |
| `is_terminal` | integer | 0 for `running`; 1 for every terminal status. |
| `updated_at` | timestamp | Time of the latest accepted revision. |

Constraint:

```text
PRIMARY KEY(
  source_id,
  destination_fingerprint,
  entity_type,
  entity_id
)
```

An upsert replaces the revision, hash, snapshot, terminal flag, and update
time for the same key. The previous snapshot is read first to derive merge
and revision behavior.

## UsageOutbox

The outbox persists each record revision that must be delivered.

| Field | Type | Constraint |
| --- | --- | --- |
| `id` | integer | Auto-increment primary key; defines oldest-first order. |
| `source_id` | string | Required. |
| `destination_fingerprint` | string | Required. |
| `entity_type` | string | `model_request`. |
| `entity_id` | string | Candidate UUID. |
| `revision` | integer | Revision of the stored record. |
| `record_json` | text | Serialized record envelope. |
| `payload_bytes` | integer | UTF-8 byte length of `record_json`. |
| `state` | string | `pending` or `quarantined`. |
| `attempts` | integer | Non-negative failed-send count. |
| `next_attempt_at` | integer | Epoch milliseconds; 0 means due immediately. |
| `last_error_code` | string or null | Last transport error code, or a rejection reason of at most 100 characters. |
| `created_at` | timestamp | Time the revision entered the outbox. |

Constraints:

```text
UNIQUE(
  source_id,
  destination_fingerprint,
  entity_type,
  entity_id,
  revision
)

INDEX usage_due(
  source_id,
  destination_fingerprint,
  state,
  next_attempt_at,
  id
)
```

`quarantined` records remain in capacity and retention accounting but are
never selected for a batch. There is no local `sending` state. A process
exit during a send leaves rows `pending` so the server can acknowledge them
idempotently as `duplicate` or `obsolete`.

## Batch

A batch is an in-memory projection of due outbox rows.

| Field | Type | Constraint |
| --- | --- | --- |
| `schemaVersion` | integer | Literal `1`. |
| `sourceId` | UUID string | Current reporting source. |
| `capabilities.skillLoads` | string array | Exactly `["native-skill", "file-read"]`. |
| `capabilities.usage` | string array | Exactly `["openai-chat", "openai-responses"]`. |
| `queue.pending` | integer | Non-negative count of `state='pending'` rows for the current source, across every destination fingerprint. Capacity includes all rows, but this field counts only pending ones. |
| `queue.dropped` | integer | Source's current `dropped_count`. |
| `records` | array | At most 100 `ModelRequestRecord` objects; total serialized `record_json` bytes at most 240 KiB. |

### Selection

At send time, after pruning:

1. Select rows where `source_id` is current, `destination_fingerprint` is the
   active destination, `state='pending'`, and `next_attempt_at <= now`.
2. Order by `id` ascending.
3. Read at most 100 rows.
4. Add rows in order while their cumulative `payload_bytes` remains at most
   `240 * 1024`; stop at the first row that would exceed the limit.
5. Serialize the selected records into the batch.

`queue.pending` is a source-wide health count: it includes pending rows
held for another destination fingerprint, even though the selected records
are restricted to the active fingerprint. This matches the reference
collector's `health()` query and FR-054's "real pending record count for
the current source".

An empty batch is valid and is sent by the periodic trigger even when no
record is pending. A batch belongs only to one source and one destination.

## AckEntry

An acknowledgement entry is valid only when its result is one of
`accepted`, `duplicate`, `obsolete`, or `rejected`, and its
`entityType + entityId + revision` matches an entry in the current batch.

| Field | Type | Constraint |
| --- | --- | --- |
| `entityType` | string | Must match a sent record. |
| `entityId` | string | Must match a sent record. |
| `revision` | integer | Must match a sent record. |
| `result` | enum | Supported result. |
| `reason` | string | Only meaningful for `rejected`; persisted at most 100 characters, default `rejected`. |

### Effects

| Result | Outbox effect |
| --- | --- |
| `accepted` | Delete matching current-batch row. |
| `duplicate` | Delete matching current-batch row. |
| `obsolete` | Delete matching current-batch row. |
| `rejected` | Set `state='quarantined'` and store a reason of at most 100 characters. |

Unknown results, malformed entries, entities outside the current batch, and
entities from another destination are ignored. Unacknowledged entries remain
`pending`. A valid acknowledgement array, including `[]`, updates
`last_ack_at`. Missing or unparseable `ack` is a send failure.

## Delivery State

### Persistent state transitions

```text
new revision ──insert──> pending
pending ──accepted/duplicate/obsolete──> deleted
pending ──rejected──> quarantined
pending ──transport failure/timeout/non-2xx──> pending (attempts + 1, next_attempt_at set)
pending or quarantined ──older than 7 days──> deleted (dropped_count += 1)
terminal entity state ──older than 30 days──> deleted
```

### Restart recovery

Before serving and before a first new capture, `recoverRunningAll` scans every
persisted non-terminal `model_request` across all sources, not only the current
configuration. Each one becomes the next `interrupted` revision with
`finishedAt` written. Recovery preserves the original `startedAt`, any known
usage snapshot, `metricAt`, and the entity row's original
`destination_fingerprint`; the interrupted outbox row is queued under that same
fingerprint, never under the current credential.

### In-memory uploader state

| Field | Type | Meaning |
| --- | --- | --- |
| `inFlight` | boolean/operation | At most one send in this process. |
| `failures` | integer 0..4 | Consecutive normal failures used in backoff. |
| `suspended` | boolean | Set by 401/403; suppresses further sends until the destination or owner binding changes. |
| `timer` | timer | One scheduled send at a time. |

`failures` is not persisted and resets on a successful valid acknowledgement.
There is no maximum number of total attempts.

## Capacity, Retention, and Deduplication

### Capacity

The database-wide outbox limits are:

- 100 MiB of `payload_bytes`;
- 100,000 rows.

All outbox states count, including `quarantined`. Before accepting a new
record revision, the system evaluates the new serialized size against both
limits. A record of more than 8,192 bytes, or one that would exceed either
capacity, is rejected without writing either the entity state or outbox row;
the current source's `dropped_count` increases by one.

### Retention

Each prune pass:

1. Deletes at most 1,000 outbox rows for the current source older than 7 days,
   regardless of state.
2. Adds the number actually deleted to that source's `dropped_count`.
3. Deletes at most 1,000 terminal entity states for the current source older
   than 30 days.

Pruning runs before and after a send, is transactional, and never touches
another source's rows.

### Deduplication

- The entity-state canonical payload hash prevents a repeated capture from
  creating a new revision.
- The outbox unique key prevents the same source, destination, entity, and
  revision from being inserted twice.
- The batches are built from persisted rows; there is no in-memory-only
  queue.

## Requirement Mapping

| Requirement group | Model element |
| --- | --- |
| FR-001..FR-010 | ReportingConfiguration, ProviderSelection, RouteCandidateAttempt |
| FR-011..FR-030 | ModelRequestRecord, UsageSnapshot, terminal-state precedence |
| FR-032..FR-038 | ReportingSource, UsageEntityState, UsageOutbox, capacity and retention |
| FR-039..FR-042 | Batch selection and queue fields |
| FR-043..FR-048 | Delivery state and uploader state |
| FR-049..FR-054 | AckEntry, quarantine, health counts |
| FR-055..FR-057 | Revision rules and batch scheduling model |
| FR-058..FR-063 | Candidate scope, destination fingerprint, payload constraints |
