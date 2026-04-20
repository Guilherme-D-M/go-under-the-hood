package escapeanalysis

import (
	"io"
	"testing"
)

// ---------------------------------------------------------------------------
// Caso 1 — retorno de ponteiro para local
// Esperado: 1 allocs/op, 16 B/op (Point = 2 × int64 = 16B, classe 16)
// ---------------------------------------------------------------------------

func BenchmarkCaseReturnPointer(b *testing.B) {
	b.ReportAllocs()
	var p *Point
	for b.Loop() {
		p = caseReturnPointer()
	}
	sinkPoint = p
}

// ---------------------------------------------------------------------------
// Caso 2 — armazenar em variável global
// Esperado: 1 allocs/op, 16 B/op
// ---------------------------------------------------------------------------

func BenchmarkCaseStoreInGlobal(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		caseStoreInGlobalAlloc()
	}
}

// ---------------------------------------------------------------------------
// Caso 3 — boxing em interface
// Esperado: 1 allocs/op, >= sizeof(namedPoint) arredondado à próxima classe
// ---------------------------------------------------------------------------

func BenchmarkCaseInterfaceBoxing(b *testing.B) {
	b.ReportAllocs()
	var s stringer
	for b.Loop() {
		s = caseInterfaceBoxing()
	}
	sinkStringer = s
}

// ---------------------------------------------------------------------------
// Caso 4 — closure retornada
// Esperado: 1-2 allocs/op (struct da closure + possivelmente var capturada)
// ---------------------------------------------------------------------------

func BenchmarkCaseClosureEscapes(b *testing.B) {
	b.ReportAllocs()
	var f func() int
	for b.Loop() {
		f = caseClosureEscapes()
	}
	sinkClosure = f
}

// Contra-exemplo: closure local, esperado 0 allocs/op
func BenchmarkCaseClosureLocal(b *testing.B) {
	b.ReportAllocs()
	var n int
	for b.Loop() {
		n = caseClosureLocal()
	}
	sinkInt = n
}

// ---------------------------------------------------------------------------
// Caso 5 — slice crescendo além do cap inicial
// Esperado: >=1 allocs/op (re-alocação do backing quando cap=4 estoura)
// ---------------------------------------------------------------------------

func BenchmarkCaseSliceGrowsUnknown(b *testing.B) {
	b.ReportAllocs()
	var s []int
	for b.Loop() {
		s = caseSliceGrowsUnknown(32)
	}
	sinkIntSlice = s
}

// ---------------------------------------------------------------------------
// Caso 6 — fmt.Fprintln com valor concreto
// Esperado: >=1 allocs/op (boxing de Point em interface{})
// ---------------------------------------------------------------------------

func BenchmarkCaseFmtBoxing(b *testing.B) {
	b.ReportAllocs()
	p := Point{X: 1, Y: 2}
	for b.Loop() {
		caseFmtBoxing(io.Discard, p)
	}
}

// ---------------------------------------------------------------------------
// Caso 7 — frame grande
// Esperado: 1 allocs/op, 65536 B/op
// ---------------------------------------------------------------------------

func BenchmarkCaseLargeStackFrame(b *testing.B) {
	b.ReportAllocs()
	var r byte
	for b.Loop() {
		r = caseLargeStackFrame()
	}
	sinkByte = r
}

// ---------------------------------------------------------------------------
// Caso 8 — enviar ponteiro por channel
// Esperado: 1 allocs/op, 16 B/op
// ---------------------------------------------------------------------------

func BenchmarkCaseSendToChannel(b *testing.B) {
	b.ReportAllocs()
	ch := make(chan *Point, 1)
	var p *Point
	for b.Loop() {
		caseSendToChannel(ch)
		p = <-ch
	}
	sinkPoint = p
}

// ---------------------------------------------------------------------------
// Caso 9 — goroutine capturando
// Esperado: >=1 allocs/op (runtime.newproc + capture)
// ---------------------------------------------------------------------------

func BenchmarkCaseGoroutineCapture(b *testing.B) {
	b.ReportAllocs()
	done := make(chan struct{}, 1)
	for b.Loop() {
		caseGoroutineCapture(done)
		<-done
	}
}

// ---------------------------------------------------------------------------
// Caso 10 — retorno como interface
// Esperado: 1 allocs/op (boxing)
// ---------------------------------------------------------------------------

func BenchmarkCaseReturnAsInterface(b *testing.B) {
	b.ReportAllocs()
	var s stringer
	for b.Loop() {
		s = caseReturnAsInterface()
	}
	sinkStringer = s
}

// ---------------------------------------------------------------------------
// Baseline — função sem escape algum, para servir de referência de "0 allocs"
// ---------------------------------------------------------------------------

//go:noinline
func baselineNoEscape() Point {
	return Point{X: 42, Y: 42}
}

// sinkPointValue é um Point por valor — atribuir a ele não causa escape do
// loop local, apenas garante que o retorno de baselineNoEscape não seja
// eliminado pelo compilador.
var sinkPointValue Point

func BenchmarkBaselineNoEscape(b *testing.B) {
	b.ReportAllocs()
	var p Point
	for b.Loop() {
		p = baselineNoEscape()
	}
	sinkPointValue = p
}
