// Package processor implementa o pipeline de processamento de transações.
//
// Arquitetura — 3 estágios conectados por canais bufferizados:
//
//	ingress ──▶ [validate] ──▶ [compute fee] ──▶ [persist] ──▶ done
//
// Cada estágio é uma pool de workers. Canais atuam como backpressure natural:
// quando um estágio fica lento, o canal anterior enche e o produtor bloqueia ou
// descarta (dependendo da política). Ver módulo 06 para CSP e módulo 08 para
// backpressure.
//
// Por que 3 estágios e não 1 handler fat?
//  1. Isolamento de latência: um estágio que faz IO (persist) não bloqueia
//     validação síncrona (CPU-bound).
//  2. Observabilidade: métricas por estágio revelam onde está o gargalo.
//  3. Evolução: trocar "in-memory persist" por "Kafka publish" é uma troca local.
//
// Por que NÃO é melhor que chamadas sequenciais em alguns casos?
//   - Overhead de canal (~80-200 ns/op) + copies de struct podem dominar
//     se cada estágio faz < 1 μs de trabalho.
//   - Para workloads CPU-heavy, um único worker por goroutine com chamadas
//     em sequência (sem canal) é mais rápido.
//
// Escolhemos pipeline aqui porque (a) é didático para o capstone e (b) o estágio
// "persist" pode crescer para IO real, onde o benefício aparece.
package processor

import (
	cryptorand "crypto/rand"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"runtime"
	"sync"
	"time"

	"go-under-the-hood/09-real-world-project/billing-engine/internal/circuit"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/metrics"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/storage"
)

// Request é a entrada do pipeline (vinda do handler HTTP).
type Request struct {
	MerchantID     string
	Currency       string
	IdempotencyKey string
	AmountCents    int64
}

// Result é a saída do pipeline.
type Result struct {
	Transaction *storage.Transaction
	Err         error
	Duration    time.Duration
}

// Erros expostos para a camada HTTP mapear para status codes.
var (
	ErrInvalidAmount    = errors.New("amount must be positive")
	ErrInvalidCurrency  = errors.New("currency not supported")
	ErrMissingMerchant  = errors.New("merchant_id is required")
	ErrMissingIdemKey   = errors.New("idempotency_key is required")
	ErrFraudCheckFailed = errors.New("fraud check failed")
	ErrCircuitOpen      = errors.New("downstream circuit open")
	ErrPipelineOverload = errors.New("pipeline is saturated")
)

// validCurrencies em set para lookup O(1). map[string]struct{} usa 0 bytes por entry.
var validCurrencies = map[string]struct{}{
	"USD": {},
	"EUR": {},
	"BRL": {},
}

// FeeBpsBasisPoints = 250 = 2.5%. Cálculo em int64 evita qualquer float — ver README.
const FeeBpsBasisPoints = 250

// Config controla dimensões do pipeline.
type Config struct {
	// StageBufferSize: capacidade dos canais entre estágios.
	//
	// Por que 1024 (não 1, não 1M)?
	//   - Pequeno demais: backpressure instantânea; produtor bloqueia a cada send.
	//   - Grande demais: latência cresce (itens ficam na fila), memória desperdiça.
	//   - 1024 * sizeof(*pipelineItem) = 8 KB por canal — cabe em L1 em máquinas modernas.
	//   - Permite absorver microburst de ~10 ms a 100k rps sem bloquear produtor.
	//
	// Regra do polegar: buffer_size ≈ (rps_burst * tempo_estagio_medio).
	// Em rps_target=100k e tempo_estagio=10 μs, buffer=1 seria suficiente em regime,
	// mas 1024 é "safe default" que absorve jitter de GC/scheduler.
	StageBufferSize int

	// WorkersPerStage: goroutines consumindo de cada canal.
	//
	// Para estágios CPU-bound (validate, compute fee), workers = GOMAXPROCS é ótimo.
	// Para estágios bloqueantes (IO, fraud check), workers > GOMAXPROCS é comum:
	// enquanto N goroutines estão em syscall, outras podem rodar no mesmo P.
	//
	// Escolha conservadora: 2×GOMAXPROCS por estágio (configurável).
	WorkersPerStage int

	// FraudCheckErrorRate: taxa de falha simulada do fraud check (0..1).
	FraudCheckErrorRate float64

	// FraudCheckMaxLatency: latência máxima simulada.
	FraudCheckMaxLatency time.Duration
}

// DefaultConfig retorna uma config sensata.
func DefaultConfig() Config {
	return Config{
		StageBufferSize:      1024,
		WorkersPerStage:      0, // preenchido em New = 2×GOMAXPROCS
		FraudCheckErrorRate:  0.05,
		FraudCheckMaxLatency: 20 * time.Millisecond,
	}
}

