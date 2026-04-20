// Package channelsinternals mede o custo real de canais em três dimensões:
// rendezvous vs buffer, tamanho de buffer, e channel vs mutex vs atomic para
// contadores compartilhados.
//
// Rodar:
//
//	go test -bench=. -benchmem -count=5
//	go test -bench=BenchmarkCounter -cpu=1,2,4,8
package channelsinternals

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// ---------------------------------------------------------------------------
// Unbuffered channel: rendezvous síncrono (producer e consumer em lockstep).
// Cada iteração custa: lock hchan + transferência direta + goready do peer.
//
// Esperado (Go 1.24, x86-64): ~150-250 ns/op.
// ---------------------------------------------------------------------------

func BenchmarkUnbufferedChannel(b *testing.B) {
	ch := make(chan int)
	done := make(chan struct{})

	go func() {
		for v := range ch {
			_ = v
		}
		close(done)
	}()

	b.ReportAllocs()
	for b.Loop() {
		ch <- 1
	}
	close(ch)
	<-done
}

// ---------------------------------------------------------------------------
// Buffered channels: cap=1, 16, 1024.
//
// Insight: o ganho cresce rapidamente de cap=0 para cap=16 (absorve jitter,
// amortiza park/wake), depois estabiliza. A partir de ~16-64 slots, o gargalo
// vira o lock do hchan — e buffer maior vira apenas memória desperdiçada.
// ---------------------------------------------------------------------------

func benchBufferedChannel(b *testing.B, capacity int) {
	ch := make(chan int, capacity)
	done := make(chan struct{})

	go func() {
		for v := range ch {
			_ = v
		}
		close(done)
	}()

	b.ReportAllocs()
	for b.Loop() {
		ch <- 1
	}
	close(ch)
	<-done
}

func BenchmarkBufferedChannel_Small(b *testing.B)  { benchBufferedChannel(b, 1) }
func BenchmarkBufferedChannel_Medium(b *testing.B) { benchBufferedChannel(b, 16) }
func BenchmarkBufferedChannel_Large(b *testing.B)  { benchBufferedChannel(b, 1024) }

// ---------------------------------------------------------------------------
// Contador compartilhado — três implementações, mesma semântica, custos
// drasticamente diferentes. Use -cpu=1,2,4,8 para ver escalabilidade.
//
// Todos usam b.RunParallel para medir sob contenção real.
// ---------------------------------------------------------------------------

// (a) Channel-based counter — um owner único processa sends.
// Esperado: ~200-500 ns/op. Não escala bem: o owner vira gargalo.
func BenchmarkCounterChannel(b *testing.B) {
	ch := make(chan int, 128)
	var counter int64
	done := make(chan struct{})

	go func() {
		for range ch {
			counter++
		}
		close(done)
	}()

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ch <- 1
		}
	})
	close(ch)
	<-done
	runtime.KeepAlive(counter)
}

// (b) Mutex-based counter — cada increment vira lock + inc + unlock.
// Esperado: ~30-100 ns/op uncontended; ~500-2000 ns sob contenção.
func BenchmarkCounterMutex(b *testing.B) {
	var (
		mu      sync.Mutex
		counter int64
	)

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			mu.Lock()
			counter++
			mu.Unlock()
		}
	})
	runtime.KeepAlive(counter)
}

// (c) Atomic counter — uma instrução LOCK XADD por incremento.
// Esperado: ~5-15 ns/op. Escala até GOMAXPROCS limitado apenas por cache coherence.
func BenchmarkCounterAtomic(b *testing.B) {
	var counter atomic.Int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			counter.Add(1)
		}
	})
	runtime.KeepAlive(counter.Load())
}

// ---------------------------------------------------------------------------
// Sanity: ping-pong em canal unbuffered — isola o custo puro do rendezvous
// (2 Gs, zero buffer, trabalho mínimo).
// ---------------------------------------------------------------------------

func BenchmarkChannelPingPong(b *testing.B) {
	ping := make(chan int)
	pong := make(chan int)
	done := make(chan struct{})

	go func() {
		for v := range ping {
			pong <- v
		}
		close(pong)
		close(done)
	}()

	b.ReportAllocs()
	for b.Loop() {
		ping <- 1
		<-pong
	}
	close(ping)
	<-done
}
