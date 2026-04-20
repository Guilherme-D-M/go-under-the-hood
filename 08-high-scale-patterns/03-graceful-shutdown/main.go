// Package main demonstra o ciclo completo de graceful shutdown de um
// servidor HTTP em Go:
//
//  1. Escuta SIGINT e SIGTERM.
//  2. Ao receber, fecha o listener (novas conexões são rejeitadas).
//  3. Aguarda, até shutdownDeadline, que todos os handlers in-flight
//     terminem.
//  4. Se exceder o deadline, força via srv.Close() (com perda de conexões).
//
// Uso:
//
//	go run main.go
//
//	# Terminal 2:
//	curl http://localhost:8080/slow &
//	pkill -TERM -f "main.go"    # ou Ctrl+C no terminal do servidor
//
// Todas as mensagens vão para stderr com timestamp RFC3339Nano, para que
// você possa ver o ordenamento exato dos eventos em um terminal real.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	addr             = ":8080"
	shutdownDeadline = 10 * time.Second
	slowSleep        = 5 * time.Second
)

func main() {
	// Logger dedicado para stderr com timestamps finos. Facilita observar
	// o timing dos eventos durante a demo.
	logger := log.New(os.Stderr, "", 0)
	logf := func(format string, args ...any) {
		ts := time.Now().UTC().Format(time.RFC3339Nano)
		logger.Printf("[%s] "+format, append([]any{ts}, args...)...)
	}

	mux := http.NewServeMux()

	// GET / — resposta imediata, smoke test.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		logf("request %s %s (immediate)", r.Method, r.URL.Path)
		_, _ = fmt.Fprintln(w, "hello from graceful shutdown demo")
	})

	// GET /slow — simula trabalho longo. Escolhemos 5 s para caber
	// confortavelmente dentro do shutdownDeadline=10 s, demonstrando o
	// drain bem-sucedido. Para ver o path de "forced shutdown", aumente
	// este valor acima de shutdownDeadline.
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		logf("request %s %s started (sleeping %s)", r.Method, r.URL.Path, slowSleep)

		// Respeita o context do request — se o cliente desconectar,
		// abortamos cedo. Esse é o hook que Shutdown *não* aciona,
		// mas que a higiene de handler exige.
		select {
		case <-time.After(slowSleep):
			logf("request %s %s completed normally", r.Method, r.URL.Path)
			_, _ = fmt.Fprintln(w, "slept 5 seconds — done")
		case <-r.Context().Done():
			logf("request %s %s canceled by client: %v", r.Method, r.URL.Path, r.Context().Err())
		}
	})

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second, // contra slowloris
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Canal de erros do ListenAndServe: assinalamos em qualquer erro
	// "real" (não http.ErrServerClosed, que é normal após Shutdown).
	serveErr := make(chan error, 1)
	go func() {
		logf("listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	// Registra signal handler para SIGINT (Ctrl+C) e SIGTERM (Kubernetes,
	// systemd). Canal bufferizado=1 para não perder o sinal se chegarmos
	// a select apenas um tick depois.
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)

	// Espera um sinal OU um erro do server.
	select {
	case err := <-serveErr:
		if err != nil {
			logf("server error: %v", err)
			os.Exit(1)
		}
		return

	case sig := <-sigs:
		logf("signal received: %s", sig)
	}

	// Inicia graceful shutdown.
	logf("shutdown initiated (deadline %s)", shutdownDeadline)
	start := time.Now()

	ctx, cancel := context.WithTimeout(context.Background(), shutdownDeadline)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		// ctx deadline excedido → forçar fechamento. Isto corta conexões
		// em aberto e é o mau resultado que queremos evitar em produção
		// (cliente vê ECONNRESET).
		logf("graceful shutdown failed after %s: %v; forcing close", time.Since(start), err)
		if cerr := srv.Close(); cerr != nil {
			logf("forced close error: %v", cerr)
		}
		os.Exit(1)
	}

	logf("shutdown complete (took %s)", time.Since(start))
}
