// Exemplo mínimo de captura de execution trace.
//
// Roda ~2s de atividade mista (HTTP, CPU, channels), salva em trace.out,
// e imprime instruções para análise.
//
// Uso:
//
//	go run .
//	go tool trace trace.out
package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime/trace"
	"sync"
	"time"
)

func main() {
	f, err := os.Create("trace.out")
	if err != nil {
		panic(err)
	}
	defer f.Close()

	if err := trace.Start(f); err != nil {
		panic(err)
	}
	defer trace.Stop()

	ctx := context.Background()

	// 1) HTTP server local em porta aleatória.
	srv, url := startServer()
	defer srv.Close()

	var wg sync.WaitGroup

	// 2) Goroutine CPU-bound — aparecerá como bloco contínuo numa P.
	wg.Add(1)
	go func() {
		defer wg.Done()
		trace.WithRegion(ctx, "cpu-burn", func() {
			var x uint64 = 1
			for i := 0; i < 50_000_000; i++ {
				x = x*6364136223846793005 + 1
			}
			sink(x)
		})
	}()

	// 3) Channel ping-pong — goroutines se acordando mutuamente.
	wg.Add(1)
	go func() {
		defer wg.Done()
		trace.WithRegion(ctx, "ping-pong", func() {
			pingPong(1_000)
		})
	}()

	// 4) Cliente HTTP interno — goroutines parkeando no netpoller.
	wg.Add(1)
	go func() {
		defer wg.Done()
		trace.WithRegion(ctx, "http-client", func() {
			client := &http.Client{Timeout: 2 * time.Second}
			for i := 0; i < 20; i++ {
				resp, err := client.Get(url + "/hello")
				if err != nil {
					return
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		})
	}()

	wg.Wait()

	fmt.Println("Trace salvo em trace.out.")
	fmt.Println("Abra com: go tool trace trace.out")
}

// startServer sobe um HTTP server em porta aleatória local.
func startServer() (*http.Server, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/hello", func(w http.ResponseWriter, r *http.Request) {
		// Latência artificial pequena para o trace ter o que mostrar no netpoller.
		time.Sleep(2 * time.Millisecond)
		io.WriteString(w, "ok")
	})
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	return srv, "http://" + ln.Addr().String()
}

// pingPong cria duas goroutines trocando valores via dois canais — produz
// muitos eventos GoBlock/GoUnblock de sincronização.
func pingPong(n int) {
	a, b := make(chan int), make(chan int)
	done := make(chan struct{})
	go func() {
		for i := 0; i < n; i++ {
			b <- <-a
		}
		close(done)
	}()
	for i := 0; i < n; i++ {
		a <- i
		<-b
	}
	<-done
}

// sink: evita DCE do loop CPU-bound.
var sinkV uint64

func sink(v uint64) { sinkV ^= v }
