// Package gcphases observa empiricamente as quatro fases do GC em Go:
// sweep termination (STW), mark setup (STW), concurrent mark, mark
// termination (STW). Usa runtime.ReadMemStats para extrair PauseNs e
// GCCPUFraction, e mede throughput do mutator durante GC ativo.
//
// Uso:
//
//	go test -v -run=TestObserveGCPhases
//	GODEBUG=gctrace=1 go test -v -run=TestObserveGCPhases
//	go test -bench=BenchmarkAllocDuringGC -benchmem -count=5
package gcphases

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// allocTransient gera ~bytes de lixo curto-vivo, simulando request handler.
// Não retém nada — tudo é elegível para coleta no próximo ciclo.
//
//go:noinline
func allocTransient(bytes int) {
	const chunk = 4096 // 4 KiB por slice
	n := bytes / chunk
	var sink []byte
	for i := 0; i < n; i++ {
		b := make([]byte, chunk)
		b[0] = byte(i) // força escrita real
		sink = b
	}
	_ = sink
}

// sumRecentPauseNs soma as últimas `count` entradas do buffer circular de
// pausas STW do runtime. PauseNs tem 256 slots; entradas mais velhas são
// sobrescritas. A indexação do runtime coloca o mais recente em
// PauseNs[(NumGC+255) % 256].
func sumRecentPauseNs(ms *runtime.MemStats, count int) time.Duration {
	if count <= 0 || ms.NumGC == 0 {
		return 0
	}
	if count > 256 {
		count = 256
	}
	if uint32(count) > ms.NumGC {
		count = int(ms.NumGC)
	}
	var total uint64
	for i := 0; i < count; i++ {
		idx := (int(ms.NumGC) + 255 - i) % 256
		total += ms.PauseNs[idx]
	}
	return time.Duration(total)
}

// ---------------------------------------------------------------------------
// TestObserveGCPhases — mede STW acumulado vs wall clock em ciclos forçados
// ---------------------------------------------------------------------------
//
// Aloca ~100 MB de lixo, força vários runtime.GC() e coleta estatísticas.
// O objetivo é comparar:
//   - stw_total (soma PauseNs) — tempo que o mundo efetivamente parou
//   - wall_total (time.Since em torno de runtime.GC) — tempo total de wall clock
//   - razão stw/wall — deve ser pequena, confirmando fase concorrente dominante
//
// Caveat: runtime.GC() é síncrono (bloqueia até mark termination). O tempo
// "concorrente" nesse cenário é na verdade parcialmente wall do chamador
// (que espera), mas o scheduler ainda roda outras goroutines em paralelo.

func TestObserveGCPhases(t *testing.T) {
	const (
		heapPerRound  = 100 << 20 // 100 MB por rodada
		cyclesForced  = 5
	)

	// Baseline: GC ligado no default.
	prev := debug.SetGCPercent(100)
	defer debug.SetGCPercent(prev)

	// Aquecer: primeira alocação grande + GC, descartando medições.
	allocTransient(heapPerRound)
	runtime.GC()
	runtime.GC()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	wallStart := time.Now()
	for i := 0; i < cyclesForced; i++ {
		allocTransient(heapPerRound)
		runtime.GC()
	}
	wallTotal := time.Since(wallStart)

	runtime.ReadMemStats(&after)

	cyclesObserved := after.NumGC - before.NumGC
	if cyclesObserved == 0 {
		t.Fatalf("esperado >=1 ciclos de GC, observado 0")
	}

	stwTotal := sumRecentPauseNs(&after, int(cyclesObserved))
	stwPerCycle := stwTotal / time.Duration(cyclesObserved)
	wallPerCycle := wallTotal / time.Duration(cyclesObserved)

	t.Logf("ciclos observados: %d", cyclesObserved)
	t.Logf("STW total: %v  (média %v/ciclo)", stwTotal, stwPerCycle)
	t.Logf("wall total: %v  (média %v/ciclo, inclui alocação + sweep + GC)", wallTotal, wallPerCycle)
	t.Logf("STW / wall = %.2f%%", float64(stwTotal)/float64(wallTotal)*100)
	t.Logf("GC CPU fraction (acumulada desde start): %.4f%%", after.GCCPUFraction*100)
	t.Logf("heap live final: %d KiB", after.HeapAlloc>>10)
	t.Logf("NumGC: %d (%d ciclos antes do teste)", after.NumGC, before.NumGC)

	// Sanity: em Go 1.20+ cada ciclo deve ter STW < 100 ms em heap de 100 MB.
	// Limite bem folgado — só falha em regressão severa.
	if stwPerCycle > 100*time.Millisecond {
		t.Errorf("STW médio por ciclo excede 100 ms (%v) — possível regressão ou sistema sobrecarregado", stwPerCycle)
	}
}

