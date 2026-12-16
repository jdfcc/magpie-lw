# Quickstart: Provider-Scoped Usage Reporting

**Feature**: `001-provider-usage-reporting`

This is a validation guide, not an implementation guide. It proves the
externally observable behavior against a disposable local collector and a
separate magpie configuration. The wire format and semantics are defined in
[contracts/wellcode-usage-batch.md](./contracts/wellcode-usage-batch.md);
the persisted fields are defined in [data-model.md](./data-model.md).

## Prerequisites

- Go 1.26.8, matching `go.mod`.
- A built magpie from this worktree.
- At least two configured providers with stable IDs `provider-a` and
  `provider-b`, both reachable through the gateway.
- A disposable local HTTP collector that can record request headers and
  bodies and return chosen status codes and `ack` JSON. Never point the
  validation at a real remote service.
- A SQLite reader. `sqlite3` is convenient; a GUI reader works as well.
- An isolated magpie configuration directory so validation never touches the
  live setup. Set `XDG_CONFIG_HOME` to a new temporary folder before
  starting magpie. The configuration file is then
  `$XDG_CONFIG_HOME/magpie/plugins.yml` and the database is
  `$XDG_CONFIG_HOME/magpie/usage-reporting.sqlite`.

The collector should implement these response modes, selected by the
configured `batchPath`:

| `batchPath` | Response |
| --- | --- |
| `/collect/accept` | `200` with an `ack` entry for every sent record, result `accepted` |
| `/collect/duplicate` | `200` with every result `duplicate` |
| `/collect/obsolete` | `200` with every result `obsolete` |
| `/collect/reject` | `200` with every result `rejected` and a reason |
| `/collect/partial` | `200` acknowledging only the first record |
| `/collect/empty` | `200` with `{"ack":[]}` |
| `/collect/unknown` | `200` with an unknown result and an unknown entity |
| `/collect/malformed` | `200` with a missing or non-array `ack` |
| `/collect/unauthorized` | `401` for the first mode and `403` for a second run |
| `/collect/error` | `429` or `500` |
| `/collect/redirect` | `302` to another local path |
| `/collect/hang` | No response for longer than 10 seconds |

Record every request's method, URL, headers, body, and time.

## Configure reporting

Stop magpie, then set the `usage-reporting` row in the isolated
`plugins.yml`. The effective settings to start with are:

```yaml
plugins:
  - id: usage-reporting
    enabled: true
    config:
      enabled: true
      endpoint: http://127.0.0.1:18080
      batchPath: /collect/accept
      runtimeId: runtime-validation
      runtimeCredential: validation-secret
      ownerBinding: owner-validation
      providers: provider-a
```

If the file already has a row for the plugin, change only its `enabled` and
`config` values. Start magpie again. The Settings form should show the same
values.

For every scenario, use a fresh copy of the isolated configuration or clear
the `usage-reporting` database between independent runs. Do not reuse rows
from a previous scenario when checking counts.

## Build and existing checks

The feature adds no new unit tests, following the project preference. Run
the existing harness before the manual scenarios:

```text
make test
```

Where `make` is unavailable:

```text
go vet -tags "production" ./...
go test -tags "production" ./...
```

Also check formatting and a plain build:

```text
gofmt -l plugins/usage-reporting internal/usage internal/gateway plugins/all
go build ./...
```

`gofmt -l` must print nothing. A failing existing test is not caused by this
feature automatically; record the failure and its issue separately.

## Scenario 1: Only selected providers produce records

1. Keep `providers: provider-a`; `provider-b` stays unselected.
2. Send one successful Chat request through A and one through B.
3. Wait for a batch.

Expected:

- Exactly one emitted record exists.
- Its `connectionId` is `provider-a`.
- `provider-b` produces no entity state, no outbox row, and no batch entry.
- `queue.pending` and the batch count reflect only real source rows, not the
  unselected request.

Repeat with a request that first tries B and falls back to A. Both upstream
requests must actually reach their provider.

Expected: only A's candidate creates a record. The B attempt leaves no
record, no increment of `dropped_count`, and no change to `last_ack_at`.

## Scenario 2: Local rejection creates nothing

Force a candidate for A to fail before its real upstream request, for
example with an invalid endpoint, a signing failure, or a local protocol
adaptation failure.

Expected: no `usage_entity_state`, `usage_outbox`, or batch entry appears,
even though the client request fails.

## Scenario 3: Chat and Responses mapping

### Chat

Send a successful non-streaming Chat request whose upstream response has:

```json
{
  "usage": {
    "prompt_tokens": 120,
    "completion_tokens": 48,
    "total_tokens": 168,
    "prompt_tokens_details": {"cached_tokens": 32},
    "completion_tokens_details": {"reasoning_tokens": 12}
  }
}
```

Expected terminal record:

