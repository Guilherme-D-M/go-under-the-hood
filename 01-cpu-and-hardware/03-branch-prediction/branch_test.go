// Package branch demonstra o impacto do branch predictor da CPU e a
// otimização de conditional move (CMOV) emitida pelo compilador Go.
//
// O experimento clássico (Mysticial 2012) mostra que processar um array
// ordenado pode ser 2-3× mais rápido que um array aleatório. Em Go 1.24+
// sobre CPUs modernas, isso **não reproduz** para `if v>=128 { s+=v }` —
// porque o compilador emite CMOVQGE (conditional move) em vez de JMP.
// Para observar o efeito real do preditor, precisamos de um corpo de if
// complexo o suficiente para forçar um branch real.
package branch

import (
	"math/rand/v2"
	"sort"
	"testing"
)

const arraySize = 32768

var (
	unsorted = makeRandomArray()
	sorted   = makeSortedArray()
)

func makeRandomArray() []int32 {
	rng := rand.New(rand.NewPCG(42, 1337))
	a := make([]int32, arraySize)
	for i := range a {
		a[i] = rng.Int32N(256)
	}
	return a
}

func makeSortedArray() []int32 {
	a := append([]int32(nil), unsorted...)
	sort.Slice(a, func(i, j int) bool { return a[i] < a[j] })
	return a
}

// ---------------------------------------------------------------------------
// Versão 1: compilador emite CMOV — sorted ≈ unsorted
// ---------------------------------------------------------------------------

//go:noinline
func SumIfSimple(a []int32) int64 {
	var s int64
	for _, v := range a {
		if v >= 128 {
			s += int64(v)
		}
	}
	return s
}

// ---------------------------------------------------------------------------
// Versão 2: corpo complexo com chamada de função — força branch real
// ---------------------------------------------------------------------------

// expensiveTransform é marcada noinline para impedir que o compilador
// "inline" a chamada e transforme o loop inteiro em cmov.
//
//go:noinline
func expensiveTransform(v int32) int64 {
	x := int64(v)
	// Algum trabalho per-item — o compilador não pode fazer CMOV através
	// de uma chamada de função.
	return x*x + x*3 + 7
}

//go:noinline
func SumIfBranch(a []int32) int64 {
	var s int64
	for _, v := range a {
		if v >= 128 {
			s += expensiveTransform(v)
		}
	}
	return s
}

// ---------------------------------------------------------------------------
// Versão 3: branchless manual — aritmética de máscara
// ---------------------------------------------------------------------------

//go:noinline
func SumBranchless(a []int32) int64 {
	var s int64
	for _, v := range a {
		diff := int64(v) - 128
		mask := diff >> 63 // -1 se v < 128; 0 se v >= 128
		s += int64(v) &^ mask
	}
	return s
}

// ---------------------------------------------------------------------------
// Benchmarks
// ---------------------------------------------------------------------------

const repeats = 100

// Simple: deveria ser imune à ordem (compilador gera CMOV).
func BenchmarkSimpleUnsorted(b *testing.B) { runBench(b, SumIfSimple, unsorted) }
func BenchmarkSimpleSorted(b *testing.B)   { runBench(b, SumIfSimple, sorted) }

// Branch: força branch real. sorted deve ser mais rápido que unsorted.
func BenchmarkBranchUnsorted(b *testing.B) { runBench(b, SumIfBranch, unsorted) }
func BenchmarkBranchSorted(b *testing.B)   { runBench(b, SumIfBranch, sorted) }

// Branchless: imune a ambos (sem branch nenhum).
func BenchmarkBranchlessUnsorted(b *testing.B) { runBench(b, SumBranchless, unsorted) }
func BenchmarkBranchlessSorted(b *testing.B)   { runBench(b, SumBranchless, sorted) }

func runBench(b *testing.B, fn func([]int32) int64, data []int32) {
	b.SetBytes(int64(len(data)) * 4 * repeats)
	for b.Loop() {
		for r := 0; r < repeats; r++ {
			_ = fn(data)
		}
	}
}
