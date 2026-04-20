// Package pitfalls demonstra os 5 pecados mortais da concorrência em Go:
// goroutine leak, data race, deadlock, close duplo, e map concorrente.
//
// TestGoroutineLeak_Detected: roda sempre; usa runtime.NumGoroutine() como oráculo.
// TestDataRace_Proof: guardado por build tag 'racy'; use `-tags=racy` para rodar.
//
// Rodar:
//
//	go test -v -run=TestGoroutineLeak_Detected
//	go test -race -tags=racy -v -run=TestDataRace
package pitfalls

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Pecado 1 — Goroutine leak
//
// A função `leakyFetch` simula o anti-padrão: lança uma G que pode bloquear
// indefinidamente em um canal, e o caller "desiste" por timeout, mas a G
// fica parkada para sempre.
//
// O teste mede NumGoroutine() antes/depois e verifica o delta positivo.
// ---------------------------------------------------------------------------

func leakyFetch() {
	ch := make(chan string) // unbuffered, nunca recebido
	go func() {
		// Simula trabalho lento: dorme 5s. Ninguém vai receber antes.
		time.Sleep(5 * time.Second)
		ch <- "result" // bloqueia — o canal não tem receiver
	}()
	// Caller "desiste" imediatamente. A G acima nunca completa o send.
}

// safeFetch é a versão corrigida: usa context para sinalizar cancelamento.
// A G interna verifica ctx.Done() e sai limpo.
func safeFetch(ctx context.Context) {
	ch := make(chan string, 1) // buffer=1 para a G nunca bloquear no send
	go func() {
		select {
		case <-time.After(5 * time.Second):
			ch <- "result"
		case <-ctx.Done():
			return // G termina limpo mesmo com ctx cancelado
		}
	}()
}

func TestGoroutineLeak_Detected(t *testing.T) {
	// Estabiliza: força GC e aguarda para limpar Gs residuais de testes anteriores.
	runtime.GC()
	runtime.Gosched()
	before := runtime.NumGoroutine()

	const leaks = 100
	for i := 0; i < leaks; i++ {
		leakyFetch()
	}

	// Aguarda um pouco para as Gs entrarem em wait.
	time.Sleep(100 * time.Millisecond)
	runtime.GC()

	after := runtime.NumGoroutine()
	delta := after - before

	t.Logf("before=%d after=%d delta=%d (esperado: ~%d)", before, after, delta, leaks)
	if delta < leaks/2 {
		t.Errorf("esperava ~%d Gs leakadas, observou delta=%d", leaks, delta)
	}
}

// TestSafeFetch_NoLeak prova que a versão com context não leaka.
// Após ctx.Cancel + wait, NumGoroutine deve voltar ao baseline.
func TestSafeFetch_NoLeak(t *testing.T) {
	runtime.GC()
	runtime.Gosched()
	before := runtime.NumGoroutine()

	ctx, cancel := context.WithCancel(context.Background())

	const spawned = 100
	for i := 0; i < spawned; i++ {
		safeFetch(ctx)
	}

	// Ainda vivas — mas prestes a sair limpo.
	time.Sleep(10 * time.Millisecond)

	cancel()                          // sinaliza todas a sair
	time.Sleep(100 * time.Millisecond) // aguarda cleanup
	runtime.GC()

	after := runtime.NumGoroutine()
	delta := after - before
	t.Logf("before=%d after=%d delta=%d (esperado: ~0)", before, after, delta)

	// Tolerância pequena para Gs internas do runtime.
	if delta > 5 {
		t.Errorf("esperava ~0 Gs leakadas após cancel, observou delta=%d", delta)
	}
}

// ---------------------------------------------------------------------------
// Pecado 4 — Close de canal compartilhado
//
// Mostra o padrão correto com sync.Once: qualquer G pode "tentar" fechar,
// mas apenas o primeiro close de fato executa. Sem o Once, close duplo
// panicaria.
// ---------------------------------------------------------------------------

func TestCloseOnce_Safe(t *testing.T) {
	ch := make(chan int, 1)
	var closeOnce sync.Once
	closeCh := func() { closeOnce.Do(func() { close(ch) }) }

	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			closeCh() // 10 Gs chamam, mas close real executa 1x
		}()
	}
	wg.Wait()

	// Verifica que está fechado (recv retorna zero, ok=false).
	_, ok := <-ch
	if ok {
		t.Fatal("esperava canal fechado, ok=false")
	}
}

// ---------------------------------------------------------------------------
// Pecado 5 — Map concorrente
//
// Demonstra o padrão correto: sync.RWMutex + map. Zero panics, zero races.
// A versão "errada" (sem mutex) causaria `fatal error: concurrent map writes`
// — propositalmente não incluída aqui para não derrubar o test runner.
// ---------------------------------------------------------------------------

type safeMap struct {
	mu sync.RWMutex
	m  map[string]int
}

func newSafeMap() *safeMap { return &safeMap{m: make(map[string]int)} }

func (s *safeMap) Set(k string, v int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k] = v
}

func (s *safeMap) Get(k string) (int, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.m[k]
	return v, ok
}

func TestSafeMap_ConcurrentAccess(t *testing.T) {
	sm := newSafeMap()
	var wg sync.WaitGroup
	const N = 1000

	// 10 writers + 10 readers concorrentes.
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < N; j++ {
				sm.Set("key", id*N+j)
			}
		}(i)
	}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < N; j++ {
				_, _ = sm.Get("key")
			}
		}()
	}
	wg.Wait()
	// Se chegamos aqui sem panic e sem race → correto.
}

// ---------------------------------------------------------------------------
// Exemplo de uso correto de atomic para evitar race em flag de shutdown.
// Compara com a versão buggy (bool simples) que só aparece com -race.
// ---------------------------------------------------------------------------

type shutdownCoord struct {
	stopped atomic.Bool
}

func (s *shutdownCoord) Stop() { s.stopped.Store(true) }

func (s *shutdownCoord) ShouldStop() bool { return s.stopped.Load() }

func TestShutdownCoord_NoRace(t *testing.T) {
	sc := &shutdownCoord{}
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for !sc.ShouldStop() {
			runtime.Gosched()
		}
	}()

	time.Sleep(10 * time.Millisecond)
	sc.Stop()
	wg.Wait()
	// Sem race — atomic.Bool garante happens-before entre Store e Load.
}
