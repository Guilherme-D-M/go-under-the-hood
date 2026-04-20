// Package gcpacer demonstra o efeito do GC Pacer e, em particular, o
// mecanismo de GC assist: goroutines que alocam muito pagam overhead em
// forma de trabalho de marcação inline. O custo aparece como latência
// adicional por alocação.
//
// Uso:
//
//	go test -bench=. -benchmem -count=5
//	GODEBUG=gcpacertrace=1,gctrace=1 go test -bench=BenchmarkPacerAssist -run=^$ -count=1 2>&1
package gcpacer

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Workload
// ---------------------------------------------------------------------------
//
// allocChunk aloca um slice de 4 KiB (classe comum em serializers e decoders).
// Cada chamada gera lixo de curta duração — o coletor precisa acompanhar.
//
// Duas variantes do loop de alocação:
//
//   Fast: sem pause — o allocator rate fica muito acima do scan rate, o pacer
//         força o mutator a ajudar via assist. Latência/op aumenta.
//
//   Slow: pause curta entre alocações — mark workers de background dão conta
//         sem assist. Latência/op fica próxima do custo "puro" de make.

const (
	chunkBytes   = 4096
	chunksPerOp  = 16        // alocações por iteração do b.Loop()
	slowPause    = 500 * time.Nanosecond
)

var sinkChunk []byte

//go:noinline
func allocChunk() []byte {
	b := make([]byte, chunkBytes)
	b[0] = 1 // escrita real, impede zero-page optimization
	return b
}

// ---------------------------------------------------------------------------
// BenchmarkPacerAssist_Fast — aloca rápido, assist provavelmente ativo
// ---------------------------------------------------------------------------
//
// Observações esperadas:
//   - gcCycles/benchmark elevado (pacer dispara frequentemente)
//   - gcCPUpct moderado/alto (mark workers + assist)
//   - ns/op > baseline simples de make, pelo custo de assist

func BenchmarkPacerAssist_Fast(b *testing.B) {
	b.ReportAllocs()
	prev := debug.SetGCPercent(100)
	defer debug.SetGCPercent(prev)

	// Estabilizar.
	runtime.GC()
	runtime.GC()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	b.ResetTimer()
	for b.Loop() {
		for i := 0; i < chunksPerOp; i++ {
			sinkChunk = allocChunk()
		}
	}
	b.StopTimer()

	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.NumGC-before.NumGC), "gcCycles/benchmark")
	b.ReportMetric(after.GCCPUFraction*100, "gcCPUpct")
	b.ReportMetric(float64(after.PauseTotalNs-before.PauseTotalNs)/1e6, "stwMs/benchmark")
}

// ---------------------------------------------------------------------------
// BenchmarkPacerAssist_Slow — aloca devagar, assist raramente ativo
// ---------------------------------------------------------------------------
//
// Mesma quantidade de alocação por iteração, mas com pausa entre chunks.
// A pausa dá tempo aos background mark workers de acompanhar; o pacer não
// precisa onerar as goroutines do mutator.
//
// O custo absoluto da pausa é adicionado ao ns/op, então a comparação
// direta com Fast é menos útil que a razão gcCycles e gcCPUpct.

func BenchmarkPacerAssist_Slow(b *testing.B) {
	b.ReportAllocs()
	prev := debug.SetGCPercent(100)
	defer debug.SetGCPercent(prev)

	runtime.GC()
	runtime.GC()

	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	b.ResetTimer()
	for b.Loop() {
		for i := 0; i < chunksPerOp; i++ {
			sinkChunk = allocChunk()
			// Pause minúscula para simular I/O — cede CPU e espalha
			// alocação no tempo, permitindo aos mark workers convergirem.
			busySleep(slowPause)
		}
	}
	b.StopTimer()

	runtime.ReadMemStats(&after)
	b.ReportMetric(float64(after.NumGC-before.NumGC), "gcCycles/benchmark")
	b.ReportMetric(after.GCCPUFraction*100, "gcCPUpct")
	b.ReportMetric(float64(after.PauseTotalNs-before.PauseTotalNs)/1e6, "stwMs/benchmark")
}

// busySleep simula latência de I/O sem liberar a P (time.Sleep libera).
// Queremos que o pacer veja o mutator como "rodando devagar" em vez de
// "em blocked state", porque o comportamento de assist difere.
//
//go:noinline
func busySleep(d time.Duration) {
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		// spin
	}
}

// ---------------------------------------------------------------------------
// BenchmarkPacerAssist_NoGC — controle sem GC, isola custo de alocação pura
// ---------------------------------------------------------------------------
//
// Com GC off, não há mark workers nem assist. ns/op aqui ≈ custo raw de
// make + write. Serve de linha de base contra o qual medir o "overhead
// induzido por GC" nos dois testes acima.
//
// Caveat: heap cresce sem limite; o teste força runtime.GC() no teardown
// para não deixar centenas de MB residuais.

func BenchmarkPacerAssist_NoGC(b *testing.B) {
	b.ReportAllocs()
	prev := debug.SetGCPercent(-1)
	defer func() {
		debug.SetGCPercent(prev)
		runtime.GC()
	}()

	runtime.GC()

	b.ResetTimer()
	for b.Loop() {
		for i := 0; i < chunksPerOp; i++ {
			sinkChunk = allocChunk()
		}
	}
}
