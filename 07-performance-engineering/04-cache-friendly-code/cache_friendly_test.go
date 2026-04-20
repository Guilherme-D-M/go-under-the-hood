// Package cachefriendly mede o impacto de layout de dados na localidade de
// cache, via três pares de benchmarks:
//
//  1. AoS (Array-of-Structs) vs SoA (Struct-of-Arrays) somando um único
//     campo — demonstra que 80 bytes/registro (AoS) contra 8 bytes/registro
//     (SoA) vira 3-8× diferença em throughput.
//  2. Row-major vs Column-major traversal de matriz 1024×1024 int64 —
//     demonstra que o mesmo número de loads em ordem vs stride grande vira
//     5-30× diferença.
//
// Reportamos via b.SetBytes(n) para que o framework imprima MB/s (ou GB/s)
// — métrica correta para loops memory-bound. `b.Loop()` é Go 1.24.
package cachefriendly

import (
	"testing"
)

// ---------------------------------------------------------------------------
// 1. Setup: Transaction struct (~80 bytes, 10 campos), AoS e SoA
// ---------------------------------------------------------------------------

// Transaction tem 10 campos totalizando 80 bytes com padding. Campos escolhidos
// para representar um registro de billing realista (ID, amount, merchant, etc.).
// O padding explícito torna o layout determinístico entre GOARCH.
type Transaction struct {
	ID         uint64  // 8
	Amount     int64   // 8   ← campo acessado no hot loop
	MerchantID uint32  // 4
	StatusCode uint32  // 4
	Timestamp  int64   // 8
	FeePerc    float32 // 4
	_          [4]byte // pad
	TaxID      uint64  // 8
	UserID     uint64  // 8
	CardHash   uint64  // 8
	Extra      uint64  // 8 — total 72 bytes → 80 arredondado pela class do alocador
}

// TransactionsSoA é o mesmo conjunto de dados em layout colunar: cada campo
// é um slice denso. Somar `Amounts` toca apenas 8 bytes/registro — 10× mais
// densidade por cache line que a versão AoS.
type TransactionsSoA struct {
	IDs         []uint64
	Amounts     []int64
	MerchantIDs []uint32
	StatusCodes []uint32
	Timestamps  []int64
	FeePercs    []float32
	TaxIDs      []uint64
	UserIDs     []uint64
	CardHashes  []uint64
	Extras      []uint64
}

const txCount = 1 << 20 // 1M transações

// Dados globais inicializados em init — fora da medida do benchmark.
var (
	aos []Transaction
	soa TransactionsSoA
)

func init() {
	aos = make([]Transaction, txCount)
	for i := range aos {
		aos[i] = Transaction{
			ID:         uint64(i),
			Amount:     int64(i * 7),
			MerchantID: uint32(i % 1000),
			StatusCode: uint32(i % 5),
			Timestamp:  int64(i),
			FeePerc:    float32(i%100) / 100.0,
			TaxID:      uint64(i * 3),
			UserID:     uint64(i * 5),
			CardHash:   uint64(i * 11),
			Extra:      uint64(i),
		}
	}

	soa = TransactionsSoA{
		IDs:         make([]uint64, txCount),
		Amounts:     make([]int64, txCount),
		MerchantIDs: make([]uint32, txCount),
		StatusCodes: make([]uint32, txCount),
		Timestamps:  make([]int64, txCount),
		FeePercs:    make([]float32, txCount),
		TaxIDs:      make([]uint64, txCount),
		UserIDs:     make([]uint64, txCount),
		CardHashes:  make([]uint64, txCount),
		Extras:      make([]uint64, txCount),
	}
	for i := 0; i < txCount; i++ {
		soa.IDs[i] = uint64(i)
		soa.Amounts[i] = int64(i * 7)
		soa.MerchantIDs[i] = uint32(i % 1000)
		soa.StatusCodes[i] = uint32(i % 5)
		soa.Timestamps[i] = int64(i)
		soa.FeePercs[i] = float32(i%100) / 100.0
		soa.TaxIDs[i] = uint64(i * 3)
		soa.UserIDs[i] = uint64(i * 5)
		soa.CardHashes[i] = uint64(i * 11)
		soa.Extras[i] = uint64(i)
	}
}

