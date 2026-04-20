// Package syncprimitives mede os custos reais de Mutex, RWMutex, Pool e Once
// em cenários que cobrem os três anti-padrões mais comuns:
//
//  1. RWMutex onde Mutex é melhor (write-heavy).
//  2. Alocação direta onde Pool é obrigatório (hot loop).
//  3. atomic.Bool guard manual onde sync.Once basta.
package syncprimitives

import (
	"sync"
	"sync/atomic"
	"testing"
)

// ---------------------------------------------------------------------------
// Shared fixture: uma struct "dados" protegida por mutex ou rwmutex.
// ---------------------------------------------------------------------------

type config struct {
	features map[string]bool
	version  int64
}

func newConfig() *config {
	return &config{
		features: map[string]bool{
			"feature_a": true,
			"feature_b": false,
			"feature_c": true,
		},
		version: 1,
	}
}

// ---------------------------------------------------------------------------
// Mutex vs RWMutex — read-heavy (99% reads, 1% writes).
// Esperado: RWMutex vence por 2-5× quando há reads paralelos reais.
// ---------------------------------------------------------------------------

func BenchmarkMutexReadHeavy(b *testing.B) {
	var (
		mu  sync.Mutex
		cfg = newConfig()
	)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%100 == 0 {
				mu.Lock()
				cfg.version++
				mu.Unlock()
			} else {
				mu.Lock()
				_ = cfg.features["feature_a"]
				mu.Unlock()
			}
			i++
		}
	})
}

func BenchmarkRWMutexReadHeavy(b *testing.B) {
	var (
		rw  sync.RWMutex
		cfg = newConfig()
	)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%100 == 0 {
				rw.Lock()
				cfg.version++
				rw.Unlock()
			} else {
				rw.RLock()
				_ = cfg.features["feature_a"]
				rw.RUnlock()
			}
			i++
		}
	})
}

// ---------------------------------------------------------------------------
// Mutex vs RWMutex — write-heavy (50% reads, 50% writes).
// Esperado: Mutex vence ou empata — RWMutex não consegue paralelizar reads
// entre writes frequentes, e paga o overhead de bookkeeping mesmo assim.
// ---------------------------------------------------------------------------

func BenchmarkMutexWriteHeavy(b *testing.B) {
	var (
		mu  sync.Mutex
		cfg = newConfig()
	)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			mu.Lock()
			if i%2 == 0 {
				cfg.version++
			} else {
				_ = cfg.features["feature_a"]
			}
			mu.Unlock()
			i++
		}
	})
}

func BenchmarkRWMutexWriteHeavy(b *testing.B) {
	var (
		rw  sync.RWMutex
		cfg = newConfig()
	)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			if i%2 == 0 {
				rw.Lock()
				cfg.version++
				rw.Unlock()
			} else {
				rw.RLock()
				_ = cfg.features["feature_a"]
				rw.RUnlock()
			}
			i++
		}
	})
}

// ---------------------------------------------------------------------------
// sync.Pool — alocação de buffer 1 KiB em hot loop.
// Esperado: sem pool = 1 alloc/op + pressure GC; com pool = 0 allocs/op.
// ---------------------------------------------------------------------------

const bufSize = 1024

var bufPool = sync.Pool{
	New: func() any {
		b := make([]byte, bufSize)
		return &b
	},
}

func BenchmarkSyncPool_WithPool(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		bufPtr := bufPool.Get().(*[]byte)
		buf := *bufPtr
		// Simula uso: escrever algo no buffer.
		for i := 0; i < 16; i++ {
			buf[i] = byte(i)
		}
		bufPool.Put(bufPtr)
	}
}

func BenchmarkSyncPool_WithoutPool(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		buf := make([]byte, bufSize)
		for i := 0; i < 16; i++ {
			buf[i] = byte(i)
		}
		_ = buf
	}
}

// ---------------------------------------------------------------------------
// sync.Once vs atomic.Bool guard — hot path (já inicializado).
// Ambos custam ~1 atomic Load. A diferença em "cold path" (primeira chamada)
// é semântica: Once garante exatamente uma execução; atomic guard não.
// ---------------------------------------------------------------------------

var (
	onceGuard    sync.Once
	onceInitDone bool

	atomicGuard atomic.Bool
	atomicInitDone bool
)

func initTarget() {
	onceInitDone = true
	atomicInitDone = true
}

func BenchmarkSyncOnce(b *testing.B) {
	// Pre-trigger para medir o hot path (caminho comum em produção).
	onceGuard.Do(initTarget)

	b.ReportAllocs()
	for b.Loop() {
		onceGuard.Do(initTarget)
	}
}

func BenchmarkAtomicGuard(b *testing.B) {
	// Pre-trigger.
	if !atomicGuard.Load() {
		initTarget()
		atomicGuard.Store(true)
	}

	b.ReportAllocs()
	for b.Loop() {
		if !atomicGuard.Load() {
			// Race condition latente: sem Mutex, duas Gs podem entrar simultaneamente.
			// Mostrado aqui só para comparação de custo; NÃO use em produção sem
			// double-checked locking com Mutex.
			initTarget()
			atomicGuard.Store(true)
		}
	}
}
