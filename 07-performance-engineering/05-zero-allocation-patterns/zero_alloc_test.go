// Package zeroalloc mede quatro gradientes de alocação:
//
//  1. Interface dispatch vs direct call (dispatch overhead + potencial boxing).
//  2. Retorno por valor vs retorno por ponteiro (escape forçado).
//  3. Slice reusado (via [:0]) vs slice novo por iteração.
//  4. Map com hint de tamanho vs map sem hint (rehash incremental).
//
// Use b.Loop() (Go 1.24+), b.ReportAllocs() e "sink" globais em todos.
package zeroalloc

import (
	"testing"
)

// ---------------------------------------------------------------------------
// Setup: tipo + interface para os primeiros dois benches
// ---------------------------------------------------------------------------

type processor interface {
	Process(x int) int
}

// concrete é o tipo com zero estado; Process é corpo trivial para maximizar
// a chance de inline quando chamado diretamente.
type concrete struct{}

func (concrete) Process(x int) int { return x*2 + 1 }

// ---------------------------------------------------------------------------
// Setup: struct pequena para value vs pointer return
// ---------------------------------------------------------------------------

// Small cabe em 16 bytes (2 × int64). O ABI amd64 retorna em até 2
// registradores valores desse tamanho → zero alloc quando por valor.
type Small struct {
	X, Y int64
}

// MakeByValue devolve a struct em registradores quando inlineada. Sem escape.
//
//go:noinline
func MakeByValue() Small { return Small{X: 1, Y: 2} }

// MakeByPointer força escape: o endereço retornado precisa sobreviver ao
// frame da função → heap.
//
//go:noinline
func MakeByPointer() *Small { return &Small{X: 1, Y: 2} }

// ---------------------------------------------------------------------------
// Sinks — globais, para evitar DCE em todos os benches
// ---------------------------------------------------------------------------

var (
	sinkInt      int
	sinkSmall    Small
	sinkSmallPtr *Small
	sinkIntSlice []int
	sinkMap      map[int]int
)

// ---------------------------------------------------------------------------
// 1) Direct call vs Interface call
// ---------------------------------------------------------------------------

// BenchmarkDirectCall: chamada concreta. Pode ser inlinada pelo compilador
// — o resultado pode ficar em registradores, com custo próximo a 0.
func BenchmarkDirectCall(b *testing.B) {
	b.ReportAllocs()
	c := concrete{}
	var out int
	for b.Loop() {
		out = c.Process(42)
	}
	sinkInt = out
}

// BenchmarkInterfaceCall: chamada via interface. Passa por itab + CALL
// indireto → não inlina. Esperado 2-5 ns/op a mais que DirectCall.
func BenchmarkInterfaceCall(b *testing.B) {
	b.ReportAllocs()
	var p processor = concrete{}
	var out int
	for b.Loop() {
		out = p.Process(42)
	}
	sinkInt = out
}

// ---------------------------------------------------------------------------
// 2) Return value vs return pointer
// ---------------------------------------------------------------------------

// BenchmarkReturnValue: zero alloc, valor em registradores.
func BenchmarkReturnValue(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		sinkSmall = MakeByValue()
	}
}

// BenchmarkReturnPointer: 1 alloc (16 B) porque o endereço do struct local
// escapa via return.
func BenchmarkReturnPointer(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		sinkSmallPtr = MakeByPointer()
	}
}

// ---------------------------------------------------------------------------
// 3) Slice fresh vs slice reusado
// ---------------------------------------------------------------------------

const sliceReuseIters = 100

// BenchmarkSliceFresh aloca um slice novo em cada iteração. Mesmo com o
// cap pré-definido, ainda é 1 alloc/op.
func BenchmarkSliceFresh(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		buf := make([]int, 0, sliceReuseIters)
		for i := 0; i < sliceReuseIters; i++ {
			buf = append(buf, i*2)
		}
		sinkIntSlice = buf
	}
}

// BenchmarkSliceReuse aloca uma vez (fora do loop) e faz Reset via [:0].
// Amortizado: 0 allocs/op.
func BenchmarkSliceReuse(b *testing.B) {
	b.ReportAllocs()
	buf := make([]int, 0, sliceReuseIters)
	for b.Loop() {
		buf = buf[:0]
		for i := 0; i < sliceReuseIters; i++ {
			buf = append(buf, i*2)
		}
		sinkIntSlice = buf
	}
}

// ---------------------------------------------------------------------------
// 4) Map grow (sem hint) vs Map presize
// ---------------------------------------------------------------------------

const mapTargetSize = 1000

// BenchmarkMapGrow: map começa com 1 bucket e cresce via rehash incremental.
// Múltiplas allocs de buckets conforme escala.
func BenchmarkMapGrow(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		m := map[int]int{}
		for i := 0; i < mapTargetSize; i++ {
			m[i] = i
		}
		sinkMap = m
	}
}

// BenchmarkMapPresize: aloca o array de buckets no tamanho-alvo de uma vez.
// Tipicamente 2-3× mais rápido e ~10× menos allocs.
func BenchmarkMapPresize(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		m := make(map[int]int, mapTargetSize)
		for i := 0; i < mapTargetSize; i++ {
			m[i] = i
		}
		sinkMap = m
	}
}
