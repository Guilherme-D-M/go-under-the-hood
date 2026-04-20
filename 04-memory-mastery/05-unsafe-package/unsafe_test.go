// Package unsafepkg mede o ganho de conversões zero-copy string ↔ []byte
// via unsafe.String / unsafe.Slice em comparação com os builtins que copiam,
// e faz assertions de layout de tipos canônicos via unsafe.Sizeof.
//
// Para rodar:
//
//	go test -bench=. -benchmem -count=5
//	go test -run=TestSizeofAlignof -v
package unsafepkg

import (
	"testing"
	"unsafe"
)

// ---------------------------------------------------------------------------
// Dado de trabalho — 4 KiB escolhido deliberadamente:
//   - Grande o suficiente para o memcpy dominar o custo em modo safe.
//   - Pequeno o suficiente para caber confortavelmente em L1/L2.
//   - Representa o tamanho típico de um payload JSON de billing médio.
// ---------------------------------------------------------------------------

const payloadSize = 4096

var (
	payloadBytes  = makePayload(payloadSize)
	payloadString = string(payloadBytes) // cópia independente para os benches de s→b
)

func makePayload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte('A' + i%26)
	}
	return b
}

// ---------------------------------------------------------------------------
// Conversões — versões safe (builtin, copia) e unsafe (zero-copy).
// ---------------------------------------------------------------------------

//go:noinline
func bytesToStringSafe(b []byte) string {
	return string(b) // aloca + memcpy
}

//go:noinline
func bytesToStringUnsafe(b []byte) string {
	// unsafe.SliceData retorna *byte (o Pointer de verdade, GC-aware).
	// unsafe.String cria o string header apontando para o mesmo backing.
	// PERIGO: se o chamador mutar b depois, s muda junto.
	return unsafe.String(unsafe.SliceData(b), len(b))
}

//go:noinline
func stringToBytesSafe(s string) []byte {
	return []byte(s) // aloca + memcpy
}

//go:noinline
func stringToBytesUnsafe(s string) []byte {
	// PERIGO: o []byte resultante nunca pode ser mutado. Strings em Go
	// são assumidas imutáveis pelo compilador e pelo runtime (string literals
	// vivem em .rodata). Mutar aqui = SIGSEGV ou corrupção silenciosa.
	return unsafe.Slice(unsafe.StringData(s), len(s))
}

// ---------------------------------------------------------------------------
// Benchmarks — []byte → string
// ---------------------------------------------------------------------------

func BenchmarkBytesToStringSafe(b *testing.B) {
	b.ReportAllocs()
	var s string
	for b.Loop() {
		s = bytesToStringSafe(payloadBytes)
	}
	sinkString = s
}

func BenchmarkBytesToStringUnsafe(b *testing.B) {
	b.ReportAllocs()
	var s string
	for b.Loop() {
		s = bytesToStringUnsafe(payloadBytes)
	}
	sinkString = s
}

// ---------------------------------------------------------------------------
// Benchmarks — string → []byte
// ---------------------------------------------------------------------------

func BenchmarkStringToBytesSafe(b *testing.B) {
	b.ReportAllocs()
	var out []byte
	for b.Loop() {
		out = stringToBytesSafe(payloadString)
	}
	sinkBytes = out
}

func BenchmarkStringToBytesUnsafe(b *testing.B) {
	b.ReportAllocs()
	var out []byte
	for b.Loop() {
		out = stringToBytesUnsafe(payloadString)
	}
	sinkBytes = out
}

// ---------------------------------------------------------------------------
// TestSizeofAlignof — assertions sobre layouts canônicos em amd64 (e em
// geral todo 64-bit platform que Go suporta com modelo LP64/LLP64 padrão).
//
// Valor didático: fixar na cabeça que:
//   - string           = 16 B (ptr + len)
//   - []T              = 24 B (ptr + len + cap)
//   - interface{}      = 16 B (typeptr + dataptr)
//   - int/uintptr/*T   = 8 B em 64-bit
// ---------------------------------------------------------------------------