- `status: completed`
- `usageStatus: complete`
- input `120`, output `48`, total `168`
- cache read `32`, reasoning `12`
- `cacheWriteTokens: null`
- `usageSource: upstream_proxy`, `mappingVersion: 1`
- `connectionId: provider-a`
- `protocol: openai-chat`

### Responses and compact

Repeat for a Responses request and for both `/v1/responses/compact` and
`/responses/compact`, using `input_tokens`, `output_tokens`,
`input_tokens_details.cached_tokens`, and
`output_tokens_details.reasoning_tokens`.

Expected: `protocol: openai-responses`, the Responses field mapping, and
the same completeness rules. A compact route is one ordinary Responses
candidate, not a second record.

## Scenario 4: Retries inside one candidate

Make one selected provider's candidate perform more than one upstream
request, for example an authentication retry, a missing-`/v1` retry, a
token-field retry, or a dictionary resend. Let an earlier response carry a
usage snapshot and a later response carry a different valid snapshot.

Expected:

- One `entityId` and one final terminal record only.
- The last valid usage snapshot wins.
- Token fields are replaced, never summed.
- The earlier non-2xx or superseded response does not create a second
  entity.

## Scenario 5: Failure, cancellation, partial, and unknown

### Upstream failure

Return a non-2xx response, close the upstream connection, or make the
response unreadable after the request was sent.

Expected: one terminal record with `status: failed`.

### Client cancellation

Cancel the client request while the selected provider's response is in
flight.

Expected: `status: cancelled` only for the exact agent-cancel path.
A magpie-internal timeout that also surfaces as `499` must be `failed`.

### Successful stream without a terminal marker

Send a successful streaming response, then close the stream without
`[DONE]`, `response.completed`, `status: completed`, or another terminal
marker.

Expected: `status: partial`; the record is not left `running`.

### Successful response without a body

Return success with no response body.

Expected: `status: completed`, `usageStatus: unknown`, and every token
number `null`.

## Scenario 6: Usage snapshots and completeness

Send a stream with repeated usage objects:

```text
usage: input 10, output 2
usage: input 20, output 5
```

Expected: the terminal record holds `20` and `5`, not `30` and `7`.

Send a response with only input tokens.

Expected: `usageStatus: partial`, input set, output and total `null`.

Send a response with no usable token number.

Expected: `usageStatus: unknown`, and every token number `null`; no field is
reported as zero.

Send invalid values such as a negative count, a fractional count, a string,
or a value above `Number.MAX_SAFE_INTEGER`.

Expected: the invalid value is treated as unavailable and cannot produce a
negative, fractional, or unsafe token count.

## Scenario 7: Terminal-state precedence

Use separate recordings so event order is unambiguous:

1. A `response.failed` or `error` event followed by `response.completed`.
2. A `response.incomplete` event followed by `response.completed`.
3. A `response.failed` event followed by a later `response.incomplete`.
4. A `response.incomplete` event followed by a later failure.
5. One event containing both a failure marker and `status: "incomplete"`.
6. `[DONE]` after an already observed failure.
7. A successful stream that ends without any terminal marker.

Expected:

- recordings 1 and 6 finish `failed`;
- recordings 2 and 3 finish `partial`;
- recording 4 finishes `failed`;
- recording 5 finishes `partial`, because incomplete is applied after failure
  within the same event;
- recording 7 finishes `partial`;
- `response.completed` and `[DONE]` never overwrite an existing terminal state.

## Scenario 8: 2 MiB parsing budget

For a non-streaming response, send more than 2 MiB before a valid usage
object and then more than 2 MiB after it.

Expected: the last valid usage snapshot before the budget is exhausted is
retained, parsing stops, and the request still reaches its normal terminal
state.

For a stream, place one complete SSE frame after more than 2 MiB of bytes,
then another valid frame within 2 MiB.

Expected: the counter resets only after a successful complete frame decode;
the later frame updates the snapshot. More than 2 MiB between successful
frame decodes stops further updates.

The request record is never dropped merely because parsing stopped.

## Scenario 9: Restart while running

1. Let a selected provider's request reach the upstream and leave the
   record at revision 1, `status: running`.
2. Terminate magpie before `Finish`.
3. Restart with the same source and destination configuration.

Expected:

- The same `sourceId` is reused.
- The entity becomes `interrupted` with `finishedAt`.
- The `startedAt` and any usage snapshot already captured are preserved.
- No second entity or duplicate terminal revision appears.

The database must not contain a local `sending` state; a row that was in a
send at exit remains `pending` and is eligible for the server's
`duplicate` or `obsolete` acknowledgement.

## Scenario 10: Batch and queue checks

Enqueue more than 100 eligible rows and enough bytes to cross 240 KiB.

Expected:

- The first batch contains at most 100 records.
- The cumulative serialized record bytes are at most `240 * 1024`.
- Rows are selected oldest first.
- A batch reaching exactly 100 rows or exactly 240 KiB is still sent; a
  batch that would exceed either limit stops before the first overflowing
  row.
