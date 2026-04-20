// Package atomicoperations demonstra os três usos canônicos de sync/atomic:
// contador simples, CAS loop condicional, e hot-reload de pointer para config.
//
// Inclui TestNonAtomicIsRace como prova — rode com `go test -race` para ver
// o race detector reportar o acesso concorrente sem sincronização.
package atomicoperations

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// ---------------------------------------------------------------------------
// Contador atômico vs não-atômico.
//
// O não-atômico é WRONG por construção — está aqui para:
//  1. Mostrar que "sintaticamente rápido" não é "correto".
//  2. Ser detectado pelo `go test -race`.
// ---------------------------------------------------------------------------

func BenchmarkAtomicAdd(b *testing.B) {
	var counter atomic.Int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			counter.Add(1)
		}
	})
	runtime.KeepAlive(counter.Load())
}

// ATENÇÃO: UNSAFE. Incrementa sem sincronização — o valor final está errado.
// O benchmark mede apenas o custo do `add` sem o LOCK prefix.
func BenchmarkNonAtomicAdd(b *testing.B) {
	var counter int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			counter++ // RACE: read + write sem sync
		}
	})
	runtime.KeepAlive(counter)
}

// Prova via race detector: esta função EXPÕE o race, então `go test -race`
// reporta. Sem -race, o teste passa mas o valor final é incorreto.
func TestNonAtomicIsRace(t *testing.T) {
	const N = 1000
	var counter int64
	var wg sync.WaitGroup

	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < N; j++ {
				counter++ // race detector pega aqui
			}
		}()
	}
	wg.Wait()

	// Sem race detector, counter pode estar incorreto — o teste não falha,
	// mas log mostra o valor observado (provavelmente != 4000).
	t.Logf("non-atomic counter final value: %d (expected 4000 sem race, provável <4000 na prática)", counter)
}

// ---------------------------------------------------------------------------
// CAS loop — saturating counter.
//
// Padrão: read old, compute new, CAS(old → new). Em alta contenção, retries
// crescem; esperado ~5-10 ns sem contenção, degradando sob concurrency alta.
// ---------------------------------------------------------------------------

const maxSaturate = 1 << 30

func BenchmarkAtomicCAS(b *testing.B) {
	var counter atomic.Int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			for {
				old := counter.Load()
				if old >= maxSaturate {
					break
				}
				if counter.CompareAndSwap(old, old+1) {
					break
				}
				// CAS falhou → outra G ganhou; tenta de novo com old novo.
			}
		}
	})
	runtime.KeepAlive(counter.Load())
}

// ---------------------------------------------------------------------------
// Hot-reload de config via atomic.Pointer[T] (Go 1.19+).
//
// Padrão clássico em produção: request handlers leem *Config; signal handler
// (ou background reloader) faz Store(&newConfig) periodicamente. Reads são
// lock-free; Writes são atômicos.
// ---------------------------------------------------------------------------

type appConfig struct {
	Features map[string]bool
	Timeout  int
	Version  int64
}

func newAppConfig(v int64) *appConfig {
	return &appConfig{
		Features: map[string]bool{"a": true, "b": false},
		Timeout:  30,
		Version:  v,
	}
}

func BenchmarkAtomicPointerLoad(b *testing.B) {
	var p atomic.Pointer[appConfig]
	p.Store(newAppConfig(1))

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			cfg := p.Load()
			_ = cfg.Timeout
		}
	})
}

func BenchmarkAtomicPointerStore(b *testing.B) {
	var p atomic.Pointer[appConfig]
	cfg := newAppConfig(1)
	p.Store(cfg)

	b.ReportAllocs()
	for b.Loop() {
		// Reutiliza o mesmo pointer para medir apenas o custo do Store.
		p.Store(cfg)
	}
}

// ---------------------------------------------------------------------------
// atomic.Value — mesma ideia mas com type assertion no Load.
// Mostramos aqui apenas para contrastar com atomic.Pointer[T].
// ---------------------------------------------------------------------------

func BenchmarkAtomicValueLoad(b *testing.B) {
	var v atomic.Value
	v.Store(newAppConfig(1))

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			cfg := v.Load().(*appConfig)
			_ = cfg.Timeout
		}
	})
}

func BenchmarkAtomicValueStore(b *testing.B) {
	var v atomic.Value
	cfg := newAppConfig(1)
	v.Store(cfg)

	b.ReportAllocs()
	for b.Loop() {
		v.Store(cfg)
	}
}
