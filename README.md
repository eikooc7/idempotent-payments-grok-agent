# Idempotent Payments + Grok Support Agent

A small, dependency-free Go service that demonstrates two things backend
teams actually get paged for:

1. **Payment idempotency done properly** — one `Idempotency-Key` charges the
   gateway *at most once*, under sequential retries and under concurrency,
   including the ambiguous "gateway timed out, did the money move?" case.
2. **A tool-grounded support agent** — answers payment questions by calling
   tools first and phrasing only from tool facts, using **Grok (xAI)** when
   configured and a deterministic template when offline or when the model
   provider fails.

Built as a personal learning project (Java/Go backend + AI agent
engineering). No company code or data. Standard library only — `go test`
and `go run` are all you need.

## Quick start

```bash
go test ./...          # unit + HTTP tests, including a 24-goroutine race test
go run ./cmd/server    # http://localhost:8080 — open / for the demo page
```

Or run the scripted demo against a running server:

```bash
./scripts/demo.sh
```

## API

### Create a payment (idempotent)

```bash
curl -i -X POST localhost:8080/v1/payments \
  -H 'Idempotency-Key: checkout-7f3a-0001' \
  -d '{"order_id":"order-1001","amount_cents":1299,"currency":"USD"}'
# -> 201 Created, payment succeeded

# Same key + same payload: replay, no second charge
curl -i -X POST localhost:8080/v1/payments \
  -H 'Idempotency-Key: checkout-7f3a-0001' \
  -d '{"order_id":"order-1001","amount_cents":1299,"currency":"USD"}'
# -> 200 OK, Idempotent-Replay: true, same payment id

# Same key + different payload: conflict
# -> 409 idempotency_conflict
```

| Case | Result |
| --- | --- |
| First call with a key | Gateway charged once, `201` |
| Retry, same key + payload | Stored result replayed, `200` + `Idempotent-Replay: true` |
| Concurrent duplicates | Single-flight: waiters block on the first attempt, then replay it |
| Same key, different payload | `409` — the key is bound to a SHA-256 payload fingerprint |
| Gateway declines | Payment `failed` (`card_declined`); retries replay the failure |
| Gateway timeout | Payment stays `processing`, `202`; never blindly re-charged |
| Missing `Idempotency-Key` | `400` with guidance |

### Reconcile an ambiguous payment

```bash
# simulate a gateway that charges but loses the response
curl -X POST localhost:8080/v1/payments -H 'Idempotency-Key: checkout-7f3a-0002' \
  -d '{"order_id":"order-1002","amount_cents":500,"currency":"USD","simulate":"timeout"}'
# -> 202, status=processing

curl -X POST localhost:8080/v1/payments/<id>/reconcile
# -> 200, status=succeeded (settled from the gateway ledger)
```

### Ask the support agent

```bash
curl -X POST localhost:8080/v1/agent/ask \
  -d '{"question":"My payment is stuck in processing, can you reconcile it?","payment_id":"pay_..."}'
```

The agent calls `get_payment_status` (and `reconcile_payment` when the
payment is stuck and the question asks about it), then phrases the answer
strictly from the returned facts. The response includes the tool trace and
which provider phrased the answer (`grok:<model>` or `offline-template`).

## Design notes

**Idempotency core** (`internal/payment`): the store maps each key to a
record holding the payload fingerprint and a `done` channel. The first
caller registers the record, releases the lock, and charges the gateway;
concurrent duplicates find the record and wait on `done` (single-flight),
then replay the settled snapshot. A fingerprint mismatch is a conflict,
not a silent overwrite. Payments are always returned by value.

**State machine**: `created -> processing -> succeeded | failed`. A gateway
timeout is deliberately *not* a failure: the charge may have happened, so
the payment remains `processing` until reconciliation asks the gateway
ledger (`Query`). Reconciliation is itself idempotent.

**Agent grounding** (`internal/agent`): the LLM never sees a question
without tool facts, and the system prompt forbids inventing amounts or
statuses. If Grok is unreachable, the same facts are phrased by a template
— support answers degrade, they don't disappear.

**Grok integration**: `XAI_API_KEY` enables the Grok provider over xAI's
OpenAI-compatible `POST /v1/chat/completions` endpoint
(`XAI_MODEL`, default `grok-4.7`; `XAI_BASE_URL`, default
`https://api.x.ai/v1`). Without a key everything still runs offline.

```
client ──POST /v1/payments (Idempotency-Key)──▶ payment.Service ──▶ Gateway (simulated PSP)
   │                                                 │  ▲                    │
   │                                                 │  └── reconcile: Query ┘
   └──POST /v1/agent/ask──▶ agent.Agent ──tools──────┘
                                 └── phrases via Grok (optional) or template
```

## Configuration

| Env | Default | Meaning |
| --- | --- | --- |
| `PORT` | `8080` | Listen port |
| `GATEWAY_LATENCY_MS` | `150` | Simulated gateway latency |
| `XAI_API_KEY` | _(unset)_ | Enables the Grok-backed agent |
| `XAI_MODEL` | `grok-4.7` | Grok model id |
| `XAI_BASE_URL` | `https://api.x.ai/v1` | Grok API base |

## From demo to production

What this demo keeps in memory, a production version would move to durable
infrastructure — the seams are already in place:

- **Store**: Postgres table with `UNIQUE(idempotency_key)`; insert-first
  wins, losers read the winner's row (the DB constraint replaces the mutex).
- **Single-flight across instances**: row lock or Redis lock per key, with
  the same wait-then-replay semantics.
- **Gateway**: real PSP client behind the `Gateway` interface, plus signed
  webhook handling as a second settlement path.
- **Reconciliation**: scheduled job sweeping `processing` payments older
  than a threshold, plus an outbox for downstream events (order paid,
  refund issued) so consumers never see a payment without its event.
- **Agent**: same tool layer, with per-tool timeouts, audit logging of
  tool calls, and evals that assert answers only contain tool facts.
- **Observability**: metrics on replay rate, conflict rate, and
  time-in-processing; alert when reconciliation lag grows.

## Tests

```bash
go test ./...            # all packages
go test -race ./...      # race detector (the concurrency test earns it)
```

Coverage highlights: replay charges exactly once, fingerprint conflicts,
24 concurrent duplicates producing one charge and one payment id,
timeout → reconcile settlement, declined-payment replay, agent grounding
and LLM-failure fallback, HTTP status/header contract.

## License

MIT — see [LICENSE](LICENSE).
