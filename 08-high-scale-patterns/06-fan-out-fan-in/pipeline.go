// Package fanoutfanin implementa o padrão pipeline clássico Go —
// fan-out (1 produtor → N workers) e fan-in (N produtores → 1 consumer).
//
// A API é intencionalmente generic (Go 1.18+) para ser reusável em
// pipelines heterogêneos. Toda propagação de cancelamento é via
// context.Context — o padrão canônico.
//
// Design:
//
//   - FanOut cria numWorkers goroutines que consomem `in` e emitem
//     em `out`. O canal `out` é fechado quando todos terminam (via
//     sync.WaitGroup em goroutine dedicada).
//   - FanIn faz o reverso: 1 goroutine por canal de entrada, todas
//     escrevem num `out` único, que é fechado quando o último terminar.
//
// Ver README §1-3 para discussão de balanceamento, cancelamento e
// composição.
package fanoutfanin

import (
	"context"
	"sync"
)

// FanOut distribui valores de `in` entre `numWorkers` goroutines que
// executam `work`, retornando um canal com os resultados.
//
// Balanceamento é automático: workers disputam o canal `in`, o runtime
// escolhe um. Workers mais rápidos pegam mais itens naturalmente.
//
// Cancelamento: se `ctx.Done()` disparar, todos os workers terminam na
// próxima iteração (após a tarefa em andamento finalizar). O canal de
// retorno é fechado quando o último worker sair.
//
// Fechamento: `out` fecha quando `in` for fechado pelo produtor E todos
// os workers tiverem drenado seus itens pendentes. Ou quando `ctx` for
// cancelado.
//
// Recomenda-se numWorkers == runtime.GOMAXPROCS(0) para CPU-bound,
// e até 10-100× GOMAXPROCS para I/O-bound (goroutines bloqueadas não
// consomem CPU).
func FanOut[In, Out any](
	ctx context.Context,
	in <-chan In,
	numWorkers int,
	work func(In) Out,
) <-chan Out {
	out := make(chan Out)

	var wg sync.WaitGroup
	wg.Add(numWorkers)

	for i := 0; i < numWorkers; i++ {
		go func() {
			defer wg.Done()
			for {
				select {
				case v, ok := <-in:
					if !ok {
						// Producer fechou o canal; worker termina.
						return
					}
					result := work(v)
					select {
					case out <- result:
					case <-ctx.Done():
						// Consumer abandonou ou timeout — não tentar
						// mais enviar.
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	// Goroutine dedicada ao close: espera TODOS os workers terminarem
	// antes de fechar `out`. Esta é a invariante que sustenta
	// `for v := range fanOut(...)` no consumidor.
	go func() {
		wg.Wait()
		close(out)
	}()

	return out
}

// FanIn mergeia N canais de entrada em um único canal de saída.
//
// Uma goroutine por canal — arquitetura O(1) por evento (vs O(N) de
// um select estático com N canais, que além disso não suporta N
// dinâmico sem `reflect.Select`, que é ordens de grandeza mais lento).
//
// NÃO preserva ordem: quem chegar primeiro ao `out` ganha. Se ordem
// importa, use uma única goroutine consumidora em vez de fan-in.
//
// Fechamento: `out` fecha quando TODOS os canais de entrada estiverem
// fechados, ou quando `ctx` for cancelado.
func FanIn[T any](
	ctx context.Context,
	channels ...<-chan T,
) <-chan T {
	out := make(chan T)

	var wg sync.WaitGroup
	wg.Add(len(channels))

	for _, ch := range channels {
		go func(c <-chan T) {
			defer wg.Done()
			for {
				select {
				case v, ok := <-c:
					if !ok {
						return
					}
					select {
					case out <- v:
					case <-ctx.Done():
						return
					}
				case <-ctx.Done():
					return
				}
			}
		}(ch)
	}

	go func() {
		wg.Wait()
		close(out)
	}()

	return out
}