type layoutCase struct {
	name    string
	got     uintptr
	want    uintptr
	align   uintptr
	wantAlg uintptr
}

func TestSizeofAlignof(t *testing.T) {
	var (
		anInt      int
		aUint32    uint32
		aPtr       *int
		aString    string
		aByteSlice []byte
		anIface    interface{}
	)

	cases := []layoutCase{
		{"int", unsafe.Sizeof(anInt), 8, unsafe.Alignof(anInt), 8},
		{"uint32", unsafe.Sizeof(aUint32), 4, unsafe.Alignof(aUint32), 4},
		{"*int", unsafe.Sizeof(aPtr), 8, unsafe.Alignof(aPtr), 8},
		{"string", unsafe.Sizeof(aString), 16, unsafe.Alignof(aString), 8},
		{"[]byte", unsafe.Sizeof(aByteSlice), 24, unsafe.Alignof(aByteSlice), 8},
		{"interface{}", unsafe.Sizeof(anIface), 16, unsafe.Alignof(anIface), 8},
	}

	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: Sizeof = %d, want %d", c.name, c.got, c.want)
		}
		if c.align != c.wantAlg {
			t.Errorf("%s: Alignof = %d, want %d", c.name, c.align, c.wantAlg)
		}
	}

	// Offsetof — valida que o compilador empacota um struct "bem ordenado"
	// sem padding surpresa.
	//
	// Layout esperado (amd64, 8-byte alignment):
	//   I int64  →  offset  0..7   (8B)
	//   P *int   →  offset  8..15  (8B)
	//   S string →  offset 16..31  (16B = ptr 8 + len 8)
	//   N byte   →  offset 32      (1B + 7B trailing padding para alinhar em 8)
	//   Sizeof   =  40
	type goodLayout struct {
		I int64
		P *int
		S string
		N byte
	}
	if got, want := unsafe.Offsetof(goodLayout{}.P), uintptr(8); got != want {
		t.Errorf("goodLayout.P offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Offsetof(goodLayout{}.S), uintptr(16); got != want {
		t.Errorf("goodLayout.S offset = %d, want %d", got, want)
	}
	if got, want := unsafe.Offsetof(goodLayout{}.N), uintptr(32); got != want {
		t.Errorf("goodLayout.N offset = %d, want %d", got, want)
	}

	// Sizeof do struct inteiro: 40 (33 de campos + 7 de trailing padding).
	if got, want := unsafe.Sizeof(goodLayout{}), uintptr(40); got != want {
		t.Errorf("Sizeof(goodLayout) = %d, want %d", got, want)
	}
}

// TestBytesToStringRoundtrip — valida que o zero-copy de fato compartilha
// o backing. Escrevemos em b e observamos que s enxerga a mutação. Isso é
// didático (mostra o perigo em código real) mas a "mutação" fica isolada
// ao teste.
func TestBytesToStringRoundtrip(t *testing.T) {
	b := []byte("hello world")
	s := unsafe.String(unsafe.SliceData(b), len(b))

	if s != "hello world" {
		t.Fatalf("inicialmente s = %q, want %q", s, "hello world")
	}

	// Mutamos b — s vê a mudança (compartilham backing).
	b[0] = 'H'

	if s != "Hello world" {
		t.Errorf("após mutar b[0], s = %q, want %q (zero-copy deveria compartilhar)", s, "Hello world")
	}
	// NOTA: este padrão é útil DIDÁTICAMENTE aqui; em código de produção
	// mutar um []byte depois de transformá-lo em string é um bug grave.
	// Compiladores podem fazer string interning, constant folding, etc. —
	// o comportamento acima é frágil e não deve ser usado em anger.
}

// ---------------------------------------------------------------------------
// Sinks — evitam DCE do resultado dos benchmarks.
// ---------------------------------------------------------------------------

var (
	sinkString string
	sinkBytes  []byte
)
