// Package stackgrowth isola empiricamente o mecanismo de crescimento de stack
// das goroutines: custo de prólogo sem morestack, amortização O(1) das chamadas
// de copystack quando a profundidade cresce, e o limite duro de 1 GB.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5
//
// Para o experimento destrutivo (crash intencional):
//
//	go test -run=TestMaxStack -count=1 -timeout=60s -v
package stackgrowth

import (
	"runtime/debug"
	"testing"
)

// ---------------------------------------------------------------------------
// Primitiva de recursão
// ---------------------------------------------------------------------------
//
// //go:noinline garante que o compilador não faça tail-call elimination nem
// inline da chamada — cada chamada tem um frame próprio, e portanto dispara
// o check de stackguard no prólogo (e eventualmente morestack).
//
// A assinatura retornando int + soma incremental evita que o compilador
// prove "esta recursão não faz nada" e elida o corpo inteiro.

//go:noinline
func recur(n int) int {
	if n == 0 {
		return 0
	}
	return 1 + recur(n-1)
}

// runInFreshGoroutine roda f numa goroutine recém-criada e espera o término.
//
// Por que numa goroutine nova? A goroutine que o testing framework usa para
// cada iteração do benchmark **já pode ter** stack grande de iterações
// anteriores (ela nunca encolhe fora de GC). Se rodássemos recur direto na
// goroutine do benchmark, só a primeira iteração mediria o crescimento; as
// seguintes rodariam numa stack já dimensionada.
//
// Spawnando uma goroutine nova garantimos que CADA iteração nasce com 2 KiB
// e dispara as chamadas de morestack/copystack que queremos medir.
func runInFreshGoroutine(depth int) int {
	done := make(chan int, 1)
	go func() {
		done <- recur(depth)
	}()
	return <-done
}

// ---------------------------------------------------------------------------
// 1. Shallow — baseline sem crescimento
// ---------------------------------------------------------------------------
//
// Profundidade 10: mesmo que cada frame tenha 64 B, cabe nos 2 KiB iniciais.
// Zero invocações de morestack. Mede o custo puro de prólogo + call + return
// em hot path — referência para comparar com os benchmarks profundos.

const shallowDepth = 10

func BenchmarkShallowCall(b *testing.B) {
	var s int
	for b.Loop() {
		s = runInFreshGoroutine(shallowDepth)
	}
	sinkInt = s
}

// ---------------------------------------------------------------------------
// 2. Deep — o crescimento em ação
// ---------------------------------------------------------------------------
//
// Faixas escolhidas para cobrir ordens de grandeza:
//
//   1_000    → stack final ~64 KB, ~5 copystacks
//  10_000    → stack final ~512 KB, ~8 copystacks
// 100_000    → stack final ~8 MB, ~12 copystacks
// 1_000_000  → stack final ~64 MB, ~15 copystacks (bem abaixo do 1 GB)
//
// Expectativa: ns/op cresce sublinear vs depth. Dividindo ns/op por depth,
// obtemos ns/frame; se a amortização O(1) funciona, esse valor fica
// aproximadamente constante (dentro de um fator ~2) entre as faixas.

func BenchmarkDeepCall(b *testing.B) {
	cases := []struct {
		name  string
		depth int
	}{
		{"1000", 1_000},
		{"10000", 10_000},
		{"100000", 100_000},
		{"1000000", 1_000_000},
	}
	for _, c := range cases {
		b.Run(c.name, func(b *testing.B) {
			var s int
			for b.Loop() {
				s = runInFreshGoroutine(c.depth)
			}
			sinkInt = s
			// Report ns/frame to make amortização visível sem pós-processamento.
			nsPerOp := float64(b.Elapsed().Nanoseconds()) / float64(b.N)
			b.ReportMetric(nsPerOp/float64(c.depth), "ns/frame")
		})
	}
}

// ---------------------------------------------------------------------------
// 3. TestMaxStack — o crash em 1 GB (DESTRUTIVO, opt-in)
// ---------------------------------------------------------------------------
//
// Este teste, se executado, ABORTARÁ O PROCESSO do binário de teste com:
//
//   runtime: goroutine stack exceeds 1000000000-byte limit
//   fatal error: stack overflow
//
// É o sintoma clássico de recursão não limitada. O objetivo didático é
// mostrar a mensagem real de erro — valor educativo alto, custo é que o
// teste crasha.
//
// Por isso, por padrão o teste chama t.Skip. Para reproduzir:
//
//   go test -run=TestMaxStack -count=1 -timeout=60s -v
//
// É normal que o "resultado" seja FAIL — o próprio crash é o sucesso do
// experimento.
//
// Implementação: uma função recursiva que aloca um buffer local de 1 KB por
// frame acelera o consumo (1 GB / 1 KB = ~1M frames, não ~20M como sem
// buffer). A variável `sink` dentro do frame impede o compilador de
// eliminar o buffer por não-uso.

//go:noinline
func recurWithFrame(n int) int {
	var buf [1024]byte
	buf[0] = byte(n)
	buf[len(buf)-1] = byte(n ^ 0xFF)
	if n == 0 {
		return int(buf[0])
	}
	// O uso do buffer após a recursão garante que o frame é mantido vivo
	// (SSA não consegue eliminar; o compilador mantém os 1024 B no frame).
	return int(buf[0]) ^ int(buf[len(buf)-1]) ^ recurWithFrame(n-1)
}

func TestMaxStack(t *testing.T) {
	t.Skip("destrutivo: o processo crasha com 'stack exceeds 1000000000-byte limit'. " +
		"Rode manualmente: go test -run=TestMaxStack -count=1 -timeout=60s -v")

	// Código unreachable sob Skip. Mantido para documentar a forma manual.
	// Limite default já é 1 GB; SetMaxStack aqui é só para explicitar.
	debug.SetMaxStack(1 << 30) // 1 GiB

	done := make(chan int, 1)
	go func() {
		// Vai crashar em ~1M frames (~1 GB).
		done <- recurWithFrame(2_000_000)
	}()
	<-done
}

// ---------------------------------------------------------------------------
// Sinks — evitam que o compilador elimine código por DCE.
// ---------------------------------------------------------------------------

var sinkInt int
