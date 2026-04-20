// Package ballast compara três estratégias de pressão de GC:
//
//  1. sem ballast, sem memory limit (default)
//  2. com ballast pré-alocado (hack Twitch 2019)
//  3. com GOMEMLIMIT via debug.SetMemoryLimit (Go 1.19+)
//
// Uso:
//
//	go test -bench=. -benchmem -count=5
//	GODEBUG=gctrace=1 go test -bench=BenchmarkWithBallast -run=^$ -count=1
package ballast

import (
	"math"
	"runtime"
	"runtime/debug"
	"testing"
)

// ---------------------------------------------------------------------------
// Workload — aloca um "request handler" sintético por iteração:
//
//   - 500 slices de 512B de payload
//   - 1 mapa de 200 entradas com string keys
//
// Cada iteração produz ~500 KiB de lixo. Iteração é curta o suficiente para
// b.Loop() rodar milhares de vezes, gerando pressão de GC mensurável em
// qualquer uma das três configurações.
// ---------------------------------------------------------------------------

const (
	bufCount  = 500
	bufSize   = 512
	mapSize   = 200
	keyPrefix = "billing-key-"
)

var (
	sinkBufs []*[bufSize]byte
	sinkMap  map[string]int
)

//go:noinline
func doWork() {
	bufs := make([]*[bufSize]byte, bufCount)
	for i := 0; i < bufCount; i++ {
		b := new([bufSize]byte)
		b[0] = byte(i)
		bufs[i] = b
	}
	m := make(map[string]int, mapSize)
	for i := 0; i < mapSize; i++ {
		// string key é intencionalmente pequena + alocada por iter → churn.
		k := keyPrefix + string(rune('A'+(i%26)))
		m[k] = i
	}
	sinkBufs = bufs
	sinkMap = m
}

// ---------------------------------------------------------------------------
// ballastGlobal — simula o pattern Twitch.
//
// Variável global para garantir que o compilador + runtime mantenham o
// backing array vivo. 100 MiB é pequeno — em produção seria vários GiB, mas
// aqui priorizamos tempo de benchmark.
// ---------------------------------------------------------------------------

const ballastBytes = 100 << 20 // 100 MiB

var ballastGlobal []byte

// ---------------------------------------------------------------------------
// helpers de setup/teardown
// ---------------------------------------------------------------------------

func stabilize() {
	// Dois GCs sequenciais: o primeiro coleta grosso, o segundo limpa o que
	// ficou pendente (finalizers, lazy sweep). Padrão comum em benchmarks
	// que precisam de baseline de MemStats estável.
	runtime.GC()
	runtime.GC()
}

func readNumGC() uint32 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.NumGC
}

// runBench é o corpo comum dos três benchmarks. Extraído para deixar o setup
// específico de cada variante aparente em cada função pública.
func runBench(b *testing.B) {
	b.ReportAllocs()
	stabilize()

	numGCBefore := readNumGC()

	b.ResetTimer()
	for b.Loop() {
		doWork()
	}
	b.StopTimer()

	numGCAfter := readNumGC()

	iterations := int64(b.N)
	if iterations == 0 {
		iterations = 1
	}

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)

	b.ReportMetric(float64(numGCAfter-numGCBefore)/float64(iterations), "numGC/op")
	b.ReportMetric(float64(ms.HeapAlloc)/(1<<20), "liveMB")
}

// ---------------------------------------------------------------------------
// BenchmarkWithoutBallast — baseline, sem nenhum tuning.
// ---------------------------------------------------------------------------

func BenchmarkWithoutBallast(b *testing.B) {
	// Garantir que não há ballast residual de outro sub-benchmark.
	ballastGlobal = nil
	// GOMEMLIMIT virtualmente infinito.
	prev := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(prev)

	runBench(b)
}

// ---------------------------------------------------------------------------
// BenchmarkWithBallast — aloca ballast de 100 MiB antes de medir.
//
// Esperado: menos ciclos de GC por iteração, porque o live set aparente
// está inflado e o heap_target escala junto.
// ---------------------------------------------------------------------------

func BenchmarkWithBallast(b *testing.B) {
	// Alocar ballast fora do b.Loop() — não queremos contar essa alocação
	// como custo da iteração.
	ballastGlobal = make([]byte, ballastBytes)
	// Tocar uma página em cada MiB para forçar residência — evita que o kernel
	// faça cow lazy e o ballast não tenha efeito real no live set contabilizado.
	for i := 0; i < ballastBytes; i += 4096 {
		ballastGlobal[i] = 1
	}
	defer func() { ballastGlobal = nil }()

	prev := debug.SetMemoryLimit(math.MaxInt64)
	defer debug.SetMemoryLimit(prev)

	runBench(b)
}

// ---------------------------------------------------------------------------
// BenchmarkWithMemoryLimit — sem ballast, com GOMEMLIMIT de 200 MiB.
//
// O efeito é parecido com ballast: o Pacer toma o min entre GOGC target e
// GOMEMLIMIT, mas aqui não estamos "inchando" live set — estamos dizendo
// "use até 200 MiB como soft cap".
//
// Nota: 200 MiB é generoso para o workload pequeno; se fosse justo demais,
// teríamos thrashing (ver README).
// ---------------------------------------------------------------------------

func BenchmarkWithMemoryLimit(b *testing.B) {
	ballastGlobal = nil
	const softLimit = 200 << 20 // 200 MiB

	prev := debug.SetMemoryLimit(softLimit)
	defer debug.SetMemoryLimit(prev)

	runBench(b)
}
