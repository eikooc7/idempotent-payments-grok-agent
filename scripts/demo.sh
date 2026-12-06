#!/usr/bin/env bash
# Scripted demo against a running server (go run ./cmd/server).
# Walks through: create -> replay -> conflict -> timeout -> reconcile -> agent.
set -euo pipefail

BASE="${BASE:-http://localhost:8080}"
KEY="demo-$(date +%s)"

json_id() { python3 -c 'import json,sys; print(json.load(sys.stdin).get("id",""))'; }

echo "== 1. Create payment (key=$KEY)"
curl -s -X POST "$BASE/v1/payments" -H "Idempotency-Key: $KEY" \
  -d '{"order_id":"order-1001","amount_cents":1299,"currency":"USD"}' | tee /tmp/demo-pay.json
echo

echo "== 2. Replay same key + payload (expect same id, no second charge)"
curl -s -D - -X POST "$BASE/v1/payments" -H "Idempotency-Key: $KEY" \
  -d '{"order_id":"order-1001","amount_cents":1299,"currency":"USD"}' | grep -iE 'HTTP/|Idempotent-Replay|"id"'
echo

echo "== 3. Same key, different amount (expect 409)"
curl -s -o /dev/null -w '%{http_code}\n' -X POST "$BASE/v1/payments" -H "Idempotency-Key: $KEY" \
  -d '{"order_id":"order-1001","amount_cents":9999,"currency":"USD"}'
echo

echo "== 4. Gateway timeout (expect 202 processing)"
TIMEOUT_JSON=$(curl -s -X POST "$BASE/v1/payments" -H "Idempotency-Key: $KEY-timeout" \
  -d '{"order_id":"order-1002","amount_cents":500,"currency":"USD","simulate":"timeout"}')
echo "$TIMEOUT_JSON"
PID=$(echo "$TIMEOUT_JSON" | json_id)
echo

echo "== 5. Reconcile from gateway ledger (expect succeeded)"
curl -s -X POST "$BASE/v1/payments/$PID/reconcile"
echo
echo

echo "== 6. Ask the support agent"
curl -s -X POST "$BASE/v1/agent/ask" \
  -d "{\"question\":\"What happened with my payment?\",\"payment_id\":\"$PID\"}"
echo
