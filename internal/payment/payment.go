// Package payment implements an idempotent payment creation flow.
//
// The core guarantee: for a given Idempotency-Key, the gateway is charged at
// most once, no matter how many times the client retries — sequentially or
// concurrently. Retries with the same key and the same business payload
// replay the original result; retries with the same key but a different
// payload are rejected as conflicts.
//
// A second guarantee covers the ambiguous case every payment system hits:
// the gateway call times out after the charge may already have happened.
// The payment then stays in "processing" (never blindly retried) until a
// reconciliation step asks the gateway ledger what actually happened.
package payment

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Status is the payment state machine state.
//
//	created -> processing -> succeeded
//	                      -> failed
//	                      -> processing (gateway timeout, awaiting reconcile)
type Status string

const (
	StatusCreated    Status = "created"
	StatusProcessing Status = "processing"
	StatusSucceeded  Status = "succeeded"
	StatusFailed     Status = "failed"
)

// Terminal reports whether the status is final.
func (s Status) Terminal() bool { return s == StatusSucceeded || s == StatusFailed }

var (
	ErrValidation     = errors.New("validation failed")
	ErrConflict       = errors.New("idempotency key reused with different payload")
	ErrNotFound       = errors.New("payment not found")
	ErrDeclined       = errors.New("gateway declined the charge")
	ErrGatewayTimeout = errors.New("gateway timed out; charge outcome unknown")
)

// CreateRequest is the business payload of a payment creation call.
type CreateRequest struct {
	OrderID     string `json:"order_id"`
	AmountCents int64  `json:"amount_cents"`
	Currency    string `json:"currency"`
	// Simulate is a demo knob understood by SimulatedGateway:
	// "", "success", "failure", or "timeout". It is not part of the
	// idempotency fingerprint because it is not business data.
	Simulate string `json:"simulate,omitempty"`
}

