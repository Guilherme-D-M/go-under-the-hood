# 08-06 — Fan-Out / Fan-In: o pipeline clássico Go

Se há um padrão que justifica Go como linguagem, é este. Um produtor emite itens num canal; N workers consomem e processam em paralelo (fan-out); o resultado é mergeado de volta num canal único (fan-in). Com `context.Context` propagando cancelamento, tem-se um *pipeline* composável, cancelável, e naturalmente balanceado.

Este experimento implementa `FanOut` e `FanIn` genéricos (Go 1.18+), com propagação de cancelamento via `ctx.Done()`. Sobre isso, os benchmarks comparam versão serial vs 8 workers em trabalho CPU-bound (SHA-256 de um buffer) — esperando **speedup proporcional a `GOMAXPROCS`** quando o trabalho é paralelisável.

A referência conceitual permanece o [blog post de Sameer Ajmani](https://go.dev/blog/pipelines) (2014), que continua sendo leitura obrigatória para qualquer dev Go serious.

---

## 1. Fan-out: N workers, 1 canal de entrada

```go
func FanOut[In, Out any](
    ctx context.Context,
    in <-chan In,
    numWorkers int,
    work func(In) Out,
) <-chan Out {
    out := make(chan Out)
    var wg sync.WaitGroup
    for i := 0; i < numWorkers; i++ {
        wg.Add(1)
        go func() {
            defer wg.Done()
            for v := range in {
                select {
                case out <- work(v):
                case <-ctx.Done():
                    return
                }
            }
        }()
    }
    go func() { wg.Wait(); close(out) }()
    return out
}
```

### 1.1 Balanceamento automático

Não há dispatcher. Não há round-robin. Os N workers fazem `<-in` simultaneamente; o Go runtime escolhe um (semanticamente arbitrário). Quem estiver disponível pega o próximo item. Workers mais rápidos pegam mais itens. Workers mais lentos pegam menos — é a semântica de um work-stealing trivial.

**Consequência:** o canal `in` é o ponto de sincronização. Se o produtor é mais lento que os workers, `<-in` bloqueia os workers (canais não bufferizados). Se os workers são mais lentos, o produtor bloqueia em `in <- v`. Contrapressão natural.

### 1.2 Propagação de cancelamento

O `select` com `ctx.Done()` é **crítico**. Sem ele, o worker fica travado em `out <- work(v)` se o consumidor do `out` abandonar:

```go
// ERRADO — deadlock silencioso
go func() {
    for v := range in {
        out <- work(v) // ← bloqueia para sempre se ninguém lê out
    }
}()
```

Com `ctx`, o worker volta quando o contexto é cancelado. Mais: quando o produtor fecha `in`, o `for range` termina e o worker sai limpo.

### 1.3 Close do output channel

O padrão `wg.Wait(); close(out)` em goroutine separada é **idiomático e crítico**. Fecha `out` **depois** que todos os workers terminaram, sinalizando fim da stream para o consumidor. Sem isso:

- O consumidor `for v := range out` trava para sempre após o último item.
- O consumidor não sabe se deve esperar mais ou se o produtor morreu.

---

## 2. Fan-in: N canais, 1 canal de saída

```go
func FanIn[T any](ctx context.Context, channels ...<-chan T) <-chan T {
    out := make(chan T)
    var wg sync.WaitGroup
    for _, ch := range channels {
        wg.Add(1)
        go func(c <-chan T) {
            defer wg.Done()
            for v := range c {
                select {
                case out <- v:
                case <-ctx.Done():
                    return
                }
            }
        }(ch)
    }
    go func() { wg.Wait(); close(out) }()
    return out
}
```

### 2.1 Por que 1 goroutine por canal

Alternativa ingênua: um `select` grande com todos os canais.

```go
// Não escala — e é sintaticamente impossível com N canais.
for {
    select {
    case v := <-ch1: out <- v
    case v := <-ch2: out <- v
    // ... não dá para fazer com N dinâmico
    }
}
```

Problema 1: um `select` com N canais tem custo O(N) por iteração (varredura linear para encontrar canal pronto). 1 goroutine por canal é O(1) amortizado por evento.

Problema 2: `select` estático não suporta N dinâmico. Haveria `reflect.Select`, que é **30× mais lento**.

A goroutina-por-canal escala linearmente, é cancelável, e os canais podem ser adicionados dinamicamente em variações do padrão.

### 2.2 Semântica de ordem

`FanIn` **não preserva ordem**. Quem chegar primeiro ao `out` ganha. Se a ordem importa, você precisa de índices explícitos nos items (ex: `type Indexed[T] struct { Index int; Val T }`) e reordenação no consumidor — mas então perde todo o ganho de paralelismo.

**Em billing:** se você está processando faturas independentes, ordem não importa. Se você está replicando transações num ledger, ordem **importa** — use uma única consumer goroutine e `chan`, não fan-in.

---

## 3. Pipeline composável

Os dois juntos:

```go
numbers := producer(ctx)                          // <-chan int
squared := FanOut(ctx, numbers, 8, func(n int) int {
    return n * n
})                                                 // <-chan int
// (várias outras etapas)
results := FanIn(ctx, squared, otherSource)       // <-chan int
for v := range results { consume(v) }
```

Cada etapa:

- Recebe um `<-chan`.
- Retorna um `<-chan`.
- Roda em goroutines próprias.
- Fecha o canal de saída quando terminou.
- Respeita `ctx.Done()`.

**Composição sem frameworks:** é Go idiomático puro.

### 3.1 Cancelation cascade

```
ctx cancelado
    ↓
consumidor de `results` abandona (ou explicita)
    ↓
FanIn workers detectam ctx.Done() ou ch fechado
    ↓
workers do FanOut idem
    ↓
producer idem (se bem escrito)
    ↓
todas as goroutines terminam limpo
```

Requer que **cada** camada propague `ctx` para as próximas. Quem esquece, cria leak de goroutine — um dos bugs mais comuns em código Go de produção.

---

## 4. Quando fan-out/fan-in ganha (e quando não)

### 4.1 Trabalho CPU-bound paralelisável

SHA-256 de 1 MB cada, 10k items. Tempo serial: ~10 s em 1 core. Com `FanOut(ctx, in, 8, hashFn)`: ~1.3 s em 8 cores. **Speedup ~7.5×** — limitado por overhead de canal e Amdahl no producer.

**Regra:** se `work(v)` é >= 10 µs e paralelisável, fan-out ganha.

### 4.2 Trabalho I/O-bound independente

100 requests HTTP para diferentes URLs. Cada uma espera ~50 ms de rede. Serial: 5 s. Com 10 workers: **0.5 s** (limitado por rede/DNS, não CPU).

Neste caso, pode subir `numWorkers` muito acima de `GOMAXPROCS` — goroutines bloqueadas em I/O não consomem CPU. Typical: 10-100× GOMAXPROCS para I/O-bound.

### 4.3 Onde **não** ganha

- Work<= 1 µs: overhead de canal (send + receive) fica >= 100 ns, come 10%+ do tempo. Melhor batch ou chunking.
- Work com dependência de ordem — fan-in perde ordem.
- Work com shared state: cada `work(v)` precisa lock, serialização efetiva. Ganho ≈ 0.

---

## 5. Anti-padrões conhecidos

### 5.1 Goroutine leak por não fechar canal

```go
// ERRADO
go func() {
    for v := range in {
        out <- work(v)
    }
    // ← esquece close(out)
}()
```

Consumidor `for v := range out` trava para sempre. Toda chamada vaza N workers + 1 mergeador. Eventualmente OOM.

**Invariante:** quem escreve no canal é quem o fecha. Produtor fecha sua saída. Fan-in fecha `out` quando todos os producers internos terminam (via `wg.Wait()`).

### 5.2 Fechar canal de entrada por acidente

```go
// ERRADO — o fanout não é dono de `in`.
close(in)
```

Quem cria o canal é quem fecha. `FanOut` recebe `in <-chan` (**receive-only**), portanto nem sintaticamente consegue fechá-lo. Essa é uma das razões de `<-chan` ser o tipo correto em APIs.

### 5.3 `numWorkers` exagerado para CPU-bound

```go
FanOut(ctx, in, 1000, cpuWork) // ← GOMAXPROCS=8
```

Vai 1000 goroutines ao runtime, mas só 8 rodam. As outras 992 ficam em `runnable`, causando **contention scheduling** (scheduler precisa eleger candidato N vezes). Custo real: mais caro que 8 workers pelo overhead do scheduler.

**Regra CPU-bound:** `numWorkers = GOMAXPROCS`.
**Regra I/O-bound:** `numWorkers` = máximo tolerado (de conexão, de memória, etc).

### 5.4 Não propagar ctx em `work`

```go
FanOut(ctx, in, 8, func(v Task) Result {
    return slowDBQuery(v) // ← sem ctx; query continua mesmo após ctx.Done()
})
```

O worker só checa ctx entre iterações; se `work` interno bloqueia, cancelamento não chega. Em `work` que faz I/O, aceitar `ctx` explicitamente:

```go
FanOut(ctx, in, 8, func(v Task) Result {
    return slowDBQuery(ctx, v) // OK
})
```

A API do `FanOut` neste módulo passa somente `v` — em produção real, considerar `work func(context.Context, In) Out`.

---

## 6. Implementação deste experimento

`pipeline.go` expõe:

```go
func FanOut[In, Out any](
    ctx context.Context,
    in <-chan In,
    numWorkers int,
    work func(In) Out,
) <-chan Out

func FanIn[T any](
    ctx context.Context,
    channels ...<-chan T,
) <-chan T
```

Escolhas:

- **Canal de saída não-bufferizado** — contrapressão imediata. Se consumer é lento, workers bloqueiam em `out <-`, que por sua vez bloqueia consumo de `in`. Alternativa: bufferizar em `numWorkers` ou mais; ganha throughput em bursts, perde contrapressão.
- **Select com `ctx.Done` dentro do worker** — essencial para cancelamento. Custo: ~10-30 ns por iteração.
- **Close do `out` em goroutine separada via `wg.Wait`** — padrão canônico.

---

## 7. Testes e benchmarks

### `TestFanOutFanIn_Basic`

1000 items, 8 workers, work trivial (identidade ou +1). Verifica:

- Todos os 1000 items aparecem no output (soma, set, etc).
- Nenhum item duplicado.
- O canal de output fecha após o producer fechar o input.

### `TestFanOutFanIn_Cancellation`

1000 items, cancelar `ctx` no meio. Verifica:

- Workers param (output channel fecha).
- Número de items processados < 1000.
- Nenhuma goroutine vazada (dá para checar com `runtime.NumGoroutine` antes/depois + delay).

### `BenchmarkFanOut_SerialBaseline`

10000 items, work CPU-bound (SHA-256 de 4 KB). Processamento serial, 1 goroutine. Baseline absoluto.

### `BenchmarkFanOut_8Workers`

Mesmo trabalho, 8 workers em FanOut. Esperado: **~7-8× mais rápido** em máquina com 8+ cores. O gap com speedup ideal (8×) vem de:

- Amdahl: producer single-threaded.
- Channel overhead: ~100-200 ns por item em canal não-bufferizado.
- Cache contention se `work` acessa memória compartilhada (não neste bench — SHA-256 opera em buffer local).

---

## 8. Como rodar

```bash
cd 08-high-scale-patterns/06-fan-out-fan-in

go test -v
go test -race -v
go test -bench=. -benchmem -count=5
go test -bench=BenchmarkFanOut -cpu=1,2,4,8  # scaling experiment
```

---

## 9. Resultados esperados

Ambiente: devcontainer Linux · Go 1.24 · i7-13700F (24 threads).

```
BenchmarkFanOut_SerialBaseline-24    <aguardando>   <allocs>
BenchmarkFanOut_8Workers-24          <aguardando>   <allocs>
```

### Leitura esperada

1. **Serial:** cada item ~X µs (SHA-256 de 4 KB ≈ 10-20 µs CPU moderna).
2. **8 workers:** cada item ~X/~7 µs de relógio — speedup sub-linear por Amdahl + canal.
3. **Scaling com `-cpu=1,2,4,8`:** speedup deveria crescer aproximadamente linearmente até saturar GOMAXPROCS, depois plateau (mais workers não ajudam se não há mais cores).

---

## 10. Referências

- Sameer Ajmani — [*Go Concurrency Patterns: Pipelines and cancellation*](https://go.dev/blog/pipelines) (2014).
- Rob Pike — [*Concurrency is not parallelism*](https://go.dev/blog/waza-talk).
- The Go Programming Language (Donovan/Kernighan), cap. 8 — "Goroutines and Channels".
- `errgroup` em `golang.org/x/sync` — extensão clássica com propagação de erro (não incluída aqui por ser fora da stdlib).

---

## 11. Perguntas para reflexão

1. **Por que `<-chan T` em parâmetro de API e não `chan T`?** (Tipo direction-aware: o receptor nem consegue acidentalmente escrever/fechar. Clareza de contrato.)
2. **Qual o custo por item de um canal não-bufferizado em Go 1.24?** (~100-250 ns/send+recv — measurable mas não dominante para work >= 1 µs.)
3. **Em fan-out CPU-bound, por que `numWorkers > GOMAXPROCS` piora?** (Scheduler overhead; goroutines runnable além dos cores = seleção extra sem ganho de paralelismo.)
4. **Como preservar ordem num pipeline?** (Índice explícito nos items + reordenação no consumidor via heap ou buffer. Mas frequentemente perde todo o ganho de paralelismo.)
5. **Qual a relação entre esse padrão e `errgroup`?** (errgroup adiciona: propagação de primeiro erro, cancelamento cascade automático, Wait() bloqueante. Vale em 90% dos casos de produção. Stdlib puro aqui por razão pedagógica.)
