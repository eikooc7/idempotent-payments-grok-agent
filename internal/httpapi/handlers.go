// Package httpapi exposes the payment service and support agent over HTTP.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"paymentsagent/internal/agent"
	"paymentsagent/internal/payment"
)

// Server wires the domain services to HTTP routes.
type Server struct {
	Payments *payment.Service
	Agent    *agent.Agent
}

// Handler returns the full route table.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/payments", s.createPayment)
	mux.HandleFunc("GET /v1/payments/{id}", s.getPayment)
	mux.HandleFunc("POST /v1/payments/{id}/reconcile", s.reconcilePayment)
	mux.HandleFunc("POST /v1/agent/ask", s.askAgent)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /{$}", s.demoPage)
	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]string{"code": code, "message": message},
	})
}

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if err := dec.Decode(v); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_json", "request body must be valid JSON")
		return false
	}
	return true
}

func (s *Server) createPayment(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if key == "" {
		writeError(w, http.StatusBadRequest, "idempotency_key_required",
			"Idempotency-Key header is required; generate one UUID per checkout attempt and reuse it on retries")
		return
	}
	var req payment.CreateRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	p, replayed, err := s.Payments.Create(r.Context(), req, key)
	switch {
	case errors.Is(err, payment.ErrValidation):
		writeError(w, http.StatusBadRequest, "validation_failed", err.Error())
		return
	case errors.Is(err, payment.ErrConflict):
		writeError(w, http.StatusConflict, "idempotency_conflict",
			"this Idempotency-Key was already used with a different payload; use a new key for a new payment")
		return
	case err != nil:
		writeError(w, http.StatusInternalServerError, "internal_error", "payment creation failed")
		return
	}

	status := http.StatusCreated
	if replayed {
		status = http.StatusOK
		w.Header().Set("Idempotent-Replay", "true")
	}
	if p.Status == payment.StatusProcessing {
		// Gateway outcome unknown; client should poll GET or reconcile.
		status = http.StatusAccepted
	}
	writeJSON(w, status, p)
}

func (s *Server) getPayment(w http.ResponseWriter, r *http.Request) {
	p, err := s.Payments.Get(r.PathValue("id"))
	if errors.Is(err, payment.ErrNotFound) {
		writeError(w, http.StatusNotFound, "payment_not_found", "no payment with that ID")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "lookup failed")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) reconcilePayment(w http.ResponseWriter, r *http.Request) {
	p, err := s.Payments.Reconcile(r.Context(), r.PathValue("id"))
	if errors.Is(err, payment.ErrNotFound) {
		writeError(w, http.StatusNotFound, "payment_not_found", "no payment with that ID")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "reconciliation failed")
		return
	}
	writeJSON(w, http.StatusOK, p)
}

func (s *Server) askAgent(w http.ResponseWriter, r *http.Request) {
	var req agent.AskRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	resp, err := s.Agent.Ask(r.Context(), req)
	if errors.Is(err, payment.ErrValidation) {
		writeError(w, http.StatusBadRequest, "validation_failed", err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", "agent failed")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

const demoHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<title>Idempotent Payments + Grok Support Agent</title>
<style>
body{font-family:system-ui,sans-serif;max-width:760px;margin:40px auto;padding:0 16px;line-height:1.5}
button{padding:8px 14px;margin:4px 4px 4px 0;cursor:pointer}
pre{background:#111;color:#eee;padding:14px;border-radius:8px;overflow:auto;min-height:120px}
input{padding:8px;width:70%}
</style></head><body>
<h1>Idempotent Payments + Grok Support Agent</h1>
<p>Create a payment, then resend the exact same request: the second call replays the
stored result instead of charging again. The timeout button simulates a gateway
response lost after the charge; reconciliation settles it from the gateway ledger.</p>
<button onclick="create('success')">Create payment</button>
<button onclick="create('success', true)">Resend same request (replay)</button>
<button onclick="create('timeout')">Simulate gateway timeout</button>
<button onclick="reconcile()">Reconcile last payment</button>
<h3>Ask the support agent</h3>
<input id="q" placeholder="Why is my payment stuck?">
<button onclick="ask()">Ask</button>
<pre id="out">Ready.</pre>
<script>
let key = null, lastId = null;
const out = document.getElementById('out');
function show(label, data){ out.textContent = label + "\n" + JSON.stringify(data, null, 2); }
async function create(simulate, reuse){
  if(!reuse || !key) key = 'demo-' + Math.random().toString(36).slice(2, 12);
  const res = await fetch('/v1/payments', {method:'POST',
    headers:{'Content-Type':'application/json','Idempotency-Key':key},
    body: JSON.stringify({order_id:'order-1001', amount_cents:1299, currency:'USD', simulate})});
  const data = await res.json();
  if(data.id) lastId = data.id;
  show('POST /v1/payments -> ' + res.status + ' (key=' + key + ')', data);
}
async function reconcile(){
  if(!lastId){ show('No payment yet', {}); return; }
  const res = await fetch('/v1/payments/' + lastId + '/reconcile', {method:'POST'});
  show('POST reconcile -> ' + res.status, await res.json());
}
async function ask(){
  const q = document.getElementById('q').value || 'What is the status of my payment?';
  const res = await fetch('/v1/agent/ask', {method:'POST',
    headers:{'Content-Type':'application/json'},
    body: JSON.stringify({question:q, payment_id:lastId})});
  show('POST /v1/agent/ask -> ' + res.status, await res.json());
}
</script></body></html>`

func (s *Server) demoPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(demoHTML))
}
