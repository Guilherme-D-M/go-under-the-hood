//go:build racy

// Testes intencionalmente "errados" — guardados pela tag `racy` para que
// NÃO rodem no CI normal (evita falsa vermelhidão ou falso positivo de ok).
//
// Rodar apenas com:
//
//	go test -race -tags=racy -v -run=TestDataRace
//
// Sob -race: o ThreadSanitizer reporta "DATA RACE" no stderr.
// Sem -race: o teste PASSA mas imprime um valor final incorreto — exemplo
// didático de por que `-race` é obrigatório em CI.
package pitfalls

import (
	"sync"
	"testing"
)

// Pecado 2 — Data race clássico.
// 4 Gs incrementando um int compartilhado sem mutex/atomic. O resultado
// final é quase certamente != 4000, mas sem -race o teste "passa".
func TestDataRace_Proof(t *testing.T) {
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
	t.Logf("counter=%d expected=%d diff=%d", counter, expected, expected-counter)
	// Intencionalmente NÃO falha no valor — o teste "passa" sem -race.
	// Com -race, o próprio detector reporta "DATA RACE" e força fail.
}
