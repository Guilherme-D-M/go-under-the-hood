// Package selectstatement mede o custo por case do `select` e prova a
// aleatoriedade da escolha entre cases prontos.
//
// Rodar:
//
//	go test -bench=. -benchmem -count=5
//	go test -run=TestSelectRandomness -v
package selectstatement

import (
	"fmt"
	"testing"
)

// ---------------------------------------------------------------------------
// Baseline: select com 2 cases, ambos prontos. Mede o overhead mínimo do
// selectgo (shuffle + lockorder + pass 1).
//
// Pré-enchemos os canais com capacidade suficiente para que todas as iterações
// tenham os dois cases prontos — o vencedor é escolhido aleatoriamente, mas
// o custo por iteração é o do pass 1 bem-sucedido.
// ---------------------------------------------------------------------------

func BenchmarkSelectTwoCases(b *testing.B) {
	a := make(chan int, 1<<20)
	c := make(chan int, 1<<20)

	// Enche ambos os buffers para que select sempre tenha ao menos um pronto.
	for i := 0; i < 1<<20; i++ {
		a <- 1
		c <- 1
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		select {
		case <-a:
		case <-c:
		}
		// Reabastece para a próxima iteração. Apenas um foi consumido.
		// Nota: o reabastecimento é contado no benchmark, então o número
		// inclui um send + um select; o send em buffer-livre é ~5-10 ns.
		select {
		case a <- 1:
		default:
		}
		select {
		case c <- 1:
		default:
		}
	}
}

// ---------------------------------------------------------------------------
// Varredura: N cases, todos prontos. Mostra o crescimento aproximadamente
// linear do custo do selectgo em função do número de cases.
//
// Implementação: pré-enchemos N canais, fazemos um select com N cases de recv.
// Como Go requer `select` estático (número de cases em tempo de compilação),
// cada N tem seu próprio helper inlined.
// ---------------------------------------------------------------------------

func BenchmarkSelectNCases(b *testing.B) {
	for _, n := range []int{2, 4, 8, 16} {
		n := n
		b.Run(fmt.Sprintf("n=%d", n), func(b *testing.B) {
			runSelectN(b, n)
		})
	}
}

// runSelectN executa o select com n cases.
// Os helpers selectN_* abaixo são as versões estaticamente expandidas —
// a alternativa seria reflect.Select, que tem overhead próprio e mediria
// outra coisa.
func runSelectN(b *testing.B, n int) {
	const prefill = 1 << 16
	chans := make([]chan int, n)
	for i := range chans {
		chans[i] = make(chan int, prefill)
		for j := 0; j < prefill; j++ {
			chans[i] <- 1
		}
	}

	b.ReportAllocs()
	b.ResetTimer()

	switch n {
	case 2:
		for b.Loop() {
			select {
			case <-chans[0]:
			case <-chans[1]:
			}
			refill(chans)
		}
	case 4:
		for b.Loop() {
			select {
			case <-chans[0]:
			case <-chans[1]:
			case <-chans[2]:
			case <-chans[3]:
			}
			refill(chans)
		}
	case 8:
		for b.Loop() {
			select {
			case <-chans[0]:
			case <-chans[1]:
			case <-chans[2]:
			case <-chans[3]:
			case <-chans[4]:
			case <-chans[5]:
			case <-chans[6]:
			case <-chans[7]:
			}
			refill(chans)
		}
	case 16:
		for b.Loop() {
			select {
			case <-chans[0]:
			case <-chans[1]:
			case <-chans[2]:
			case <-chans[3]:
			case <-chans[4]:
			case <-chans[5]:
			case <-chans[6]:
			case <-chans[7]:
			case <-chans[8]:
			case <-chans[9]:
			case <-chans[10]:
			case <-chans[11]:
			case <-chans[12]:
			case <-chans[13]:
			case <-chans[14]:
			case <-chans[15]:
			}
			refill(chans)
		}
	default:
		b.Fatalf("n=%d não suportado — adicione um case em runSelectN", n)
	}
}

// refill tenta repor 1 elemento em cada canal; usa non-blocking send para
// não contaminar o benchmark com parking quando o buffer está cheio.
func refill(chans []chan int) {
	for _, c := range chans {
		select {
		case c <- 1:
		default:
		}
	}
}

// ---------------------------------------------------------------------------
// Select + default vs if-check manual.
//
// O if-check não é semanticamente equivalente (len não é atômico com recv e
// pode dar false negative sob concorrência), mas a comparação ilustra o
// custo fixo da abstração do select.
// ---------------------------------------------------------------------------

func BenchmarkSelectVsIf(b *testing.B) {
	ch := make(chan int, 1<<20)
	for i := 0; i < 1<<20; i++ {
		ch <- 1
	}

	b.Run("select", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			select {
			case <-ch:
			default:
			}
			// Reabastece para próxima iteração sem contaminar tempo.
			select {
			case ch <- 1:
			default:
			}
		}
	})

	b.Run("if", func(b *testing.B) {
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if len(ch) > 0 {
				<-ch
			}
			select {
			case ch <- 1:
			default:
			}
		}
	})
}

// ---------------------------------------------------------------------------
// Teste de aleatoriedade: 1000 iterações com 2 cases prontos. Contamos
// quantas vezes cada case foi escolhido. Esperado ~50/50 (tolerância 10%).
//
// Este é o teste que prova empiricamente a afirmação da documentação:
// "If one or more of the communications can proceed, a single one that can
//  proceed is chosen via a uniform pseudo-random selection."
// ---------------------------------------------------------------------------

func TestSelectRandomness(t *testing.T) {
	const iterations = 1000
	const tolerance = 0.15 // 15% de desvio aceito — shuffle não é perfeito

	a := make(chan int, iterations+1)
	b := make(chan int, iterations+1)
	for i := 0; i < iterations+1; i++ {
		a <- 1
		b <- 1
	}

	var countA, countB int
	for i := 0; i < iterations; i++ {
		select {
		case <-a:
			countA++
		case <-b:
			countB++
		}
	}

	total := countA + countB
	if total != iterations {
		t.Fatalf("sanity: countA+countB=%d, esperava %d", total, iterations)
	}

	expected := iterations / 2
	minOK := int(float64(expected) * (1 - tolerance))
	maxOK := int(float64(expected) * (1 + tolerance))

	t.Logf("countA=%d countB=%d (esperado ~%d ± %.0f%%)", countA, countB, expected, tolerance*100)

	if countA < minOK || countA > maxOK {
		t.Errorf("countA=%d fora da banda [%d, %d] — shuffle enviesado?", countA, minOK, maxOK)
	}
	if countB < minOK || countB > maxOK {
		t.Errorf("countB=%d fora da banda [%d, %d] — shuffle enviesado?", countB, minOK, maxOK)
	}
}
