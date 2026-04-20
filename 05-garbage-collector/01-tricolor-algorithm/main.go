// Package main é o programa observacional do sub-experimento 01.
//
// Ele constrói repetidamente árvores de objetos (root → children → grandchildren),
// descarta-as, e força o GC a trabalhar. Rode com GODEBUG=gctrace=1 e observe
// os ciclos acontecendo no stderr.
//
// Uso:
//
//	GODEBUG=gctrace=1 go run .
//	GODEBUG=gctrace=1,gcpacertrace=1 go run .
//	GOGC=10 GODEBUG=gctrace=1 go run .
//	GOGC=off go run .
//
// Objetivo: ver — em tempo real — como o GC reage a pressão de alocação.
package main

import (
	"fmt"
	"os"
	"runtime"
	"time"
)

// ---------------------------------------------------------------------------
// Modelo — uma árvore de 3 níveis (root → children → grandchildren)
//
// A escolha de 3 níveis é pedagógica: reproduz o cenário típico de um handler
// de billing (request → entities → nested fields) com um grafo suficiente para
// o GC ter o que scanear.
// ---------------------------------------------------------------------------

type Grandchild struct {
	ID      int64
	Payload [64]byte // 64B — preenche ~1 cache line
}

type Child struct {
	ID          int64
	Grandchilds []*Grandchild
	Payload     [64]byte
}

type Root struct {
	ID       int64
	Children []*Child
	Payload  [64]byte
}

// newTree aloca uma árvore com nChildren filhos, cada um com nGrandchilds.
// Total de objetos = 1 + nChildren + nChildren*nGrandchilds.
//
// Com nChildren=10 e nGrandchilds=10 temos 111 objetos por árvore. Repetido
// em loop, gera pressão perceptível no GC com poucos megabytes de heap.
func newTree(id int64, nChildren, nGrandchilds int) *Root {
	root := &Root{ID: id}
	root.Children = make([]*Child, nChildren)
	for i := 0; i < nChildren; i++ {
		c := &Child{ID: int64(i)}
		c.Grandchilds = make([]*Grandchild, nGrandchilds)
		for j := 0; j < nGrandchilds; j++ {
			c.Grandchilds[j] = &Grandchild{ID: int64(j)}
		}
		root.Children[i] = c
	}
	return root
}

// ---------------------------------------------------------------------------
// Helpers de observação
// ---------------------------------------------------------------------------

func snapshotGC() (numGC uint32, heapAlloc uint64, pauseTotalNs uint64) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.NumGC, m.HeapAlloc, m.PauseTotalNs
}

func printSummary(label string, numGCBefore, numGCAfter uint32, pauseNsBefore, pauseNsAfter uint64, heapAllocAfter uint64, elapsed time.Duration) {
	gcCount := numGCAfter - numGCBefore
	pauseTotal := time.Duration(pauseNsAfter - pauseNsBefore)
	fmt.Fprintf(os.Stdout,
		"[%s] wall=%v  GC_cycles=%d  GC_pause_total=%v  HeapAlloc=%.2f MB\n",
		label, elapsed, gcCount, pauseTotal, float64(heapAllocAfter)/(1<<20),
	)
}

// ---------------------------------------------------------------------------
// Main — três fases observacionais
// ---------------------------------------------------------------------------

