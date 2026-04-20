// Package stackvsheap mede o custo absoluto de alocação em três dimensões:
//
//  1. Stack vs heap para struct pequeno (32B): custo mínimo da diferença.
//  2. Stack vs heap para struct grande-mas-não-gigante (256B): custo do
//     zeroing proporcional ao tamanho em ambos os regimes.
//  3. Cadeia de chamadas profunda (5 níveis): custo composto e pressão
//     futura no GC — o cenário realista de um handler em billing.
//
// Verifique as decisões do compilador antes de confiar nos números:
//
//	go build -gcflags="-m" ./...
//
// Depois meça:
//
//	go test -bench=. -benchmem -count=5
package stackvsheap

import "testing"

// ---------------------------------------------------------------------------
// Tipos usados nos benchmarks
// ---------------------------------------------------------------------------

// widget tem 32 bytes (4 × int64) — cai na classe de tamanho 32, uma das
// mais frequentes em hot paths reais.
type widget struct {
	a, b, c, d int64
}

// bigWidget tem 256 bytes — classe 256. Grande o suficiente para que o
// custo de zeroing seja visível, pequeno o suficiente para ainda estar na
// fast path do mcache (não vai para mheap large-object).
type bigWidget struct {
	Data [32]int64 // 256 B
}

// ---------------------------------------------------------------------------
// 1. Stack-only vs heap-forced — o diferencial mínimo
// ---------------------------------------------------------------------------
//
// Ambas as funções fazem trabalho lógico idêntico. A única diferença está
// em onde o compilador coloca `w`:
//
//   makeWidgetStack retorna um int64 → w pode ficar no frame.
//   makeWidgetHeap  retorna &w       → w escapa → heap.
//
// Confirme com:
//   go build -gcflags="-m" ./... 2>&1 | grep -E "makeWidget(Stack|Heap)"
//
// Esperado:
//   makeWidgetHeap:  "moved to heap: w"
//   makeWidgetStack: nada (ou "inlining call to ..." — mas //go:noinline previne)

//go:noinline
func makeWidgetStack() int64 {
	w := widget{a: 1, b: 2, c: 3, d: 4}
	return w.a + w.b + w.c + w.d
}

//go:noinline
func makeWidgetHeap() *widget {
	w := widget{a: 1, b: 2, c: 3, d: 4}
	return &w
}

func BenchmarkStackOnly(b *testing.B) {
	b.ReportAllocs()
	var s int64
	for b.Loop() {
		s = makeWidgetStack()
	}
	sinkInt64 = s
}

func BenchmarkHeapForced(b *testing.B) {
	b.ReportAllocs()
	var p *widget
	for b.Loop() {
		p = makeWidgetHeap()
	}
	sinkWidget = p
}

// ---------------------------------------------------------------------------
// 2. Many fields (256B) — custo do zeroing
// ---------------------------------------------------------------------------
//
// Stack zera 256B a cada iteração (memclr local). Heap também zera, mas num
// span já warm da mcache. A diferença entre os dois revela o custo fixo do
// mallocgc fast path em cima do memclr comum.

//go:noinline
func makeBigWidgetStack() int64 {
	w := bigWidget{}
	w.Data[0] = 1
	w.Data[len(w.Data)-1] = 2
	return w.Data[0] + w.Data[len(w.Data)-1]
}

//go:noinline
func makeBigWidgetHeap() *bigWidget {
	w := bigWidget{}
	w.Data[0] = 1
	w.Data[len(w.Data)-1] = 2
	return &w
}

func BenchmarkStackManyFields(b *testing.B) {
	b.ReportAllocs()
	var s int64
	for b.Loop() {
		s = makeBigWidgetStack()
	}
	sinkInt64 = s
}

func BenchmarkHeapManyFields(b *testing.B) {
	b.ReportAllocs()
	var p *bigWidget
	for b.Loop() {
		p = makeBigWidgetHeap()
	}
	sinkBigWidget = p
}

// ---------------------------------------------------------------------------
// 3. Cadeia de chamadas profunda — pressão de GC composta
// ---------------------------------------------------------------------------
//
// Simula um handler com 5 etapas, cada uma criando seu struct local. Na
// versão stack, os 5 frames coexistem na stack da goroutine (160B total) e
// são liberados em cascata nos returns. Na versão heap, cada função
// contribui com UM objeto de 32B que vive pelo menos até o fim da operação.
//
// Resultado esperado:
//   - StackDeep: 0 allocs/op, ~baseline × 5 ns
//   - HeapDeep:  5 allocs/op, muito mais devagar que 5× o HeapForced
//     (porque o GC começa a rodar durante o benchmark)

//go:noinline
func stackStep1(n int64) int64 {
	w := widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w.a + w.b + w.c + w.d + stackStep2(n+1)
}

//go:noinline
func stackStep2(n int64) int64 {
	w := widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w.a + w.b + w.c + w.d + stackStep3(n+1)
}

//go:noinline
func stackStep3(n int64) int64 {
	w := widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w.a + w.b + w.c + w.d + stackStep4(n+1)
}

//go:noinline
func stackStep4(n int64) int64 {
	w := widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w.a + w.b + w.c + w.d + stackStep5(n+1)
}

//go:noinline
func stackStep5(n int64) int64 {
	w := widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w.a + w.b + w.c + w.d
}

//go:noinline
func heapStep1(n int64) *widget {
	w := &widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	// O uso do retorno de heapStep2 força o compilador a enxergar a cadeia
	// como real; o resultado numérico é acumulado em w.d.
	next := heapStep2(n + 1)
	w.d += next.a + next.b + next.c + next.d
	return w
}

//go:noinline
func heapStep2(n int64) *widget {
	w := &widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	next := heapStep3(n + 1)
	w.d += next.a + next.b + next.c + next.d
	return w
}

//go:noinline
func heapStep3(n int64) *widget {
	w := &widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	next := heapStep4(n + 1)
	w.d += next.a + next.b + next.c + next.d
	return w
}

//go:noinline
func heapStep4(n int64) *widget {
	w := &widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	next := heapStep5(n + 1)
	w.d += next.a + next.b + next.c + next.d
	return w
}

//go:noinline
func heapStep5(n int64) *widget {
	w := &widget{a: n, b: n + 1, c: n + 2, d: n + 3}
	return w
}

func BenchmarkStackDeep(b *testing.B) {
	b.ReportAllocs()
	var s int64
	for b.Loop() {
		s = stackStep1(1)
	}
	sinkInt64 = s
}

func BenchmarkHeapDeep(b *testing.B) {
	b.ReportAllocs()
	var p *widget
	for b.Loop() {
		p = heapStep1(1)
	}
	sinkWidget = p
}

// ---------------------------------------------------------------------------
// Sinks — prevenir DCE e manter os ponteiros "vivos" do ponto de vista do
// compilador. sinkWidget em especial garante que o widget heap não seja
// dead-stored.
// ---------------------------------------------------------------------------

var (
	sinkInt64     int64
	sinkWidget    *widget
	sinkBigWidget *bigWidget
)
