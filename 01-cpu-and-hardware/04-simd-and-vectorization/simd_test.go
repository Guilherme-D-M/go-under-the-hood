// Package simd demonstra que o compilador Go não auto-vetoriza
// loops aritméticos triviais. Inspecione com `go build -gcflags="-S"`
// e procure por ADDSS (escalar) — nunca VADDPS (vetor AVX).
package simd

import "testing"

const N = 1 << 16 // 64K floats × 4B = 256 KB (cabe em L2)

var (
	a = makeFloats(N, 1.5)
	b = makeFloats(N, 2.5)
	c = make([]float32, N)
)

func makeFloats(n int, base float32) []float32 {
	f := make([]float32, n)
	for i := range f {
		f[i] = base + float32(i)*0.001
	}
	return f
}

//go:noinline
func VectorAdd(dst, a, b []float32) {
	for i := range dst {
		dst[i] = a[i] + b[i]
	}
}

//go:noinline
func DotProduct(a, b []float32) float32 {
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

func BenchmarkVectorAdd(b *testing.B) {
	for b.Loop() {
		VectorAdd(c, a, globalB)
	}
}

func BenchmarkDotProduct(b *testing.B) {
	for b.Loop() {
		_ = DotProduct(a, globalB)
	}
}

// Evita confusão de nomes com `b *testing.B` no corpo do benchmark.
var globalB = b
