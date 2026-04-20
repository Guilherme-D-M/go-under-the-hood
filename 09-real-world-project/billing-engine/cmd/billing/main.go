// billing é o binário do serviço de billing.
//
// Responsabilidades:
//  1. Parsear flags/env.
//  2. Montar logger estruturado (slog JSON).
//  3. Instanciar store + ratelimit + processor + HTTP mux.
//  4. Expor métricas Prometheus em /metrics (mesma porta).
//  5. Instalar SIGTERM/SIGINT handler → graceful shutdown.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"

	"go-under-the-hood/09-real-world-project/billing-engine/internal/api"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/processor"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/ratelimit"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/storage"
)

func main() {
	var (
		addr          = flag.String("addr", ":8080", "endereço HTTP (API + /metrics)")
		shutdownGrace = flag.Duration("shutdown-grace", 10*time.Second, "tempo máximo para drenar em SIGTERM")
		ratePerMerch  = flag.Float64("rate-per-merchant", 1000, "requests/s por merchant_id")
		submitTimeout = flag.Duration("submit-timeout", 500*time.Millisecond, "timeout para enfileirar no pipeline")
		maxBodyBytes  = flag.Int64("max-body-bytes", 64*1024, "tamanho máximo do JSON de request")
	)
	flag.Parse()

	// slog JSON para stdout — pronto para ingestão de qualquer log pipeline moderno.
	// Em produção plugaria LevelVar + signal handler para bump dinâmico.
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	logger.Info("starting billing engine",
		"addr", *addr,
		"rate_per_merchant", *ratePerMerch,
		"shutdown_grace", *shutdownGrace,
	)

	// Contexto principal cancelado em SIGINT/SIGTERM. Workers do processor usam
	// este ctx para abortar se necessário. HTTP server usa Shutdown(ctx) separado.
	rootCtx, rootCancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer rootCancel()

	store := storage.New()
	limiter := ratelimit.NewLimiter(*ratePerMerch)
	proc := processor.New(rootCtx, processor.DefaultConfig(), store, logger)

	srv := &api.Server{
		Logger:        logger,
		Processor:     proc,
		Store:         store,
		Limiter:       limiter,
		MaxBodyBytes:  *maxBodyBytes,
		SubmitTimeout: *submitTimeout,
	}

	mux := http.NewServeMux()
	// API principal montada no prefixo "/" via delegation para o sub-mux do Server.
	mux.Handle("/", srv.Routes())
	// Métricas no mesmo processo/porta — simplifica deploy em K8s (um único Service).
	mux.Handle("/metrics", promhttp.Handler())

	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second, // proteção contra slowloris
		IdleTimeout:       120 * time.Second,
	}

	// Servidor roda em goroutine separada para permitir select no main.
	serverErr := make(chan error, 1)
	go func() {
		logger.Info("http listening", "addr", *addr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			serverErr <- err
		}
	}()

	// Bloqueia até SIGTERM OU erro fatal de listen.
	select {
	case err := <-serverErr:
		logger.Error("http server failed", "err", err)
		os.Exit(1)
	case <-rootCtx.Done():
		logger.Info("shutdown signal received")
	}

	// --- Graceful shutdown ---
	// Ordem: (1) para de aceitar requests novos, (2) drena in-flight, (3) drena pipeline.
	// Compartilham o mesmo orçamento de tempo para garantir saída em <= grace.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), *shutdownGrace)
	defer cancel()

	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("http shutdown error", "err", err)
	}
	if err := proc.Shutdown(*shutdownGrace); err != nil {
		logger.Warn("processor shutdown error", "err", err)
	}

	logger.Info("bye")
}
