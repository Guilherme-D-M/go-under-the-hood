// Package cachelines demonstra empiricamente o impacto da hierarquia de cache
// e do fenômeno de false sharing em Go.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5 -cpu=1,2,4,8
package cachelines

import (
	"math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
)

// ---------------------------------------------------------------------------
// 1. Acesso sequencial vs aleatório
// ---------------------------------------------------------------------------
//
// Um array de int64 (8 bytes cada). Somamos todos os elementos, variando:
//   - acesso em ordem (índice crescente)
//   - acesso em ordem embaralhada (mesma quantidade de trabalho, sem localidade)
//
// O prefetcher de hardware reconhece padrões sequenciais e pré-carrega
// cache lines antes de você pedi-las. Acesso aleatório derrota o prefetcher.

const (
	smallSize  = 4 * 1024          // 32 KB   → cabe em L1
	mediumSize = 32 * 1024         // 256 KB  → cabe em L2
	largeSize  = 1 * 1024 * 1024   // 8 MB    → cabe em L3
	hugeSize   = 16 * 1024 * 1024  // 128 MB  → precisa ir à RAM
)

// Geramos os dados uma vez, para não poluir o benchmark com setup.
var (
	smallData, mediumData, largeData, hugeData []int64
	smallPerm, mediumPerm, largePerm, hugePerm []int
)

func init() {
	smallData = makeData(smallSize)
	mediumData = makeData(mediumSize)
	largeData = makeData(largeSize)
	hugeData = makeData(hugeSize)

	smallPerm = makePerm(smallSize)
	mediumPerm = makePerm(mediumSize)
	largePerm = makePerm(largeSize)
	hugePerm = makePerm(hugeSize)
}

func makeData(n int) []int64 {
	d := make([]int64, n)
	for i := range d {
		d[i] = int64(i)
	}
	return d
}

func makePerm(n int) []int {
	p := make([]int, n)
	for i := range p {
		p[i] = i
	}
	rng := rand.New(rand.NewPCG(42, 1337))
	rng.Shuffle(n, func(i, j int) { p[i], p[j] = p[j], p[i] })
	return p
}

//go:noinline
func sumSequential(d []int64) int64 {
	var s int64
	for _, v := range d {
		s += v
	}
	return s
}

//go:noinline
func sumViaPerm(d []int64, perm []int) int64 {
	var s int64
	for _, idx := range perm {
		s += d[idx]
	}
	return s
}

func BenchmarkSequentialAccess_L1(b *testing.B) {
	b.SetBytes(int64(len(smallData)) * 8)
	for b.Loop() {
		_ = sumSequential(smallData)
	}
}

func BenchmarkSequentialAccess_L3(b *testing.B) {
	b.SetBytes(int64(len(largeData)) * 8)
	for b.Loop() {
		_ = sumSequential(largeData)
	}
}

func BenchmarkSequentialAccess_RAM(b *testing.B) {
	b.SetBytes(int64(len(hugeData)) * 8)
	for b.Loop() {
		_ = sumSequential(hugeData)
	}
}

func BenchmarkRandomAccess_L1(b *testing.B) {
	b.SetBytes(int64(len(smallData)) * 8)
	for b.Loop() {
		_ = sumViaPerm(smallData, smallPerm)
	}
}

func BenchmarkRandomAccess_L2(b *testing.B) {
	b.SetBytes(int64(len(mediumData)) * 8)
	for b.Loop() {
		_ = sumViaPerm(mediumData, mediumPerm)
	}
}

func BenchmarkRandomAccess_L3(b *testing.B) {
	b.SetBytes(int64(len(largeData)) * 8)
	for b.Loop() {
		_ = sumViaPerm(largeData, largePerm)
	}
}

func BenchmarkRandomAccess_RAM(b *testing.B) {
	b.SetBytes(int64(len(hugeData)) * 8)
	for b.Loop() {
		_ = sumViaPerm(hugeData, hugePerm)
	}
}

// ---------------------------------------------------------------------------
// 2. Stride — o degrau da cache line
// ---------------------------------------------------------------------------
//
// Percorremos N elementos com stride variável. Enquanto stride*sizeof(int64) < 64
// (cache line), acessamos múltiplos elementos por cache line trazida da RAM.
// Ao ultrapassar 64 bytes, cada acesso = 1 cache line = cache miss novo.

const strideSize = 64 * 1024 * 1024 / 8 // 64 MB em int64

var strideData = make([]int64, strideSize)

func sumStride(d []int64, stride int) int64 {
	var s int64
	for i := 0; i < len(d); i += stride {
		s += d[i]
	}
	return s
}

func BenchmarkStride_1(b *testing.B)    { benchStride(b, 1) }
func BenchmarkStride_8(b *testing.B)    { benchStride(b, 8) }    // 64B: 1 por cache line
func BenchmarkStride_16(b *testing.B)   { benchStride(b, 16) }   // 128B
func BenchmarkStride_64(b *testing.B)   { benchStride(b, 64) }   // 512B
func BenchmarkStride_512(b *testing.B)  { benchStride(b, 512) }  // 4KB = 1 página
func BenchmarkStride_4096(b *testing.B) { benchStride(b, 4096) } // 32KB — mata TLB

func benchStride(b *testing.B, stride int) {
	b.ReportMetric(float64(stride*8), "bytes/stride")
	for b.Loop() {
		_ = sumStride(strideData, stride)
	}
}

// ---------------------------------------------------------------------------
// 3. False sharing
// ---------------------------------------------------------------------------
//
// Duas goroutines incrementam variáveis independentes. Em FalseSharing, as
// variáveis caem na mesma cache line → cada incremento invalida a cópia
// da outra goroutine (protocolo MESI) → paralelismo serializa.
//
// Em NoFalseSharing, padding força as variáveis a cache lines diferentes.

const iterations = 10_000_000

type sharedCounters struct {
	a atomic.Int64
	b atomic.Int64
	// sem padding: a e b cabem na mesma cache line de 64B
}

type paddedCounters struct {
	a atomic.Int64
	_ [56]byte // padding até completar 64 bytes
	b atomic.Int64
	_ [56]byte
}

func BenchmarkFalseSharing(b *testing.B) {
	if runtime.GOMAXPROCS(0) < 2 {
		b.Skip("precisa de pelo menos 2 Ps para demonstrar")
	}
	for b.Loop() {
		c := &sharedCounters{}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				c.a.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				c.b.Add(1)
			}
		}()
		wg.Wait()
	}
}

func BenchmarkNoFalseSharing(b *testing.B) {
	if runtime.GOMAXPROCS(0) < 2 {
		b.Skip("precisa de pelo menos 2 Ps para demonstrar")
	}
	for b.Loop() {
		c := &paddedCounters{}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				c.a.Add(1)
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				c.b.Add(1)
			}
		}()
		wg.Wait()
	}
}
