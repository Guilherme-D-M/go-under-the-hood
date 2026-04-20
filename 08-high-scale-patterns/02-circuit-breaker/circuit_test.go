package circuitbreaker

import (
	"errors"
	"testing"
	"time"
)

var errDownstream = errors.New("simulated downstream failure")

// feedFailures envia n chamadas falhando pelo breaker; ignora os erros.
func feedFailures(b *CircuitBreaker, n int) {
	for i := 0; i < n; i++ {
		_ = b.Execute(func() error { return errDownstream })
	}
}

// feedSuccesses envia n chamadas bem-sucedidas.
func feedSuccesses(b *CircuitBreaker, n int) {
	for i := 0; i < n; i++ {
		_ = b.Execute(func() error { return nil })
	}
}

// TestCircuitBreaker_TripsOnFailures: após MinRequests chamadas com
// ratio acima do threshold, breaker vai a Open.
func TestCircuitBreaker_TripsOnFailures(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         10,
		FailureRatio:        0.5,
		OpenDuration:        time.Minute,
		HalfOpenMaxRequests: 3,
	})

	// 10 falhas consecutivas: 100% de failure ratio > 0.5, total >= minRequests.
	feedFailures(b, 10)

	if s := b.State(); s != StateOpen {
		t.Fatalf("esperava StateOpen após 10 falhas, obteve %s", s)
	}

	// Próxima Execute deve retornar ErrCircuitOpen sem invocar fn.
	called := false
	err := b.Execute(func() error {
		called = true
		return nil
	})
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("esperava ErrCircuitOpen, obteve %v", err)
	}
	if called {
		t.Fatal("fn foi invocada em estado Open — deveria ser fail-fast")
	}
}

// TestCircuitBreaker_DoesNotTripBelowMinRequests: amostra pequena (mesmo
// com 100% de falha) não abre o breaker.
func TestCircuitBreaker_DoesNotTripBelowMinRequests(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         10,
		FailureRatio:        0.5,
		OpenDuration:        time.Minute,
		HalfOpenMaxRequests: 3,
	})

	feedFailures(b, 5) // abaixo de MinRequests=10

	if s := b.State(); s != StateClosed {
		t.Fatalf("esperava StateClosed com 5 falhas < MinRequests=10, obteve %s", s)
	}
}

// TestCircuitBreaker_RecoversAfterTimeout: após OpenDuration, breaker
// transiciona para HalfOpen e permite probe.
func TestCircuitBreaker_RecoversAfterTimeout(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         5,
		FailureRatio:        0.5,
		OpenDuration:        50 * time.Millisecond,
		HalfOpenMaxRequests: 3,
	})

	feedFailures(b, 5)
	if s := b.State(); s != StateOpen {
		t.Fatalf("esperava StateOpen, obteve %s", s)
	}

	// Antes do timeout: ainda Open.
	time.Sleep(20 * time.Millisecond)
	if s := b.State(); s != StateOpen {
		t.Fatalf("esperava ainda StateOpen a 20ms, obteve %s", s)
	}

	// Após o timeout: transição lazy para HalfOpen na próxima chamada.
	time.Sleep(50 * time.Millisecond)

	called := false
	err := b.Execute(func() error {
		called = true
		return nil
	})
	if err != nil {
		t.Fatalf("probe em HalfOpen deveria ser permitido, obteve %v", err)
	}
	if !called {
		t.Fatal("probe em HalfOpen não invocou fn")
	}
}

// TestCircuitBreaker_HalfOpenSuccessCloses: HalfOpenMaxRequests sucessos
// consecutivos fecham o breaker (volta a Closed).
func TestCircuitBreaker_HalfOpenSuccessCloses(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         5,
		FailureRatio:        0.5,
		OpenDuration:        20 * time.Millisecond,
		HalfOpenMaxRequests: 3,
	})

	feedFailures(b, 5)
	time.Sleep(30 * time.Millisecond)

	// Força a transição Open → HalfOpen olhando o estado.
	if s := b.State(); s != StateHalfOpen {
		t.Fatalf("esperava StateHalfOpen após timeout, obteve %s", s)
	}

	feedSuccesses(b, 3) // = HalfOpenMaxRequests

	if s := b.State(); s != StateClosed {
		t.Fatalf("esperava StateClosed após %d sucessos em HalfOpen, obteve %s", 3, s)
	}
}

