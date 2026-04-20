// Package pointermechanics mede o custo de value receiver vs pointer receiver
// para structs pequenos e grandes, demonstra o bug clássico do backing array
// compartilhado em slice, e mede alocação em atribuição a interface.
//
// Uso:
//
//	go test -v -run=. ./...
//	go test -bench=. -benchmem -count=5
//	go build -gcflags="-m" ./... 2>&1 | grep -E "escapes|moved"
package pointermechanics

import (
	"slices"
	"testing"
)

// ---------------------------------------------------------------------------
// Tipos de apoio
// ---------------------------------------------------------------------------

// SmallPoint — 16 B. Cabe em 2 registradores; cópia é praticamente grátis.
type SmallPoint struct {
	X, Y float64
}

// Distance via value receiver.
//
//go:noinline
func (p SmallPoint) DistanceValue() float64 {
	return p.X*p.X + p.Y*p.Y
}

// Distance via pointer receiver — mesmo código, deref extra.
//
//go:noinline
func (p *SmallPoint) DistancePointer() float64 {
	return p.X*p.X + p.Y*p.Y
}

// BigStruct — 1 KiB. Copiar por valor custa memcpy de 1024 bytes por chamada.
type BigStruct struct {
	Data [1024]byte
}

// Checksum via value receiver — cada chamada copia 1 KiB para o frame.
//
//go:noinline
func (b BigStruct) ChecksumValue() byte {
	var x byte
	for _, v := range b.Data {
		x ^= v
	}
	return x
}

// Checksum via pointer receiver — nenhuma cópia do payload.
//
//go:noinline
func (b *BigStruct) ChecksumPointer() byte {
	var x byte
	for _, v := range b.Data {
		x ^= v
	}
	return x
}

// Sinks para impedir DCE.
var (
	sinkFloat float64
	sinkByte  byte
	sinkSlice []int
	sinkAny   any
)

// ---------------------------------------------------------------------------
// BenchmarkValueReceiver vs BenchmarkPointerReceiver — struct pequeno (16 B)
// ---------------------------------------------------------------------------
//
// Esperado: praticamente empate. Com ABI interna de Go 1.17+, structs que
// cabem em poucos registradores são passados por register — não há
// vantagem de cache para ponteiro.

func BenchmarkValueReceiverSmall(b *testing.B) {
	p := SmallPoint{X: 3, Y: 4}
	var x float64
	for b.Loop() {
		x += p.DistanceValue()
	}
	sinkFloat = x
}

func BenchmarkPointerReceiverSmall(b *testing.B) {
	p := SmallPoint{X: 3, Y: 4}
	var x float64
	for b.Loop() {
		x += (&p).DistancePointer()
	}
	sinkFloat = x
}

// ---------------------------------------------------------------------------
// BenchmarkValueReceiver vs BenchmarkPointerReceiver — struct grande (1 KiB)
// ---------------------------------------------------------------------------
//
// Esperado: pointer vence com larga margem. A cópia de 1 KiB/call é ~50-80 ns
// em silício moderno + cache pollution.

func BenchmarkValueReceiverBig(b *testing.B) {
	var big BigStruct
	for i := range big.Data {
		big.Data[i] = byte(i)
	}
	var x byte
	for b.Loop() {
		x ^= big.ChecksumValue() // cópia de 1 KiB por iteração
	}
	sinkByte = x
}

func BenchmarkPointerReceiverBig(b *testing.B) {
	var big BigStruct
	for i := range big.Data {
		big.Data[i] = byte(i)
	}
	var x byte
	for b.Loop() {
		x ^= big.ChecksumPointer()
	}
	sinkByte = x
}

// ---------------------------------------------------------------------------
// BenchmarkSliceAppendSharedBacking — o bug clássico e sua defesa (Clone)
// ---------------------------------------------------------------------------
//
// mutateShared ilustra o problema: se o caller tem cap > len, o append
// reaproveita o backing — e a escrita em s[0] corrompe o original.
//
// mutateIsolated faz slices.Clone antes. O benchmark mede o custo adicional
// da cópia defensiva.

