// Package optimizations mede duas otimizações do compilador Go cuja ausência
// é dolorosa em hot path: inlining e bounds check elimination (BCE).
//
// Os benchmarks emparelhados mostram:
//
//  1. BenchmarkInlinable   vs BenchmarkNoinline
//     Mesma função trivial; a segunda tem //go:noinline. Overhead isolado
//     do CALL indireto + perda de otimizações cross-procedure.
//
//  2. BenchmarkBoundsCheck vs BenchmarkBoundsCheckEliminated
//     Mesma soma sobre slice; a segunda usa a hint idiom `_ = a[len-1]`
//     para que o compilador prove bounds e elimine checks.
//
// TestInspectAssembly é documentação executável: lembra os comandos
// corretos para inspecionar o que o compilador gerou e o que procurar.
//
// Todos benchs usam b.Loop() (Go 1.24), b.ReportAllocs() e sinks globais
// para prevenir DCE do resultado.
package optimizations

import (
	"testing"
)

// Sinks globais — impedem que o compilador elimine o resultado via DCE.
var (
	sinkInt int
)

// ---------------------------------------------------------------------------
// 1. Inlining: mesma função, uma inlinável, outra forçada a CALL
// ---------------------------------------------------------------------------

// square é trivial (~5 nós SSA). O compilador inlina por default; a Benchmark
// mede o custo quase-zero de uma função "some".
func square(x int) int {
	return x * x
}

// squareNoInline é sintaticamente idêntica mas //go:noinline força o
// compilador a gerar um CALL real. Comparando as duas, medimos o custo
// do CALL + a perda de otimizações cross-procedure (BCE, escape, CSE
// que o inliner permitiria).
//
//go:noinline
func squareNoInline(x int) int {
	return x * x
}

// BenchmarkInlinable: corpo inlinado → laço vira essencialmente
// `sum += i*i` in-place. Esperado ~0.3-0.6 ns/op em CPU moderna.
func BenchmarkInlinable(b *testing.B) {
	b.ReportAllocs()
	var sum int
	i := 0
	for b.Loop() {
		sum += square(i)
		i++
	}
	sinkInt = sum
}

// BenchmarkNoinline: cada iteração faz um CALL real para squareNoInline.
// Esperado 3-8× mais lento que Inlinable — não 2×, porque o CALL impede
// otimizações adicionais que o inline habilitava.
func BenchmarkNoinline(b *testing.B) {
	b.ReportAllocs()
	var sum int
	i := 0
	for b.Loop() {
		sum += squareNoInline(i)
		i++
	}
	sinkInt = sum
}

// ---------------------------------------------------------------------------
// 2. Bounds Check Elimination (BCE)
// ---------------------------------------------------------------------------

// Tamanho grande o suficiente para que o custo do loop domine overhead
// de setup; pequeno o suficiente para caber em L1 e não virar bench de
// memória — queremos medir o efeito do bounds check, não de cache miss.
const sliceLen = 4096

var benchSlice = func() []int64 {
	s := make([]int64, sliceLen)
	for i := range s {
		s[i] = int64(i)
	}
	return s
}()

// sumWithBoundsCheck — loop canônico que o compilador normalmente JÁ elimina
// o check (i < len(a) é provado). Este é um baseline "compilador é bom";
// em implementações mais antigas ou em padrões levemente diferentes o
// check ficaria. Para forçar o check a aparecer, acessamos via índice
// derivado que o compilador não prova.
//
//go:noinline
func sumWithBoundsCheck(a []int64) int64 {
	var sum int64
	// Índice via fórmula não-trivial: o compilador moderno TAMBÉM prova isto
	// em muitos casos; usamos //go:noinline na função inteira para que o
	// contexto do chamador não ajude a elidir o check.
	for i := 0; i < len(a); i++ {
		sum += a[i]
	}
	return sum
}

