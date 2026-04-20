// Package main gera um trace.out realista a partir de uma carga sintética
// variada, para que o usuário treine a leitura da UI do `go tool trace`.
//
// O programa, em ~2 segundos, simultaneamente:
//
//  1. Sobe um servidor HTTP local na porta 6061 e auto-gera ~200 requests
//     com handlers de diferentes perfis (CPU-bound, I/O-bound, canal).
//  2. Dispara goroutines de CPU-burn em paralelo (trabalho puramente
//     computacional) — ocupa todos os Ps.
//  3. Roda um loop de ping-pong entre duas goroutines por um canal
//     unbuffered — exercita GoBlockSend/GoBlockRecv no trace.
//  4. Insere sleeps ocasionais (simulando latência de I/O externo) —
//     deixa Ps ociosos por curtos períodos, visível como gaps no timeline.
//
// Todas as operações relevantes são envoltas em `trace.WithRegion` para
// aparecerem nomeadas no trace, e o handler HTTP principal abre um
// `trace.NewTask` por request.
//
// IMPORTANTE: este é um programa runnable, não um benchmark. O objetivo é
// produzir um `trace.out` de ~5–20 MiB, não medir nada.
package main

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"runtime/trace"
	"sync"
	"time"
)

const (
	traceDuration = 2 * time.Second
	httpReqCount  = 200
	pingPongIters = 5000
	cpuWorkers    = 4
)

func main() {
	// ---------------------------------------------------------------------
	// Setup do arquivo de trace
	// ---------------------------------------------------------------------
	f, err := os.Create("trace.out")
	if err != nil {
		log.Fatalf("create trace file: %v", err)
	}
	defer f.Close()

	if err := trace.Start(f); err != nil {
		log.Fatalf("trace.Start: %v", err)
	}
	// trace.Stop() no final garante flush do buffer em disco. Sem isso, o
	// arquivo fica incompleto e `go tool trace` recusa.
	defer trace.Stop()

	log.Printf("trace iniciado — produzindo carga por %s", traceDuration)
	log.Printf("GOMAXPROCS=%d NumCPU=%d", runtime.GOMAXPROCS(0), runtime.NumCPU())

	// Task raiz: agrupa tudo que acontece neste run. Aparece na view "User-
	// defined tasks" da UI.
	ctx, rootTask := trace.NewTask(context.Background(), "traceLab-session")
	defer rootTask.End()

	// Timeout global. Todas as goroutines filhas respeitam este ctx.
	runCtx, cancel := context.WithTimeout(ctx, traceDuration)
	defer cancel()

	// ---------------------------------------------------------------------
	// Servidor HTTP local (em goroutine) — atende requests do próprio
	// cliente. Usamos httptest.NewServer para evitar porta fixa e conflito.
	// ---------------------------------------------------------------------
	srv := httptest.NewServer(buildMux())
	defer srv.Close()

	var wg sync.WaitGroup

	// ---------------------------------------------------------------------
	// Workload 1: cliente HTTP que martela o servidor local
	// ---------------------------------------------------------------------
	wg.Add(1)
	go func() {
		defer wg.Done()
		runHTTPClients(runCtx, srv.URL)
	}()

	// ---------------------------------------------------------------------
	// Workload 2: CPU-bound workers puros (sem syscall, sem canal)
	// ---------------------------------------------------------------------
	for i := 0; i < cpuWorkers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			runCPUBurn(runCtx, id)
		}(i)
	}

	// ---------------------------------------------------------------------
	// Workload 3: ping-pong entre duas goroutines via canal unbuffered
	// ---------------------------------------------------------------------
	wg.Add(1)
	go func() {
		defer wg.Done()
		runPingPong(runCtx)
	}()

	// ---------------------------------------------------------------------
	// Workload 4: goroutine "tímida" — acorda, faz pouco trabalho, dorme
	// Simula cron / flusher de métricas / healthcheck periódico
	// ---------------------------------------------------------------------
	wg.Add(1)
	go func() {
		defer wg.Done()
		runPeriodicWaker(runCtx)
	}()

	wg.Wait()
	log.Printf("carga concluída — finalizando trace")

	// Dá tempo para eventos pendentes do netpoller/scheduler serem flushados.
	time.Sleep(50 * time.Millisecond)

	printInstructions()
}

