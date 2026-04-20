//go:build racy

// Testes intencionalmente "errados" — guardados pela tag `racy` para que NÃO
// rodem no CI normal. Mesmo padrão do módulo 07-common-pitfalls.
//
// Rodar apenas com:
//
//	go test -race -tags=racy -v -run=TestDataRace
//
// Sob -race: o ThreadSanitizer reporta "DATA RACE" e força fail.
// Sem -race: o teste PASSA (ou imprime valor incorreto) — exemplo didático de
// por que `-race` é obrigatório em CI.
package memorymodel

import (
	"sync"
	"testing"
)

// TestDataRace_Counter — 4 Gs incrementando um int compartilhado sem mutex
// nem atomic. Resultado final é quase certamente != 4000, mas sem -race o
// teste "passa" (log apenas). Com -race, o detector reporta o acesso
// concorrente sem sincronização.
func TestDataRace_Counter(t *testing.T) {
	const goroutines = 4
	const iterations = 1000

	var counter int
	var wg sync.WaitGroup
	wg.Add(goroutines)

	for i := 0; i < goroutines; i++ {
		go func() {
			defer wg.Done()
			for j := 0; j < iterations; j++ {
				counter++ // RACE: read + modify + write sem sync
			}
		}()
	}
	wg.Wait()

	expected := goroutines * iterations
	t.Logf("counter=%d expected=%d diff=%d (sem -race, diff quase sempre > 0)",
		counter, expected, expected-counter)
	// Intencionalmente NÃO falha pelo valor — o ponto é que -race pega o UB
	// mesmo quando a execução "acerta" o total por acaso.
}

// TestDataRace_UnsyncFlag — padrão clássico de "busy-wait sem atomic".
// Writer seta a flag, reader roda em loop lendo. Sem atomic, o compilador
// pode hoistear o read para fora do loop (caching em registrador) e o reader
// nunca observa a mudança — loop infinito potencial.
//
// Na prática em x86-64 com Go 1.24, o compilador raramente hoisteia fora de
// loops com function calls (o runtime.Gosched impede). Mas o detector -race
// reporta o acesso concorrente sem HB, que é o bug formal.
func TestDataRace_UnsyncFlag(t *testing.T) {
	var flag bool
	done := make(chan struct{})

	go func() {
		for !flag { // RACE: read sem sync
			// Sem Gosched: compilador PODE otimizar o loop e nunca sair.
			// Com Gosched: escapa do hoisting via function call barrier.
			// Ainda assim, é UB formal.
		}
		close(done)
	}()

	// Dá tempo da G entrar no loop.
	// (Não dorme explicitamente para manter o teste determinístico sob -race:
	//  o detector registra o conflito na primeira troca de estado.)
	flag = true // RACE: write sem sync
	<-done
	t.Logf("flag observado como true eventualmente — mas UB formal ocorreu")
}
