package payment

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

func newTestService(latency time.Duration) (*Service, *SimulatedGateway) {
	gw := NewSimulatedGateway(latency)
	return NewService(gw), gw
}

var testReq = CreateRequest{OrderID: "order-1001", AmountCents: 1299, Currency: "USD"}

func TestCreateThenReplayChargesOnce(t *testing.T) {
	svc, gw := newTestService(0)
	ctx := context.Background()

	first, replayed, err := svc.Create(ctx, testReq, "key-0001")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if replayed {
		t.Fatal("first call must not be a replay")
	}
	if first.Status != StatusSucceeded {
		t.Fatalf("status = %s, want succeeded", first.Status)
	}

	second, replayed, err := svc.Create(ctx, testReq, "key-0001")
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if !replayed {
		t.Fatal("second call with same key must be a replay")
	}
	if second.ID != first.ID {
		t.Fatalf("replay returned different payment: %s vs %s", second.ID, first.ID)
	}
	if got := gw.ChargeCalls(); got != 1 {
		t.Fatalf("gateway charged %d times, want exactly 1", got)
	}
}

func TestSameKeyDifferentPayloadConflicts(t *testing.T) {
	svc, _ := newTestService(0)
	ctx := context.Background()

	if _, _, err := svc.Create(ctx, testReq, "key-0002"); err != nil {
		t.Fatalf("create: %v", err)
	}
	other := testReq
	other.AmountCents = 2599
	if _, _, err := svc.Create(ctx, other, "key-0002"); !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestConcurrentDuplicatesChargeOnce(t *testing.T) {
	svc, gw := newTestService(40 * time.Millisecond)
	ctx := context.Background()

	const n = 24
	ids := make([]string, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			p, _, err := svc.Create(ctx, testReq, "key-0003")
			ids[i], errs[i] = p.ID, err
		}(i)
	}
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil {
			t.Fatalf("goroutine %d: %v", i, errs[i])
		}
		if ids[i] != ids[0] {
			t.Fatalf("goroutine %d got payment %s, want %s", i, ids[i], ids[0])
		}
	}
	if got := gw.ChargeCalls(); got != 1 {
		t.Fatalf("gateway charged %d times under concurrency, want exactly 1", got)
	}
}

func TestGatewayTimeoutThenReconcile(t *testing.T) {
	svc, gw := newTestService(0)
	ctx := context.Background()

	req := testReq
	req.Simulate = "timeout"
	p, _, err := svc.Create(ctx, req, "key-0004")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.Status != StatusProcessing {
		t.Fatalf("status after timeout = %s, want processing", p.Status)
	}

	// A retry during the ambiguous window must replay, never re-charge.
	replay, replayed, err := svc.Create(ctx, req, "key-0004")
	if err != nil || !replayed || replay.ID != p.ID {
		t.Fatalf("replay during processing: replayed=%v err=%v", replayed, err)
	}
	if got := gw.ChargeCalls(); got != 1 {
		t.Fatalf("gateway charged %d times, want 1", got)
	}

	settled, err := svc.Reconcile(ctx, p.ID)
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if settled.Status != StatusSucceeded || settled.GatewayRef == "" {
		t.Fatalf("after reconcile: status=%s ref=%q, want succeeded with ref", settled.Status, settled.GatewayRef)
	}

	// Reconcile is idempotent too.
	again, err := svc.Reconcile(ctx, p.ID)
	if err != nil || again.Status != StatusSucceeded {
		t.Fatalf("second reconcile: status=%s err=%v", again.Status, err)
	}
}

func TestDeclinedPaymentReplaysFailure(t *testing.T) {
	svc, gw := newTestService(0)
	ctx := context.Background()

	req := testReq
	req.Simulate = "failure"
	p, _, err := svc.Create(ctx, req, "key-0005")
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if p.Status != StatusFailed || p.FailureReason != "card_declined" {
		t.Fatalf("status=%s reason=%s, want failed/card_declined", p.Status, p.FailureReason)
	}
	replay, replayed, err := svc.Create(ctx, req, "key-0005")
	if err != nil || !replayed || replay.Status != StatusFailed {
		t.Fatalf("replay: replayed=%v status=%s err=%v", replayed, replay.Status, err)
	}
	if got := gw.ChargeCalls(); got != 1 {
		t.Fatalf("gateway charged %d times, want 1", got)
	}
}

func TestValidation(t *testing.T) {
	svc, _ := newTestService(0)
	ctx := context.Background()

	cases := []struct {
		name string
		req  CreateRequest
		key  string
	}{
		{"short key", testReq, "abc"},
		{"missing order", CreateRequest{AmountCents: 100, Currency: "USD"}, "key-0006"},
		{"zero amount", CreateRequest{OrderID: "o1", AmountCents: 0, Currency: "USD"}, "key-0006"},
		{"lowercase currency", CreateRequest{OrderID: "o1", AmountCents: 100, Currency: "usd"}, "key-0006"},
		{"bad simulate", CreateRequest{OrderID: "o1", AmountCents: 100, Currency: "USD", Simulate: "explode"}, "key-0006"},
	}
	for _, tc := range cases {
		if _, _, err := svc.Create(ctx, tc.req, tc.key); !errors.Is(err, ErrValidation) {
			t.Errorf("%s: err = %v, want ErrValidation", tc.name, err)
		}
	}
}

func TestGetNotFound(t *testing.T) {
	svc, _ := newTestService(0)
	if _, err := svc.Get("pay_000000000000"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}
