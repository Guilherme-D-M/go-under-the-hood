// Package virtualmemory demonstra o uso de mmap anônimo e file-backed, e
// compara mmap vs io.ReadAll em leitura sequencial e aleatória.
//
// Os testes usam syscall.Mmap/Munmap (disponíveis em Linux, Darwin, BSDs).
// Em Windows, os benchmarks são pulados — a API nativa é CreateFileMapping,
// com semântica similar mas assinatura distinta.
//
// Uso:
//
//	go test -v -run=. ./...
//	go test -bench=. -benchmem -count=5
//	perf stat -e minor-faults,major-faults go test -bench=BenchmarkMmapRead -run=^$ -count=1
package virtualmemory

import (
	cryptorand "crypto/rand"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"
)

// ---------------------------------------------------------------------------
// TestMmapAnon — mmap anônimo (MAP_ANON|MAP_PRIVATE), escrita e leitura
// ---------------------------------------------------------------------------
//
// Equivalente, em espírito, ao que runtime.sysAlloc faz: pede páginas ao
// kernel, escreve, lê, libera.
//
// Importante:
//   - MAP_ANON (Linux) / MAP_ANONYMOUS: a região não é lastreada em arquivo.
//   - MAP_PRIVATE: escritas ficam privadas ao processo (CoW em relação ao zero-page).
//   - Páginas são zeradas "de graça" pelo kernel (zero page compartilhada).

func TestMmapAnon(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mmap POSIX indisponível em Windows; usar CreateFileMapping nativamente")
	}

	const size = 4 * 4096 // 16 KiB — 4 páginas
	region, err := syscall.Mmap(
		-1, 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_ANON|syscall.MAP_PRIVATE,
	)
	if err != nil {
		t.Fatalf("mmap anon: %v", err)
	}
	defer func() {
		if err := syscall.Munmap(region); err != nil {
			t.Errorf("munmap: %v", err)
		}
	}()

	// Páginas anônimas vêm zeradas — verificar.
	for i, b := range region {
		if b != 0 {
			t.Fatalf("byte %d não veio zerado: %#x", i, b)
		}
	}

	// Escrever padrão em cada página — dispara minor page faults no primeiro
	// toque (lazy allocation).
	for i := range region {
		region[i] = byte(i & 0xff)
	}

	// Ler de volta e conferir.
	for i, b := range region {
		if want := byte(i & 0xff); b != want {
			t.Fatalf("byte %d: got %#x, want %#x", i, b, want)
		}
	}
}

// ---------------------------------------------------------------------------
// TestMmapFile — mmap file-backed, modificação via slice, persistência no disco
// ---------------------------------------------------------------------------
//
// Demonstra que alterações via ponteiro na região mapeada são visíveis ao
// reler o arquivo (MAP_SHARED).

func TestMmapFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mmap POSIX indisponível em Windows")
	}

	dir := t.TempDir()
	path := filepath.Join(dir, "mmap_file.bin")

	const size = 8 * 1024 // 8 KiB
	initial := make([]byte, size)
	for i := range initial {
		initial[i] = 0xAA
	}
	if err := os.WriteFile(path, initial, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer f.Close()

	region, err := syscall.Mmap(
		int(f.Fd()), 0, size,
		syscall.PROT_READ|syscall.PROT_WRITE,
		syscall.MAP_SHARED,
	)
	if err != nil {
		t.Fatalf("mmap file: %v", err)
	}

	// Modificar via slice — kernel propagará para o arquivo em alguma hora,
	// mas msync força sync imediato.
	for i := 0; i < 128; i++ {
		region[i] = 0x55
	}

	// Verificar que o arquivo em disco tem as alterações após unmap + reler.
	if err := syscall.Munmap(region); err != nil {
		t.Fatalf("munmap: %v", err)
	}
	if err := f.Sync(); err != nil {
		t.Fatalf("fsync: %v", err)
	}

	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reread: %v", err)
	}
	for i := 0; i < 128; i++ {
		if got[i] != 0x55 {
			t.Fatalf("byte %d no disco não foi atualizado: got %#x, want 0x55", i, got[i])
		}
	}
	for i := 128; i < size; i++ {
		if got[i] != 0xAA {
			t.Fatalf("byte %d foi corrompido: got %#x, want 0xAA", i, got[i])
		}
	}
}

