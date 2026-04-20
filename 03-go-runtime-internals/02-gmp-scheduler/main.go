// Programa demonstrativo de work stealing no scheduler GMP.
//
// Como rodar (devcontainer Linux recomendado):
//
//	GODEBUG=schedtrace=1000 go run .
//	GODEBUG=schedtrace=1000,scheddetail=1 go run .
//	GOMAXPROCS=2 GODEBUG=schedtrace=1000 go run .
//
// O programa cria um produtor que enfileira tarefas CPU-bound num canal e
// vários consumidores. Como o produtor roda mais rápido que um único consumidor,
// a runq do P onde o produtor vive enche de "wakeups" de consumidores (uma G
// por item enviado, quando o consumidor está parkeado no <-ch). Esse
// desbalanceamento é exatamente o gatilho do work stealing — outros Ps ociosos
// vão roubar Gs prontas da runq do P-produtor.
//
// O output do schedtrace mostrará:
//   - `runqueue=N` (tamanho da global runq, pode oscilar)
//   - `[a b c d ...]` runq local de cada P — observar como valores migram
//     entre Ps ao longo do tempo.
package main

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
)

const (
	numTasks       = 200_000
	cpuWorkPerTask = 2_000 // iterações de uma conta trivial por tarefa
)

// cpuWork executa trabalho CPU-bound determinístico. Sem I/O, sem alocação.
// Marcado noinline para garantir que o prólogo crie ponto de preempção (Go ≥ 1.14
// também pode preemptar assincronamente, mas queremos o efeito clássico também).
//
//go:noinline
func cpuWork(iterations int, seed uint64) uint64 {
	x := seed
	for i := 0; i < iterations; i++ {
		// Hash multiplicativo simples — impede DCE pelo compilador.
		x = x*6364136223846793005 + 1442695040888963407
	}
	return x
}

func main() {
	gomaxprocs := runtime.GOMAXPROCS(0)
	numWorkers := gomaxprocs * 2 // mais workers que Ps — garante contenção no chan

	fmt.Printf("GOMAXPROCS=%d  workers=%d  tasks=%d\n",
		gomaxprocs, numWorkers, numTasks)
	fmt.Println("Dica: rode com GODEBUG=schedtrace=1000 para ver o scheduler em ação.")
	fmt.Println()

	tasks := make(chan uint64, 64) // buffer pequeno → back-pressure no producer
	var processed atomic.Uint64
	var wg sync.WaitGroup

	// ---- Workers (consumidores) ----
	for w := 0; w < numWorkers; w++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			var local uint64
			for seed := range tasks {
				_ = cpuWork(cpuWorkPerTask, seed)
				local++
			}
			processed.Add(local)
		}(w)
	}

	// ---- Producer ----
	// Roda no P da goroutine principal. O canal com buffer pequeno faz com que
	// cada send acorde um consumidor — essa sequência de wakeups lota a runq
	// local do P-producer antes de ser distribuída via stealing.
	start := time.Now()
	go func() {
		for i := 0; i < numTasks; i++ {
			tasks <- uint64(i)
		}
		close(tasks)
	}()

	wg.Wait()
	elapsed := time.Since(start)

	fmt.Printf("Processed %d tasks em %v (%.0f tasks/s)\n",
		processed.Load(), elapsed,
		float64(processed.Load())/elapsed.Seconds())
}