func main() {
	// Banner de uso — imprime no stderr para não atrapalhar leitura do trace.
	fmt.Fprintln(os.Stderr, "=== Módulo 05 · 01-tricolor-algorithm · programa observacional ===")
	fmt.Fprintln(os.Stderr, "Rode com: GODEBUG=gctrace=1 go run .")
	fmt.Fprintln(os.Stderr, "Veja: https://go.dev/doc/gc-guide")
	fmt.Fprintln(os.Stderr, "")

	// Estabilizar baseline antes de medir — pattern padrão para benchmarks GC.
	runtime.GC()
	runtime.GC()

	// ------------------------------------------------------------------
	// Fase 1 — carga leve: poucas árvores pequenas, heap estável.
	//
	// Esperado: 1-3 ciclos de GC, pausas curtas (< 1ms).
	// ------------------------------------------------------------------
	fmt.Fprintln(os.Stderr, "--- Fase 1: carga leve (100 árvores pequenas) ---")
	numGCBefore, _, pauseBefore := snapshotGC()
	start := time.Now()

	for i := 0; i < 100; i++ {
		tree := newTree(int64(i), 5, 5) // 31 objetos por árvore
		_ = tree                        // descarta imediatamente → lixo de curta vida
	}

	numGCAfter, heapAfter, pauseAfter := snapshotGC()
	printSummary("fase1", numGCBefore, numGCAfter, pauseBefore, pauseAfter, heapAfter, time.Since(start))

	// ------------------------------------------------------------------
	// Fase 2 — carga pesada: muitas árvores, maiores. Pressiona o Pacer.
	//
	// Esperado: dezenas de ciclos, pausas somadas visíveis, CPU-fraction
	// de GC em ~15-25%.
	// ------------------------------------------------------------------
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "--- Fase 2: carga pesada (10000 árvores grandes) ---")
	numGCBefore, _, pauseBefore = snapshotGC()
	start = time.Now()

	for i := 0; i < 10000; i++ {
		tree := newTree(int64(i), 10, 10) // 111 objetos por árvore
		// Usamos o retorno para impedir dead-code elimination
		if tree.ID < 0 {
			panic("unreachable")
		}
	}

	numGCAfter, heapAfter, pauseAfter = snapshotGC()
	printSummary("fase2", numGCBefore, numGCAfter, pauseBefore, pauseAfter, heapAfter, time.Since(start))

	// ------------------------------------------------------------------
	// Fase 3 — heap com live set grande retido (simula cache em memória).
	//
	// Aqui mantemos referência para 1000 árvores vivas simultaneamente —
	// o live set cresce. Com GOGC=100, o heap_target acompanha, então a
	// frequência de GC **diminui** mesmo alocando muito (porque o goal
	// escala com o live set).
	// ------------------------------------------------------------------
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "--- Fase 3: live set retido (1000 árvores simultâneas) ---")
	numGCBefore, _, pauseBefore = snapshotGC()
	start = time.Now()

	retained := make([]*Root, 1000)
	for i := 0; i < 1000; i++ {
		retained[i] = newTree(int64(i), 10, 10)
	}

	// Aloca mais lixo em cima do live set — o GC vai agora trabalhar
	// com um baseline maior, pausas proporcionalmente maiores em
	// absoluto, mas frequência menor.
	for i := 0; i < 5000; i++ {
		tree := newTree(int64(i), 10, 10)
		if tree.ID < 0 {
			panic("unreachable")
		}
	}

	numGCAfter, heapAfter, pauseAfter = snapshotGC()
	printSummary("fase3", numGCBefore, numGCAfter, pauseBefore, pauseAfter, heapAfter, time.Since(start))

	// KeepAlive para garantir que 'retained' não seja coletado antes desta linha
	// (embora nosso printf já dependa dele, é idiomático marcar).
	runtime.KeepAlive(retained)

	// ------------------------------------------------------------------
	// Nota final de como ler a saída
	// ------------------------------------------------------------------
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "=== Interpretação ===")
	fmt.Fprintln(os.Stderr, "Cada linha 'gc N @Xs Y%: ...' no stderr é um ciclo completo de GC.")
	fmt.Fprintln(os.Stderr, "  - 'X%' = fração de CPU gasta em GC desde início do programa")
	fmt.Fprintln(os.Stderr, "  - '0.012+0.91+0.021 ms clock' = STW_sweep + concurrent_mark + STW_mark (wall)")
	fmt.Fprintln(os.Stderr, "  - '12->13->7 MB' = heap_start → heap_end_mark → live_after_sweep")
	fmt.Fprintln(os.Stderr, "  - 'N MB goal' = target calculado pelo Pacer para o próximo ciclo")
	fmt.Fprintln(os.Stderr, "")
	fmt.Fprintln(os.Stderr, "Tente rodar com:")
	fmt.Fprintln(os.Stderr, "  GOGC=10   (mais frequente, menos memória, mais CPU)")
	fmt.Fprintln(os.Stderr, "  GOGC=500  (menos frequente, mais memória, menos CPU)")
	fmt.Fprintln(os.Stderr, "  GOGC=off  (GC desligado — heap cresce monotonicamente)")
}