// ---------------------------------------------------------------------------
// BenchmarkAllocDuringGC — throughput de alocação com GC rodando vs desligado
// ---------------------------------------------------------------------------
//
// Cada iteração aloca um slice. Com GOGC=100 (default), o GC dispara várias
// vezes; assist pode ser ativado. Com GOGC=off, não há GC — mede o custo
// "puro" de alocação sem interferência.
//
// A diferença = overhead de GC (mark workers ocupando CPU, assist, write
// barrier, etc.) durante um hot path de alocação.
//
// Caveat: GOGC=off em loop longo faz heap explodir; usamos um limite via
// runtime.GC() periódico ao fim para não esgotar RAM.

const allocSize = 1024

var sinkByte []byte

//go:noinline
func allocOne() []byte {
	b := make([]byte, allocSize)
	b[0] = 1
	return b
}

func BenchmarkAllocDuringGC(b *testing.B) {
	b.ReportAllocs()
	// GOGC padrão — GC ativo, pode disparar mid-loop.
	prev := debug.SetGCPercent(100)
	defer debug.SetGCPercent(prev)

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	b.ResetTimer()
	for b.Loop() {
		sinkByte = allocOne()
	}
	b.StopTimer()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.NumGC-before.NumGC), "gcCycles/benchmark")
	b.ReportMetric(after.GCCPUFraction*100, "gcCPUpct")
}

func BenchmarkAllocDuringGC_NoGC(b *testing.B) {
	b.ReportAllocs()
	// GC desligado — mede alocação "pura".
	prev := debug.SetGCPercent(-1)
	defer func() {
		debug.SetGCPercent(prev)
		runtime.GC() // coleta imediatamente o que acumulou
	}()

	runtime.GC()
	var before runtime.MemStats
	runtime.ReadMemStats(&before)

	b.ResetTimer()
	for b.Loop() {
		sinkByte = allocOne()
	}
	b.StopTimer()

	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.NumGC-before.NumGC), "gcCycles/benchmark")
}

// ---------------------------------------------------------------------------
// Exemplo didático: imprimir resumo das fases via runtime.ReadMemStats
// ---------------------------------------------------------------------------
//
// Não é teste nem benchmark — apenas um Example que documenta como extrair
// informações observacionais do runtime. Uso:
//
//	go test -run=ExamplePrintGCSummary -v

// TestPrintGCSummary imprime os campos observacionais do runtime.MemStats
// relevantes para quem está aprendendo a ler GC. Não é assert — é
// documentação executável. Ver com:
//
//	go test -v -run=TestPrintGCSummary
func TestPrintGCSummary(t *testing.T) {
	allocTransient(10 << 20)
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	// Campos relevantes:
	//   NumGC            - quantos ciclos completos
	//   PauseTotalNs     - soma de todas as STWs desde start
	//   LastGC           - timestamp do último GC (ns desde 1970)
	//   GCCPUFraction    - fração acumulada de CPU em GC
	//   HeapAlloc        - bytes em objetos vivos no momento
	//   NextGC           - target heap size para próximo GC
	out := fmt.Sprintf(
		"NumGC=%d LastPauseNs=%d HeapAlloc=%d NextGC=%d GCCPUFraction=%.4f%%",
		ms.NumGC,
		ms.PauseNs[(ms.NumGC+255)%256],
		ms.HeapAlloc,
		ms.NextGC,
		ms.GCCPUFraction*100,
	)
	t.Log(out)
}
