// Package pooling mede o ganho de sync.Pool em duas situações canônicas:
//
//  1. Pool de *bytes.Buffer para encoding / serialização.
//  2. Pool de *[]byte para scratch buffers em parsing.
//
// Todos os benches usam b.RunParallel: sync.Pool só mostra seu valor real
// sob concorrência, porque sua arquitetura per-P evita contention em
// runtime.mallocgc — vantagem invisível em loops single-threaded.
//
// Padrão de sink: em b.RunParallel, usamos variáveis locais à goroutine
// (pb) e ocasionalmente gravamos em um sink global para evitar DCE.
package pooling

import (
	"bytes"
	"sync"
	"testing"
)

// ---------------------------------------------------------------------------
// Setup: pools + sinks
// ---------------------------------------------------------------------------

const (
	bufferWrites = 20
	sliceTarget  = 1024
)

var (
	bufferPool = sync.Pool{
		New: func() any { return new(bytes.Buffer) },
	}

	// Importante: *[]byte, não []byte. Guardar um ponteiro evita o boxing
	// do slice header (3 words) em interface{}, que em algumas versões do
	// runtime consome uma alocação extra.
	sliceBytePool = sync.Pool{
		New: func() any {
			b := make([]byte, 0, sliceTarget)
			return &b
		},
	}

	// Sinks globais para previnir DCE quando o compilador tentar remover
	// os corpos dos loops paralelos.
	sinkByte byte
)

// ---------------------------------------------------------------------------
// 1) bytes.Buffer com vs sem pool
// ---------------------------------------------------------------------------

// BenchmarkBufferWithPool reutiliza *bytes.Buffer vindo do pool.
// Após warmup, 0 allocs/op; overhead de Get/Put + Reset.
func BenchmarkBufferWithPool(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		var tally byte
		for pb.Next() {
			buf := bufferPool.Get().(*bytes.Buffer)
			buf.Reset()
			buf.WriteString("hello")
			for i := 0; i < bufferWrites; i++ {
				buf.WriteString(" world")
			}
			// "consome" o buffer para impedir DCE do loop
			if data := buf.Bytes(); len(data) > 0 {
				tally ^= data[0]
			}
			bufferPool.Put(buf)
		}
		// Evita DCE da var local: escreve no sink global ao fim do PB.
		sinkByte ^= tally
	})
}

// BenchmarkBufferWithoutPool aloca um Buffer novo por iteração.
// Cada iteração paga o growth geométrico do bytes.Buffer interno.
func BenchmarkBufferWithoutPool(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		var tally byte
		for pb.Next() {
			buf := new(bytes.Buffer)
			buf.WriteString("hello")
			for i := 0; i < bufferWrites; i++ {
				buf.WriteString(" world")
			}
			if data := buf.Bytes(); len(data) > 0 {
				tally ^= data[0]
			}
		}
		sinkByte ^= tally
	})
}

// ---------------------------------------------------------------------------
// 2) []byte com vs sem pool
// ---------------------------------------------------------------------------

// BenchmarkByteSliceWithPool demonstra o padrão *[]byte no pool. O backing
// array é preservado entre iterações; só zera o cursor com [:0].
func BenchmarkByteSliceWithPool(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		var tally byte
		for pb.Next() {
			bufPtr := sliceBytePool.Get().(*[]byte)
			*bufPtr = (*bufPtr)[:0]
			for i := 0; i < sliceTarget; i++ {
				*bufPtr = append(*bufPtr, byte(i))
			}
			if len(*bufPtr) > 0 {
				tally ^= (*bufPtr)[0]
			}
			sliceBytePool.Put(bufPtr)
		}
		sinkByte ^= tally
	})
}

// BenchmarkByteSliceWithoutPool aloca slice novo por iteração.
// Como o tamanho é fixo e conhecido, o cap pré-alocado limita allocs a 1/op,
// mas a pressão no GC ainda aparece sob concorrência.
func BenchmarkByteSliceWithoutPool(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		var tally byte
		for pb.Next() {
			buf := make([]byte, 0, sliceTarget)
			for i := 0; i < sliceTarget; i++ {
				buf = append(buf, byte(i))
			}
			if len(buf) > 0 {
				tally ^= buf[0]
			}
		}
		sinkByte ^= tally
	})
}