//go:noinline
func mutateShared(s []int) []int {
	s = append(s, 999)
	s[0] = -1
	return s
}

//go:noinline
func mutateIsolated(s []int) []int {
	s = slices.Clone(s)
	s = append(s, 999)
	s[0] = -1
	return s
}

// TestSliceBackingCorruption demonstra que mutateShared corrompe o caller
// quando cap > len. Não é benchmark — é teste de correção para tornar o bug
// executável e visível.
func TestSliceBackingCorruption(t *testing.T) {
	original := make([]int, 3, 4)
	original[0] = 1
	original[1] = 2
	original[2] = 3

	_ = mutateShared(original)

	// Com cap=4 e len=3, o append coube no backing existente — logo s[0] = -1
	// atingiu o backing que o caller também aponta.
	if original[0] != -1 {
		t.Fatalf("esperado corrupção em original[0] (-1), got %d — "+
			"comportamento depende da versão de Go e do runtime, mas deveria "+
			"exibir compartilhamento de backing", original[0])
	}
}

// TestSliceCloneIsolation — a defesa via slices.Clone preserva o caller.
func TestSliceCloneIsolation(t *testing.T) {
	original := make([]int, 3, 4)
	original[0] = 1
	original[1] = 2
	original[2] = 3

	_ = mutateIsolated(original)

	if original[0] != 1 {
		t.Fatalf("slices.Clone falhou em isolar; got original[0] = %d", original[0])
	}
}

func BenchmarkSliceAppendSharedBacking(b *testing.B) {
	b.ReportAllocs()
	// cap > len garante reuso do backing no append (quando possível).
	original := make([]int, 3, 4)
	original[0] = 1
	original[1] = 2
	original[2] = 3
	var s []int
	for b.Loop() {
		s = mutateShared(original)
	}
	sinkSlice = s
}

func BenchmarkSliceAppendCloneIsolated(b *testing.B) {
	b.ReportAllocs()
	original := make([]int, 3, 4)
	original[0] = 1
	original[1] = 2
	original[2] = 3
	var s []int
	for b.Loop() {
		s = mutateIsolated(original)
	}
	sinkSlice = s
}

// ---------------------------------------------------------------------------
// BenchmarkInterfaceAssignment — quando boxing aloca
// ---------------------------------------------------------------------------
//
// Três cenários:
//   1. int pequeno → any: pool estático do runtime pode evitar alloc
//      (runtime.staticuint64s). Depende da versão.
//   2. struct → any: boxing clássico, 1 alloc, tamanho da classe mais próxima.
//   3. *struct → any: zero alloc — o ponteiro já é a data word da interface.

//go:noinline
func assignIntToAny(i int) any { return i }

//go:noinline
func assignStructToAny(p SmallPoint) any { return p }

//go:noinline
func assignPointerToAny(p *SmallPoint) any { return p }

func BenchmarkInterfaceAssignIntSmall(b *testing.B) {
	b.ReportAllocs()
	var a any
	for b.Loop() {
		a = assignIntToAny(42) // valor estaticamente conhecido pequeno
	}
	sinkAny = a
}

func BenchmarkInterfaceAssignIntDynamic(b *testing.B) {
	b.ReportAllocs()
	var a any
	n := 0
	for b.Loop() {
		n++
		a = assignIntToAny(n) // valor dinâmico — não cabe no pool estático
	}
	sinkAny = a
}

func BenchmarkInterfaceAssignStruct(b *testing.B) {
	b.ReportAllocs()
	var a any
	p := SmallPoint{X: 1, Y: 2}
	for b.Loop() {
		a = assignStructToAny(p) // boxing: 1 alloc
	}
	sinkAny = a
}

func BenchmarkInterfaceAssignPointer(b *testing.B) {
	b.ReportAllocs()
	var a any
	p := &SmallPoint{X: 1, Y: 2}
	for b.Loop() {
		a = assignPointerToAny(p) // zero alloc — ponteiro vira data word
	}
	sinkAny = a
}
