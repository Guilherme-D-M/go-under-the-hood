// Package ctxswitch mede o custo de um context switch cooperativo entre
// goroutines em três regimes: canal unbuffered, sync.Cond sobre sync.Mutex,
// e runtime.Gosched().
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5 -cpu=1,2,4
package ctxswitch

import (
	"runtime"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// 1. Ping-pong via canal unbuffered
// ---------------------------------------------------------------------------
//
// Duas goroutines trocam um token por um canal sem buffer. Cada par
// send/receive envolve um direct handoff no runtime (ver runtime/chan.go).
//
// Por iteração do b.Loop(), fazemos 1 send + 1 receive na goroutine principal,
// o que corresponde a 2 switches (main→B e B→main). Reportamos ns/switch.

func BenchmarkChannelPingPong(b *testing.B) {
	ping := make(chan struct{})
	pong := make(chan struct{})
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-ping:
				pong <- struct{}{}
			case <-done:
				return
			}
		}
	}()

	b.ResetTimer()
	for b.Loop() {
		ping <- struct{}{}
		<-pong
	}
	b.StopTimer()
	close(done)

	// Cada iteração = 2 context switches (ida + volta).
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*2), "ns/switch")
}

// ---------------------------------------------------------------------------
// 2. Ping-pong via sync.Mutex + sync.Cond
// ---------------------------------------------------------------------------
//
// Mesma ideia, mas usando um cond var alternando um estado inteiro. Mede
// o custo quando a sincronização é via primitiva explícita (Wait/Signal).
// Em caminho feliz, sync.Cond usa o semafore interno do runtime — não cai
// em futex real porque não há contenção cross-thread séria.

func BenchmarkMutexCondPingPong(b *testing.B) {
	var mu sync.Mutex
	cond := sync.NewCond(&mu)

	// turn == 0: vez de A (worker); turn == 1: vez de B (bench main).
	turn := 0
	stop := false

	go func() {
		mu.Lock()
		for {
			for turn != 0 && !stop {
				cond.Wait()
			}
			if stop {
				mu.Unlock()
				return
			}
			turn = 1
			cond.Signal()
		}
	}()

	b.ResetTimer()
	mu.Lock()
	for b.Loop() {
		// esperar vez de B (turn == 1)
		for turn != 1 {
			cond.Wait()
		}
		turn = 0
		cond.Signal()
	}
	stop = true
	cond.Broadcast()
	mu.Unlock()
	b.StopTimer()

	// Cada iteração ~= 2 switches entre goroutines.
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*2), "ns/switch")
}

// ---------------------------------------------------------------------------
// 3. runtime.Gosched — yield direto ao scheduler
// ---------------------------------------------------------------------------
//
// Gosched devolve a thread M ao scheduler. Se houver outra goroutine pronta,
// ela roda; se não, a mesma goroutine volta (findrunnable retorna ela mesma).
// Útil para isolar o overhead *do próprio scheduler*, sem o custo adicional
// de uma handoff sincronizada.

func BenchmarkRuntimeGosched(b *testing.B) {
	for b.Loop() {
		runtime.Gosched()
	}
}

// Variante: Gosched com uma goroutine "parasita" consumindo CPU.
// Força findrunnable a escolher entre duas Gs reais — caso mais próximo
// do que acontece em um programa com muitas goroutines prontas.

func BenchmarkRuntimeGoschedWithBuddy(b *testing.B) {
	stop := make(chan struct{})
	go func() {
		for {
			select {
			case <-stop:
				return
			default:
				runtime.Gosched()
			}
		}
	}()

	b.ResetTimer()
	for b.Loop() {
		runtime.Gosched()
	}
	b.StopTimer()
	close(stop)
}