// pipelineItem circula pelos estágios. Agrupa request + result parcial + canal de resposta.
//
// Tamanho: ponteiros + strings + canal. ~96 bytes em 64-bit. Poderíamos usar
// sync.Pool para reciclar estes items em workloads > 1M rps (ver módulo 07).
// Abaixo disso, o allocator já lida bem.
type pipelineItem struct {
	req   Request
	tx    *storage.Transaction
	err   error
	start time.Time
	done  chan Result // buffer 1 para não bloquear o worker final
}

// Processor é o pipeline completo, com workers e canais pré-conectados.
type Processor struct {
	cfg     Config
	store   *storage.Store
	breaker *circuit.Breaker
	logger  *slog.Logger

	validateCh chan *pipelineItem
	feeCh      chan *pipelineItem
	persistCh  chan *pipelineItem

	// WaitGroups separadas por estágio — permitem fechar feeCh só depois que
	// TODOS os workers de validate saírem (caso contrário, um worker que ainda
	// estiver tentando "p.feeCh <- item" dispararia panic em channel fechado).
	validateWG sync.WaitGroup
	feeWG      sync.WaitGroup
	persistWG  sync.WaitGroup

	// wg agrega as três acima para Shutdown aguardar tudo.
	wg sync.WaitGroup
}

// New cria um processor e inicia os workers.
// O ctx é usado para abortar workers em shutdown forçado.
func New(ctx context.Context, cfg Config, store *storage.Store, logger *slog.Logger) *Processor {
	if cfg.WorkersPerStage <= 0 {
		cfg.WorkersPerStage = 2 * runtime.GOMAXPROCS(0)
	}

	p := &Processor{
		cfg:        cfg,
		store:      store,
		logger:     logger,
		validateCh: make(chan *pipelineItem, cfg.StageBufferSize),
		feeCh:      make(chan *pipelineItem, cfg.StageBufferSize),
		persistCh:  make(chan *pipelineItem, cfg.StageBufferSize),
	}

	p.breaker = circuit.New(circuit.Config{
		FailureRatio: 0.5,
		MinRequests:  20,
		OpenTimeout:  3 * time.Second,
		OnTrip: func() {
			metrics.CircuitBreakerTrips.Inc()
			logger.Warn("circuit breaker tripped", "component", "fraud_check")
		},
	})

	p.validateWG.Add(cfg.WorkersPerStage)
	p.feeWG.Add(cfg.WorkersPerStage)
	p.persistWG.Add(cfg.WorkersPerStage)
	p.wg.Add(3 * cfg.WorkersPerStage)

	for i := 0; i < cfg.WorkersPerStage; i++ {
		go p.runValidate(ctx)
		go p.runComputeFee(ctx)
		go p.runPersist(ctx)
	}

	// Coordenadores de fechamento:
	// Só fechamos feeCh depois que TODOS os workers de validate saíram.
	// Idem para persistCh após todos os workers de fee. Isso elimina a janela
	// de "send em canal fechado" que existiria com defer close dentro do worker.
	go func() {
		p.validateWG.Wait()
		close(p.feeCh)
	}()
	go func() {
		p.feeWG.Wait()
		close(p.persistCh)
	}()

	return p
}

// Submit enfileira um request no pipeline.
//
// Contrato: o chamador deve ler Result via o canal retornado (buffer 1).
// Em ctx cancel antes de entrar no pipeline, retorna ErrPipelineOverload no canal.
func (p *Processor) Submit(ctx context.Context, req Request) <-chan Result {
	done := make(chan Result, 1)
	item := &pipelineItem{
		req:   req,
		start: time.Now(),
		done:  done,
	}

	metrics.InflightTransactions.Inc()
	select {
	case p.validateCh <- item:
		return done
	case <-ctx.Done():
		metrics.InflightTransactions.Dec()
		done <- Result{Err: ErrPipelineOverload, Duration: time.Since(item.start)}
		return done
	}
}

// Shutdown fecha canais ingress e aguarda drenagem até timeout.
func (p *Processor) Shutdown(timeout time.Duration) error {
	close(p.validateCh)
	// feeCh e persistCh serão fechados pelos workers anteriores ao terminar.

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return nil
	case <-time.After(timeout):
		return fmt.Errorf("processor shutdown timed out after %s", timeout)
	}
}

// --- Estágio 1: Validate ---------------------------------------------------

