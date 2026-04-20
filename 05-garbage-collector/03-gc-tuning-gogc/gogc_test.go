// Package gogctuning mede o impacto de GOGC no tempo de alocação e na
// frequência observada de ciclos de GC, usando debug.SetGCPercent para
// alterar o knob dentro do próprio benchmark.
//
// Uso:
//
//	go test -bench=. -benchmem -count=5
//	go test -bench=BenchmarkAllocationUnderGOGC/gogc=50 -benchmem -count=5
//	GODEBUG=gctrace=1 go test -bench=BenchmarkAllocationUnderGOGC -run=^$ -count=1
package gogctuning

import (
	"runtime"
	"runtime/debug"
	"testing"
)

// ---------------------------------------------------------------------------
// Workload — aloca 10 000 slices de 1 KiB por iteração.
//
// É intencionalmente simples: cada iteração gera ~10 MiB de lixo de curta vida,
// cenário típico de request handler em microsserviço. Queremos que o GC tenha
// trabalho para fazer em qualquer valor de GOGC, e que a fração de CPU em GC
// seja mensurável.
// ---------------------------------------------------------------------------

const (
	slicesPerIter = 10_000
	sliceBytes    = 1024
)

// sink impede dead-code elimination das allocs.
var sink []byte

//go:noinline
func allocateBatch() {
	last := sink
	for i := 0; i < slicesPerIter; i++ {
		buf := make([]byte, sliceBytes)
		// Escrever em um byte força materialização real (defeats zeroing skip).
		buf[0] = byte(i)
		last = buf
	}
	sink = last
}

// ---------------------------------------------------------------------------
// BenchmarkAllocationUnderGOGC — sub-benchmarks variando GOGC
//
// Cada sub-benchmark:
//   1. Guarda o GOGC atual.
//   2. Ajusta para o valor desejado via debug.SetGCPercent.
//   3. Estabiliza (runtime.GC() 2x) e lê NumGC de baseline.
//   4. Executa o loop b.Loop() com o workload.
//   5. Lê NumGC final, reporta gcCycles/op e heap live set final.
//   6. Restaura GOGC.
// ---------------------------------------------------------------------------

var gogcValues = []struct {
	name    string
	percent int
}{
	{"gogc=50", 50},
	{"gogc=100", 100},
	{"gogc=200", 200},
	{"gogc=off", -1},
}

func BenchmarkAllocationUnderGOGC(b *testing.B) {
	for _, tc := range gogcValues {
		b.Run(tc.name, func(b *testing.B) {
			runAllocBenchWithGOGC(b, tc.percent)
		})
	}
}

// runAllocBenchWithGOGC é o corpo de cada sub-benchmark. Extraído para função
// separada para evitar repetição e tornar a mecânica de setup/teardown
// explícita.
func runAllocBenchWithGOGC(b *testing.B, pct int) {
	b.ReportAllocs()

	// Salvar GOGC atual para restaurar no defer.
	previous := debug.SetGCPercent(pct)
	defer debug.SetGCPercent(previous)

	// Estabilizar baseline: dois GCs para garantir que qualquer lixo pendente
	// de benchmarks anteriores (ou do init) seja processado.
	runtime.GC()
	runtime.GC()

	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)

	b.ResetTimer()
	for b.Loop() {
		allocateBatch()
	}
	b.StopTimer()

	runtime.ReadMemStats(&msAfter)

	// b.N é o número de iterações (definido pelo testing framework via b.Loop()).
	// Não existe API pública estável pra obter o N "final" exato de b.Loop(),
	// mas b.N é atualizado pelo framework; para microbenchmarks com b.Loop()
	// ele tipicamente reflete o total rodado. Caveat documentado no README.
	iterations := int64(b.N)
	if iterations == 0 {
		iterations = 1
	}

	gcDelta := msAfter.NumGC - msBefore.NumGC
	liveBytes := msAfter.HeapAlloc

	b.ReportMetric(float64(gcDelta)/float64(iterations), "gcCycles/op")
	b.ReportMetric(float64(liveBytes)/(1<<20), "liveMB")
}

// ---------------------------------------------------------------------------
// BenchmarkAllocationBaseline — referência sem manipulação de GOGC
//
// Serve como controle: qualquer regressão visível aqui indica ruído de
// ambiente (CPU scaling, background tasks) mais do que efeito de GOGC.
// ---------------------------------------------------------------------------

func BenchmarkAllocationBaseline(b *testing.B) {
	b.ReportAllocs()
	runtime.GC()
	runtime.GC()

	var msBefore, msAfter runtime.MemStats
	runtime.ReadMemStats(&msBefore)

	b.ResetTimer()
	for b.Loop() {
		allocateBatch()
	}
	b.StopTimer()

	runtime.ReadMemStats(&msAfter)

	iterations := int64(b.N)
	if iterations == 0 {
		iterations = 1
	}

	b.ReportMetric(float64(msAfter.NumGC-msBefore.NumGC)/float64(iterations), "gcCycles/op")
	b.ReportMetric(float64(msAfter.HeapAlloc)/(1<<20), "liveMB")
}
