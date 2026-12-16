# Contract: WellCode Usage Batch

**Feature**: `001-provider-usage-reporting`

**Compatibility baseline**: WellCode 0.1.18
`usage-collector.js`, `model-usage.js`, and the usage schema in `index.js`

This contract defines what the plugin sends to the remote runtime service,
what it accepts back, and where in the gateway a record may begin. The local
state behind the contract is described in
[data-model.md](../data-model.md).

## Scope

The plugin uploads only `model_request` records. The only protocols it
declares and emits are:

- `openai-chat`
- `openai-responses`

Anthropic Messages, `count_tokens`, WebSocket traffic, and every other
outbound protocol are outside this contract and produce no record.

## Transport

```http
POST {endpoint}{batchPath}
content-type: application/json
x-code-runtime-id: {runtimeId}
authorization: Bearer {runtimeCredential}
```

- `endpoint` is a configured absolute HTTP or HTTPS base URL with no
  embedded user information.
- `batchPath` is a configured absolute path. Its default is
  `/api/runtime/usage/batches`.
- `endpoint` is normalized without a trailing slash and `batchPath` begins
  with `/`; the request URL is their exact concatenation.
- These are the only authentication inputs. The plugin adds no cookie,
  query parameter, identity field, alternate token format, signature, or
  sign-in flow.
- A request times out after 10 seconds. Redirects are never followed; a
  `3xx` response is a failed delivery.
- Only a `2xx` response with a valid acknowledgement document is a
  successful delivery.

The runtime credential is never written to SQLite, a record, a batch, a
diagnostic message, or a log. The destination fingerprint defined in the
data model is the only credential-derived value kept locally.

## Request document

```json
{
  "schemaVersion": 1,
  "sourceId": "a3d9d9e2-4f14-4f7d-a6f5-9a5f4dc2c7b6",
  "capabilities": {
    "skillLoads": ["native-skill", "file-read"],
    "usage": ["openai-chat", "openai-responses"]
  },
  "queue": {
    "pending": 2,
    "dropped": 0
  },
  "records": []
}
```

| Field | Type | Constraint |
| --- | --- | --- |
| `schemaVersion` | integer | Exactly `1`. |
| `sourceId` | UUID string | Stable for the configured `(runtimeId, ownerBinding)` pair. |
| `capabilities.skillLoads` | string array | Exactly `["native-skill", "file-read"]`, in that order. |
| `capabilities.usage` | string array | Exactly `["openai-chat", "openai-responses"]`, in that order. |
| `queue.pending` | integer | Non-negative count of every `state='pending'` outbox row for the current source, across all destination fingerprints. |
| `queue.dropped` | integer | The source's monotonic drop count. |
| `records` | object array | Zero to 100 records; their serialized bytes total at most `240 * 1024`. |

`queue.pending` is a source health count, not the number of records in this
request. A batch may select fewer records because of the byte budget or
because other pending rows belong to a different destination fingerprint.

An empty `records` array is valid. The periodic sender emits such a batch
even when nothing is pending.

## Record document

### Envelope

```json
{
  "entityType": "model_request",
  "entityId": "4b8b64da-7e21-4f54-88d9-572e6bb806f7",
  "revision": 1,
  "metricAt": "2026-12-02T08:15:04.123Z",
  "occurredAt": "2026-12-02T08:15:04.123Z",
  "payload": {}
}
```

| Field | Type | Constraint |
| --- | --- | --- |
| `entityType` | string | Literal `model_request`. |
| `entityId` | string | 1..200 characters; a UUID generated for the routing candidate. |
| `revision` | integer | Positive and at most `Number.MAX_SAFE_INTEGER`. |
| `metricAt` | timestamp | The first capture time; fixed for later revisions. |
| `occurredAt` | timestamp | The capture time of this revision. |
| `payload` | object | Strict `model_request` payload below. |

Timestamps are ISO-8601 datetimes normalized to UTC.

### Payload

