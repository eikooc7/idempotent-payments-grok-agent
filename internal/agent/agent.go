// Package agent is a small support agent grounded in payment tools.
//
// The design rule is strict grounding: the agent never invents a payment
// fact. It first calls tools (get_payment_status, reconcile_payment) to
// fetch ground truth, then asks an LLM to phrase the answer from those
// facts only. If no LLM is configured — or the LLM call fails — a
// deterministic template phrases the same facts, so the service works
// fully offline and degrades gracefully.
//
// The LLM provider is Grok (xAI) over its OpenAI-compatible chat
// completions endpoint, enabled by setting XAI_API_KEY.
package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"paymentsagent/internal/payment"
)

// LLM phrases an answer from a system prompt and a fact-bearing user prompt.
type LLM interface {
	Name() string
	Complete(ctx context.Context, system, user string) (string, error)
}

// GrokLLM calls the xAI Grok API (OpenAI-compatible chat completions).
type GrokLLM struct {
	APIKey  string
	Model   string
	BaseURL string
	Client  *http.Client
}

// NewGrokFromEnv returns a GrokLLM when XAI_API_KEY is set, else nil.
// XAI_MODEL overrides the model (default grok-4.7); XAI_BASE_URL overrides
// the API base (default https://api.x.ai/v1).
func NewGrokFromEnv() *GrokLLM {
	key := os.Getenv("XAI_API_KEY")
	if key == "" {
		return nil
	}
	model := os.Getenv("XAI_MODEL")
	if model == "" {
		model = "grok-4.7"
	}
	base := os.Getenv("XAI_BASE_URL")
	if base == "" {
		base = "https://api.x.ai/v1"
	}
	return &GrokLLM{
		APIKey:  key,
		Model:   model,
		BaseURL: strings.TrimRight(base, "/"),
		Client:  &http.Client{Timeout: 30 * time.Second},
	}
}

func (g *GrokLLM) Name() string { return "grok:" + g.Model }

func (g *GrokLLM) Complete(ctx context.Context, system, user string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"model": g.Model,
		"messages": []map[string]string{
			{"role": "system", "content": system},
			{"role": "user", "content": user},
		},
		"max_completion_tokens": 300,
		"temperature":           0.2,
	})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+g.APIKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := g.Client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("grok api: status %d", resp.StatusCode)
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return "", err
	}
	if len(parsed.Choices) == 0 || strings.TrimSpace(parsed.Choices[0].Message.Content) == "" {
		return "", fmt.Errorf("grok api: empty completion")
	}
	return strings.TrimSpace(parsed.Choices[0].Message.Content), nil
}

// ToolCall records one tool invocation for transparency in responses.
type ToolCall struct {
	Tool   string `json:"tool"`
	Input  string `json:"input"`
	Output string `json:"output"`
}

// AskRequest is a support question, optionally pinned to a payment.
type AskRequest struct {
	Question  string `json:"question"`
	PaymentID string `json:"payment_id,omitempty"`
}

// AskResponse carries the phrased answer plus the tool trace behind it.
type AskResponse struct {
	Answer    string           `json:"answer"`
	Provider  string           `json:"provider"`
	ToolCalls []ToolCall       `json:"tool_calls"`
	Payment   *payment.Payment `json:"payment,omitempty"`
}

// Agent answers payment support questions using tools + optional LLM.
type Agent struct {
	Payments *payment.Service
	LLM      LLM // nil means offline template mode
}

var paymentIDPattern = regexp.MustCompile(`pay_[0-9a-f]{12}`)

var reconcileHints = []string{
	"reconcile", "stuck", "processing", "pending", "timeout", "timed out",
	"对账", "卡住", "处理中", "超时",
}

func wantsReconcile(question string) bool {
	q := strings.ToLower(question)
	for _, hint := range reconcileHints {
		if strings.Contains(q, hint) {
			return true
		}
	}
	return false
}

func formatAmount(cents int64, currency string) string {
	return fmt.Sprintf("%s %d.%02d", currency, cents/100, cents%100)
}

