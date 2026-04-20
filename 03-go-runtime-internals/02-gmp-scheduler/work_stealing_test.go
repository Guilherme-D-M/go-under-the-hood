// Benchmark de throughput do work stealing.
//
// Para rodar:
//
//	go test -bench=. -benchmem -cpu=1,2,4,8
//
// A flag -cpu faz o testing framework rodar cada benchmark várias vezes,
// cada uma com um GOMAXPROCS diferente (reportado como sufixo -N no nome).
package main

import (
	"runtime"
	"sync"
	"testing"
)

// BenchmarkWorkStealing mede throughput de um pool de workers consumindo tarefas
// CPU-bound de um canal.
//
// Design. Um único producer enfileira `tasksPerOp` tarefas; N workers (N =
// GOMAXPROCS * 2) consomem. Esperamos que:
//   - Com GOMAXPROCS=1, não há paralelismo real; o custo é dominado pelo CPU.
//   - Com GOMAXPROCS=2/4/8, esperamos escala próxima de linear até ~4 cores;
//     após isso, a contenção no canal compartilhado limita o ganho.
//
// Trade-off. Usamos um canal compartilhado porque é o padrão idiomático em
// pipelines reais, e expõe naturalmente o cenário onde o runtime redistribui
// goroutines acordadas (uma por receive) entre Ps. Uma versão "pura" com runqs
// dedicados por worker veria escala mais linear, mas não seria representativa
// do que acontece na prática em código Go real.
const (
	tasksPerOp     = 10_000
	cpuBurnPerTask = 500
)

//go:noinline
func benchBurn(iter int, seed uint64) uint64 {
	x := seed
	for i := 0; i < iter; i++ {
		x = x*6364136223846793005 + 1442695040888963407
	}
	return x
}

func BenchmarkWorkStealing(b *testing.B) {
	// 2× workers que Ps garante contenção no chan e força redistribuição.
	numWorkers := runtime.GOMAXPROCS(0) * 2
	if numWorkers < 1 {
		numWorkers = 1
	}

	for b.Loop() {
		tasks := make(chan uint64, 64)
		var wg sync.WaitGroup
		wg.Add(numWorkers)

		for w := 0; w < numWorkers; w++ {
			go func() {
				defer wg.Done()
				var acc uint64
				for seed := range tasks {
					acc ^= benchBurn(cpuBurnPerTask, seed)
				}
				sinkOnce(acc)
			}()
		}

		for i := 0; i < tasksPerOp; i++ {
			tasks <- uint64(i)
		}
		close(tasks)
		wg.Wait()
	}

	b.ReportMetric(float64(tasksPerOp), "tasks/op")
}

// ---- sink: evita DCE ----

var (
	sinkMu    sync.Mutex
	sinkValue uint64
)

func sinkOnce(v uint64) {
	sinkMu.Lock()
	sinkValue ^= v
	sinkMu.Unlock()
}
