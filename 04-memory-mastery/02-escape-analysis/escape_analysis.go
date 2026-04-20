// Package escapeanalysis demonstra, por código executável e benchmarks, os 10
// padrões canônicos que levam (ou não) um valor ao heap em Go.
//
// Cada função "caseXXX" isola uma situação que o escape analysis trata de forma
// distinta. O arquivo de teste mede o custo em allocs/op.
//
// Para ver as decisões do compilador:
//
//	go build -gcflags="-m -m" ./...
//
// Para medir o custo:
//
//	go test -bench=. -benchmem -count=5
package escapeanalysis

import (
	"fmt"
	"io"
)

// ---------------------------------------------------------------------------
// Tipos compartilhados
// ---------------------------------------------------------------------------

// Point é um struct pequeno usado nos casos que comparam valor vs ponteiro.
type Point struct {
	X, Y int64
}

// BigFrame é propositalmente grande para disparar o threshold de stack frame.
// O compilador Go, por padrão, promove frames maiores que ~64 KB para heap.
type BigFrame struct {
	Data [1 << 16]byte // 64 KiB
}

// Stringer local para evitar dependência externa em casos de interface.
type stringer interface {
	String() string
}

// namedPoint satisfaz stringer para demonstrar boxing concreto → interface.
type namedPoint struct {
	Name string
	Pt   Point
}

func (n namedPoint) String() string { return n.Name }

// ---------------------------------------------------------------------------
// Caso 1 — Retorno de ponteiro para local → heap (escape)
// ---------------------------------------------------------------------------
//
// Saída esperada de `-gcflags="-m"`:
//   ./escape_analysis.go:XX:6: can inline caseReturnPointer
//   ./escape_analysis.go:XX:6: &Point{...} escapes to heap
//
// O endereço do literal precisa sobreviver ao retorno — classic escape.

//go:noinline
func caseReturnPointer() *Point {
	p := Point{X: 1, Y: 2}
	return &p
}

// ---------------------------------------------------------------------------
// Caso 2 — Armazenamento em variável package-level → heap
// ---------------------------------------------------------------------------
//
// Globais residem no BSS/heap. Qualquer ponteiro guardado neles escapa
// tipicamente com a anotação "leaking param: p".

var globalPointer *Point

//go:noinline
func caseStoreInGlobal(p *Point) {
	globalPointer = p
}

// Variante que gera a alocação internamente, para isolar o custo no benchmark.

//go:noinline
func caseStoreInGlobalAlloc() {
	globalPointer = &Point{X: 3, Y: 4}
}

// ---------------------------------------------------------------------------
// Caso 3 — Interface com valor concreto → boxing no heap
// ---------------------------------------------------------------------------
//
// interface{} tem header {typeptr, dataptr}. Para um valor que não cabe em
// uma word, o runtime precisa armazená-lo em algum lugar endereçável → heap.
//
// Saída esperada:
//   ./escape_analysis.go:XX: p escapes to heap
//   ./escape_analysis.go:XX: namedPoint{...} does not escape  (no caller)
//
// Dependendo da versão do Go e se o tipo cabe em uma word, pode haver
// otimização para tipos pequenos (ver src/runtime/iface.go convT*).

//go:noinline
func caseInterfaceBoxing() stringer {
	return namedPoint{Name: "origin", Pt: Point{}}
}

// ---------------------------------------------------------------------------
// Caso 4 — Closure capturando variável por referência → pode escapar
// ---------------------------------------------------------------------------
//
// Se a closure é invocada imediatamente e não escapa, o compilador consegue
// manter as variáveis na stack. Se a closure é retornada (ou enviada para
// channel/goroutine), as capturas vão ao heap.
//
// Esta função retorna a closure → garante escape.

//go:noinline
func caseClosureEscapes() func() int {
	count := 0
	return func() int {
		count++
		return count
	}
}

// Contra-exemplo: closure invocada in-place. Modernos compiladores Go
// conseguem manter "count" na stack aqui.

//go:noinline
func caseClosureLocal() int {
	count := 0
	fn := func() { count++ }
	fn()
	fn()
	return count
}

// ---------------------------------------------------------------------------
// Caso 5 — Slice com append de tamanho desconhecido em compile-time → heap
// ---------------------------------------------------------------------------
//
// `make([]T, n)` com n estático pequeno pode ficar na stack. Com n dinâmico
// (parâmetro) ou quando o append cresce além do cap inicial, o backing array
// vai ao heap.

//go:noinline
func caseSliceGrowsUnknown(n int) []int {
	s := make([]int, 0, 4)
	for i := 0; i < n; i++ {
		s = append(s, i)
	}
	return s
}

// ---------------------------------------------------------------------------
// Caso 6 — fmt.Fprintln / fmt.Sprintln com valor concreto → escape via interface{}
// ---------------------------------------------------------------------------
//
// fmt.* aceita ...any. Passar um Point concreto obriga o compilador a
// colocar o valor numa interface{}, com boxing correspondente → heap.
//
// Usamos io.Discard para não gerar I/O real no benchmark.

//go:noinline
func caseFmtBoxing(w io.Writer, p Point) {
	fmt.Fprintln(w, p)
}

// ---------------------------------------------------------------------------
// Caso 7 — Stack frame > threshold (~64 KB) → heap
// ---------------------------------------------------------------------------
//
// Mesmo sem ponteiros fugindo, objetos grandes demais para o frame ficam
// no heap. O threshold é definido em cmd/compile/internal/ir/cfg.go
// (MaxStackVarSize = 10 MB em releases recentes, mas o compilador ainda
// promove estruturas >64 KB em vários caminhos).

//go:noinline
func caseLargeStackFrame() byte {
	var frame BigFrame
	frame.Data[0] = 0xAB
	frame.Data[len(frame.Data)-1] = 0xCD
	return frame.Data[0] ^ frame.Data[len(frame.Data)-1]
}

// ---------------------------------------------------------------------------
// Caso 8 — Envio de ponteiro por channel → heap
// ---------------------------------------------------------------------------
//
// O receptor pode ser outra goroutine em outra stack. Qualquer ponteiro que
// atravesse channel tem lifetime além do frame de origem → escapa.

//go:noinline
func caseSendToChannel(ch chan<- *Point) {
	p := &Point{X: 7, Y: 8}
	ch <- p
}

// ---------------------------------------------------------------------------
// Caso 9 — Goroutine capturando variável local → escape
// ---------------------------------------------------------------------------
//
// A goroutine nova vive em outra stack. Qualquer variável capturada por ela
// precisa estar num espaço compartilhado → heap.

//go:noinline
func caseGoroutineCapture(done chan<- struct{}) {
	p := Point{X: 9, Y: 10}
	go func() {
		_ = p.X + p.Y
		done <- struct{}{}
	}()
}

// ---------------------------------------------------------------------------
// Caso 10 — Retorno como interface → boxing no heap
// ---------------------------------------------------------------------------
//
// Similar ao caso 3, mas demonstrando a variação: função que produz um valor
// concreto e o retorna com tipo interface. Muito comum em construtores
// "func New() error", "func New() io.Reader".

//go:noinline
func caseReturnAsInterface() stringer {
	return namedPoint{Name: "boxed", Pt: Point{X: 11, Y: 12}}
}

// ---------------------------------------------------------------------------
// Helpers para os benchmarks consumirem os retornos e não serem elididos.
// ---------------------------------------------------------------------------

// Sinks evitam que o compilador otimize chamadas "dead".
var (
	sinkPoint    *Point
	sinkStringer stringer
	sinkClosure  func() int
	sinkIntSlice []int
	sinkByte     byte
	sinkInt      int
)
