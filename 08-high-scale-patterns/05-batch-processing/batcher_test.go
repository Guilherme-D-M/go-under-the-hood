package batchprocessing

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestBatcher_SizeTrigger: envia exatamente flushSize items; espera
// que 1 flush aconteça sem depender do time trigger.
func TestBatcher_SizeTrigger(t *testing.T) {
	const N = 10

	var (
		flushes atomic.Int32
		total   atomic.Int32
	)

	done := make(chan struct{}, 1)
	b := NewBatcher[int](N, time.Hour /* time trigger desativado */, func(batch []int) {
		flushes.Add(1)
		total.Add(int32(len(batch)))
		select {
		case done <- struct{}{}:
		default:
		}
	})

	for i := 0; i < N; i++ {
		b.Add(i)
	}

	// Espera o flush por size disparar.
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("size-trigger não disparou em 1s")
	}

	b.Close()

	if f := flushes.Load(); f != 1 {
		t.Errorf("esperava exatamente 1 flush, obteve %d", f)
	}
	if tot := total.Load(); tot != N {
		t.Errorf("esperava %d items totais, obteve %d", N, tot)
	}
}

// TestBatcher_TimeTrigger: envia 1 item (abaixo de flushSize). Espera
// que o time trigger flush após flushInterval.
func TestBatcher_TimeTrigger(t *testing.T) {
	var (
		flushes atomic.Int32
		total   atomic.Int32
	)

	done := make(chan struct{}, 1)
	b := NewBatcher[int](100, 50*time.Millisecond, func(batch []int) {
		flushes.Add(1)
		total.Add(int32(len(batch)))
		select {
		case done <- struct{}{}:
		default:
		}
	})

	b.Add(42) // só 1 item, longe do size=100

	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("time-trigger não disparou em 500ms (interval=50ms)")
	}

	b.Close()

	if f := flushes.Load(); f < 1 {
		t.Errorf("esperava ≥ 1 flush, obteve %d", f)
	}
	if tot := total.Load(); tot != 1 {
		// Close pode flushar "vazio" se o buffer já foi drenado.
		// Mas o item 42 tem que aparecer exatamente uma vez.
		t.Errorf("esperava 1 item total, obteve %d", tot)
	}
}

// TestBatcher_CloseFlushesPending: k items < flushSize, depois Close.
// O flush deve conter os k items — no-data-loss em shutdown normal.
func TestBatcher_CloseFlushesPending(t *testing.T) {
	const K = 5

	var total atomic.Int32
	var mu sync.Mutex
	var received []int

	b := NewBatcher[int](100, time.Hour, func(batch []int) {
		total.Add(int32(len(batch)))
		mu.Lock()
		received = append(received, batch...)
		mu.Unlock()
	})

	for i := 0; i < K; i++ {
		b.Add(i)
	}

	b.Close()

	if tot := total.Load(); tot != K {
		t.Fatalf("esperava %d items após Close, obteve %d", K, tot)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(received) != K {
		t.Errorf("esperava %d items recebidos, obteve %d", K, len(received))
	}
}

// TestBatcher_NoLostItems: stress test — 1000 items, verificar que
// todos chegaram exatamente uma vez. Combina size e time triggers.
func TestBatcher_NoLostItems(t *testing.T) {
	const N = 1000

	var total atomic.Int32

	b := NewBatcher[int](50, 10*time.Millisecond, func(batch []int) {
		total.Add(int32(len(batch)))
	})

	for i := 0; i < N; i++ {
		b.Add(i)
	}

	b.Close()

	if tot := total.Load(); tot != N {
		t.Errorf("esperava %d items totais, obteve %d (gap: %d)", N, tot, N-int(tot))
	}
}

// BenchmarkBatcherAdd mede o custo por Add com flushFn no-op.
// Esperado: ~50-200 ns (send em canal bufferizado).
//
// Este custo precisa ser substancialmente MENOR que o custo fixo que
// se tenta amortizar. Caso contrário, o batcher é overhead líquido.
func BenchmarkBatcherAdd(b *testing.B) {
	// flushFn no-op; flushSize alto para não disparar flushes durante o bench
	// (queremos medir só o custo do Add, não o do flush).
	batcher := NewBatcher[int](1_000_000, time.Hour, func(batch []int) {})
	defer batcher.Close()

	b.ReportAllocs()
	for b.Loop() {
		batcher.Add(1)
	}
}

// BenchmarkBatcherThroughput compara throughput com flushFn simulando
// uma syscall cara (sleep 100 µs). Com size=100, o custo por item
// efetivo fica ~1 µs (100 µs amortizado sobre 100 items).
//
// Comparar com BenchmarkBatcherThroughput_NoBatch para quantificar
// o ganho. Esperado: ~50-100× mais throughput.
func BenchmarkBatcherThroughput(b *testing.B) {
	flush := func(batch []int) {
		// Simula custo fixo por operação (syscall, roundtrip HTTP, etc.)
		time.Sleep(100 * time.Microsecond)
	}
	batcher := NewBatcher[int](100, 10*time.Millisecond, flush)

	b.ReportAllocs()
	for b.Loop() {
		batcher.Add(1)
	}

	batcher.Close()
}

// BenchmarkBatcherThroughput_NoBatch é o baseline: cada Add dispara
// flush imediatamente (flushSize=1). Aproxima "código ingênuo sem
// batching" — 1 syscall por item.
//
// Esperado: ~100 µs/op (domina o sleep).
func BenchmarkBatcherThroughput_NoBatch(b *testing.B) {
	flush := func(batch []int) {
		time.Sleep(100 * time.Microsecond)
	}
	batcher := NewBatcher[int](1, time.Hour, flush)

	b.ReportAllocs()
	for b.Loop() {
		batcher.Add(1)
	}

	batcher.Close()
}
