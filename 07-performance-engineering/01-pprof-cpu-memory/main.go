// Package main sobe um servidor HTTP com endpoints patologicamente construídos
// para exercitar os profiles do pprof:
//
//   - /hot     → CPU-bound: factorial + prime sieve em loop
//   - /alloc   → Alloc-pressure: aloca 1 KiB N vezes por request
//   - /leak    → Goroutine leak: goroutines parkadas em canal que ninguém lê
//
// Os handlers foram escritos deliberadamente para aparecerem no topo do
// flame graph / heap profile quando sob carga. Veja README.md para o workflow
// de captura e leitura.
//
// IMPORTANTE: nunca exponha :6060 publicamente em produção. Dump do heap via
// /debug/pprof/heap pode conter dados sensíveis (payloads, tokens, chaves).
package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	_ "net/http/pprof" // registra /debug/pprof/* no http.DefaultServeMux
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const addr = ":6060"

func main() {
	// Liga block e mutex profiling — por default vêm desligados (overhead).
	// rate=10_000 ns: captura eventos com espera ≥ 10 μs.
	runtime.SetBlockProfileRate(10_000)
	// fraction=1: captura 100% dos eventos de contenção de mutex.
	runtime.SetMutexProfileFraction(1)

	mux := http.DefaultServeMux
	mux.HandleFunc("/hot", hotHandler)
	mux.HandleFunc("/alloc", allocHandler)
	mux.HandleFunc("/leak", leakHandler)
	mux.HandleFunc("/", rootHandler)

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}

	// Graceful shutdown: captura SIGINT/SIGTERM e drena conexões.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	go func() {
		log.Printf("pprof server listening on %s", addr)
		printInstructions()
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutdown signal received, draining...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("shutdown error: %v", err)
	}
	log.Println("server stopped cleanly")
}

// hotHandler queima CPU com duas rotinas conhecidas por serem CPU-bound:
// factorial recursivo e crivo de Eratóstenes. Ambas aparecem com nome no flame.
func hotHandler(w http.ResponseWriter, r *http.Request) {
	iters := parseIntDefault(r.URL.Query().Get("iters"), 100_000)

	var total uint64
	for i := 0; i < iters; i++ {
		total += factorial(12)
	}
	primes := primeSieve(iters)

	fmt.Fprintf(w, "hot: iters=%d total=%d primes=%d\n", iters, total, len(primes))
}

// factorial recursivo (não tail-recursive) para aparecer com stack própria
// no flame graph. Custo O(n) com frames empilhados.
func factorial(n uint64) uint64 {
	if n <= 1 {
		return 1
	}
	return n * factorial(n-1)
}

// primeSieve — crivo de Eratóstenes. Alocação única do slice + muitas
// leituras/escritas que exercitam cache. Aparece dominante em CPU profile
// quando iters é grande.
func primeSieve(n int) []int {
	if n < 2 {
		return nil
	}
	sieve := make([]bool, n+1)
	for i := 2; i*i <= n; i++ {
		if sieve[i] {
			continue
		}
		for j := i * i; j <= n; j += i {
			sieve[j] = true
		}
	}
	primes := make([]int, 0, n/10)
	for i := 2; i <= n; i++ {
		if !sieve[i] {
			primes = append(primes, i)
		}
	}
	return primes
}

// allocHandler aloca N fatias de 1 KiB sem reuso algum. Dominante em heap
// profile com -alloc_objects. Use para ver como o pprof aponta a linha
// exata do make().
func allocHandler(w http.ResponseWriter, r *http.Request) {
	n := parseIntDefault(r.URL.Query().Get("n"), 100)

	bufs := make([][]byte, 0, n)
	for i := 0; i < n; i++ {
		// Alocação deliberada: cada iteração cria 1 KiB no heap.
		// O cap do slice externo pré-alocado evita ruído do próprio append.
		bufs = append(bufs, make([]byte, 1024))
	}

	// Escreve algum byte para evitar que o compilador elimine a alocação
	// via dead-store analysis.
	var sum byte
	for _, b := range bufs {
		b[0] = byte(len(b))
		sum += b[0]
	}
	fmt.Fprintf(w, "alloc: n=%d sum=%d\n", n, sum)
}

// leakHandler vaza N goroutines: cada uma fica parkada em <-ch sem ninguém
// para fechar ou enviar. Aparecem todas no /debug/pprof/goroutine com a
// mesma stack — assinatura clássica de leak.
//
// O canal é capturado e referenciado por uma var global (leakedChans) para
// garantir que o GC NÃO colete o canal (senão as goroutines seriam também
// descartadas e não teríamos leak visível).
func leakHandler(w http.ResponseWriter, r *http.Request) {
	n := parseIntDefault(r.URL.Query().Get("n"), 50)

	ch := make(chan struct{})
	leakedMu.Lock()
	leakedChans = append(leakedChans, ch)
	leakedMu.Unlock()

	for i := 0; i < n; i++ {
		go func() {
			<-ch // nunca recebe — goroutine parkada para sempre
		}()
	}
	fmt.Fprintf(w, "leak: spawned=%d total_goroutines=%d\n", n, runtime.NumGoroutine())
}

// rootHandler dá um overview humano.
func rootHandler(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	fmt.Fprintf(w, `pprof lab — experimente os endpoints:

  /hot?iters=200000     CPU-bound (factorial + prime sieve)
  /alloc?n=500          allocation pressure (500 x 1KiB por request)
  /leak?n=100           goroutine leak (100 Gs parkadas por request)

Dashboards pprof:

  http://localhost%s/debug/pprof/
  go tool pprof http://localhost%s/debug/pprof/profile?seconds=30
  go tool pprof http://localhost%s/debug/pprof/heap
  curl -s http://localhost%s/debug/pprof/goroutine?debug=1
`, addr, addr, addr, addr)
}

// printInstructions imprime no stdout as primeiras ações de laboratório.
func printInstructions() {
	fmt.Println()
	fmt.Println("  ──────────── pprof lab ────────────")
	fmt.Println("  gere carga em outro terminal:")
	fmt.Println()
	fmt.Printf("    curl 'http://localhost%s/hot?iters=200000'\n", addr)
	fmt.Printf("    curl 'http://localhost%s/alloc?n=500'\n", addr)
	fmt.Printf("    curl 'http://localhost%s/leak?n=100'\n", addr)
	fmt.Println()
	fmt.Println("  capture profiles:")
	fmt.Println()
	fmt.Printf("    go tool pprof http://localhost%s/debug/pprof/profile?seconds=30\n", addr)
	fmt.Printf("    go tool pprof http://localhost%s/debug/pprof/heap\n", addr)
	fmt.Printf("    go tool pprof -alloc_objects http://localhost%s/debug/pprof/heap\n", addr)
	fmt.Printf("    curl -s 'http://localhost%s/debug/pprof/goroutine?debug=1' | head -30\n", addr)
	fmt.Println()
	fmt.Println("  Ctrl+C para encerrar (shutdown gracioso).")
	fmt.Println("  ───────────────────────────────────")
	fmt.Println()
}

// parseIntDefault parseia um inteiro; em falha retorna o default.
func parseIntDefault(s string, def int) int {
	if s == "" {
		return def
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return def
	}
	return n
}

// leakedChans preserva referência aos canais do /leak para que o GC não os
// colete — senão as goroutines seriam coletadas junto e não veríamos leak
// acumulando no goroutine profile.
var (
	leakedMu    sync.Mutex
	leakedChans []chan struct{}
)