func facts(p payment.Payment) string {
	var b strings.Builder
	fmt.Fprintf(&b, "payment_id=%s order_id=%s amount=%s status=%s",
		p.ID, p.OrderID, formatAmount(p.AmountCents, p.Currency), p.Status)
	if p.GatewayRef != "" {
		fmt.Fprintf(&b, " gateway_ref=%s", p.GatewayRef)
	}
	if p.FailureReason != "" {
		fmt.Fprintf(&b, " failure_reason=%s", p.FailureReason)
	}
	return b.String()
}

// templateAnswer phrases ground truth deterministically. It is both the
// offline mode and the fallback when the LLM is unavailable.
func templateAnswer(p payment.Payment) string {
	amount := formatAmount(p.AmountCents, p.Currency)
	switch p.Status {
	case payment.StatusSucceeded:
		return fmt.Sprintf("Payment %s for order %s (%s) succeeded. Gateway reference: %s. No further action is needed.",
			p.ID, p.OrderID, amount, p.GatewayRef)
	case payment.StatusFailed:
		return fmt.Sprintf("Payment %s for order %s (%s) failed (%s). No charge was completed; the customer can safely retry checkout, which will use a new idempotency key.",
			p.ID, p.OrderID, amount, p.FailureReason)
	default:
		return fmt.Sprintf("Payment %s for order %s (%s) is still processing: the gateway response timed out, so the charge outcome is not yet confirmed. Reconciliation checks the gateway ledger to settle it — the payment is never blindly re-charged.",
			p.ID, p.OrderID, amount)
	}
}

const systemPrompt = "You are a payment support agent. Answer the user's question using ONLY the tool facts provided. " +
	"Be concise (2-3 sentences). Never invent amounts, statuses, or references. " +
	"If the payment is processing, explain that reconciliation against the gateway ledger settles it and it is never blindly re-charged."

// Ask runs the tool-grounded answering loop.
func (a *Agent) Ask(ctx context.Context, req AskRequest) (AskResponse, error) {
	question := strings.TrimSpace(req.Question)
	if question == "" {
		return AskResponse{}, fmt.Errorf("%w: question is required", payment.ErrValidation)
	}
	resp := AskResponse{ToolCalls: []ToolCall{}}

	paymentID := strings.TrimSpace(req.PaymentID)
	if paymentID == "" {
		paymentID = paymentIDPattern.FindString(question)
	}
	if paymentID == "" {
		resp.Provider = "offline-template"
		resp.Answer = "I can check a payment's status, explain a failure, or reconcile a stuck payment. Please include the payment ID (it looks like pay_xxxxxxxxxxxx) in your question."
		return resp, nil
	}

	p, err := a.Payments.Get(paymentID)
	resp.ToolCalls = append(resp.ToolCalls, ToolCall{Tool: "get_payment_status", Input: paymentID, Output: toolOutput(p, err)})
	if err != nil {
		resp.Provider = "offline-template"
		resp.Answer = fmt.Sprintf("I couldn't find payment %s. Please double-check the payment ID from the checkout response.", paymentID)
		return resp, nil
	}

	if p.Status == payment.StatusProcessing && wantsReconcile(question) {
		updated, rerr := a.Payments.Reconcile(ctx, paymentID)
		resp.ToolCalls = append(resp.ToolCalls, ToolCall{Tool: "reconcile_payment", Input: paymentID, Output: toolOutput(updated, rerr)})
		if rerr == nil {
			p = updated
		}
	}

	resp.Payment = &p
	if a.LLM != nil {
		user := fmt.Sprintf("Question: %s\nTool facts: %s", question, facts(p))
		if answer, err := a.LLM.Complete(ctx, systemPrompt, user); err == nil {
			resp.Answer = answer
			resp.Provider = a.LLM.Name()
			return resp, nil
		}
		// Fall through to the template: a support answer must not fail
		// just because the model provider did.
	}
	resp.Answer = templateAnswer(p)
	resp.Provider = "offline-template"
	return resp, nil
}

func toolOutput(p payment.Payment, err error) string {
	if err != nil {
		return "error: " + err.Error()
	}
	return facts(p)
}