// TestCircuitBreaker_HalfOpenFailureReopens: uma falha em HalfOpen
// volta o breaker para Open com timer resetado.
func TestCircuitBreaker_HalfOpenFailureReopens(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         5,
		FailureRatio:        0.5,
		OpenDuration:        20 * time.Millisecond,
		HalfOpenMaxRequests: 3,
	})

	feedFailures(b, 5)
	time.Sleep(30 * time.Millisecond)

	if s := b.State(); s != StateHalfOpen {
		t.Fatalf("esperava StateHalfOpen, obteve %s", s)
	}

	// Uma falha em HalfOpen.
	_ = b.Execute(func() error { return errDownstream })

	if s := b.State(); s != StateOpen {
		t.Fatalf("esperava StateOpen após falha em HalfOpen, obteve %s", s)
	}
}

// TestCircuitBreaker_HalfOpenLimitsInFlight: em HalfOpen, apenas
// HalfOpenMaxRequests chamadas entram; as demais recebem ErrCircuitOpen.
func TestCircuitBreaker_HalfOpenLimitsInFlight(t *testing.T) {
	b := New(Config{
		Window:              20,
		MinRequests:         5,
		FailureRatio:        0.5,
		OpenDuration:        20 * time.Millisecond,
		HalfOpenMaxRequests: 2,
	})

	feedFailures(b, 5)
	time.Sleep(30 * time.Millisecond)
	_ = b.State() // força avaliação

	// Lança 5 "slow" calls em paralelo. Apenas 2 devem conseguir entrar.
	type res struct{ err error }
	ch := make(chan res, 5)
	block := make(chan struct{})
	for i := 0; i < 5; i++ {
		go func() {
			err := b.Execute(func() error {
				<-block
				return nil
			})
			ch <- res{err}
		}()
	}

	// Damos tempo para todas as 5 competirem pelo gate.
	time.Sleep(20 * time.Millisecond)

	// Fecha block para liberar as 2 que entraram.
	close(block)

	var inflight, rejected int
	for i := 0; i < 5; i++ {
		r := <-ch
		if r.err == nil {
			inflight++
		} else if errors.Is(r.err, ErrCircuitOpen) {
			rejected++
		} else {
			t.Fatalf("erro inesperado: %v", r.err)
		}
	}

	if inflight != 2 {
		t.Errorf("esperava 2 chamadas in-flight, obteve %d", inflight)
	}
	if rejected != 3 {
		t.Errorf("esperava 3 rejeições, obteve %d", rejected)
	}
}

// BenchmarkCircuitBreaker_Execute_Closed mede overhead do breaker no
// happy path (Closed + fn no-op). Esperado: ~80-200 ns/op.
//
// O custo é: lock/unlock do mutex + branch do state + record de outcome +
// branch do shouldOpen. Zero alocações (fn é stack-allocated).
func BenchmarkCircuitBreaker_Execute_Closed(b *testing.B) {
	br := New(Config{
		Window:              100,
		MinRequests:         20,
		FailureRatio:        0.5,
		OpenDuration:        time.Hour,
		HalfOpenMaxRequests: 3,
	})

	noop := func() error { return nil }

	b.ReportAllocs()
	for b.Loop() {
		_ = br.Execute(noop)
	}
}

// BenchmarkCircuitBreaker_Execute_Open mede overhead no estado Open,
// onde fn *não* é chamada — fail-fast. Esperado: ~20-50 ns/op, ainda
// mais barato que Closed.
func BenchmarkCircuitBreaker_Execute_Open(b *testing.B) {
	br := New(Config{
		Window:              20,
		MinRequests:         5,
		FailureRatio:        0.5,
		OpenDuration:        time.Hour, // fica em Open pelo bench inteiro
		HalfOpenMaxRequests: 3,
	})
	feedFailures(br, 5)
	if s := br.State(); s != StateOpen {
		b.Fatalf("precondição: breaker deveria estar Open, está %s", s)
	}

	noop := func() error { return nil }

	b.ReportAllocs()
	for b.Loop() {
		_ = br.Execute(noop)
	}
}
