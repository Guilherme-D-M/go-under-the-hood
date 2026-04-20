// Package backpressure demonstra e mede o comportamento das três
// políticas clássicas de canal bounded em Go:
//
//   - Blocking: ch <- v espera até haver espaço. Backpressure puro.
//   - Rejecting: select/default incrementa um contador de drops quando cheio.
//   - (Drop-oldest não é medido aqui; tem race entre producers múltiplos.)
//
// O foco é contrastar throughput × perda × latência.
package backpressure

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// slowConsumer drena ch aplicando um "sleep" por elemento para simular
// um consumidor que faz I/O. Sai quando ch é fechado.
func slowConsumer(ch <-chan int, perItem time.Duration, done *sync.WaitGroup) {
	defer done.Done()
	for range ch {
		if perItem > 0 {
			time.Sleep(perItem)
		}
	}
}

// TestBackpressure_Demo é menos um teste de correção e mais uma
// demonstração do fenômeno: com cap pequeno e consumidor ~10× mais lento
// que o produtor, o produtor é forçado a sincronizar com o consumidor.
func TestBackpressure_Demo(t *testing.T) {
	const (
		bufCap         = 10
		itemsToProduce = 200
		consumerSleep  = 500 * time.Microsecond
	)

	ch := make(chan int, bufCap)
	var wg sync.WaitGroup
	wg.Add(1)
	go slowConsumer(ch, consumerSleep, &wg)

	start := time.Now()
	for i := 0; i < itemsToProduce; i++ {
		ch <- i // bloqueia quando cheio (backpressure)
	}
	producerElapsed := time.Since(start)

	close(ch)
	wg.Wait()

	// Em regime saturado, o produtor gasta ~ itemsToProduce * consumerSleep,
	// menos o primeiro lote que enche o buffer sem bloquear.
	minExpected := time.Duration(itemsToProduce-bufCap) * consumerSleep
	if producerElapsed < minExpected/2 {
		t.Errorf("producer was not throttled: ran in %s, expected ≥ %s (half of %s)",
			producerElapsed, minExpected/2, minExpected)
	}

	t.Logf("producer throttled: %d items in %s (≈%s/item)",
		itemsToProduce, producerElapsed, producerElapsed/itemsToProduce)
}

// BenchmarkBoundedChannelFull_Blocking: produtor faz `ch <- v` num canal
// cap=bufCap, consumidor é intencionalmente ~100 ns/item mais lento.
// Medimos o tempo por send do produtor, que refletirá o throughput do
// consumidor em regime saturado (backpressure propagando).
//
// Esperado: ns/op ≈ consumer step time; zero drops (drops não medidos
// porque não existem nessa política).
func BenchmarkBoundedChannelFull_Blocking(b *testing.B) {
	const (
		bufCap         = 16
		consumerBusyNS = 100 // ~100 ns de trabalho sintético por item
	)

	ch := make(chan int, bufCap)
	var consumerWG sync.WaitGroup
	consumerWG.Add(1)
	stop := make(chan struct{})

	go func() {
		defer consumerWG.Done()
		for {
			select {
			case <-ch:
				// Trabalho sintético: loop tight que o compilador não elimina.
				busy := consumerBusyNS
				for i := 0; i < busy; i++ {
					_ = i * i
				}
			case <-stop:
				// Drena o restante para não bloquear o producer se sobrar algo.
				for len(ch) > 0 {
					<-ch
				}
				return
			}
		}
	}()

	b.ReportAllocs()
	for b.Loop() {
		ch <- 1
	}
	b.StopTimer()

	close(stop)
	consumerWG.Wait()
}

// BenchmarkBoundedChannelFull_Rejecting: produtor usa select/default.
// Consumidor idêntico ao blocking. Medimos o ns/op do produtor (que
// agora é quase só o custo do select) e contabilizamos drops.
//
// Esperado: ns/op muito menor (~50-100 ns) mas `drops` > 0 reportado.
func BenchmarkBoundedChannelFull_Rejecting(b *testing.B) {
	const (
		bufCap         = 16
		consumerBusyNS = 100
	)

	ch := make(chan int, bufCap)
	var consumerWG sync.WaitGroup
	consumerWG.Add(1)
	stop := make(chan struct{})

	go func() {
		defer consumerWG.Done()
		for {
			select {
			case <-ch:
				busy := consumerBusyNS
				for i := 0; i < busy; i++ {
					_ = i * i
				}
			case <-stop:
				for len(ch) > 0 {
					<-ch
				}
				return
			}
		}
	}()

	var drops int64

	b.ReportAllocs()
	for b.Loop() {
		select {
		case ch <- 1:
			// enfileirou
		default:
			drops++
		}
	}
	b.StopTimer()

	close(stop)
	consumerWG.Wait()

	b.ReportMetric(float64(drops), "drops")
	b.ReportMetric(float64(drops)*100.0/float64(b.N), "%dropped")
}

// BenchmarkBoundedChannelFull_Rejecting_Parallel mostra o mesmo cenário
// sob múltiplos produtores concorrentes — o caso real de N handlers HTTP
// empurrando eventos para uma fila interna.
func BenchmarkBoundedChannelFull_Rejecting_Parallel(b *testing.B) {
	const (
		bufCap         = 16
		consumerBusyNS = 100
	)

	ch := make(chan int, bufCap)
	var consumerWG sync.WaitGroup
	consumerWG.Add(1)
	stop := make(chan struct{})

	go func() {
		defer consumerWG.Done()
		for {
			select {
			case <-ch:
				busy := consumerBusyNS
				for i := 0; i < busy; i++ {
					_ = i * i
				}
			case <-stop:
				for len(ch) > 0 {
					<-ch
				}
				return
			}
		}
	}()

	var drops atomic.Int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			select {
			case ch <- 1:
			default:
				drops.Add(1)
			}
		}
	})
	b.StopTimer()

	close(stop)
	consumerWG.Wait()

	b.ReportMetric(float64(drops.Load()), "drops")
}