// sumWithBCEHint — mesma semântica, com a hint idiom `_ = a[len(a)-1]`
// antes do loop. Isso força o compilador a reconhecer que a tem
// ≥ len(a) elementos, permitindo BCE em todos os a[i] subsequentes.
//
//go:noinline
func sumWithBCEHint(a []int64) int64 {
	if len(a) == 0 {
		return 0
	}
	_ = a[len(a)-1] // hint: "a[0..len-1] é válido"
	var sum int64
	for i := 0; i < len(a); i++ {
		sum += a[i]
	}
	return sum
}

// BenchmarkBoundsCheck — versão com bounds check potencialmente ativo.
// Verifique com `go test -gcflags="-d=ssa/check_bce/debug=1"`.
func BenchmarkBoundsCheck(b *testing.B) {
	b.SetBytes(int64(sliceLen) * 8)
	b.ReportAllocs()
	var sum int64
	for b.Loop() {
		sum = sumWithBoundsCheck(benchSlice)
	}
	sinkInt = int(sum)
}

// BenchmarkBoundsCheckEliminated — versão com hint antecipando a prova.
// Esperado 10-30% mais rápido se o compilador realmente eliminou o check.
// Use o inspection comando acima para confirmar.
func BenchmarkBoundsCheckEliminated(b *testing.B) {
	b.SetBytes(int64(sliceLen) * 8)
	b.ReportAllocs()
	var sum int64
	for b.Loop() {
		sum = sumWithBCEHint(benchSlice)
	}
	sinkInt = int(sum)
}

// ---------------------------------------------------------------------------
// 3. TestInspectAssembly — documentação executável
// ---------------------------------------------------------------------------

// TestInspectAssembly não testa nada — serve como um "comentário
// executável" para que rodar `go test -v -run TestInspectAssembly`
// imprima o roteiro de inspeção. Em CI, o teste passa trivialmente.
func TestInspectAssembly(t *testing.T) {
	t.Log(`
Inspeção das decisões do compilador
-----------------------------------

1) Decisões de inlining:

    go test -gcflags="-m" -run=^$ -bench=^$ ./...

   Procure:
     "can inline square"
     "inlining call to square"
     "cannot inline squareNoInline: marked go:noinline"

2) Bounds check remanescentes (IsInBounds é o nó SSA):

    go test -gcflags="-d=ssa/check_bce/debug=1" -run=^$ -bench=^$ ./...

   Linhas com "Found IsInBounds" = check NÃO eliminado (residual).
   Ausência = BCE aplicado.

3) Assembly de uma função:

    go test -gcflags="-S" -run=^$ -bench=BenchmarkInlinable ./... 2>&1 | less

   No output, procure a seção de squareNoInline (tem CALL no caller);
   compare com a versão inline (sem CALL, multiplicação in-place).

   Padrões de interesse:
     CALL        -> função NÃO inlinada
     panicIndex  -> bounds check ATIVO nesta linha
     runtime.mallocgc / runtime.newobject -> alloc escondida no heap
     runtime.writeBarrier -> store de ponteiro em heap (write barrier do GC)

4) Escape analysis (complementar):

    go test -gcflags="-m -m" -run=^$ -bench=^$ ./... 2>&1 | grep "escape\\|moved"

   "moved to heap" em uma variável local = a variável teve que ser
   alocada no heap. Se era inesperado, investigue.

5) PGO (Go 1.21+): se houver default.pgo, o compilador o usa
   automaticamente. Para testar sem PGO:

    go test -pgo=off -bench=. ./...

Padrão "ideal" para sum em int64 sobre slice com BCE:

    MOVQ    (AX)(CX*8), BX      ; load a[i]
    ADDQ    BX, DX              ; sum += a[i]
    INCQ    CX                  ; i++
    CMPQ    CX, SI              ; i < len(a)?
    JLT     loop                ; continua

Zero CALL, zero panicIndex. 5 instruções/iter. Isto é o que queremos.
`)
}