// buildMux monta os handlers. Cada handler envolve seu corpo em
// trace.WithRegion para aparecer nomeado no trace.
func buildMux() http.Handler {
	mux := http.NewServeMux()

	// /cpu: queima CPU por ~500 μs. Aparece como região "cpuHandler".
	mux.HandleFunc("/cpu", func(w http.ResponseWriter, r *http.Request) {
		ctx, task := trace.NewTask(r.Context(), "GET /cpu")
		defer task.End()
		trace.WithRegion(ctx, "cpuHandler", func() {
			var s uint64
			for i := uint64(0); i < 200_000; i++ {
				s += i * i
			}
			fmt.Fprintf(w, "cpu: %d\n", s)
		})
	})

	// /sleep: dorme 2 ms. Visível como gap no P e como GoBlock no goroutine
	// view. Simula uma chamada RPC externa.
	mux.HandleFunc("/sleep", func(w http.ResponseWriter, r *http.Request) {
		ctx, task := trace.NewTask(r.Context(), "GET /sleep")
		defer task.End()
		trace.WithRegion(ctx, "sleepHandler", func() {
			time.Sleep(2 * time.Millisecond)
			fmt.Fprintln(w, "slept")
		})
	})

	// /alloc: pressão de GC — aloca 1 MiB e retorna. Induz ciclos de GC
	// visíveis no trace (GCStart/GCDone events).
	mux.HandleFunc("/alloc", func(w http.ResponseWriter, r *http.Request) {
		ctx, task := trace.NewTask(r.Context(), "GET /alloc")
		defer task.End()
		trace.WithRegion(ctx, "allocHandler", func() {
			bufs := make([][]byte, 0, 1024)
			for i := 0; i < 1024; i++ {
				bufs = append(bufs, make([]byte, 1024))
			}
			// força o compilador a não eliminar a alocação
			runtime.KeepAlive(bufs)
			fmt.Fprintf(w, "alloc: %d bufs\n", len(bufs))
		})
	})

	return mux
}

// runHTTPClients dispara requests sequenciais + paralelos ao servidor local.
// Cada request entra como uma task distinta no trace. O padrão "round-robin
// entre endpoints" produz uma mistura rica de perfis (CPU, sleep, alloc).
func runHTTPClients(ctx context.Context, base string) {
	trace.WithRegion(ctx, "httpClientDriver", func() {
		client := &http.Client{Timeout: 500 * time.Millisecond}
		paths := []string{"/cpu", "/sleep", "/alloc"}

		// Primeira onda: sequencial. Deixa a medida inicial clara na timeline.
		for i := 0; i < httpReqCount/2; i++ {
			if ctx.Err() != nil {
				return
			}
			doRequest(ctx, client, base+paths[i%len(paths)])
		}

		// Segunda onda: 16 clientes em paralelo. Cria contenção real no
		// servidor, mostra Ps saturados no timeline.
		var inner sync.WaitGroup
		for w := 0; w < 16; w++ {
			inner.Add(1)
			go func() {
				defer inner.Done()
				for i := 0; i < httpReqCount/32; i++ {
					if ctx.Err() != nil {
						return
					}
					doRequest(ctx, client, base+paths[i%len(paths)])
				}
			}()
		}
		inner.Wait()
	})
}

// doRequest faz uma chamada HTTP e descarta o corpo. Envolvida em região
// para que "clientRequest" apareça no trace com duração medida.
func doRequest(ctx context.Context, client *http.Client, url string) {
	trace.WithRegion(ctx, "clientRequest", func() {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			return
		}
		// Drena o body — sem isso o keep-alive não reaproveita a conexão e
		// o trace fica poluído com reconexões TCP.
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	})
}

