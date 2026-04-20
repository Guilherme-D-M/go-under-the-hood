// Package concparallel materializa em nanossegundos a distinção de Rob Pike:
// concorrência = estrutura (decomposição), paralelismo = execução simultânea.
//
// O benchmark "ConcurrentSum" roda com GOMAXPROCS=1 — mesma estrutura
// concorrente do "ParallelSum", mas serializada pelo scheduler. Resultado
// esperado: pior que o baseline SerialSum (mesmo trabalho + overhead).
//
// "ParallelSum" usa o GOMAXPROCS default (multi-core) e mostra speedup real,
// limitado por Amdahl (setup + agregação final).
//
// Rodar:
//
//	go test -bench=. -benchmem -count=5
//	GOMAXPROCS=1 go test -bench=BenchmarkConcurrentSum -benchmem
//	GOMAXPROCS=8 go test -bench=BenchmarkParallelSum  -benchmem
package concparallel

import (
	"fmt"
	"runtime"
	"sync"
	"testing"
)

// vectorSize é grande o suficiente para o trabalho CPU-bound dominar o
// overhead de fan-out. Vetores pequenos fazem o overhead vencer — o que
// mascararia o ponto didático do benchmark.
const vectorSize = 1 << 20 // 1 Mi elementos = 8 MiB (não cabe em L2, cabe em L3)

// makeVector aloca um vetor preenchido com valores determinísticos. A soma
// exata não importa (não validamos) — só queremos trabalho CPU real.
func makeVector(n int) []int64 {
	xs := make([]int64, n)
	for i := range xs {
		xs[i] = int64(i & 0xFF) // padrão pequeno evita overflow
	}
	return xs
}

// sumSerial é a primitiva que todas as variantes chamam: um loop tight.
// Compilador produz código SIMD-friendly. Inlined em todos os benchmarks.
func sumSerial(xs []int64) int64 {
	var s int64
	for _, x := range xs {
		s += x
	}
	return s
}

// ---------------------------------------------------------------------------
// (a) Serial — baseline. Uma G soma o vetor inteiro.
// ---------------------------------------------------------------------------

func BenchmarkSerialSum(b *testing.B) {
	xs := makeVector(vectorSize)

	b.ResetTimer()
	b.ReportAllocs()
	var acc int64
	for b.Loop() {
		acc = sumSerial(xs)
	}
	runtime.KeepAlive(acc)
}

// ---------------------------------------------------------------------------
// concurrentSumWorkers: divide xs em W partes, W Gs somam em paralelo lógico,
// uma G principal agrega. É a estrutura concorrente canônica (fan-out/fan-in).
// ---------------------------------------------------------------------------

func concurrentSumWorkers(xs []int64, workers int) int64 {
	if workers <= 1 {
		return sumSerial(xs)
	}

	chunkLen := (len(xs) + workers - 1) / workers // ceil
	partials := make([]int64, workers)

	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		start := i * chunkLen
		end := start + chunkLen
		if end > len(xs) {
			end = len(xs)
		}
		if start >= end {
			break
		}
		wg.Add(1)
		go func(idx int, chunk []int64) {
			defer wg.Done()
			partials[idx] = sumSerial(chunk)
		}(i, xs[start:end])
	}
	wg.Wait()

	var total int64
	for _, p := range partials {
		total += p
	}
	return total
}

// ---------------------------------------------------------------------------
// (b) Concurrent (GOMAXPROCS=1) — estrutura concorrente, execução serial.
//
// Forçamos GOMAXPROCS=1 dentro do benchmark para demonstrar que a decomposição
// em N Gs NÃO acelera quando há apenas 1 thread OS disponível. O resultado é
// tipicamente pior que SerialSum: mesmo trabalho + overhead de fan-out + WG.
//
// Esta é a prova empírica da distinção de Rob Pike: concorrência ≠ aceleração.
// ---------------------------------------------------------------------------

func BenchmarkConcurrentSum(b *testing.B) {
	xs := makeVector(vectorSize)

	// Salva e restaura GOMAXPROCS para não contaminar outros benchmarks.
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	for _, workers := range []int{1, 2, 4, 8, 16} {
		w := workers
		b.Run(fmt.Sprintf("workers=%d", w), func(b *testing.B) {
			b.ReportAllocs()
			var acc int64
			for b.Loop() {
				acc = concurrentSumWorkers(xs, w)
			}
			runtime.KeepAlive(acc)
		})
	}
}

// ---------------------------------------------------------------------------
// (c) Parallel (GOMAXPROCS default) — estrutura concorrente, execução real
// em múltiplos cores. Mostra o speedup de fato.
//
// Esperado: quase linear até workers ≈ NumCPU físico; plateau (ou leve piora)
// além disso devido a contenção de cache / HT lanes já saturadas.
// ---------------------------------------------------------------------------

func BenchmarkParallelSum(b *testing.B) {
	xs := makeVector(vectorSize)

	// NÃO mexe em GOMAXPROCS — usa o default (NumCPU).
	for _, workers := range []int{1, 2, 4, 8, 16} {
		w := workers
		b.Run(fmt.Sprintf("workers=%d", w), func(b *testing.B) {
			b.ReportAllocs()
			var acc int64
			for b.Loop() {
				acc = concurrentSumWorkers(xs, w)
			}
			runtime.KeepAlive(acc)
		})
	}
}

// ---------------------------------------------------------------------------
// Sanity test: as três versões devem produzir o mesmo resultado numérico.
// Não é um benchmark — é um guard contra regressões que "aceleram" quebrando
// a correção (ex: workers que perdem elementos no particionamento).
// ---------------------------------------------------------------------------

func TestAllVariantsAgree(t *testing.T) {
	xs := makeVector(vectorSize)
	serial := sumSerial(xs)

	for _, w := range []int{1, 2, 3, 4, 8, 13, 16} {
		got := concurrentSumWorkers(xs, w)
		if got != serial {
			t.Errorf("workers=%d: got %d, want %d (serial baseline)", w, got, serial)
		}
	}
}
