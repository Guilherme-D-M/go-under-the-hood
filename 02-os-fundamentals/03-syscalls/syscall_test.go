// Package syscalls mede o custo de uma syscall no-op comparado a uma
// chamada de função Go pura. A diferença é o overhead da transição
// userspace ↔ kernel mode.
package syscalls

import (
	"os"
	"syscall"
	"testing"
)

// Baseline: função Go que retorna um valor. Com //go:noinline, garantimos
// que há realmente uma chamada (CALL + RET) para comparação justa.
//
//go:noinline
func noopGoFunc() int {
	return 42
}

func BenchmarkNoopGoFunc(b *testing.B) {
	var total int
	for b.Loop() {
		total += noopGoFunc()
	}
	_ = total
}

// syscall.Getpid é um wrapper fino sobre a syscall SYS_getpid.
// Em Linux, isso é raw syscall (não VDSO). Em Windows, é NtQueryInformationProcess ou equivalente.
func BenchmarkGetpid(b *testing.B) {
	var total int
	for b.Loop() {
		total += syscall.Getpid()
	}
	_ = total
}

// Uma syscall que faz mais trabalho: escrever 0 bytes em /dev/null.
// Mede o overhead adicional de validação de argumentos + cópia.
//
// Em Windows, usa "NUL". Em Linux/Darwin, "/dev/null".
func BenchmarkWriteDevNull(b *testing.B) {
	path := "/dev/null"
	if os.PathSeparator == '\\' {
		path = "NUL"
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		b.Skipf("abrir %s: %v", path, err)
	}
	defer f.Close()

	buf := []byte{'x'}
	b.ResetTimer()
	for b.Loop() {
		_, _ = f.Write(buf)
	}
}

// time.Now() em Linux usa VDSO (clock_gettime sem transição para kernel).
// Em Go, isso deve ser muito mais rápido que uma syscall "real".
func BenchmarkTimeNow(b *testing.B) {
	var x int64
	for b.Loop() {
		x += int64(nowUnixNano())
	}
	_ = x
}

// Indirection para evitar que o compilador dobre `time.Now().UnixNano()`
// em algo inesperado.
//
//go:noinline
func nowUnixNano() int64 {
	return nowWall()
}

//go:noinline
func nowWall() int64 {
	return nowStdlib()
}

// Em um arquivo separado poderíamos usar `time.Now().UnixNano()`.
// Aqui, para isolar e não poluir o benchmark com imports opacos:
func nowStdlib() int64 {
	return timeNow()
}
