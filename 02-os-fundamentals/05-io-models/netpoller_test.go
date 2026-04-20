// Package iomodels demonstra como o netpoller do Go transforma o padrão
// "uma goroutine por conexão" em algo escalável. O servidor é ingênuo de
// propósito — toda a mágica está no runtime.
//
// Para rodar:
//
//	go test -run TestEchoServer -v
//	go test -bench=. -benchmem -count=3
package iomodels

import (
	"bytes"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Servidor echo: ingênuo de propósito
// ---------------------------------------------------------------------------
//
// Uma goroutine por conexão, for { read; write }. O runtime + netpoller
// cuidam de todo o park/unpark invisivelmente. No Linux, a syscall real
// envolvida é epoll_wait; no macOS, kqueue; no Windows, IOCP.

type echoServer struct {
	ln     net.Listener
	active atomic.Int64 // conexões atualmente servidas
	total  atomic.Int64 // total de conexões aceitas
	wg     sync.WaitGroup
	stop   atomic.Bool
}

// startEchoServer sobe um listener em 127.0.0.1:0 (OS escolhe porta) e
// serve conexões até Close ser chamado.
func startEchoServer(t testing.TB) *echoServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	s := &echoServer{ln: ln}

	s.wg.Add(1)
	go s.acceptLoop()

	t.Cleanup(func() {
		s.Close()
	})
	return s
}

func (s *echoServer) addr() string {
	return s.ln.Addr().String()
}

func (s *echoServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			if s.stop.Load() {
				return
			}
			// listener fechado ou transiente — encerra
			return
		}
		s.total.Add(1)
		s.active.Add(1)
		s.wg.Add(1)
		go s.serve(conn)
	}
}

func (s *echoServer) serve(conn net.Conn) {
	defer s.wg.Done()
	defer s.active.Add(-1)
	defer conn.Close()

	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			if _, werr := conn.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

func (s *echoServer) Close() {
	if s.stop.Swap(true) {
		return
	}
	_ = s.ln.Close()
	// Damos um curto tempo para conexões ativas encerrarem; benchmarks
	// fecham as conexões do lado cliente antes de sair.
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// ---------------------------------------------------------------------------
// 1. Smoke test — correção do echo
// ---------------------------------------------------------------------------

func TestEchoServer(t *testing.T) {
	s := startEchoServer(t)

	conn, err := net.Dial("tcp", s.addr())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	payload := []byte("hello netpoller")
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}

	resp := make([]byte, len(payload))
	if _, err := io.ReadFull(conn, resp); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(resp, payload) {
		t.Fatalf("echo mismatch: got %q want %q", resp, payload)
	}
}

// ---------------------------------------------------------------------------
// 2. Benchmarks: N clientes concorrentes fazendo round-trips
// ---------------------------------------------------------------------------
//
// Cada iteração do b.Loop() dispara N conexões em paralelo; cada conexão
// faz *roundtripsPerConn* round-trips de `payload`. Reportamos:
//   - ns/op (tempo total do lote)
//   - conn/s (conexões abertas + servidas por segundo)
//   - ns/conn (tempo médio por conexão)
//
// b.SetBytes com o total transferido por iteração dá MB/s via -benchmem.

const roundtripsPerConn = 4

var payload = bytes.Repeat([]byte("x"), 128)

func benchConcurrent(b *testing.B, n int) {
	s := startEchoServer(b)
	addr := s.addr()

	// Cada conexão: n_rt round-trips; payload ida + volta por rt.
	bytesPerIter := int64(n) * int64(roundtripsPerConn) * int64(len(payload)) * 2
	b.SetBytes(bytesPerIter)
	b.ReportAllocs()

	b.ResetTimer()
	for b.Loop() {
		var wg sync.WaitGroup
		wg.Add(n)
		for i := 0; i < n; i++ {
			go func() {
				defer wg.Done()
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					b.Errorf("dial: %v", err)
					return
				}
				defer conn.Close()

				buf := make([]byte, len(payload))
				for j := 0; j < roundtripsPerConn; j++ {
					if _, err := conn.Write(payload); err != nil {
						b.Errorf("write: %v", err)
						return
					}
					if _, err := io.ReadFull(conn, buf); err != nil {
						b.Errorf("read: %v", err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}
	b.StopTimer()

	// conn/s: total de conexões abertas durante o bench / tempo total.
	totalConns := float64(b.N) * float64(n)
	b.ReportMetric(totalConns/b.Elapsed().Seconds(), "conn/s")
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/totalConns, "ns/conn")
}

func BenchmarkConcurrentConnections100(b *testing.B)  { benchConcurrent(b, 100) }
func BenchmarkConcurrentConnections1000(b *testing.B) { benchConcurrent(b, 1000) }
func BenchmarkConcurrentConnections5000(b *testing.B) { benchConcurrent(b, 5000) }