// Sinks globais — atribuir a elas força a preservação do resultado.
var (
	sinkInt64 int64
)

// ---------------------------------------------------------------------------
// Benchmarks AoS vs SoA (soma de Amount)
// ---------------------------------------------------------------------------

// BenchmarkSumAmountsAoS itera `[]Transaction` somando apenas `Amount`.
// Eficiência de cache line: 8 bytes úteis em 80 bytes carregados = 10%.
// SetBytes reporta os bytes "úteis" (Amount), não os carregados — o gap
// entre os dois é exatamente a ineficiência.
func BenchmarkSumAmountsAoS(b *testing.B) {
	b.SetBytes(int64(txCount) * 8) // 8 bytes úteis por registro
	b.ReportAllocs()
	var sum int64
	for b.Loop() {
		sum = 0
		for i := range aos {
			sum += aos[i].Amount
		}
		sinkInt64 = sum
	}
}

// BenchmarkSumAmountsSoA itera diretamente `Amounts []int64` — cada cache
// line (64 bytes) traz 8 valores úteis. Eficiência: 100%.
func BenchmarkSumAmountsSoA(b *testing.B) {
	b.SetBytes(int64(txCount) * 8)
	b.ReportAllocs()
	var sum int64
	amounts := soa.Amounts
	for b.Loop() {
		sum = 0
		for i := range amounts {
			sum += amounts[i]
		}
		sinkInt64 = sum
	}
}

// ---------------------------------------------------------------------------
// 2. Setup: matriz 1024×1024 de int64 (8 MiB — estoura L2, parcial L3)
// ---------------------------------------------------------------------------

const matrixDim = 1024 // 1024×1024 × 8 bytes = 8 MiB

var matrix [][]int64

func init() {
	matrix = make([][]int64, matrixDim)
	for i := range matrix {
		matrix[i] = make([]int64, matrixDim)
		for j := range matrix[i] {
			matrix[i][j] = int64(i*matrixDim + j)
		}
	}
}

// ---------------------------------------------------------------------------
// Benchmarks matrix traversal: row-major vs column-major
// ---------------------------------------------------------------------------

// BenchmarkMatrixTraverseRowMajor percorre a matriz no pattern natural do
// layout Go: índice interno varia o offset dentro do slice de linha.
// Cache lines consecutivas são trazidas em sequência; o hardware prefetcher
// identifica o stride e pré-carrega. Esperar 20-40 GB/s em CPU moderna.
func BenchmarkMatrixTraverseRowMajor(b *testing.B) {
	b.SetBytes(int64(matrixDim) * int64(matrixDim) * 8)
	b.ReportAllocs()
	var sum int64
	for b.Loop() {
		sum = 0
		for i := 0; i < matrixDim; i++ {
			row := matrix[i] // hoisting: range-check para row fora do inner
			for j := 0; j < matrixDim; j++ {
				sum += row[j]
			}
		}
		sinkInt64 = sum
	}
}

// BenchmarkMatrixTraverseColMajor percorre em ordem hostil ao layout:
// cada `matrix[i][j]` com `j` fixo salta 8 KiB (1024×8) entre iterações do
// inner loop. O prefetcher não ajuda com strides tão largos; cada load é
// cache miss. Esperar 1-5 GB/s — 5-30× pior que row-major.
func BenchmarkMatrixTraverseColMajor(b *testing.B) {
	b.SetBytes(int64(matrixDim) * int64(matrixDim) * 8)
	b.ReportAllocs()
	var sum int64
	for b.Loop() {
		sum = 0
		for j := 0; j < matrixDim; j++ {
			for i := 0; i < matrixDim; i++ {
				sum += matrix[i][j]
			}
		}
		sinkInt64 = sum
	}
}