// ---------------------------------------------------------------------------
// BenchmarkMmapRead vs BenchmarkIoRead — 10 MiB, sequencial e random
// ---------------------------------------------------------------------------
//
// Os benchmarks comparam leitura de 10 MiB de um arquivo temporário:
//   - Sequencial: percorrer do byte 0 ao último.
//   - Random: N acessos a offsets aleatórios.
//
// Expectativa:
//   - Sequencial: io.ReadAll geralmente vence (readahead do kernel, 1 cópia).
//   - Random: mmap vence (sem syscall por acesso; page fault só no primeiro
//     toque de cada página).

const benchFileSize = 10 << 20 // 10 MiB

// setupBenchFile cria um arquivo com bytes aleatórios do tamanho fixado.
// Subtest-level helper; usado pelos benchmarks.
func setupBenchFile(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	path := filepath.Join(dir, "bench.bin")
	buf := make([]byte, benchFileSize)
	if _, err := cryptorand.Read(buf); err != nil {
		tb.Fatalf("rand: %v", err)
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		tb.Fatalf("write: %v", err)
	}
	return path
}

// sinkByte evita dead-code elimination dos bytes lidos.
var sinkByte byte

func BenchmarkMmapRead_Sequential(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("mmap POSIX indisponível em Windows")
	}
	path := setupBenchFile(b)

	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatalf("open: %v", err)
		}
		region, err := syscall.Mmap(
			int(f.Fd()), 0, benchFileSize,
			syscall.PROT_READ, syscall.MAP_SHARED,
		)
		if err != nil {
			f.Close()
			b.Fatalf("mmap: %v", err)
		}
		var x byte
		for i := 0; i < benchFileSize; i++ {
			x ^= region[i]
		}
		sinkByte = x
		_ = syscall.Munmap(region)
		_ = f.Close()
	}
}

func BenchmarkIoRead_Sequential(b *testing.B) {
	path := setupBenchFile(b)

	b.ResetTimer()
	for b.Loop() {
		f, err := os.Open(path)
		if err != nil {
			b.Fatalf("open: %v", err)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			f.Close()
			b.Fatalf("read: %v", err)
		}
		var x byte
		for _, by := range data {
			x ^= by
		}
		sinkByte = x
		_ = f.Close()
	}
}

// Random access — 10 000 acessos a offsets aleatórios por iteração.
const randomAccessesPerIter = 10_000

func BenchmarkMmapRead_Random(b *testing.B) {
	if runtime.GOOS == "windows" {
		b.Skip("mmap POSIX indisponível em Windows")
	}
	path := setupBenchFile(b)

	f, err := os.Open(path)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer f.Close()

	region, err := syscall.Mmap(
		int(f.Fd()), 0, benchFileSize,
		syscall.PROT_READ, syscall.MAP_SHARED,
	)
	if err != nil {
		b.Fatalf("mmap: %v", err)
	}
	defer syscall.Munmap(region)

	// RNG determinístico para reprodutibilidade entre runs.
	rng := rand.New(rand.NewPCG(42, 1337))

	b.ResetTimer()
	for b.Loop() {
		var x byte
		for i := 0; i < randomAccessesPerIter; i++ {
			off := rng.IntN(benchFileSize)
			x ^= region[off]
		}
		sinkByte = x
	}
}

func BenchmarkIoRead_Random(b *testing.B) {
	path := setupBenchFile(b)

	f, err := os.Open(path)
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	defer f.Close()

	rng := rand.New(rand.NewPCG(42, 1337))
	buf := make([]byte, 1)

	b.ResetTimer()
	for b.Loop() {
		var x byte
		for i := 0; i < randomAccessesPerIter; i++ {
			off := int64(rng.IntN(benchFileSize))
			if _, err := f.ReadAt(buf, off); err != nil {
				b.Fatalf("readat: %v", err)
			}
			x ^= buf[0]
		}
		sinkByte = x
	}
}
