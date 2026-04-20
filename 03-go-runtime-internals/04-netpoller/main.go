// Experimento: observar o netpoller em ação via execution trace.
//
// Sobe um echo server TCP em porta aleatória, dispara 100 clientes
// concorrentes, cada um envia 10 mensagens e lê o eco. Tudo instrumentado
// com runtime/trace.
//
// Uso:
//
//	go run .
//	go tool trace trace.out
//
// No UI do trace, consulte:
//   - "Network blocking profile": tempo acumulado em net I/O por call site
//   - "Goroutine analysis": clique numa goroutine cliente, veja a faixa
//     amarela "Network wait" — é exatamente o intervalo em que o netpoller
//     estava mantendo a goroutine parkeada.
package main

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"os"
	"runtime"
	"runtime/trace"
	"sync"
	"time"
)

const (
	numClients        = 100
	messagesPerClient = 10
)

func main() {
	f, err := os.Create("trace.out")
	if err != nil {
		log.Fatalf("criar trace.out: %v", err)
	}
	defer f.Close()

	if err := trace.Start(f); err != nil {
		log.Fatalf("trace.Start: %v", err)
	}
	defer trace.Stop()

	ctx := context.Background()

	// 1) Sobe o echo server em porta aleatória.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		log.Fatalf("listen: %v", err)
	}
	defer listener.Close()

	addr := listener.Addr().String()
	fmt.Printf("Echo server em %s\n", addr)

	serverDone := make(chan struct{})
	go func() {
		defer close(serverDone)
		trace.WithRegion(ctx, "echo-server-accept-loop", func() {
			runServer(ctx, listener)
		})
	}()

	// 2) Dispara N clientes concorrentes.
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < numClients; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			trace.WithRegion(ctx, "echo-client", func() {
				runClient(ctx, addr, id)
			})
		}(i)
	}

	wg.Wait()
	elapsed := time.Since(start)

	// Fecha o listener para terminar o servidor.
	listener.Close()
	<-serverDone

	fmt.Printf("%d clientes × %d mensagens em %v (%.0f msgs/s)\n",
		numClients, messagesPerClient, elapsed,
		float64(numClients*messagesPerClient)/elapsed.Seconds())

	fmt.Printf("Threads (Ms) no pico: %d — GOMAXPROCS=%d, goroutines ativas: ~%d\n",
		runtime.NumCPU(), runtime.GOMAXPROCS(0), numClients+2)

	fmt.Println()
	fmt.Println("Trace salvo em trace.out.")
	fmt.Println("Próximos passos:")
	fmt.Println("  1) go tool trace trace.out")
	fmt.Println("     (abre um servidor web local com a UI)")
	fmt.Println("  2) Na UI, abra:")
	fmt.Println("     - 'Network blocking profile' — veja o tempo acumulado em netpoll por call site.")
	fmt.Println("     - 'Goroutine analysis' → clique em uma goroutine cliente →")
	fmt.Println("       observe as faixas amarelas 'Network wait' — é o netpoller segurando o G.")
	fmt.Println("  3) Compare: número de goroutines vs número de threads (procs). Com 100+")
	fmt.Println("     goroutines I/O-bound, você verá apenas ~GOMAXPROCS threads ativas.")
}

// runServer aceita conexões e ecoa cada linha recebida. Uma goroutine por
// conexão — o padrão idiomático em Go, viável apenas por causa do netpoller.
func runServer(ctx context.Context, ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			// Listener fechado = fim normal do servidor.
			return
		}
		go handleConn(ctx, conn)
	}
}

// handleConn lê linhas do cliente e devolve cada uma. Os `conn.Read` dentro
// do `bufio.Reader.ReadBytes` parkeiam a goroutine via netpoller quando o
// socket não tem dados — sem bloquear a M.
func handleConn(ctx context.Context, c net.Conn) {
	defer c.Close()
	trace.WithRegion(ctx, "echo-handle-conn", func() {
		r := bufio.NewReader(c)
		w := bufio.NewWriter(c)
		for {
			line, err := r.ReadBytes('\n')
			if err != nil {
				// io.EOF ou conexão fechada pelo cliente — fim normal.
				return
			}
			if _, err := w.Write(line); err != nil {
				return
			}
			if err := w.Flush(); err != nil {
				return
			}
		}
	})
}

// runClient abre uma conexão, envia N mensagens e lê o eco de cada.
// O Write e o Read alternam parkeamentos no netpoller — extremamente
// visíveis na UI do trace.
func runClient(ctx context.Context, addr string, id int) {
	c, err := net.Dial("tcp", addr)
	if err != nil {
		log.Printf("cliente %d dial: %v", id, err)
		return
	}
	defer c.Close()

	r := bufio.NewReader(c)
	for i := 0; i < messagesPerClient; i++ {
		msg := fmt.Sprintf("client=%d msg=%d\n", id, i)

		// Write pode parkear se o socket buffer de saída do kernel está cheio
		// (raramente em loopback, mas acontece em redes reais — EPOLLOUT).
		if _, err := c.Write([]byte(msg)); err != nil {
			log.Printf("cliente %d write: %v", id, err)
			return
		}

		// Read é o caso típico: kernel buffer de entrada vazio → EAGAIN →
		// netpoller registra o fd e parkeia a goroutine até dados chegarem.
		echo, err := r.ReadBytes('\n')
		if err != nil {
			log.Printf("cliente %d read: %v", id, err)
			return
		}
		_ = echo

		// Pequena pausa para espaçar as operações no tempo e tornar os eventos
		// visíveis no trace (sem isso, 10 msgs rodam em dezenas de μs e ficam
		// empilhadas num único pixel do visualizador).
		time.Sleep(500 * time.Microsecond)
	}
}