| Field | Type | Running (revision 1) | Terminal (revision 2) |
| --- | --- | --- | --- |
| `connectionId` | string | Required | Required |
| `modelId` | string | Required | Required |
| `protocol` | enum | Required | Required |
| `status` | enum | `running` | `completed`, `failed`, `cancelled`, `partial`, or `interrupted` |
| `startedAt` | timestamp | Required | Required; unchanged from revision 1 |
| `finishedAt` | timestamp | Absent | Required |
| `resolvedModel` | string | Absent | Optional; 1..200 characters |
| `inputTokens` | integer or null | Absent | Required representation |
| `outputTokens` | integer or null | Absent | Required representation |
| `totalTokens` | integer or null | Absent | Required representation |
| `cacheReadTokens` | integer or null | Absent | Required representation |
| `cacheWriteTokens` | null | Absent | Always `null` |
| `reasoningTokens` | integer or null | Absent | Required representation |
| `usageStatus` | enum | `unknown` | `complete`, `partial`, or `unknown` |
| `usageSource` | string | Absent | Literal `upstream_proxy` |
| `mappingVersion` | integer | Absent | Literal `1` |

Rules:

- `connectionId` is the stable ID of the provider that actually received
  the upstream request. It is never a model alias, routing-group name, or
  another member of a fallback chain.
- `modelId` is the routed model requested for the candidate, or `unknown`
  when absent.
- `resolvedModel` comes only from a non-empty upstream response `model`
  string. It never replaces `modelId` for routing or attribution.
- Token counts are JSON integers, non-negative, and no greater than
  `9,007,199,254,740,991`.
- `unknown` usage means every token number is `null`; zero must not stand
  in for unknown.
- `complete` requires valid input and output tokens.
- `partial` requires at least one valid value among input, output, and
  total tokens.
- Cache-read and reasoning tokens may add detail but cannot make a snapshot
  `complete`.
- `totalTokens` uses a valid upstream total unchanged. It is computed as
  input plus output only when both are valid and the sum is a safe integer.
- The serialized envelope is at most 8,192 UTF-8 bytes.
- No request body, response body, prompt, conversation content,
  authorization header, runtime credential, provider key, or other free-form
  content is part of a record.

## Response and acknowledgements

A successful response is a JSON object whose top-level `ack` member is an
array:

```json
{
  "ack": [
    {
      "entityType": "model_request",
      "entityId": "4b8b64da-7e21-4f54-88d9-572e6bb806f7",
      "revision": 2,
      "result": "accepted"
    }
  ]
}
```

The acknowledgement array is read from `ack`. A `data.ack` wrapper is not
part of this contract. `{"ack":[]}` is valid and acknowledges nothing.

An `ack` entry is usable only when:

1. `result` is `accepted`, `duplicate`, `obsolete`, or `rejected`;
2. `entityType`, `entityId`, and `revision` match a record sent in the
   current batch; and
3. the entry belongs to the current source and destination.

| Result | Effect |
| --- | --- |
| `accepted` | Delete the matching outbox row. |
| `duplicate` | Delete the matching outbox row. |
| `obsolete` | Delete the matching outbox row. |
| `rejected` | Move the matching row to `quarantined`; store a reason of at most 100 characters, defaulting to `rejected`. |

Unknown results, unknown records, malformed entries, and entries from
another batch are ignored. Records not acknowledged by the current batch
stay `pending`. A valid array, including an empty one, updates the source's
`last_ack_at`.

A partial acknowledgement is still a successful request. It does not delete
an unacknowledged row, does not increment that row's failure count, and
leaves it eligible for a later batch.

### Status handling

| Response | Delivery result |
| --- | --- |
| `2xx` with a valid top-level `ack` array | Success; apply the acknowledged entries. |
| `2xx` with a missing, non-array, or unparseable `ack` | Failure; keep every row and apply normal backoff. |
| `401` or `403` | Stop sending for this process session. Keep collecting and persisting records. Do not enter normal backoff. |
| `3xx` | Failure; redirects are not followed. |
| `408`, `429`, any `5xx`, or another non-`2xx` status | Failure; keep the batch and apply normal backoff. |
| Timeout or transport error | Failure; keep the batch and apply normal backoff. |

No record is deleted because a request failed. A process exit during a send
leaves the rows `pending`; the next run may receive `duplicate` or
`obsolete` for an already processed batch.

## Provider-scope contract

The selection is a set of exact stable provider IDs. At routing-candidate
start the implementation takes an immutable configuration snapshot,
including the selected-provider set and destination fingerprint.

```text
candidate C begins
  ├─ config disabled, unusable, or C.providerId not selected
  │     └─ no trace and no record
  ├─ local signing / endpoint / request / adaptation checks fail
  │     └─ no trace and no record
  └─ immediately before the first supported upstream p.Do
        └─ Start(protocol)
```

