// Package alignment demonstra, por medida, o impacto do layout de struct no
// tamanho em bytes, no custo de alocação, e na densidade de cache.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5
//	go test -v -run=TestSizes
package alignment

import (
	"fmt"
	"runtime"
	"testing"
	"unsafe"
)

// ---------------------------------------------------------------------------
// Dois layouts com os MESMOS campos em ORDEM diferente
// ---------------------------------------------------------------------------

// BadLayout intercala tipos pequenos e grandes → o compilador precisa inserir
// padding para alinhar cada int64 em múltiplo de 8 bytes.
//
//  offset 0:  B1 bool       (1B)
//  offset 1:  _  [7]byte    (7B padding para alinhar I64a em 8)
//  offset 8:  I64a int64    (8B)
//  offset 16: B2 bool       (1B)
//  offset 17: _  [7]byte    (7B padding para alinhar I64b em 8)
//  offset 24: I64b int64    (8B)
//  offset 32: B3 bool       (1B)
//  offset 33: _  [7]byte    (7B padding trailing para alinhar [N]BadLayout)
//  ───────────────────────────────
//  total:     40 bytes
type BadLayout struct {
	B1   bool
	I64a int64
	B2   bool
	I64b int64
	B3   bool
}

// GoodLayout coloca os 8B primeiro, depois os 1B em sequência.
//
//  offset 0:  I64a int64    (8B)
//  offset 8:  I64b int64    (8B)
//  offset 16: B1   bool     (1B)
//  offset 17: B2   bool     (1B)
//  offset 18: B3   bool     (1B)
//  offset 19: _    [5]byte  (5B padding trailing para alinhar [N]GoodLayout)
//  ───────────────────────────────
//  total:     24 bytes
type GoodLayout struct {
	I64a int64
	I64b int64
	B1   bool
	B2   bool
	B3   bool
}

// ---------------------------------------------------------------------------
// TestSizes imprime sizes e offsets — útil pra ver a tabela "de olho"
// ---------------------------------------------------------------------------

func TestSizes(t *testing.T) {
	t.Helper()
	bad := BadLayout{}
	good := GoodLayout{}

	t.Logf("BadLayout  size=%d align=%d", unsafe.Sizeof(bad), unsafe.Alignof(bad))
	t.Logf("  B1   offset=%d size=%d", unsafe.Offsetof(bad.B1), unsafe.Sizeof(bad.B1))
	t.Logf("  I64a offset=%d size=%d", unsafe.Offsetof(bad.I64a), unsafe.Sizeof(bad.I64a))
	t.Logf("  B2   offset=%d size=%d", unsafe.Offsetof(bad.B2), unsafe.Sizeof(bad.B2))
	t.Logf("  I64b offset=%d size=%d", unsafe.Offsetof(bad.I64b), unsafe.Sizeof(bad.I64b))
	t.Logf("  B3   offset=%d size=%d", unsafe.Offsetof(bad.B3), unsafe.Sizeof(bad.B3))

	t.Logf("GoodLayout size=%d align=%d", unsafe.Sizeof(good), unsafe.Alignof(good))
	t.Logf("  I64a offset=%d", unsafe.Offsetof(good.I64a))
	t.Logf("  I64b offset=%d", unsafe.Offsetof(good.I64b))
	t.Logf("  B1   offset=%d", unsafe.Offsetof(good.B1))
	t.Logf("  B2   offset=%d", unsafe.Offsetof(good.B2))
	t.Logf("  B3   offset=%d", unsafe.Offsetof(good.B3))

	if unsafe.Sizeof(bad) <= unsafe.Sizeof(good) {
		t.Errorf("expected BadLayout (%d) > GoodLayout (%d)", unsafe.Sizeof(bad), unsafe.Sizeof(good))
	}
}

// ---------------------------------------------------------------------------
// Benchmarks de alocação — quanto o layout importa?
// ---------------------------------------------------------------------------

const allocBatch = 1 << 20 // 1 M structs por iteração

// sinks para evitar dead-code elimination.
var (
	sinkBadSlice  []BadLayout
	sinkGoodSlice []GoodLayout
)

func BenchmarkAllocBad(b *testing.B) {
	b.ReportAllocs()
	var s []BadLayout
	for b.Loop() {
		s = make([]BadLayout, allocBatch)
	}
	sinkBadSlice = s
}

func BenchmarkAllocGood(b *testing.B) {
	b.ReportAllocs()
	var s []GoodLayout
	for b.Loop() {
		s = make([]GoodLayout, allocBatch)
	}
	sinkGoodSlice = s
}

// ---------------------------------------------------------------------------
// MemStats diff — mede HeapAlloc antes/depois de alocar 1M de cada
// ---------------------------------------------------------------------------

func TestMemStatsDiff(t *testing.T) {
	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)

	s := make([]BadLayout, allocBatch)
	runtime.ReadMemStats(&after)
	badBytes := after.HeapAlloc - before.HeapAlloc
	t.Logf("BadLayout  × %d → HeapAlloc delta = %d bytes (%.2f MB)", allocBatch, badBytes, float64(badBytes)/(1<<20))
	runtime.KeepAlive(s)

	runtime.GC()
	runtime.ReadMemStats(&before)
	s2 := make([]GoodLayout, allocBatch)
	runtime.ReadMemStats(&after)
	goodBytes := after.HeapAlloc - before.HeapAlloc
	t.Logf("GoodLayout × %d → HeapAlloc delta = %d bytes (%.2f MB)", allocBatch, goodBytes, float64(goodBytes)/(1<<20))
	runtime.KeepAlive(s2)

	if badBytes <= goodBytes {
		t.Errorf("expected BadLayout to use MORE memory than GoodLayout, got bad=%d good=%d", badBytes, goodBytes)
	}
	fmt.Printf("savings = %.2f%% by re-ordering fields\n", 100*float64(badBytes-goodBytes)/float64(badBytes))
}

// ---------------------------------------------------------------------------
// BenchmarkCacheSum — iteração por um campo, demonstra efeito de densidade
// ---------------------------------------------------------------------------
//
// Ao somar I64a em cada struct, o stride entre acessos relevantes é:
//   - BadLayout:  40 bytes (1.6 structs / cache line de 64B)
//   - GoodLayout: 24 bytes (2.6 structs / cache line)
//
// Struct menor → mais structs por cache line → menos cache misses.

const cacheBatch = 1 << 20 // 1M

var (
	badArr  []BadLayout
	goodArr []GoodLayout
)

func init() {
	badArr = make([]BadLayout, cacheBatch)
	goodArr = make([]GoodLayout, cacheBatch)
	for i := 0; i < cacheBatch; i++ {
		badArr[i].I64a = int64(i)
		goodArr[i].I64a = int64(i)
	}
}

//go:noinline
func sumBad(arr []BadLayout) int64 {
	var s int64
	for i := range arr {
		s += arr[i].I64a
	}
	return s
}

//go:noinline
func sumGood(arr []GoodLayout) int64 {
	var s int64
	for i := range arr {
		s += arr[i].I64a
	}
	return s
}

func BenchmarkCacheSumBad(b *testing.B) {
	b.SetBytes(int64(len(badArr)) * int64(unsafe.Sizeof(BadLayout{})))
	var s int64
	for b.Loop() {
		s = sumBad(badArr)
	}
	_ = s
}

func BenchmarkCacheSumGood(b *testing.B) {
	b.SetBytes(int64(len(goodArr)) * int64(unsafe.Sizeof(GoodLayout{})))
	var s int64
	for b.Loop() {
		s = sumGood(goodArr)
	}
	_ = s
}
