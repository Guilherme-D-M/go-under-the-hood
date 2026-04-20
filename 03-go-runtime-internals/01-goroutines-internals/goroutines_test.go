// Package goroutines mede empiricamente o custo de criação, o crescimento
// dinâmico da stack e o footprint de memória por goroutine.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5
package goroutines

import (
	"runtime"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// 1. Custo de criação de uma goroutine
// ---------------------------------------------------------------------------
//
// Uma goroutine que faz trabalho trivial (soma dois inteiros) e sinaliza via
// WaitGroup. O custo medido inclui:
//   - runtime.newproc (alocar/reusar uma *g do pool gfree)
//   - push na runq local do P
//   - escalonamento na M (trivial, já está rodando outro G)
//   - execução do corpo
//   - WaitGroup.Done → wakeup da goroutine principal
//
// É intencionalmente "end-to-end": comparar com pthread_create+join (~50-150μs)
// dá a ordem de grandeza correta do ganho M:N sobre 1:1.

func BenchmarkGoroutineCreation(b *testing.B) {
	var x int64
	for b.Loop() {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			x += 1 // trabalho trivial para evitar DCE pelo compilador
			wg.Done()
		}()
		wg.Wait()
	}
	_ = x
}

// ---------------------------------------------------------------------------
// 2. Recursão profunda — stack cresce dinamicamente
// ---------------------------------------------------------------------------
//
// Demonstração empírica de que a stack de uma goroutine cresce sob demanda.
// Um programa C com a mesma recursão estouraria a default pthread stack
// (8 MB) em ~1M frames (cada frame tem alguns bytes). Aqui, o runtime chama
// morestack/copystack transparentemente cada vez que dobra a stack.
//
// Usamos //go:noinline para garantir que cada chamada realmente aloca um
// frame — sem isso, o compilador poderia fazer tail-call optimization ou
// inlining agressivo e esvaziar o teste.

//go:noinline
func recur(n int) int {
	if n == 0 {
		return 0
	}
	return 1 + recur(n-1)
}

func BenchmarkDeepRecursion(b *testing.B) {
	cases := []int{1_000, 10_000, 100_000}
	for _, depth := range cases {
		b.Run(itoa(depth), func(b *testing.B) {
			for b.Loop() {
				// Roda numa goroutine dedicada: a stack inicial de 2 KB será
				// certamente excedida, disparando morestack múltiplas vezes.
				done := make(chan int, 1)
				go func() { done <- recur(depth) }()
				<-done
			}
		})
	}
}

// itoa sem depender de strconv para manter o arquivo auto-contido.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// ---------------------------------------------------------------------------
// 3. Memória por goroutine
// ---------------------------------------------------------------------------
//
// Spawna N goroutines bloqueadas num channel sem receptor. Mede HeapInuse
// antes e depois e reporta o delta / N. O valor deve refletir, em ordem:
//   - ~2 KB da stack inicial (g.stack.hi - g.stack.lo)
//   - ~400 B da struct g em si
//   - overhead de sudog (allocada quando a goroutine parkea num channel)
//
// Chamamos runtime.GC() antes de cada medição para estabilizar o heap: sem
// isso, o crescimento de mheap spans (que vem em múltiplos de 8KB) contamina
// a diferença.

const spawnCount = 10_000

func BenchmarkMemoryPerGoroutine(b *testing.B) {
	for b.Loop() {
		// Baseline: forçar GC e ler HeapInuse antes do spawn.
		runtime.GC()
		var before runtime.MemStats
		runtime.ReadMemStats(&before)

		block := make(chan struct{})
		var started sync.WaitGroup
		started.Add(spawnCount)

		for i := 0; i < spawnCount; i++ {
			go func() {
				started.Done()
				<-block // parkea indefinidamente em _Gwaiting
			}()
		}
		started.Wait()

		// Depois de todas estarem parkeadas, medir novamente.
		runtime.GC()
		var after runtime.MemStats
		runtime.ReadMemStats(&after)

		perG := float64(after.HeapInuse-before.HeapInuse) / float64(spawnCount)
		b.ReportMetric(perG, "bytes/goroutine")

		// Liberar as goroutines para não vazarem entre iterações do benchmark.
		close(block)
	}
}
