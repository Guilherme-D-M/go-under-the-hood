// Package batchprocessing implementa um micro-batcher genérico baseado
// em canal + goroutine consumidora.
//
// O batcher acumula itens até atingir flushSize ou até que flushInterval
// expire, o que vier primeiro. Então chama flushFn com o slice acumulado.
// É o padrão que sustenta producers de Kafka, SDK OpenTelemetry, etc.
//
// Design:
//
//   - Add envia em um canal bufferizado; é não-bloqueante na maioria
//     dos casos, bloqueia como forma de contrapressão se o consumidor
//     está atrás (canal cheio).
//   - Uma única goroutine interna faz o loop de consumo. O buffer de
//     acumulação é thread-local dela — sem locks, sem contention.
//   - Close sinaliza via canal `done`, aguarda a goroutine drenar o
//     canal de entrada e flushar pendings.
//
// Ver README §5 para discussão detalhada do trade-off de `Add` bloqueante
// vs drop-on-full.
package batchprocessing

import (
	"sync"
	"time"
)

// Batcher acumula itens de tipo T e chama flushFn em batch.
//
// Thread-safe: Add pode ser chamado de qualquer goroutine. Close deve
// ser chamado exatamente uma vez, por um único caller — tipicamente na
// rotina de shutdown do processo.
type Batcher[T any] struct {
	in       chan T
	done     chan struct{}
	flushFn  func([]T)
	size     int
	interval time.Duration
	wg       sync.WaitGroup
}

// NewBatcher cria e inicia um Batcher.
//
//   - flushSize: quantos itens acumular antes de flushar (gatilho "size").
//   - flushInterval: tempo máximo no buffer antes de flushar (gatilho "time").
//   - flushFn: callback chamada com o slice acumulado. Pode bloquear —
//     enquanto ela estiver ativa, o loop do batcher não consome do canal,
//     o que eventualmente bloqueia Add como contrapressão.
//
// O buffer interno do canal é 2×flushSize — folga para ~1 flush de
// atraso antes de Add bloquear.
//
// Precondições: flushSize > 0, flushInterval > 0, flushFn != nil.
// Em produção real, adicionar validações; aqui são implícitas.
func NewBatcher[T any](flushSize int, flushInterval time.Duration, flushFn func([]T)) *Batcher[T] {
	b := &Batcher[T]{
		in:       make(chan T, flushSize*2),
		done:     make(chan struct{}),
		flushFn:  flushFn,
		size:     flushSize,
		interval: flushInterval,
	}
	b.wg.Add(1)
	go b.loop()
	return b
}

// Add envia um item ao batcher. Custo esperado: ~50-200 ns (send em
// canal bufferizado).
//
// Bloqueia se o canal interno estiver cheio — é a contrapressão natural
// quando flushFn não dá conta do ritmo de Add. Callers em hot path
// devem considerar wrapper com `select + default` (drop-on-full) se o
// SLO não permite o bloqueio. Ver README §5.
func (b *Batcher[T]) Add(v T) {
	b.in <- v
}

// Close sinaliza fim de vida do batcher:
//
//  1. Fecha o canal `done` (impede novo Add pelo loop).
//  2. Aguarda o loop drenar o canal de entrada e flushar pendings.
//
// Deve ser chamado uma única vez. Chamar Add após Close causa panic
// (send em canal fechado não se aplica aqui porque `in` não é fechado;
// o caller que chamar Add após Close vai bloquear para sempre — em
// produção, proteger com flag atômica).
//
// Esta implementação prioriza simplicidade; para hardening real, ver
// 03-graceful-shutdown.
func (b *Batcher[T]) Close() {
	close(b.done)
	b.wg.Wait()
}

// loop é a goroutine única que consome o canal, acumula no buffer
// local e flusha por size ou por tempo.
//
// O buffer `buf` é thread-local — nenhum lock necessário. É reusado
// entre flushes via `buf[:0]` (preserva capacity do slice, evitando
// realocação em regime).
func (b *Batcher[T]) loop() {
	defer b.wg.Done()

	buf := make([]T, 0, b.size)
	ticker := time.NewTicker(b.interval)
	defer ticker.Stop()

	flush := func() {
		if len(buf) == 0 {
			return
		}
		// Passa uma cópia ao flushFn para que o caller possa reter o
		// slice se quiser, sem preocupação que vamos sobrescrever no
		// próximo ciclo. Custo: 1 cópia; em regime, amortizada.
		out := make([]T, len(buf))
		copy(out, buf)
		b.flushFn(out)
		buf = buf[:0]
	}

	for {
		select {
		case v := <-b.in:
			buf = append(buf, v)
			if len(buf) >= b.size {
				flush()
				// Após size-trigger, "reinicia" a janela de tempo para
				// não flushar de novo logo em seguida por time-trigger.
				// Ticker.Reset está disponível desde Go 1.15.
				ticker.Reset(b.interval)
			}

		case <-ticker.C:
			flush()

		case <-b.done:
			// Drenar o canal de entrada: há itens já enviados por
			// Add que ainda não foram consumidos. Precisamos flushá-los
			// antes de sair, senão perdemos dados.
			for {
				select {
				case v := <-b.in:
					buf = append(buf, v)
					if len(buf) >= b.size {
						flush()
					}
				default:
					// Canal vazio — flusha pendings e termina.
					flush()
					return
				}
			}
		}
	}
}