// runCPUBurn queima CPU em loop, sem syscall alguma. Aparece como um bloco
// contínuo em um dos Ps — exemplifica trabalho "puramente computacional" e
// serve de linha de base para comparar com workloads que bloqueiam.
func runCPUBurn(ctx context.Context, id int) {
	trace.WithRegion(ctx, fmt.Sprintf("cpuBurn-%d", id), func() {
		var s uint64 = 1
		for {
			if ctx.Err() != nil {
				return
			}
			// batch de trabalho curto para permitir preempção cooperativa
			for i := uint64(0); i < 50_000; i++ {
				s = s*1103515245 + 12345
			}
			// o compilador não elimina s porque KeepAlive torna-o observável
			runtime.KeepAlive(s)
		}
	})
}

// runPingPong cria duas goroutines que trocam um sinal por canal unbuffered.
// Cada `<-ch` e `ch <- v` gera GoBlock/GoUnblock no trace. É o caso canônico
// de "ver o scheduler acordando goroutines" na UI.
func runPingPong(ctx context.Context) {
	trace.WithRegion(ctx, "pingPongDriver", func() {
		ping := make(chan struct{})
		pong := make(chan struct{})

		// jogador A: envia ping, espera pong
		go func() {
			for i := 0; i < pingPongIters; i++ {
				select {
				case ping <- struct{}{}:
				case <-ctx.Done():
					return
				}
				select {
				case <-pong:
				case <-ctx.Done():
					return
				}
			}
		}()

		// jogador B: recebe ping, devolve pong
		for i := 0; i < pingPongIters; i++ {
			select {
			case <-ping:
			case <-ctx.Done():
				return
			}
			select {
			case pong <- struct{}{}:
			case <-ctx.Done():
				return
			}
		}
	})
}

// runPeriodicWaker dorme, acorda, faz trabalho trivial, repete. Produz um
// padrão de "dentes de serra" no goroutine view — útil para treinar o olho
// para reconhecer tasks periódicas. Também gera eventos GoBlockNet/timer
// no netpoller.
func runPeriodicWaker(ctx context.Context) {
	trace.WithRegion(ctx, "periodicWaker", func() {
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				trace.WithRegion(ctx, "periodicWork", func() {
					// trabalho curto, ~50 μs
					var s uint64
					for i := uint64(0); i < 20_000; i++ {
						s += i
					}
					runtime.KeepAlive(s)
				})
			}
		}
	})
}

// printInstructions explica o próximo passo. O `go tool trace` abre um
// servidor web local em porta efêmera e imprime a URL.
func printInstructions() {
	fmt.Println()
	fmt.Println("  ──────────── trace gerado ────────────")
	fmt.Println()
	fmt.Println("  Arquivo: ./trace.out")
	fmt.Println()
	fmt.Println("  Abra a UI:")
	fmt.Println()
	fmt.Println("    go tool trace trace.out")
	fmt.Println()
	fmt.Println("  Views recomendadas para estudar:")
	fmt.Println()
	fmt.Println("    • View trace                     ─ timeline principal por P")
	fmt.Println("    • Goroutine analysis             ─ quais funções bloquearam mais")
	fmt.Println("    • Network blocking profile       ─ tempo parado em netpoller")
	fmt.Println("    • Synchronization blocking       ─ canal/mutex/WG")
	fmt.Println("    • Syscall blocking profile       ─ tempo em kernel")
	fmt.Println("    • Scheduler latency profile      ─ tempo runnable→running")
	fmt.Println("    • User-defined regions           ─ suas marcações com WithRegion")
	fmt.Println()
	fmt.Println("  O que procurar:")
	fmt.Println()
	fmt.Println("    1. Gaps simultâneos em todos os Ps ⇒ STW de GC")
	fmt.Println("    2. Goroutines em 'scheduler wait' longo ⇒ starvation")
	fmt.Println("    3. Regions 'cpuBurn-N' ocupam Ps continuamente ⇒ sem gap")
	fmt.Println("    4. Regions 'pingPongDriver' ⇒ flip-flop rápido entre 2 Gs")
	fmt.Println("    5. Region 'periodicWork' ⇒ dentes de serra em cadência 50ms")
	fmt.Println("    6. Tasks 'GET /sleep' ⇒ G sai de running → GoBlockNet → runnable")
	fmt.Println()
	fmt.Println("  ──────────────────────────────────────")
	fmt.Println()
}
