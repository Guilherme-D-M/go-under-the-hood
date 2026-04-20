// Package procthreads mede empiricamente o custo de criação, teardown e memória
// de goroutines em Go 1.24. A motivação é comparar com o custo conhecido de
// threads POSIX (pthread_create ~50-100 μs, stack 1-8 MB) sem precisar usar CGo
// para criar threads nativas — os números do pthread estão citados no README.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5
package procthreads

import (
	"runtime"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// 1. Custo de criação + teardown de goroutines
// ---------------------------------------------------------------------------
//
// Cada iteração spawna N goroutines que não fazem trabalho — apenas decrementam
// um WaitGroup. Medimos ns/op e dividimos por N para obter o custo amortizado
// por goroutine. Três tamanhos: 1k, 10k, 100k.
//
// Amortização: overhead fixo do setup (alocar WaitGroup, fechar canal) dilui
// conforme N cresce, enquanto o alocador de Gs (gfree) pode sofrer mais
// contenção global em N alto. O sweet spot típico fica em 10k-100k.

//go:noinline
func spawnAndWait(n int) {
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			wg.Done()
		}()
	}
	wg.Wait()
}

func BenchmarkGoroutineSpawn1K(b *testing.B) {
	const n = 1_000
	b.ReportAllocs()
	for b.Loop() {
		spawnAndWait(n)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/goroutine")
}

func BenchmarkGoroutineSpawn10K(b *testing.B) {
	const n = 10_000
	b.ReportAllocs()
	for b.Loop() {
		spawnAndWait(n)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/goroutine")
}

func BenchmarkGoroutineSpawn100K(b *testing.B) {
	const n = 100_000
	b.ReportAllocs()
	for b.Loop() {
		spawnAndWait(n)
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/goroutine")
}

// ---------------------------------------------------------------------------
// 2. Custo de memória por goroutine viva
// ---------------------------------------------------------------------------
//
// Spawnamos 100k goroutines que bloqueiam em um canal sem receptor. Elas ficam
// "waiting" no scheduler, com stack inicial de 2 KB (_StackMin) e sem crescimento.
// Medimos HeapInuse antes e depois; o delta / 100k é o custo aproximado de memória
// por goroutine bloqueada.
//
// Nota: HeapInuse inclui stacks, mas a struct `g` e alguns metadados vivem em
// arenas separadas (não-heap). Por isso o número medido é um *lower bound* sobre
// o custo total de memória do runtime — mas já ilustra a ordem de grandeza.

const memGoroutines = 100_000

func BenchmarkGoroutineMemory(b *testing.B) {
	// Este benchmark não se beneficia de b.Loop() multi-iteração, pois o
	// setup/teardown domina. Usamos b.Loop() mas mantemos o cálculo de
	// bytes/goroutine com a última medição.
	var bytesPerG float64

	for b.Loop() {
		runtime.GC()
		runtime.GC() // segunda GC para estabilizar — recomendado pelo runtime
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		// Canal sem receptor: 100k goroutines vão parkear em chanrecv.
		done := make(chan struct{})
		ready := make(chan struct{}, memGoroutines)

		for i := 0; i < memGoroutines; i++ {
			go func() {
				ready <- struct{}{}
				<-done // bloqueia para sempre (até fechar)
			}()
		}

		// Garante que todas já foram escalonadas e parkearam.
		for i := 0; i < memGoroutines; i++ {
			<-ready
		}
		// Um GC aqui contabiliza apenas o que sobreviveu.
		runtime.GC()

		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		delta := int64(after.HeapInuse) - int64(before.HeapInuse)
		bytesPerG = float64(delta) / float64(memGoroutines)

		// Libera todas as goroutines.
		close(done)
	}

	b.ReportMetric(bytesPerG, "B/goroutine")
}
