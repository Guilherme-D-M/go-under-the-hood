package fanoutfanin

import (
	"context"
	"crypto/sha256"
	"sync/atomic"
	"testing"
	"time"
)

// TestFanOutFanIn_Basic: 1000 items, 8 workers, verificar que todos
// são processados exatamente uma vez (via soma).
func TestFanOutFanIn_Basic(t *testing.T) {
	const N = 1000
	ctx := context.Background()

	in := make(chan int, N)
	for i := 1; i <= N; i++ {
		in <- i
	}
	close(in)

	out := FanOut(ctx, in, 8, func(n int) int { return n * 2 })

	var total atomic.Int64
	var count atomic.Int32
	for v := range out {
		total.Add(int64(v))
		count.Add(1)
	}

	// Soma esperada: 2 × sum(1..N) = 2 × N(N+1)/2 = N(N+1).
	expected := int64(N) * int64(N+1)
	if got := total.Load(); got != expected {
		t.Errorf("soma errada: esperava %d, obteve %d", expected, got)
	}
	if c := count.Load(); c != N {
		t.Errorf("count errado: esperava %d, obteve %d", N, c)
	}
}

// TestFanOutFanIn_Cancellation: cancela ctx no meio; verifica que
// workers param (output channel fecha) e que o número de items
// processados é estritamente menor que N.
func TestFanOutFanIn_Cancellation(t *testing.T) {
	const N = 10_000

	ctx, cancel := context.WithCancel(context.Background())

	in := make(chan int, N)
	for i := 0; i < N; i++ {
		in <- i
	}
	close(in)

	// Work lento para que o cancel chegue antes do fim.
	slow := func(n int) int {
		time.Sleep(100 * time.Microsecond)
		return n
	}

	out := FanOut(ctx, in, 4, slow)

	// Cancela após 10ms — tempo suficiente para alguns items passarem,
	// mas muito curto para processar todos os 10k.
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	var processed int
	for range out {
		processed++
	}

	if processed >= N {
		t.Fatalf("esperava processed < %d após cancel, obteve %d (cancel não teve efeito)", N, processed)
	}
	if processed == 0 {
		// Soft check — em máquinas muito lentas, pode ser 0; mas tipicamente >0.
		t.Logf("aviso: 0 items processados antes do cancel (máquina muito lenta ou bug)")
	}
	t.Logf("processou %d/%d antes do cancel", processed, N)
}

// TestFanIn_Merge: 3 canais separados, cada um com items distintos;
// fan-in recebe todos sem perder nenhum.
func TestFanIn_Merge(t *testing.T) {
	ctx := context.Background()

	mkChan := func(start, count int) <-chan int {
		c := make(chan int, count)
		for i := 0; i < count; i++ {
			c <- start + i
		}
		close(c)
		return c
	}

	a := mkChan(0, 100)
	b := mkChan(1000, 100)
	c := mkChan(2000, 100)

	out := FanIn(ctx, a, b, c)

	seen := make(map[int]bool)
	for v := range out {
		if seen[v] {
			t.Errorf("item duplicado: %d", v)
		}
		seen[v] = true
	}
	if len(seen) != 300 {
		t.Errorf("esperava 300 items únicos, obteve %d", len(seen))
	}
}

// sha256Work: trabalho CPU-bound deterministic. Opera em buffer
// próprio para não haver cache contention entre workers.
func sha256Work(seed int) [32]byte {
	buf := make([]byte, 4096)
	// Preenche com algo que depende de `seed` para impedir o compilador
	// de cachear (não que ele faria em work opaco, mas por higiene).
	for i := range buf {
		buf[i] = byte(seed + i)
	}
	return sha256.Sum256(buf)
}

// BenchmarkFanOut_SerialBaseline: mesmo trabalho total, 1 goroutine.
// Baseline contra o qual medimos speedup.
func BenchmarkFanOut_SerialBaseline(b *testing.B) {
	const workPerIter = 1000

	b.ReportAllocs()
	for b.Loop() {
		for i := 0; i < workPerIter; i++ {
			_ = sha256Work(i)
		}
	}
}

// BenchmarkFanOut_8Workers: mesmo trabalho total em 8 workers via
// FanOut. Esperado: ~7-8× mais rápido que serial em máquina com
// 8+ cores (limitado por Amdahl no producer + overhead de canal).
func BenchmarkFanOut_8Workers(b *testing.B) {
	const workPerIter = 1000
	ctx := context.Background()

	b.ReportAllocs()
	for b.Loop() {
		in := make(chan int, workPerIter)
		for i := 0; i < workPerIter; i++ {
			in <- i
		}
		close(in)

		out := FanOut(ctx, in, 8, sha256Work)
		// Drenar totalmente — essencial para que o bench reflita o
		// tempo total e não apenas o primeiro item.
		for range out {
		}
	}
}

// BenchmarkFanOut_NumWorkers varia numWorkers em 1, 2, 4, 8. Útil
// para visualizar a curva de speedup via -benchtime ou -count.
//
// Alternativa manual ao -cpu= flag que muda GOMAXPROCS; aqui fixamos
// GOMAXPROCS (vindo do ambiente) e variamos workers.
func BenchmarkFanOut_NumWorkers(b *testing.B) {
	const workPerIter = 500
	ctx := context.Background()

	cases := []int{1, 2, 4, 8}
	for _, nw := range cases {
		b.Run(bench_name(nw), func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				in := make(chan int, workPerIter)
				for i := 0; i < workPerIter; i++ {
					in <- i
				}
				close(in)
				out := FanOut(ctx, in, nw, sha256Work)
				for range out {
				}
			}
		})
	}
}

// bench_name monta um nome legível para o sub-bench (evita importar
// fmt só para isso — convenção da stdlib em micro-packages).
func bench_name(n int) string {
	switch n {
	case 1:
		return "workers-1"
	case 2:
		return "workers-2"
	case 4:
		return "workers-4"
	case 8:
		return "workers-8"
	}
	return "workers-other"
}
