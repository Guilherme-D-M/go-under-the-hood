// Package circuitbreaker implementa o padrão circuit breaker (Nygard 2007)
// em ~200 linhas de stdlib.
//
// A state machine tem três estados:
//
//   - StateClosed:   operação normal; outcomes são registrados numa janela
//                    (ring buffer). Se a fração de falhas excede threshold,
//                    transiciona para StateOpen.
//   - StateOpen:     toda Execute é rejeitada com ErrCircuitOpen (fail-fast)
//                    até que OpenDuration tenha passado.
//   - StateHalfOpen: permite HalfOpenMaxRequests chamadas como probe.
//                    Se todas sucedem, volta a Closed. Qualquer falha, volta
//                    a Open com timer resetado.
//
// Toda a sincronização é via um único sync.Mutex — não é o design mais
// rápido possível, mas é o mais claro para o pedagogo. Para benchmarks,
// ver 02-circuit-breaker/README.md.
package circuitbreaker

import (
	"errors"
	"sync"
	"time"
)

// ErrCircuitOpen é retornado por Execute quando o breaker está em
// StateOpen ou em StateHalfOpen com probes já em voo.
var ErrCircuitOpen = errors.New("circuit breaker: open")

// State representa o estado atual da state machine.
type State int

const (
	StateClosed State = iota
	StateOpen
	StateHalfOpen
)

// String devolve o nome humano do estado (útil para logs e debug).
func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half-open"
	default:
		return "unknown"
	}
}

// Config agrupa os parâmetros do breaker. Zeros são substituídos por
// defaults razoáveis em New.
type Config struct {
	// Window é o tamanho do ring buffer de outcomes.
	// Mais comprido = decisão mais lenta para mudar, mais dados.
	Window int

	// MinRequests é o mínimo de amostras na janela antes de considerar
	// o ratio para abrir. Evita trip com amostra minúscula.
	MinRequests int

	// FailureRatio é o limite fração (0..1). Se failures/total > este,
	// o breaker vai para Open.
	FailureRatio float64

	// OpenDuration é quanto tempo o breaker fica em Open antes de
	// permitir probe em Half-Open.
	OpenDuration time.Duration

	// HalfOpenMaxRequests é o máximo de chamadas concorrentes permitidas
	// em Half-Open (probes). Rigorosamente deve ser pequeno (1-5).
	HalfOpenMaxRequests int
}

// CircuitBreaker é a implementação da state machine.
//
// A única sincronização é o mutex; todo o estado é protegido por ele.
type CircuitBreaker struct {
	cfg Config

	mu       sync.Mutex
	state    State
	openedAt time.Time

	// Ring buffer de outcomes: true = failure, false = success.
	// `head` é o próximo slot a escrever; `filled` cresce até len(outcomes)
	// e depois satura (é o `ring já preenchido completamente`).
	outcomes []bool
	head     int
	filled   int
	failures int // contador redundante para evitar O(N) no shouldOpen

	// Contador de probes em voo em StateHalfOpen.
	halfOpenInFlight int
	// Contador de sucessos consecutivos em Half-Open para promover a Closed.
	halfOpenSuccesses int
}

// New cria um breaker com a config dada. Defaults aplicados se os campos
// relevantes estiverem zerados:
//
//   - Window=100, MinRequests=20, FailureRatio=0.5
//   - OpenDuration=30s, HalfOpenMaxRequests=3
func New(cfg Config) *CircuitBreaker {
	if cfg.Window <= 0 {
		cfg.Window = 100
	}
	if cfg.MinRequests <= 0 {
		cfg.MinRequests = 20
	}
	if cfg.FailureRatio <= 0 {
		cfg.FailureRatio = 0.5
	}
	if cfg.OpenDuration <= 0 {
		cfg.OpenDuration = 30 * time.Second
	}
	if cfg.HalfOpenMaxRequests <= 0 {
		cfg.HalfOpenMaxRequests = 3
	}
	return &CircuitBreaker{
		cfg:      cfg,
		state:    StateClosed,
		outcomes: make([]bool, cfg.Window),
	}
}

