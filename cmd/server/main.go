// Command server runs the idempotent payments + support agent demo.
//
// Configuration via environment:
//
//	PORT                listen port (default 8080)
//	GATEWAY_LATENCY_MS  simulated gateway latency (default 150)
//	XAI_API_KEY         enables the Grok-backed agent (optional)
//	XAI_MODEL           Grok model id (default grok-4.7)
//	XAI_BASE_URL        Grok API base (default https://api.x.ai/v1)
package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"paymentsagent/internal/agent"
	"paymentsagent/internal/httpapi"
	"paymentsagent/internal/payment"
)

func main() {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	latency := 150 * time.Millisecond
	if v := os.Getenv("GATEWAY_LATENCY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms >= 0 {
			latency = time.Duration(ms) * time.Millisecond
		}
	}

	payments := payment.NewService(payment.NewSimulatedGateway(latency))

	ag := &agent.Agent{Payments: payments}
	if grok := agent.NewGrokFromEnv(); grok != nil {
		ag.LLM = grok
		log.Printf("support agent: Grok provider enabled (model %s)", grok.Model)
	} else {
		log.Print("support agent: offline template mode (set XAI_API_KEY to enable Grok)")
	}

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           (&httpapi.Server{Payments: payments, Agent: ag}).Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	log.Printf("listening on http://localhost:%s (demo page at /)", port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server: %v", err)
	}
}
