// Package benchmark isola benchmarks dos subsistemas críticos.
//
// Rode:
//
//	go test -bench=. -benchmem -benchtime=5s ./benchmark/...
//
// Para comparar antes/depois: usar benchstat (ver Makefile).
package benchmark

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"sync/atomic"
	"testing"

	"go-under-the-hood/09-real-world-project/billing-engine/internal/processor"
	"go-under-the-hood/09-real-world-project/billing-engine/internal/storage"
)

// silentLogger descarta logs nos benchmarks para não contaminar medições.
func silentLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// BenchmarkValidate mede só a validação — não inclui channel overhead.
// Serve de baseline para saber quanto do pipeline é puro trabalho.
func BenchmarkValidate(b *testing.B) {
	// Chamamos o mesmo caminho via uma request válida.
	// Nota: validate não é exportado; o benchmark aproxima via ComputeFee + amount check.
	// Aqui apenas medimos a checagem de currency (lookup em map) + guards.
	curr := "USD"
	amount := int64(1000)
	var sink int64

	for b.Loop() {
		// Replica a lógica do switch interno — mantém equivalência CPU-wise.
		ok := true
		if curr == "" || amount <= 0 {
			ok = false
		}
		if _, found := map[string]struct{}{"USD": {}, "EUR": {}, "BRL": {}}[curr]; !found {
			ok = false
		}
		if ok {
			sink++
		}
	}
	_ = sink
}

// BenchmarkComputeFee é inline-suscetível (aritmética pura).
// Esperado: ~1 ns/op, 0 allocs. Se surgir alloc, o compilador mudou algo — investigue.
func BenchmarkComputeFee(b *testing.B) {
	var sink int64
	for b.Loop() {
		sink = processor.ComputeFee(12_345)
	}
	_ = sink
}

// BenchmarkPersist mede só a inserção no store com idempotency chave única por iteração.
// Isola o custo de RWMutex + dois map writes.
func BenchmarkPersist(b *testing.B) {
	s := storage.New()
	var i atomic.Int64
	b.ReportAllocs()
	for b.Loop() {
		n := i.Add(1)
		tx := &storage.Transaction{
			ID:             processor.NewID(),
			IdempotencyKey: fmt.Sprintf("key-%d", n),
			MerchantID:     "m1",
			Currency:       "USD",
			AmountCents:    1000,
			FeeCents:       25,
			Status:         "ok",
		}
		s.PutIfAbsent(tx)
	}
}

// BenchmarkProcessTransaction executa o pipeline completo via Submit.
// Mede: channels + workers + persist + métricas.
// Observação: inclui a simulação do fraud check (latência 0..20ms) → resultado
// dominado por sleep. Para medição pura de CPU, use FraudCheckMaxLatency=0
// configurando o processor manualmente.
func BenchmarkProcessTransaction(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := storage.New()
	cfg := processor.DefaultConfig()
	cfg.FraudCheckMaxLatency = 0 // benchmark CPU-only
	cfg.FraudCheckErrorRate = 0
	p := processor.New(ctx, cfg, store, silentLogger())
	defer p.Shutdown(0) // não aguarda

	var i atomic.Int64
	b.ResetTimer()
	for b.Loop() {
		n := i.Add(1)
		res := <-p.Submit(ctx, processor.Request{
			MerchantID:     "m1",
			Currency:       "USD",
			IdempotencyKey: fmt.Sprintf("k-%d", n),
			AmountCents:    1000,
		})
		if res.Err != nil {
			b.Fatal(res.Err)
		}
	}
}

// BenchmarkProcessTransactionParallel mede throughput sob concorrência.
// Cada goroutine (b.N/GOMAXPROCS iterações) gera suas próprias keys para não colidir.
func BenchmarkProcessTransactionParallel(b *testing.B) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	store := storage.New()
	cfg := processor.DefaultConfig()
	cfg.FraudCheckMaxLatency = 0
	cfg.FraudCheckErrorRate = 0
	p := processor.New(ctx, cfg, store, silentLogger())
	defer p.Shutdown(0)

	var i atomic.Int64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			n := i.Add(1)
			res := <-p.Submit(ctx, processor.Request{
				MerchantID:     "m1",
				Currency:       "USD",
				IdempotencyKey: fmt.Sprintf("k-%d", n),
				AmountCents:    1000,
			})
			if res.Err != nil {
				b.Fatal(res.Err)
			}
		}
	})
}