// Payment is the stored payment record. It is always returned by value so
// callers can never mutate store internals.
type Payment struct {
	ID             string    `json:"id"`
	OrderID        string    `json:"order_id"`
	AmountCents    int64     `json:"amount_cents"`
	Currency       string    `json:"currency"`
	Status         Status    `json:"status"`
	IdempotencyKey string    `json:"idempotency_key"`
	GatewayRef     string    `json:"gateway_ref,omitempty"`
	FailureReason  string    `json:"failure_reason,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// Gateway is the downstream payment processor. A production implementation
// would call a real PSP; the interface is the seam where that lives.
type Gateway interface {
	// Charge attempts one charge. ErrGatewayTimeout means the outcome is
	// unknown and must be resolved via Query, never by charging again.
	Charge(ctx context.Context, paymentID string, amountCents int64, simulate string) (ref string, err error)
	// Query reports whether the gateway ledger holds a charge for paymentID.
	Query(ctx context.Context, paymentID string) (charged bool, ref string, err error)
}

// SimulatedGateway is an in-memory Gateway for demos and tests. It keeps its
// own ledger so timeout reconciliation behaves like the real thing: a
// "timeout" charge is recorded in the ledger but the response is lost.
type SimulatedGateway struct {
	Latency time.Duration

	mu          sync.Mutex
	ledger      map[string]string // paymentID -> gateway ref
	chargeCalls int
}

func NewSimulatedGateway(latency time.Duration) *SimulatedGateway {
	return &SimulatedGateway{Latency: latency, ledger: make(map[string]string)}
}

func (g *SimulatedGateway) Charge(ctx context.Context, paymentID string, _ int64, simulate string) (string, error) {
	if g.Latency > 0 {
		select {
		case <-time.After(g.Latency):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.chargeCalls++
	switch simulate {
	case "failure":
		return "", ErrDeclined
	case "timeout":
		// The money moved, but the caller never learns that from this call.
		g.ledger[paymentID] = "gw_" + paymentID
		return "", ErrGatewayTimeout
	default:
		ref := "gw_" + paymentID
		g.ledger[paymentID] = ref
		return ref, nil
	}
}

func (g *SimulatedGateway) Query(_ context.Context, paymentID string) (bool, string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	ref, ok := g.ledger[paymentID]
	return ok, ref, nil
}

// ChargeCalls reports how many times Charge was invoked. Tests use it to
// prove the at-most-once guarantee.
func (g *SimulatedGateway) ChargeCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.chargeCalls
}

type idemRecord struct {
	fingerprint string
	paymentID   string
	done        chan struct{} // closed when the first attempt settles
}

// Service owns payment creation, lookup, and reconciliation.
type Service struct {
	gateway Gateway
	now     func() time.Time
	newID   func() string

	mu    sync.Mutex
	byID  map[string]*Payment
	byKey map[string]*idemRecord
}

func NewService(gateway Gateway) *Service {
	return &Service{
		gateway: gateway,
		now:     time.Now,
		newID:   randomPaymentID,
		byID:    make(map[string]*Payment),
		byKey:   make(map[string]*idemRecord),
	}
}

func randomPaymentID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // crypto/rand failure is unrecoverable
	}
	return "pay_" + hex.EncodeToString(b[:])
}

// Fingerprint hashes the business payload an idempotency key is bound to.
func Fingerprint(req CreateRequest) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s", req.OrderID, req.AmountCents, req.Currency)))
	return hex.EncodeToString(sum[:])
}

func validate(req CreateRequest, key string) error {
	if len(key) < 8 || len(key) > 128 {
		return fmt.Errorf("%w: Idempotency-Key must be 8-128 characters", ErrValidation)
	}
	if strings.TrimSpace(req.OrderID) == "" || len(req.OrderID) > 64 {
		return fmt.Errorf("%w: order_id is required (max 64 chars)", ErrValidation)
	}
	if req.AmountCents <= 0 || req.AmountCents > 100_000_000 {
		return fmt.Errorf("%w: amount_cents must be between 1 and 100000000", ErrValidation)
	}
	if len(req.Currency) != 3 || req.Currency != strings.ToUpper(req.Currency) {
		return fmt.Errorf("%w: currency must be a 3-letter uppercase code", ErrValidation)
	}
	switch req.Simulate {
	case "", "success", "failure", "timeout":
	default:
		return fmt.Errorf("%w: simulate must be success, failure, or timeout", ErrValidation)
	}
	return nil
}

// Create creates a payment exactly once per idempotency key.
//
//   - First call with a key: charges the gateway, returns replayed=false.
//   - Retry with same key and payload: waits for the first attempt if it is
//     still in flight (single-flight), then returns the stored result with
//     replayed=true. The gateway is not charged again.
//   - Retry with same key but different payload: ErrConflict.
//   - Gateway timeout: the payment stays in processing; call Reconcile.
func (s *Service) Create(ctx context.Context, req CreateRequest, key string) (Payment, bool, error) {
	if err := validate(req, key); err != nil {
		return Payment{}, false, err
	}
	fp := Fingerprint(req)

	s.mu.Lock()
	if rec, ok := s.byKey[key]; ok {
		if rec.fingerprint != fp {
			s.mu.Unlock()
			return Payment{}, false, ErrConflict
		}
		done, id := rec.done, rec.paymentID
		s.mu.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
			return Payment{}, false, ctx.Err()
		}
		p, err := s.Get(id)
		return p, true, err
	}

	now := s.now().UTC()
	p := &Payment{
		ID:             s.newID(),
		OrderID:        req.OrderID,
		AmountCents:    req.AmountCents,
		Currency:       req.Currency,
		Status:         StatusProcessing,
		IdempotencyKey: key,
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	rec := &idemRecord{fingerprint: fp, paymentID: p.ID, done: make(chan struct{})}
	s.byID[p.ID] = p
	s.byKey[key] = rec
	s.mu.Unlock()

	// The gateway call happens outside the lock so concurrent duplicates
	// can register as waiters instead of serializing on the mutex.
	ref, err := s.gateway.Charge(ctx, p.ID, req.AmountCents, req.Simulate)

	s.mu.Lock()
	switch {
	case err == nil:
		p.Status = StatusSucceeded
		p.GatewayRef = ref
	case errors.Is(err, ErrDeclined):
		p.Status = StatusFailed
		p.FailureReason = "card_declined"
	case errors.Is(err, ErrGatewayTimeout):
		// Outcome unknown. Stay in processing; reconciliation decides.
		p.Status = StatusProcessing
		p.FailureReason = "gateway_timeout"
	default:
		p.Status = StatusFailed
		p.FailureReason = "gateway_error"
	}
	p.UpdatedAt = s.now().UTC()
	snapshot := *p
	close(rec.done)
	s.mu.Unlock()

	return snapshot, false, nil
}

// Get returns a snapshot of a payment by ID.
func (s *Service) Get(id string) (Payment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.byID[id]
	if !ok {
		return Payment{}, ErrNotFound
	}
	return *p, nil
}

// Reconcile resolves a processing payment by asking the gateway ledger.
// Terminal payments are returned unchanged, so Reconcile is itself safe to
// call repeatedly.
func (s *Service) Reconcile(ctx context.Context, id string) (Payment, error) {
	s.mu.Lock()
	p, ok := s.byID[id]
	if !ok {
		s.mu.Unlock()
		return Payment{}, ErrNotFound
	}
	if p.Status.Terminal() {
		snapshot := *p
		s.mu.Unlock()
		return snapshot, nil
	}
	s.mu.Unlock()

	charged, ref, err := s.gateway.Query(ctx, id)
	if err != nil {
		return Payment{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if charged {
		p.Status = StatusSucceeded
		p.GatewayRef = ref
		p.FailureReason = ""
	} else {
		p.Status = StatusFailed
		p.FailureReason = "not_charged_at_gateway"
	}
	p.UpdatedAt = s.now().UTC()
	return *p, nil
}
