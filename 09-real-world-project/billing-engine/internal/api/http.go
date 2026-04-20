// Package api contém a camada HTTP — handlers finos, middleware de log/metric,
// e integração com ratelimit + processor.
//
// Princípio: handlers não têm lógica de negócio. Eles só:
//  1. Decodificam JSON.
//  2. Checam rate limit.
//  3. Chamam processor.Submit.
//  4. Codificam resposta.
//
// Toda regra (validação, fee, idempotência) vive em processor/. Isso mantém
// fácil testar o processor sem HTTP e substituir a camada de transporte depois
// (ex: adicionar gRPC) sem tocar no core.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go-under-the-hood/09-real-world-project/billing-engine/internal/metrics"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/processor"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/ratelimit"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/storage"
)

// Server agrupa dependências injetadas em main.
type Server struct {
	Logger    *slog.Logger
	Processor *processor.Processor
	Store     *storage.Store
	Limiter   *ratelimit.Limiter

	// MaxBodyBytes protege contra clients maliciosos enviando gigabytes.
	MaxBodyBytes int64

	// SubmitTimeout cancela a submissão se o pipeline estiver saturado.
	SubmitTimeout time.Duration
}

// bufPool recicla bytes.Buffer usados na decodificação de request bodies.
// Ver módulo 07 sobre sync.Pool: hot path de alocações de curta duração.
// Em 100k rps, evita ~1.6 GB/min de allocs (16 KB pooled × rps).
var bufPool = sync.Pool{
	New: func() any { return new(bytes.Buffer) },
}

// Request bodies e response bodies têm tipos explícitos (sem map[string]any)
// para dar ao compilador informação de tamanho e evitar reflection.

type transactionRequest struct {
	MerchantID     string `json:"merchant_id"`
	Currency       string `json:"currency"`
	IdempotencyKey string `json:"idempotency_key"`
	AmountCents    int64  `json:"amount_cents"`
}

type transactionResponse struct {
	ID             string `json:"id"`
	MerchantID     string `json:"merchant_id"`
	Currency       string `json:"currency"`
	IdempotencyKey string `json:"idempotency_key"`
	Status         string `json:"status"`
	AmountCents    int64  `json:"amount_cents"`
	FeeCents       int64  `json:"fee_cents"`
	DurationMicros int64  `json:"duration_micros"`
	CreatedAt      string `json:"created_at"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// Routes retorna o handler root com todas as rotas registradas.
// Usa http.ServeMux (Go 1.22+) com pattern matching por método.
func (s *Server) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/transactions", s.handleCreateTransaction)
	mux.HandleFunc("GET /v1/transactions/{id}", s.handleGetTransaction)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	return s.withMiddleware(mux)
}

// withMiddleware aplica logging estruturado de cada request.
func (s *Server) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: 200}
		next.ServeHTTP(rec, r)
		s.Logger.LogAttrs(r.Context(), slog.LevelInfo, "http_request",
			slog.String("method", r.Method),
			slog.String("path", r.URL.Path),
			slog.Int("status", rec.status),
			slog.Duration("dur", time.Since(start)),
		)
	})
}

// statusRecorder captura status code para logging/metrics.
type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

// --- Handlers --------------------------------------------------------------

func (s *Server) handleCreateTransaction(w http.ResponseWriter, r *http.Request) {
	// Limite defensivo de body — evita decode de 1 GB malicioso.
	r.Body = http.MaxBytesReader(w, r.Body, s.MaxBodyBytes)

	// Buffer pooled: copia body em memória uma vez para decode eficiente.
	buf := bufPool.Get().(*bytes.Buffer)
	buf.Reset()
	defer bufPool.Put(buf)
	if _, err := io.Copy(buf, r.Body); err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}

	var req transactionRequest
	dec := json.NewDecoder(buf)
	dec.DisallowUnknownFields() // proteção contra typos silenciosos em clientes
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}

	// Rate limit por merchant_id. Fail-fast antes de tocar o pipeline.
	if !s.Limiter.Allow(req.MerchantID) {
		metrics.RateLimitedTotal.Inc()
		metrics.TransactionsTotal.WithLabelValues("rejected").Inc()
		writeError(w, http.StatusTooManyRequests, "rate limit exceeded")
		return
	}

	// Timeout: se o pipeline está saturado, abortamos em vez de bloquear indefinidamente.
	ctx, cancel := context.WithTimeout(r.Context(), s.SubmitTimeout)
	defer cancel()

	resultCh := s.Processor.Submit(ctx, processor.Request{
		MerchantID:     req.MerchantID,
		Currency:       req.Currency,
		IdempotencyKey: req.IdempotencyKey,
		AmountCents:    req.AmountCents,
	})

	var res processor.Result
	select {
	case res = <-resultCh:
	case <-r.Context().Done():
		writeError(w, http.StatusGatewayTimeout, "client gone")
		return
	}

	if res.Err != nil {
		status, msg := classifyErr(res.Err)
		writeError(w, status, msg)
		return
	}

	tx := res.Transaction
	writeJSON(w, http.StatusOK, transactionResponse{
		ID:             tx.ID,
		MerchantID:     tx.MerchantID,
		Currency:       tx.Currency,
		IdempotencyKey: tx.IdempotencyKey,
		AmountCents:    tx.AmountCents,
		FeeCents:       tx.FeeCents,
		Status:         tx.Status,
		CreatedAt:      tx.CreatedAt.UTC().Format(time.RFC3339Nano),
		DurationMicros: res.Duration.Microseconds(),
	})
}

func (s *Server) handleGetTransaction(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "missing id")
		return
	}
	tx := s.Store.GetByID(id)
	if tx == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	writeJSON(w, http.StatusOK, transactionResponse{
		ID:             tx.ID,
		MerchantID:     tx.MerchantID,
		Currency:       tx.Currency,
		IdempotencyKey: tx.IdempotencyKey,
		AmountCents:    tx.AmountCents,
		FeeCents:       tx.FeeCents,
		Status:         tx.Status,
		CreatedAt:      tx.CreatedAt.UTC().Format(time.RFC3339Nano),
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// --- helpers ---------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, errorResponse{Error: msg})
}

// classifyErr mapeia erros internos → (HTTP status, mensagem segura ao cliente).
// Nunca vazamos stack traces ou detalhes internos de banco.
func classifyErr(err error) (int, string) {
	switch {
	case errors.Is(err, processor.ErrInvalidAmount),
		errors.Is(err, processor.ErrInvalidCurrency),
		errors.Is(err, processor.ErrMissingMerchant),
		errors.Is(err, processor.ErrMissingIdemKey):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, processor.ErrCircuitOpen):
		return http.StatusServiceUnavailable, "downstream unavailable"
	case errors.Is(err, processor.ErrPipelineOverload):
		return http.StatusServiceUnavailable, "server overloaded"
	case errors.Is(err, processor.ErrFraudCheckFailed):
		return http.StatusBadGateway, "fraud check error"
	default:
		return http.StatusInternalServerError, "internal error"
	}
}
