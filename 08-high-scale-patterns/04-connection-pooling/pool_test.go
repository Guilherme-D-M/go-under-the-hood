// Package connectionpooling compara três configurações de http.Client
// contra um httptest.Server local, isolando o custo de handshake.
//
// Os benchmarks são deliberadamente brutalmente simples: um GET contra
// um handler que responde "ok". O que muda entre os três é apenas o
// Transport. Em loopback, a diferença entre (NoPool) e (TunedPool)
// ainda é expressiva — em produção cross-AZ, multiplique o delta por
// ordens de grandeza.
//
// Todos os benchmarks rodam sob b.RunParallel com GOMAXPROCS workers:
// a disputa entre workers é o que expõe o gotcha de MaxIdleConnsPerHost=2.
package connectionpooling

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// metricConnsPerSec é a unidade reportada em b.ReportMetric — centralizada
// para evitar duplicação da string literal e manter os três benchmarks
// consistentes.
const metricConnsPerSec = "conns/s"

// newTestServer retorna um server HTTP local que responde com 200 OK
// e um corpo trivial. Sem latência artificial — queremos isolar o
// overhead de conexão, não de processamento.
func newTestServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
}

// doRequest faz um GET e drena o body completamente — condição
// necessária para a conexão voltar ao pool (ver README §5.2).
func doRequest(b *testing.B, client *http.Client, url string, conns *atomic.Int64) {
	resp, err := client.Get(url)
	if err != nil {
		b.Fatalf("client.Get: %v", err)
	}
	// Drenar antes de fechar — essencial para reuse da conexão.
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	conns.Add(1)
}

// TestPoolReusesConnections valida que o TunedPool faz requests
// sequenciais contra o mesmo host sem erro — sanidade básica. O sinal
// quantitativo de reuso vs não-reuso vem dos benchmarks.
//
// Contar conexões TCP exatas aqui exigiria um Listener wrapper custom
// (http.Server.ConnState tem semântica sutil com keep-alive e não dá
// o contador que queremos de forma trivial); deixamos isso para os
// benchmarks, onde o delta de latência é o indicador direto.
func TestPoolReusesConnections(t *testing.T) {
	var requests atomic.Int64

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()

	tuned := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     30 * time.Second,
		},
		Timeout: 5 * time.Second,
	}

	const N = 50
	for i := 0; i < N; i++ {
		resp, err := tuned.Get(srv.URL)
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}

	if got := requests.Load(); got != N {
		t.Errorf("esperava %d requests no handler, obteve %d", N, got)
	}
}

// BenchmarkClientNoPool mede o custo quando DisableKeepAlives=true
// força fechamento da conexão após cada response. Em loopback o custo
// é ~50-200 µs por iteração (dial + response). Em rede real, +RTT.
//
// Este é o "piso" do que custa falar HTTP sem pool — quanto cada
// request paga em overhead fixo de transporte.
func BenchmarkClientNoPool(b *testing.B) {
	srv := newTestServer()
	defer srv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true, // força nova conexão por request
		},
		Timeout: 5 * time.Second,
	}

	var conns atomic.Int64
	start := time.Now()

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doRequest(b, client, srv.URL, &conns)
		}
	})

	elapsed := time.Since(start).Seconds()
	b.ReportMetric(float64(conns.Load())/elapsed, metricConnsPerSec)
}

// BenchmarkClientDefaultPool usa o DefaultTransport — MaxIdleConnsPerHost=2.
// Com 10 workers (GOMAXPROCS) disputando 2 slots idle, 8 de cada 10
// iterações abrem conexão nova. O "pool" existe mas é insuficiente —
// o gotcha silencioso do Go em microserviços.
//
// Esperado: melhor que NoPool (os 2 slots funcionam), mas muito pior
// que TunedPool.
func BenchmarkClientDefaultPool(b *testing.B) {
	srv := newTestServer()
	defer srv.Close()

	// Crucial: clonar DefaultTransport para garantir isolamento entre
	// benchmarks. DefaultClient seria compartilhado com outros testes.
	client := &http.Client{
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
		Timeout:   5 * time.Second,
	}

	var conns atomic.Int64
	start := time.Now()

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doRequest(b, client, srv.URL, &conns)
		}
	})

	elapsed := time.Since(start).Seconds()
	b.ReportMetric(float64(conns.Load())/elapsed, metricConnsPerSec)
}

// BenchmarkClientTunedPool usa MaxIdleConnsPerHost=100 — folga para os
// 10 workers manterem conexão quente sem disputar slot. Iteração
// domina o custo do request útil, handshake é amortizado.
//
// Esperado: 10-50× mais rápido que NoPool em loopback.
func BenchmarkClientTunedPool(b *testing.B) {
	srv := newTestServer()
	defer srv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        1000,
			MaxIdleConnsPerHost: 100, // o ajuste que importa
			IdleConnTimeout:     60 * time.Second,
			// Demais defaults: ForceAttemptHTTP2, timeouts razoáveis.
		},
		Timeout: 5 * time.Second,
	}

	var conns atomic.Int64
	start := time.Now()

	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			doRequest(b, client, srv.URL, &conns)
		}
	})

	elapsed := time.Since(start).Seconds()
	b.ReportMetric(float64(conns.Load())/elapsed, metricConnsPerSec)
}

// BenchmarkClientTunedPool_SingleWorker é um controle: o TunedPool com
// apenas 1 worker não sofre contenção nem de pool nem de conexão.
// Mede o piso absoluto de latência HTTP em loopback com keep-alive.
//
// Útil para interpretar quão "próximo do ideal" o bench paralelo fica.
func BenchmarkClientTunedPoolSingleWorker(b *testing.B) {
	srv := newTestServer()
	defer srv.Close()

	client := &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:        100,
			MaxIdleConnsPerHost: 100,
			IdleConnTimeout:     60 * time.Second,
		},
		Timeout: 5 * time.Second,
	}

	var conns atomic.Int64
	start := time.Now()

	b.ReportAllocs()
	for b.Loop() {
		doRequest(b, client, srv.URL, &conns)
	}

	elapsed := time.Since(start).Seconds()
	b.ReportMetric(float64(conns.Load())/elapsed, metricConnsPerSec)
}
