package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"paymentsagent/internal/agent"
	"paymentsagent/internal/payment"
)

func testServer() http.Handler {
	svc := payment.NewService(payment.NewSimulatedGateway(0))
	return (&Server{Payments: svc, Agent: &agent.Agent{Payments: svc}}).Handler()
}

func postPayment(t *testing.T, h http.Handler, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/v1/payments", strings.NewReader(body))
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

const body = `{"order_id":"order-1001","amount_cents":1299,"currency":"USD"}`

func TestCreateAndReplayOverHTTP(t *testing.T) {
	h := testServer()

	first := postPayment(t, h, "key-http-1", body)
	if first.Code != http.StatusCreated {
		t.Fatalf("first status = %d, want 201; body=%s", first.Code, first.Body)
	}
	var p payment.Payment
	if err := json.Unmarshal(first.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}

	second := postPayment(t, h, "key-http-1", body)
	if second.Code != http.StatusOK {
		t.Fatalf("replay status = %d, want 200", second.Code)
	}
	if second.Header().Get("Idempotent-Replay") != "true" {
		t.Fatal("replay must set Idempotent-Replay: true")
	}
	var replay payment.Payment
	if err := json.Unmarshal(second.Body.Bytes(), &replay); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replay.ID != p.ID {
		t.Fatalf("replay ID %s != original %s", replay.ID, p.ID)
	}
}

func TestMissingIdempotencyKey(t *testing.T) {
	h := testServer()
	rec := postPayment(t, h, "", body)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", rec.Code)
	}
}

func TestConflictOverHTTP(t *testing.T) {
	h := testServer()
	postPayment(t, h, "key-http-2", body)
	rec := postPayment(t, h, "key-http-2", `{"order_id":"order-1001","amount_cents":9999,"currency":"USD"}`)
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", rec.Code)
	}
}

func TestTimeoutReturns202ThenReconcile(t *testing.T) {
	h := testServer()
	rec := postPayment(t, h, "key-http-3", `{"order_id":"order-3003","amount_cents":500,"currency":"USD","simulate":"timeout"}`)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", rec.Code, rec.Body)
	}
	var p payment.Payment
	if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/payments/"+p.ID+"/reconcile", nil)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, req)
	if rec2.Code != http.StatusOK {
		t.Fatalf("reconcile status = %d, want 200", rec2.Code)
	}
	var settled payment.Payment
	if err := json.Unmarshal(rec2.Body.Bytes(), &settled); err != nil {
		t.Fatalf("decode settled: %v", err)
	}
	if settled.Status != payment.StatusSucceeded {
		t.Fatalf("settled status = %s, want succeeded", settled.Status)
	}
}

func TestAgentAskOverHTTP(t *testing.T) {
	h := testServer()
	created := postPayment(t, h, "key-http-4", body)
	var p payment.Payment
	if err := json.Unmarshal(created.Body.Bytes(), &p); err != nil {
		t.Fatalf("decode: %v", err)
	}

	req := httptest.NewRequest(http.MethodPost, "/v1/agent/ask",
		strings.NewReader(`{"question":"what happened with my payment?","payment_id":"`+p.ID+`"}`))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body)
	}
	var resp agent.AskResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if !strings.Contains(resp.Answer, "succeeded") {
		t.Fatalf("answer: %q", resp.Answer)
	}
}