- A periodic send with no pending rows still sends a valid empty batch.

Inspect the result before acknowledgement:

```sql
SELECT id, state, attempts, next_attempt_at, payload_bytes
FROM usage_outbox
ORDER BY id;
```

Use the contract's `queue.pending` definition, not the row count of the
current batch:

```sql
SELECT count(*)
FROM usage_outbox
WHERE source_id = ? AND state = 'pending';
```

The count includes pending rows for every destination fingerprint and
excludes `quarantined` rows.

## Scenario 11: ACK handling

Run separate clean batches against each collector mode.

| Mode | Expected outbox |
| --- | --- |
| `accept` | Matching rows deleted. |
| `duplicate` | Matching rows deleted. |
| `obsolete` | Matching rows deleted. |
| `reject` | Matching rows become `quarantined` with a reason of at most 100 characters; they still count toward capacity. |
| `partial` | Acknowledged rows deleted; all others remain `pending`. |
| `empty` | No row deleted; `last_ack_at` updates. |
| `unknown` | Unknown result and unknown entity ignored; valid batch is still a successful request. |
| `malformed` | No row deleted; the batch is a failure and is retried with backoff. |

Check entity and delivery state:

```sql
SELECT entity_type, entity_id, revision, snapshot_json
FROM usage_entity_state
ORDER BY entity_id;

SELECT source_id, last_ack_at, dropped_count
FROM usage_source;
```

Unknown acknowledgement entries and entries from another batch must not
delete a different record.

## Scenario 12: Authentication stop and normal backoff

### 401 or 403

Point `batchPath` at `/collect/unauthorized` and let the first batch fail.

Expected:

- No further upload requests for the rest of the process session.
- New selected-provider requests still create and persist records.
- Those records remain `pending`; they are not quarantined or dropped.
- Restarting or reconfiguring may try again; no ordinary exponential
  retry loop is entered.

### 429, 5xx, redirect, timeout, malformed ACK

Expected:

- The current rows remain `pending`.
- `attempts` increases for an ordinary transport/server failure.
- `next_attempt_at` moves forward.
- The delay follows `min(5 minutes, 30 seconds * 2^failures)` plus up to one
  second of jitter.
- The client request path is not blocked by the reporting uploader.
- Redirects are not followed.

## Scenario 13: Destination isolation

1. Let a record for endpoint/credential A remain pending.
2. Change `endpoint`, `runtimeId`, or `runtimeCredential` to B.
3. Send a new request through the selected provider.
4. Inspect both destinations in the collector.

Expected:

- B never receives A's record.
- The new record carries a different `destination_fingerprint`.
- A's row remains locally pending until A is restored or seven-day retention
  removes it.
- Restoring A makes the row eligible again; the source ID remains stable.

Check:

```sql
SELECT destination_fingerprint, state, payload_bytes, record_json
FROM usage_outbox
ORDER BY id;
```

The fingerprint is a lowercase SHA-256 hex value and is not reversible to
the credential.

## Scenario 14: Capacity, retention, and privacy

Use a scratch database to exercise these without affecting other validation:

- a single record serialized to more than 8,192 bytes;
- a queue at 100 MiB or 100,000 rows;
- an outbox row older than seven days;
- a terminal entity state older than 30 days.

Expected:

- An oversized record or one that would exceed capacity is rejected,
  `dropped_count` increases once, and neither an entity row nor an outbox
  row is silently overwritten.
- Retention removes at most 1,000 expired outbox rows per pass, including
  quarantined rows, and adds the deleted count to `dropped_count`.
- Expired terminal entity state is removed without affecting newer state.

Finally, search the collector captures, `plugins.yml` copies made for
debugging, logs, SQLite rows, and `snapshot_json` values:

Expected: no request body, response body, prompt, conversation content,
`authorization` header value, runtime credential, or provider key appears.
Only the destination fingerprint may represent the credential.

## Acceptance checklist

- [ ] Selected-provider candidates produce exactly one record each.
- [ ] Unselected providers produce no record or queue change.
- [ ] Cross-provider fallback records only the selected provider candidate.
- [ ] Candidate-internal retries merge into one record with the last valid
      usage snapshot.
- [ ] Chat, Responses, and compact map to the declared protocols.
- [ ] Terminal states, completeness, and timestamps match the contract.
- [ ] 2 MiB parsing exhaustion keeps the last snapshot and the record.
- [ ] Restart turns an unfinished `running` record into `interrupted`.
- [ ] Batch limits, empty periodic batches, and queue counts are correct.
- [ ] Every ACK result has the specified delete, quarantine, or retain
      effect.
- [ ] 401/403 stops sends without stopping capture.
- [ ] Destination isolation and retention behave as specified.
- [ ] No secret or body content leaks.
