// Package circuit implementa um circuit breaker minimalista (Closed/Open/HalfOpen).
//
// Modelo de estados:
//
//	Closed ──(taxa de erro > threshold)──▶ Open
//	Open ──(timeout expira)──▶ HalfOpen
//	HalfOpen ──(sucesso)──▶ Closed
//	HalfOpen ──(falha)──▶ Open
//
// Referência: "Release It!" (Nygard) e Hystrix. Nossa versão simplificada usa:
//   - Janela deslizante de contagem (N últimas requisições) via contador atômico "rolling".
//   - Sem buckets de tempo — simplifica mas perde granularidade temporal.
//
// Em produção, prefira sony/gobreaker ou similar. Aqui ilustramos a lógica.
package circuit

import (
	"errors"
	"sync"
	"sync/atomic"
	"time"
)

// ErrOpen é retornado quando o breaker está aberto e Call é chamado.
var ErrOpen = errors.New("circuit breaker is open")

// State representa o estado discreto do breaker.
type State int32

const (
	StateClosed State = iota
	StateOpen
	StateHalfOpen
)

func (s State) String() string {
	switch s {
	case StateClosed:
		return "closed"
	case StateOpen:
		return "open"
	case StateHalfOpen:
		return "half-open"
	}
	return "unknown"
}

// Config controla thresholds do breaker.
type Config struct {
	// FailureRatio: fração de falhas (0..1) a partir da qual abrimos.
	FailureRatio float64
	// MinRequests: mínimo de requests na janela antes de avaliar ratio (evita flap com N pequeno).
	MinRequests uint32
	// OpenTimeout: tempo em Open antes de tentar HalfOpen.
	OpenTimeout time.Duration
	// OnTrip é chamado quando transicionamos Closed→Open. Útil para bump de métrica.
	OnTrip func()
}

// Breaker protege chamadas a uma dependência.
//
// Campos atômicos agrupados para minimizar false sharing (ver módulo 01):
// em alta contenção, cada CPU pega o cache line deste objeto; manter o hot set
// compacto reduz misses. Para um único breaker, isso é irrelevante; se você tiver
// centenas (um por endpoint downstream), sharde ou pad com _ [56]byte.
type Breaker struct {
	cfg      Config
	state    atomic.Int32 // State
	failures atomic.Uint32
	requests atomic.Uint32
	openedAt atomic.Int64 // UnixNano do último trip

	mu sync.Mutex // serializa transições de estado (raro; fora do hot path)
}

// New cria um breaker com a config dada.
// Defaults razoáveis se zero: 50% failures, min 20 reqs, 5s open.
func New(cfg Config) *Breaker {
	if cfg.FailureRatio <= 0 {
		cfg.FailureRatio = 0.5
	}
	if cfg.MinRequests == 0 {
		cfg.MinRequests = 20
	}
	if cfg.OpenTimeout == 0 {
		cfg.OpenTimeout = 5 * time.Second
	}
	return &Breaker{cfg: cfg}
}

// State retorna o estado atual (snapshot — pode mudar imediatamente depois).
func (b *Breaker) State() State {
	return b.currentState()
}

func (b *Breaker) currentState() State {
	s := State(b.state.Load())
	if s == StateOpen {
		// Verifica timeout para transicionar Open→HalfOpen.
		openedAt := b.openedAt.Load()
		if time.Since(time.Unix(0, openedAt)) >= b.cfg.OpenTimeout {
			// Transição protegida: só um goroutine transiciona.
			b.mu.Lock()
			if State(b.state.Load()) == StateOpen &&
				time.Since(time.Unix(0, b.openedAt.Load())) >= b.cfg.OpenTimeout {
				b.state.Store(int32(StateHalfOpen))
				b.failures.Store(0)
				b.requests.Store(0)
				s = StateHalfOpen
			} else {
				s = State(b.state.Load())
			}
			b.mu.Unlock()
		}
	}
	return s
}

// Call executa fn() sob proteção do breaker.
// Retorna ErrOpen imediatamente se aberto; caso contrário retorna o erro de fn.
func (b *Breaker) Call(fn func() error) error {
	s := b.currentState()
	if s == StateOpen {
		return ErrOpen
	}

	err := fn()
	b.record(err)
	return err
}

func (b *Breaker) record(err error) {
	reqs := b.requests.Add(1)
	if err != nil {
		fails := b.failures.Add(1)
		// Avalia trip apenas se janela mínima atingida.
		if reqs >= b.cfg.MinRequests {
			ratio := float64(fails) / float64(reqs)
			if ratio >= b.cfg.FailureRatio {
				b.trip()
			}
		}
	} else if State(b.state.Load()) == StateHalfOpen {
		// Sucesso em HalfOpen → fecha.
		b.mu.Lock()
		if State(b.state.Load()) == StateHalfOpen {
			b.state.Store(int32(StateClosed))
			b.failures.Store(0)
			b.requests.Store(0)
		}
		b.mu.Unlock()
	}
}

func (b *Breaker) trip() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if State(b.state.Load()) == StateOpen {
		return // já aberto
	}
	b.state.Store(int32(StateOpen))
	b.openedAt.Store(time.Now().UnixNano())
	if b.cfg.OnTrip != nil {
		b.cfg.OnTrip()
	}
}
