// Package memorymodel materializa as garantias de happens-before do Go Memory
// Model em testes executáveis, e mede o overhead de correção (atomic) vs
// leitura sem sincronização (UB — detectado por `go test -race`).
//
// Rodar:
//
//	go test -bench=. -benchmem -count=5
//	go test -race -v
//
// Os testes com race intencional estão em `memory_model_racy_test.go` e só
// rodam com `-tags=racy`.
package memorymodel

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// ---------------------------------------------------------------------------
// Benchmark: leitura sem sync vs atomic.Load
//
// UnsyncRead é "mais rápido" na prática mas INCORRETO sob a spec — é data race
// se outra G está escrevendo concorrentemente. Aqui, rodamos em thread single
// durante o benchmark (writer paralelo em outra G) para que o detector pegue.
//
// AtomicRead é a versão correta; em x86-64 tem custo quase zero (MOV comum).
// ---------------------------------------------------------------------------

// BenchmarkUnsyncRead mede o custo de um read não-atômico contrato-incorreto.
// O benchmark NÃO lança writer concorrente — roda solo para que o número
// meça só o custo da instrução, não o efeito de contenção. A discussão no
// README explica por que "rápido" aqui não é "aceitável".
func BenchmarkUnsyncRead(b *testing.B) {
	var counter int64 = 42
	var sink int64

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sink = counter // read sem sync
	}
	runtime.KeepAlive(sink)
}

// BenchmarkAtomicRead mede o custo de um atomic.Load — mesma operação, com
// a garantia de SC. Em x86, esperado sub-ns; em ARM, ~5 ns (DMB ISH).
func BenchmarkAtomicRead(b *testing.B) {
	var counter atomic.Int64
	counter.Store(42)
	var sink int64

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		sink = counter.Load()
	}
	runtime.KeepAlive(sink)
}

// ---------------------------------------------------------------------------
// Happens-before via channel send/recv.
//
// Garantia da spec: uma escrita que precede um send happens-before o recv
// correspondente; portanto, após <-done, a leitura de `data` vê 42.
//
// Sem o close/recv, o teste seria data race e -race reportaria.
// ---------------------------------------------------------------------------

func TestHappensBefore_Channel(t *testing.T) {
	const iterations = 1000 // repetir para aumentar chance de exposição se HB quebrado

	for i := 0; i < iterations; i++ {
		var data int
		done := make(chan struct{})

		go func() {
			data = 42    // escrita A
			close(done)  // sincronização S1
		}()

		<-done           // sincronização S2 (S1 happens-before S2)
		if data != 42 {  // leitura B (A happens-before B via S1 → S2)
			t.Fatalf("iteration %d: data=%d, want 42 — HB quebrado?", i, data)
		}
	}
}

// TestHappensBefore_ChannelSend exerceu a variante com send não-fechamento:
// a escrita antes do send é visível após o recv correspondente.
func TestHappensBefore_ChannelSend(t *testing.T) {
	const iterations = 1000

	for i := 0; i < iterations; i++ {
		var payload struct {
			a, b, c int
		}
		ch := make(chan struct{})

		go func() {
			payload.a = 1
			payload.b = 2
			payload.c = 3
			ch <- struct{}{} // S1: send
		}()

		<-ch // S2: recv — tudo que aconteceu antes de S1 é visível aqui
		if payload.a != 1 || payload.b != 2 || payload.c != 3 {
			t.Fatalf("iteration %d: payload=%+v, want {1,2,3}", i, payload)
		}
	}
}

// ---------------------------------------------------------------------------
// Happens-before via Mutex.Unlock → Lock.
//
// A G1 adquire, escreve, libera. A G principal adquire depois e lê. A spec
// garante que tudo escrito antes do Unlock é visível após o Lock que sucede.
// ---------------------------------------------------------------------------

func TestHappensBefore_Mutex(t *testing.T) {
	const iterations = 1000

	for i := 0; i < iterations; i++ {
		var mu sync.Mutex
		var data int
		ready := make(chan struct{}) // só para coordenar ordem do teste

		mu.Lock() // G principal segura primeiro para G1 bloquear
		go func() {
			mu.Lock()
			data = 42 // escrita A, sob o lock
			mu.Unlock()   // S1: Unlock
			close(ready)
		}()

		mu.Unlock() // libera para G1
		<-ready     // aguarda G1 ter feito Unlock e fechado ready

		mu.Lock()  // S2: Lock — observa o Unlock de G1, HB estabelecido
		got := data // leitura B
		mu.Unlock()

		if got != 42 {
			t.Fatalf("iteration %d: data=%d, want 42 — HB quebrado?", i, got)
		}
	}
}

// ---------------------------------------------------------------------------
// Happens-before via atomic.Store/Load.
//
// O padrão "seqlock-lite": uma flag atomic sinaliza que um valor correlato
// está pronto. A leitura do valor após ver flag=true é garantida ver o
// estado escrito antes do Store(true). Go dá SC, então isso é trivialmente
// correto — diferente de C++ com memory_order_relaxed.
// ---------------------------------------------------------------------------

func TestHappensBefore_Atomic(t *testing.T) {
	const iterations = 1000

	for i := 0; i < iterations; i++ {
		var data int
		var ready atomic.Bool

		go func() {
			data = 42        // escrita A
			ready.Store(true) // S1: atomic store (SC)
		}()

		for !ready.Load() { // S2: atomic load — espera ver true
			runtime.Gosched()
		}
		if data != 42 {
			t.Fatalf("iteration %d: data=%d, want 42 — atomic HB quebrado?", i, data)
		}
	}
}
