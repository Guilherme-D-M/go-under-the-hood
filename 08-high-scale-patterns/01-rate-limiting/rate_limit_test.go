package ratelimiting

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestTokenBucket_Allow verifica os três comportamentos canônicos:
//
//  1. Burst inicial passa — as primeiras `burst` chamadas sucedem.
//  2. Sexta chamada (com burst=5) é rejeitada.
//  3. Após tempo suficiente para refill, chamada volta a ser aceita.
func TestTokenBucket_Allow(t *testing.T) {
	// rate=10 tps; burst=5. Bucket começa cheio.
	b := NewTokenBucket(10, 5)

	// (1) Burst inicial: 5 chamadas consecutivas passam.
	for i := 0; i < 5; i++ {
		if !b.Allow() {
			t.Fatalf("chamada %d rejeitada dentro do burst inicial", i+1)
		}
	}

	// (2) Sexta chamada: bucket vazio, refill desprezível (time.Now monotônico).
	if b.Allow() {
		t.Fatal("chamada 6 deveria ser rejeitada (bucket vazio, sem refill)")
	}

	// (3) Espera o suficiente para gerar ≥ 1 token (1/rate = 100 ms).
	//     Adicionamos margem para jitter do scheduler.
	time.Sleep(150 * time.Millisecond)
	if !b.Allow() {
		t.Fatal("chamada após sleep de 150 ms deveria ser aceita (refill)")
	}
}

// TestTokenBucket_AllowN verifica semântica all-or-nothing com n custom.
func TestTokenBucket_AllowN(t *testing.T) {
	b := NewTokenBucket(100, 10)

	// Pede 7 tokens de uma vez (bucket tem 10) — passa.
	if !b.AllowN(7) {
		t.Fatal("AllowN(7) deveria passar com bucket cheio (burst=10)")
	}

	// Restam ~3 tokens. Pede 5 — rejeita sem consumir.
	if b.AllowN(5) {
		t.Fatal("AllowN(5) deveria falhar: restam ~3 tokens")
	}

	// Ainda pode consumir 2, mostrando que os ~3 continuam lá.
	if !b.AllowN(2) {
		t.Fatal("AllowN(2) deveria passar: restam ~3 tokens após AllowN(5) falhar")
	}
}

// TestTokenBucket_DoesNotExceedBurst verifica que o bucket não acumula
// além de burst após longos períodos de inatividade.
func TestTokenBucket_DoesNotExceedBurst(t *testing.T) {
	b := NewTokenBucket(1000, 10) // rate alto, burst baixo

	time.Sleep(50 * time.Millisecond) // "tempo muito longo" — geraria 50 tokens sem o cap

	// Primeiras 10 chamadas passam (burst).
	for i := 0; i < 10; i++ {
		if !b.Allow() {
			t.Fatalf("chamada %d rejeitada — bucket deveria estar em burst=10", i+1)
		}
	}
	// 11ª deve rejeitar — provando que a saturação em `burst` funcionou.
	if b.Allow() {
		t.Fatal("11ª chamada passou — bucket acumulou além de burst")
	}
}

// BenchmarkTokenBucket_Allow mede o custo single-thread de Allow(),
// isolado de contenção. Esperado: ~30-100 ns/op.
//
// Composto de: time.Now (~15-25 ns), aritmética (~5 ns), mutex uncontended
// (~10-20 ns). Não há alocação — tudo em stack.
func BenchmarkTokenBucket_Allow(b *testing.B) {
	// rate/burst absurdos para que Allow NUNCA rejeite — queremos medir
	// o happy path, não o branch miss de false.
	bucket := NewTokenBucket(1e12, 1e12)

	b.ReportAllocs()
	for b.Loop() {
		bucket.Allow()
	}
}

// BenchmarkTokenBucket_Parallel mede sob contenção. Cada goroutine chama
// Allow num loop; a cache line do mutex oscila entre os cores (MESI) e
// a latência cresce proporcionalmente a GOMAXPROCS.
//
// Esperado: ~150-500 ns/op dependendo de cores. Comparar com o single-
// thread para ver o "imposto de contenção" do mutex.
func BenchmarkTokenBucket_Parallel(b *testing.B) {
	bucket := NewTokenBucket(1e12, 1e12)

	var allowed, denied atomic.Int64

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if bucket.Allow() {
				allowed.Add(1)
			} else {
				denied.Add(1)
			}
		}
	})

	// Métricas extras para depuração, não para comparação.
	b.ReportMetric(float64(allowed.Load()), "allowed")
	b.ReportMetric(float64(denied.Load()), "denied")
}