// State retorna o estado atual após avaliar timers (Open → HalfOpen se
// OpenDuration expirou). Não altera contadores de probe.
func (b *CircuitBreaker) State() State {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.evaluateStateLocked(time.Now())
	return b.state
}

// Execute chama fn() se o breaker permitir, registra o outcome e atualiza
// a state machine. Retorna ErrCircuitOpen se o breaker rejeitou fn.
func (b *CircuitBreaker) Execute(fn func() error) error {
	if err := b.beforeCall(); err != nil {
		return err
	}
	err := fn()
	b.afterCall(err == nil)
	return err
}

// beforeCall faz o gating: pode a chamada prosseguir? Retorna
// ErrCircuitOpen se não.
func (b *CircuitBreaker) beforeCall() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.evaluateStateLocked(time.Now())

	switch b.state {
	case StateClosed:
		return nil
	case StateOpen:
		return ErrCircuitOpen
	case StateHalfOpen:
		if b.halfOpenInFlight >= b.cfg.HalfOpenMaxRequests {
			// Já temos o teto de probes; rejeita o excedente.
			return ErrCircuitOpen
		}
		b.halfOpenInFlight++
		return nil
	}
	return nil
}

// afterCall registra o outcome e atualiza a state machine de acordo.
func (b *CircuitBreaker) afterCall(success bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	switch b.state {
	case StateClosed:
		b.recordOutcomeLocked(!success)
		if b.shouldOpenLocked() {
			b.toOpenLocked(time.Now())
		}

	case StateHalfOpen:
		b.halfOpenInFlight--
		if !success {
			// Qualquer falha reabre, com timer resetado.
			b.toOpenLocked(time.Now())
			return
		}
		b.halfOpenSuccesses++
		if b.halfOpenSuccesses >= b.cfg.HalfOpenMaxRequests {
			b.toClosedLocked()
		}

	case StateOpen:
		// Não deveria chegar aqui: beforeCall não permitiria. Defesa em
		// profundidade caso alguém chame afterCall manualmente.
	}
}

// evaluateStateLocked executa transições baseadas em tempo (Open →
// HalfOpen). Não transiciona por outcome.
func (b *CircuitBreaker) evaluateStateLocked(now time.Time) {
	if b.state == StateOpen && now.Sub(b.openedAt) >= b.cfg.OpenDuration {
		b.state = StateHalfOpen
		b.halfOpenInFlight = 0
		b.halfOpenSuccesses = 0
	}
}

// recordOutcomeLocked enfileira um outcome no ring buffer, mantendo o
// contador `failures` consistente.
func (b *CircuitBreaker) recordOutcomeLocked(failed bool) {
	if b.filled >= len(b.outcomes) {
		// Vamos sobrescrever um slot pré-existente; se era failure,
		// decrementa o contador agregado.
		if b.outcomes[b.head] {
			b.failures--
		}
	} else {
		b.filled++
	}
	b.outcomes[b.head] = failed
	if failed {
		b.failures++
	}
	b.head = (b.head + 1) % len(b.outcomes)
}

// shouldOpenLocked aplica a regra: total ≥ MinRequests AND
// failures/total > FailureRatio.
func (b *CircuitBreaker) shouldOpenLocked() bool {
	if b.filled < b.cfg.MinRequests {
		return false
	}
	ratio := float64(b.failures) / float64(b.filled)
	return ratio > b.cfg.FailureRatio
}

// toOpenLocked transiciona para Open, reseta timer e probe counters.
func (b *CircuitBreaker) toOpenLocked(now time.Time) {
	b.state = StateOpen
	b.openedAt = now
	b.halfOpenInFlight = 0
	b.halfOpenSuccesses = 0
}

// toClosedLocked transiciona para Closed e limpa a janela para dar um
// "clean slate" — assim o breaker não reabre imediato com falhas antigas.
func (b *CircuitBreaker) toClosedLocked() {
	b.state = StateClosed
	b.halfOpenInFlight = 0
	b.halfOpenSuccesses = 0
	for i := range b.outcomes {
		b.outcomes[i] = false
	}
	b.head = 0
	b.filled = 0
	b.failures = 0
}
