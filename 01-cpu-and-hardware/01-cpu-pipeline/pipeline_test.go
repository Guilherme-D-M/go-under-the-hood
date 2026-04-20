// Package pipeline demonstra Instruction-Level Parallelism (ILP):
// loops com múltiplos acumuladores independentes rodam mais rápido
// que loops com uma única cadeia de dependência, mesmo fazendo a
// mesma quantidade de trabalho.
package pipeline

import "testing"

// Dois tamanhos: um cabe em L1 (ILP é o gargalo), o outro não (banda de
// memória é o gargalo). Comparar os dois isola o efeito do ILP.
const (
	NSmall = 1 << 11 // 2K elementos × 8B = 16 KB (cabe em L1=32KB)
	NLarge = 1 << 20 // 1M elementos × 8B = 8 MB  (cabe em L3, não em L1/L2)
)

var (
	smallData = makeData(NSmall)
	largeData = makeData(NLarge)
)

func makeData(n int) []int64 {
	d := make([]int64, n)
	for i := range d {
		d[i] = int64(i)
	}
	return d
}

// Cadeia serial: cada iteração depende do resultado anterior.
//
//go:noinline
func SumSerial(a []int64) int64 {
	var s int64
	for _, v := range a {
		s += v
	}
	return s
}

// 2 acumuladores independentes.
//
//go:noinline
func SumILP2(a []int64) int64 {
	var s0, s1 int64
	i := 0
	for ; i+1 < len(a); i += 2 {
		s0 += a[i]
		s1 += a[i+1]
	}
	s := s0 + s1
	for ; i < len(a); i++ {
		s += a[i]
	}
	return s
}

// 4 acumuladores independentes.
//
//go:noinline
func SumILP4(a []int64) int64 {
	var s0, s1, s2, s3 int64
	i := 0
	for ; i+3 < len(a); i += 4 {
		s0 += a[i]
		s1 += a[i+1]
		s2 += a[i+2]
		s3 += a[i+3]
	}
	s := s0 + s1 + s2 + s3
	for ; i < len(a); i++ {
		s += a[i]
	}
	return s
}

// 8 acumuladores — geralmente satura as portas de execução.
//
//go:noinline
func SumILP8(a []int64) int64 {
	var s0, s1, s2, s3, s4, s5, s6, s7 int64
	i := 0
	for ; i+7 < len(a); i += 8 {
		s0 += a[i]
		s1 += a[i+1]
		s2 += a[i+2]
		s3 += a[i+3]
		s4 += a[i+4]
		s5 += a[i+5]
		s6 += a[i+6]
		s7 += a[i+7]
	}
	s := s0 + s1 + s2 + s3 + s4 + s5 + s6 + s7
	for ; i < len(a); i++ {
		s += a[i]
	}
	return s
}

// Small (in-L1): o gargalo é a dependência de dados (ILP real).
func BenchmarkSmallSerial(b *testing.B) { runSum(b, SumSerial, smallData) }
func BenchmarkSmallILP2(b *testing.B)   { runSum(b, SumILP2, smallData) }
func BenchmarkSmallILP4(b *testing.B)   { runSum(b, SumILP4, smallData) }
func BenchmarkSmallILP8(b *testing.B)   { runSum(b, SumILP8, smallData) }

// Large (in-L3): o gargalo passa a ser a banda de memória;
// o efeito do ILP fica limitado ao ganho extra por loads em voo.
func BenchmarkLargeSerial(b *testing.B) { runSum(b, SumSerial, largeData) }
func BenchmarkLargeILP2(b *testing.B)   { runSum(b, SumILP2, largeData) }
func BenchmarkLargeILP4(b *testing.B)   { runSum(b, SumILP4, largeData) }
func BenchmarkLargeILP8(b *testing.B)   { runSum(b, SumILP8, largeData) }

func runSum(b *testing.B, fn func([]int64) int64, d []int64) {
	b.SetBytes(int64(len(d)) * 8)
	for b.Loop() {
		_ = fn(d)
	}
}
