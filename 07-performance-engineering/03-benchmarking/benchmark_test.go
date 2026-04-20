// Package benchmarking contém benchmarks pedagógicos emparelhados demonstrando
// os três anti-padrões mais comuns em Go e seus fixes:
//
//   - slice grow sem prealoc  vs  make([]T, 0, N)
//   - s += "x"                vs  strings.Builder
//   - bytes.Buffer novo       vs  bytes.Buffer com Reset()
//
// Todos usam b.Loop() (Go 1.24+) e b.ReportAllocs(). O padrão "sink global"
// evita que o compilador elimine o corpo do loop via DCE (dead code elim).
package benchmarking

import (
	"bytes"
	"strings"
	"testing"
)

// Parâmetros dos benches — escolhidos para que o custo relativo seja
// dramaticamente visível, sem exagerar no tempo total.
const (
	sliceTargetLen    = 1000
	stringConcatIters = 1000
	bufWrites         = 200
)

// Variáveis "sink" globais. Atribuir a elas força o compilador a preservar
// o valor computado, prevenindo dead-code elimination do benchmark body.
var (
	sinkIntSlice []int
	sinkString   string
	sinkBytes    []byte
)

// ---------------------------------------------------------------------------
// Slice: grow sem prealloc vs com prealloc
// ---------------------------------------------------------------------------

// BenchmarkSliceAppendGrow cresce o slice em potências de 2. Para N=1000,
// são ~10 realocações (1→2→4→...→1024) + memcpy em cada.
func BenchmarkSliceAppendGrow(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var s []int
		for i := 0; i < sliceTargetLen; i++ {
			s = append(s, i)
		}
		sinkIntSlice = s
	}
}

// BenchmarkSliceAppendPrealloc usa make([]int, 0, N) e sofre 1 alocação
// única. Geralmente 3-10× mais rápido que Grow.
func BenchmarkSliceAppendPrealloc(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s := make([]int, 0, sliceTargetLen)
		for i := 0; i < sliceTargetLen; i++ {
			s = append(s, i)
		}
		sinkIntSlice = s
	}
}

// ---------------------------------------------------------------------------
// String: += (O(n²)) vs strings.Builder (O(n) amortizado)
// ---------------------------------------------------------------------------

// BenchmarkStringConcatOperator demonstra o anti-padrão clássico: strings são
// imutáveis, então cada `s += "x"` aloca novo buffer + memcpy. Custo O(n²)
// em bytes alocados. Em loops grandes, pode ser 100-500× mais lento que o
// equivalente com strings.Builder.
func BenchmarkStringConcatOperator(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var s string
		for i := 0; i < stringConcatIters; i++ {
			s += "abc"
		}
		sinkString = s
	}
}

// BenchmarkStringsBuilder usa strings.Builder — internamente mantém um
// []byte que cresce geometricamente. Com .Grow(n) antecipado, vira uma
// única alocação.
func BenchmarkStringsBuilder(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var bld strings.Builder
		bld.Grow(stringConcatIters * 3) // 3 bytes por iter; pré-aloca exato
		for i := 0; i < stringConcatIters; i++ {
			bld.WriteString("abc")
		}
		sinkString = bld.String()
	}
}

// BenchmarkStringsBuilderNoGrow — sem .Grow: o Builder ainda ganha do `+=`
// por ordens de magnitude, mas aloca mais vezes (growth geométrico). Útil
// para mostrar que .Grow é otimização marginal sobre um fix já enorme.
func BenchmarkStringsBuilderNoGrow(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var bld strings.Builder
		for i := 0; i < stringConcatIters; i++ {
			bld.WriteString("abc")
		}
		sinkString = bld.String()
	}
}

// ---------------------------------------------------------------------------
// bytes.Buffer: reuso com Reset() vs buffer fresh por iteração
// ---------------------------------------------------------------------------

// BenchmarkBytesBufferReuse usa Reset() para reaproveitar o backing array.
// Após a primeira iteração, o buffer está dimensionado; iterações
// subsequentes são zero-alloc amortizado.
func BenchmarkBytesBufferReuse(b *testing.B) {
	b.ReportAllocs()
	var buf bytes.Buffer
	for b.Loop() {
		buf.Reset()
		for i := 0; i < bufWrites; i++ {
			buf.WriteString("hello-world ")
		}
		sinkBytes = buf.Bytes()
	}
}

// BenchmarkBytesBufferFresh cria buffer novo a cada iteração. Passa por
// growth geométrico toda vez. 5-15× mais lento que o reuse.
func BenchmarkBytesBufferFresh(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		var buf bytes.Buffer
		for i := 0; i < bufWrites; i++ {
			buf.WriteString("hello-world ")
		}
		sinkBytes = buf.Bytes()
	}
}