func (p *Processor) runValidate(ctx context.Context) {
	defer p.wg.Done()
	defer p.validateWG.Done()
	for {
		select {
		case item, ok := <-p.validateCh:
			if !ok {
				return
			}
			p.validate(item)
			select {
			case p.feeCh <- item:
			case <-ctx.Done():
				p.finalize(item, ErrPipelineOverload)
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

func (p *Processor) validate(item *pipelineItem) {
	r := item.req
	switch {
	case r.MerchantID == "":
		item.err = ErrMissingMerchant
	case r.IdempotencyKey == "":
		item.err = ErrMissingIdemKey
	case r.AmountCents <= 0:
		item.err = ErrInvalidAmount
	default:
		if _, ok := validCurrencies[r.Currency]; !ok {
			item.err = ErrInvalidCurrency
		}
	}
}

// --- Estágio 2: Compute fee + fraud check ----------------------------------

func (p *Processor) runComputeFee(ctx context.Context) {
	defer p.wg.Done()
	defer p.feeWG.Done()
	for {
		select {
		case item, ok := <-p.feeCh:
			if !ok {
				return
			}
			if item.err == nil {
				p.computeFee(ctx, item)
			}
			select {
			case p.persistCh <- item:
			case <-ctx.Done():
				p.finalize(item, ErrPipelineOverload)
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// ComputeFee é exportado apenas para benchmarks individualizarem o estágio.
// Em código de produção a regra seria inlined dentro do worker.
func ComputeFee(amountCents int64) int64 {
	return (amountCents * FeeBpsBasisPoints) / 10_000
}

func (p *Processor) computeFee(ctx context.Context, item *pipelineItem) {
	fee := ComputeFee(item.req.AmountCents)

	err := p.breaker.Call(func() error {
		return simulateFraudCheck(ctx, p.cfg.FraudCheckMaxLatency, p.cfg.FraudCheckErrorRate)
	})
	if err != nil {
		if errors.Is(err, circuit.ErrOpen) {
			item.err = ErrCircuitOpen
		} else {
			item.err = ErrFraudCheckFailed
		}
		return
	}

	item.tx = &storage.Transaction{
		MerchantID:     item.req.MerchantID,
		Currency:       item.req.Currency,
		AmountCents:    item.req.AmountCents,
		FeeCents:       fee,
		IdempotencyKey: item.req.IdempotencyKey,
	}
}

// simulateFraudCheck dorme 0..max e falha com probabilidade errorRate.
// Em produção seria uma chamada HTTP/gRPC a um serviço externo.
func simulateFraudCheck(ctx context.Context, max time.Duration, errorRate float64) error {
	if max <= 0 {
		max = time.Millisecond
	}
	d := time.Duration(mrand.Int64N(int64(max)))
	select {
	case <-time.After(d):
	case <-ctx.Done():
		return ctx.Err()
	}
	if mrand.Float64() < errorRate {
		return errors.New("fraud service 5xx")
	}
	return nil
}

// --- Estágio 3: Persist ----------------------------------------------------

func (p *Processor) runPersist(ctx context.Context) {
	defer p.wg.Done()
	defer p.persistWG.Done()
	for {
		select {
		case item, ok := <-p.persistCh:
			if !ok {
				return
			}
			p.persist(item)
		case <-ctx.Done():
			return
		}
	}
}

func (p *Processor) persist(item *pipelineItem) {
	if item.err != nil {
		p.finalize(item, item.err)
		return
	}

	item.tx.ID = NewID()
	item.tx.CreatedAt = time.Now()
	item.tx.Status = "ok"

	stored, existed := p.store.PutIfAbsent(item.tx)
	if existed {
		// Retorna a gravação original — nunca cobra duas vezes.
		item.tx = stored
	}

	p.finalize(item, nil)
}

// --- Finalização comum -----------------------------------------------------

func (p *Processor) finalize(item *pipelineItem, err error) {
	dur := time.Since(item.start)
	metrics.InflightTransactions.Dec()
	metrics.TransactionDuration.Observe(dur.Seconds())

	status := "ok"
	switch {
	case errors.Is(err, ErrInvalidAmount),
		errors.Is(err, ErrInvalidCurrency),
		errors.Is(err, ErrMissingMerchant),
		errors.Is(err, ErrMissingIdemKey):
		status = "rejected"
	case err != nil:
		status = "error"
	}
	metrics.TransactionsTotal.WithLabelValues(status).Inc()

	// Buffer 1 garante que o send não bloqueia; default protege contra bug em Submit.
	select {
	case item.done <- Result{Transaction: item.tx, Err: err, Duration: dur}:
	default:
		p.logger.Error("dropped result — caller did not read channel")
	}
}

// --- Utilidades ------------------------------------------------------------

// NewID gera um ID aleatório 128-bit em hex (32 chars). Crypto RNG é ~200 ns/op;
// para > 500k IDs/s/core considere snowflake ou UUIDv7.
func NewID() string {
	var b [16]byte
	_, _ = cryptorand.Read(b[:])
	return hex.EncodeToString(b[:])
}