`Start` is called immediately before every real supported upstream request and
accepts only `openai-chat` or `openai-responses`. Its record creation is
idempotent: the first call records revision 1 with `running` and `unknown`, and
later calls do not create another record. Every supported `Start` updates the
candidate's last protocol.

Every non-nil response actually returned by an upstream `p.Do` is observed,
including a non-2xx response that an in-candidate retry later replaces.
`Response` also updates the last observed supported protocol. `Finish` is
called once when the candidate ends, writes one terminal revision carrying
that last protocol, and uses the last valid usage snapshot; tokens from
different upstream requests are never summed.

A new provider candidate, including a cross-provider fallback, is a separate
decision and a separate record. Candidate-internal retries stay in one
record.

The candidate handle is attached only around `s.attempt`; the attachment
always replaces an outer candidate in the request context, so a nested
`s.serve` starts with its own candidate handles. Direct `p.Do` paths outside
the candidate loop carry none. A helper request that carries the context is
observed only when its provider ID matches the candidate and its protocol is
supported; a helper for another provider does not touch the outer record.

The observer:

- must be used only in the routing-candidate path;
- must not replace `res.Body` with a buffered copy;
- reads each chunk once and passes the same bytes to the existing reader;
- preserves streaming and backpressure;
- never retains a complete response body; and
- declares `usage.NoBodies`.

Do not attach this contract to direct `p.Do` paths in `decide.go`,
`codex_backend.go`, `deepseek_files.go`, `draw*.go`, `embeddings.go`,
`native.go`, `search*.go`, or `video.go`; nor to held responses, queue
waits or refusals, missing endpoints, signing failures, revoked sign-ins,
Claude Subscription's Anthropic path, `count_tokens`, WebSockets, or any
unsupported protocol.

## Terminal-marker ordering

Within each decoded event the parser applies these checks in this fixed order:

1. `value.error`, `type: "error"` and `type: "response.failed"` set `failed`.
2. `type: "response.incomplete"` and `status: "incomplete"` set `partial`,
   replacing an earlier assignment.
3. `type: "response.completed"` and `status: "completed"` set `completed` only
   when no state is set.
4. `[DONE]` sets `completed` only when no state is set.

Events are processed in arrival order. Consequently failure followed by
incomplete is `partial`, incomplete followed by failure is `failed`, and one
event containing both markers is `partial`. A later completed marker or
`[DONE]` never overwrites an existing terminal state. At candidate finish, a
successful stream with no marker is `partial`; a successful non-stream body
read completely is `completed`; a successful response without a body is
`completed` with `usageStatus: unknown`.

## Batch selection and scheduling

- Select due rows for the current source and active destination fingerprint:
  `state='pending'` and `next_attempt_at <= now`, oldest `id` first.
- Read at most 100 rows. Add rows in order while their cumulative serialized
  bytes remain at most `240 * 1024`; stop at the first row that would
  exceed it.
- Send at most one batch at a time per process, including timer, threshold,
  and manual triggers.
- The first send after startup is delayed by `random() * 3000 ms`.
- Reaching 100 pending rows schedules a send after about 1000 ms, unless a
  batch is in flight, the uploader has stopped on 401/403, or a failure
  backoff is active.
- Regular and post-failure scheduling is
  `min(300000, 30000 * 2^failures) + random() * 1000 ms`.
- `failures` is capped at 4 for backoff, resets on a successful valid
  acknowledgement, and never imposes a total-attempt limit.
- A periodic send still submits an empty `records` array when nothing is
  pending.

Records for another destination fingerprint are never sent with the current
credential. They remain until that destination configuration returns or
the seven-day retention rule removes them.

## Intentional differences from WellCode

- WellCode captures immediately before its `fetch`. This plugin creates the
  record only after provider selection, signing, endpoint selection,
  request construction, and local adaptation checks succeed, immediately
  before the real upstream `p.Do`. This difference is required by the
  provider-scope rule: a local refusal must not create an upstream record.
- WellCode's other entity types, WebSocket transport, and Anthropic usage
  are not emitted.
- Records are partitioned by destination fingerprint so a changed endpoint
  or credential cannot receive old payloads.
- There is no local `sending` state; interrupted sends remain `pending`, as
  in WellCode 0.1.18.

## Verification

Use the scenarios in [quickstart.md](../quickstart.md) to verify provider
filtering, record lifecycle, batch limits, ACK outcomes, 401/403 stopping,
restart recovery, and the absence of leaked bodies or credentials.
