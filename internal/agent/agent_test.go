package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"paymentsagent/internal/payment"
)

type fakeLLM struct {
	answer string
	err    error
}

func (f fakeLLM) Name() string { return "fake-llm" }
func (f fakeLLM) Complete(_ context.Context, _, _ string) (string, error) {
	return f.answer, f.err
}

func setup(t *testing.T) (*Agent, payment.Payment) {
	t.Helper()
	svc := payment.NewService(payment.NewSimulatedGateway(0))
	p, _, err := svc.Create(context.Background(),
		payment.CreateRequest{OrderID: "order-1001", AmountCents: 1299, Currency: "USD"}, "key-agent-1")
	if err != nil {
		t.Fatalf("seed payment: %v", err)
	}
	return &Agent{Payments: svc}, p
}

func TestAskStatusOffline(t *testing.T) {
	ag, p := setup(t)
	resp, err := ag.Ask(context.Background(), AskRequest{Question: "What is the status of " + p.ID + "?"})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if resp.Provider != "offline-template" {
		t.Fatalf("provider = %s, want offline-template", resp.Provider)
	}
	if !strings.Contains(resp.Answer, "succeeded") || !strings.Contains(resp.Answer, "USD 12.99") {
		t.Fatalf("answer not grounded in facts: %q", resp.Answer)
	}
	if len(resp.ToolCalls) != 1 || resp.ToolCalls[0].Tool != "get_payment_status" {
		t.Fatalf("tool trace = %+v", resp.ToolCalls)
	}
}

func TestAskUsesLLMWhenConfigured(t *testing.T) {
	ag, p := setup(t)
	ag.LLM = fakeLLM{answer: "Your payment went through successfully."}
	resp, err := ag.Ask(context.Background(), AskRequest{Question: "did it work?", PaymentID: p.ID})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if resp.Provider != "fake-llm" || resp.Answer != "Your payment went through successfully." {
		t.Fatalf("provider=%s answer=%q", resp.Provider, resp.Answer)
	}
}

func TestAskFallsBackWhenLLMFails(t *testing.T) {
	ag, p := setup(t)
	ag.LLM = fakeLLM{err: errors.New("provider down")}
	resp, err := ag.Ask(context.Background(), AskRequest{Question: "status?", PaymentID: p.ID})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if resp.Provider != "offline-template" || !strings.Contains(resp.Answer, "succeeded") {
		t.Fatalf("fallback failed: provider=%s answer=%q", resp.Provider, resp.Answer)
	}
}

func TestAskReconcilesStuckPayment(t *testing.T) {
	svc := payment.NewService(payment.NewSimulatedGateway(0))
	ctx := context.Background()
	p, _, err := svc.Create(ctx,
		payment.CreateRequest{OrderID: "order-2002", AmountCents: 500, Currency: "USD", Simulate: "timeout"}, "key-agent-2")
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	if p.Status != payment.StatusProcessing {
		t.Fatalf("seed status = %s, want processing", p.Status)
	}
	ag := &Agent{Payments: svc}
	resp, err := ag.Ask(ctx, AskRequest{Question: "My payment is stuck in processing, can you reconcile it?", PaymentID: p.ID})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if resp.Payment == nil || resp.Payment.Status != payment.StatusSucceeded {
		t.Fatalf("payment after agent reconcile: %+v", resp.Payment)
	}
	found := false
	for _, tc := range resp.ToolCalls {
		if tc.Tool == "reconcile_payment" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected reconcile_payment in tool trace: %+v", resp.ToolCalls)
	}
}

func TestAskWithoutPaymentID(t *testing.T) {
	ag, _ := setup(t)
	resp, err := ag.Ask(context.Background(), AskRequest{Question: "hello?"})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if !strings.Contains(resp.Answer, "payment ID") {
		t.Fatalf("answer should ask for a payment ID: %q", resp.Answer)
	}
}

func TestAskUnknownPayment(t *testing.T) {
	ag, _ := setup(t)
	resp, err := ag.Ask(context.Background(), AskRequest{Question: "status of pay_000000000000?"})
	if err != nil {
		t.Fatalf("ask: %v", err)
	}
	if !strings.Contains(resp.Answer, "couldn't find") {
		t.Fatalf("answer: %q", resp.Answer)
	}
}
