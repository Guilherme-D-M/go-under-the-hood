# 06-01 — Concorrência vs Paralelismo: a distinção de Rob Pike, empiricamente

> "Concurrency is about **dealing** with lots of things at once. Parallelism is about **doing** lots of things at once." — Rob Pike, *Concurrency is not Parallelism* (2012)

Este sub-experimento existe para **materializar em nanossegundos** a diferença entre os dois conceitos. A confusão entre os termos é responsável por code reviews intermináveis e por designs que "parecem paralelos" mas rodam em lockstep. Em billing, confundir os dois custa capacidade de throughput por máquina — e portanto custa dinheiro real.

---

## 1. Definição formal

### Concorrência — propriedade de **estrutura**

Concorrência é a **decomposição** de um programa em tarefas logicamente independentes que podem progredir em qualquer ordem relativa. É uma propriedade do **design**, não da execução.

- Você escolhe concorrência quando escreve `go handleRequest(conn)` em vez de um loop sequencial.
- A decomposição existe **independentemente** de haver 1 ou N cores.
- Um programa pode ser concorrente e nunca rodar duas coisas simultaneamente (event loop single-threaded do Node.js é o exemplo canônico).

### Paralelismo — propriedade de **execução**

Paralelismo é a **execução simultânea** de duas ou mais tarefas, em instantes de tempo que se sobrepõem. É uma propriedade do **runtime** + **hardware**.

- Paralelismo exige N ≥ 2 cores ativos (ou N unidades de execução — SIMD lanes, GPU warps, etc.).
- Pode existir **sem** concorrência explícita (SIMD: uma instrução opera sobre 8 lanes do mesmo registrador; o programador não escreveu 8 tarefas).
- É o que **acelera** o wallclock.

### A equação canônica

```
Programa concorrente  ≠  Programa rápido
Programa paralelo     ≠  Programa correto
Programa concorrente + hardware paralelo = programa rápido (se bem desenhado)
```

Go separa explicitamente as duas camadas:

- `go f()` → expressa concorrência (decomposição).
- `GOMAXPROCS` → controla paralelismo (quantos OS threads executam Gs simultaneamente).

---

## 2. Exemplo 1 — Web server concorrente, **não** paralelo

Um servidor HTTP com:

```go
for {
    conn, _ := ln.Accept()
    go handleConn(conn)   // decomposição concorrente
}
```

Rodando com `GOMAXPROCS=1`: cada request é uma goroutine independente, mas apenas **uma** executa a qualquer momento. O scheduler entrelaça.

**Resultado:** alta concorrência (milhares de Gs), zero paralelismo (1 thread OS ativa). Se cada request faz I/O bloqueante, o scheduler (via `netpoller`) consegue servir 10k conexões com 1 core — sem paralelismo. Esse é o modelo do Node.js, Python asyncio, e de qualquer runtime event-loop.

---

## 3. Exemplo 2 — Map-reduce paralelo

```go
func parallelSum(xs []int) int {
    n := runtime.NumCPU()
    chunks := chunkify(xs, n)
    results := make([]int, n)
    var wg sync.WaitGroup
    for i, chunk := range chunks {
        wg.Add(1)
        go func(i int, c []int) {
            defer wg.Done()
            results[i] = sumSerial(c)
        }(i, chunk)
    }
    wg.Wait()
    total := 0
    for _, r := range results { total += r }
    return total
}
```

Rodando com `GOMAXPROCS=8`: **8 goroutines executam em 8 cores simultaneamente**. O wallclock cai (quase) linearmente com N cores — se o trabalho por chunk é dominado por CPU e o tamanho do vetor é grande o suficiente para amortizar o overhead do fan-out.

**Resultado:** concorrência (8 goroutines) **e** paralelismo (8 threads OS simultâneas). Throughput = 8× o serial (no limite ideal).

---

## 4. Amdahl's Law — o teto do speedup paralelo

Um programa tem uma fração `p` de trabalho paralelizável e `(1-p)` de trabalho serial (setup, agregação final, barreiras). O speedup máximo com N cores é:

```
S(N) = 1 / ((1-p) + p/N)

lim N→∞  S(N) = 1 / (1-p)
```

### Consequências práticas

| Paralelizável | Speedup em 8 cores | Speedup em ∞ cores |
|---------------|---------------------|---------------------|
| 50% | 1.78× | 2× |
| 90% | 4.71× | 10× |
| 95% | 6.15× | 20× |
| 99% | 7.48× | 100× |

Para **cobrar** o custo de adicionar cores em uma máquina, `p` precisa ser alto. Em billing:

- **Validação de transações individuais** (stateless): p ≈ 0.99 — escala bem.
- **Agregação de saldo global** (fan-in em um counter): p ≈ 0.5-0.7 — satura rápido.
- **Pipeline com estágio síncrono final** (persist → ledger): o estágio serial dominaria se não fosse sharded.

A **re-arquitetura para aumentar p** (sharding por account, batching, agregação hierárquica) é o que diferencia sistemas que escalam de sistemas que ficam presos em 4× de speedup mesmo em máquinas de 32 cores.

---

## 5. O benchmark — o que vamos medir

Três versões da mesma operação (soma de um vetor grande):

### `BenchmarkSerialSum` (baseline)

Uma única goroutine soma `N` elementos. Define o baseline de wallclock sem overhead de coordenação.

### `BenchmarkConcurrentSum` (concorrente, **não** paralelo)

O vetor é dividido em `W` partes, `W` goroutines somam em paralelo lógico — **mas** `GOMAXPROCS=1`. O scheduler entrelaça as Gs em um único thread. O resultado é matematicamente correto, mas o wallclock é **pior** que o serial:

- Mesmo trabalho de CPU.
- **Mais** overhead: criar W goroutines, WG.Add/Done, agregação.

Isso prova empiricamente que **concorrência sem paralelismo não acelera** — pode degradar.

### `BenchmarkParallelSum` (concorrente **e** paralelo)

Mesmíssimo código da versão concorrente, mas com `GOMAXPROCS = runtime.NumCPU()`. Agora as `W` goroutines são realmente distribuídas pelos cores disponíveis.

- Speedup esperado: próximo de `NumCPU()` para W ≥ NumCPU e vetor grande.
- Limitado por Amdahl: setup de chunks + agregação são seriais.

### Sub-benchmarks por número de workers

Usamos `b.Run(fmt.Sprintf("workers=%d", n))` com W ∈ {1, 2, 4, 8, 16}. Observações esperadas:

- `workers=1` (concurrent) ≈ serial + overhead pequeno.
- `workers=NumCPU` (parallel) ≈ máximo speedup.
- `workers > NumCPU` (parallel) → platô ou ligeira piora (cache thrash, contention).

---

## 6. Como rodar

```bash
cd 06-concurrency-deep-dive/01-concurrency-vs-parallelism

# Benchmark completo:
go test -bench=. -benchmem -count=5

# Comparar especificamente concorrente serial (GOMAXPROCS=1) vs paralelo:
GOMAXPROCS=1 go test -bench=BenchmarkConcurrentSum -benchmem -count=3
GOMAXPROCS=8 go test -bench=BenchmarkParallelSum -benchmem -count=3

# Varrer cores disponíveis (o benchmark usa b.Run internamente):
go test -bench=BenchmarkParallelSum -cpu=1,2,4,8 -benchmem
```

---

## 7. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkConcurrentSum/workers=1-24    292 µs/op
BenchmarkConcurrentSum/workers=2-24    180 µs/op   1.62× speedup
BenchmarkConcurrentSum/workers=4-24    151 µs/op   1.94× speedup
BenchmarkConcurrentSum/workers=8-24    123 µs/op   2.38× speedup
BenchmarkConcurrentSum/workers=16-24   144 µs/op   overhead domina — piora

BenchmarkParallelSum/workers=1-24      278 µs/op
BenchmarkParallelSum/workers=2-24      165 µs/op   1.68×
BenchmarkParallelSum/workers=4-24      139 µs/op   2.00×
BenchmarkParallelSum/workers=8-24      149 µs/op   ~1.87× (começa a saturar)
BenchmarkParallelSum/workers=16-24     162 µs/op   overhead
```

### Leitura

1. **Escalamento sub-linear.** Workers 1→8 dá apenas **2.4× speedup**, não 8×. O trabalho é memory-bound: soma de inteiros está limitada pela banda de memória (~45 GB/s no L3 do i7-13700F), não pela CPU. Adicionar cores acima disso não ajuda.
2. **Workers=16 piora.** Criar e sincronizar 16 goroutines custa mais do que se ganha com o trabalho adicional paralelizável. Existe um **ponto ótimo** — geralmente `W ≈ NumCPU físico / 2` a `NumCPU físico` para cargas memory-bound, ou `NumCPU` para CPU-bound puro.
3. **ConcurrentSum ≈ ParallelSum porque GOMAXPROCS = 24 default.** Esses benchmarks não isolam "concorrente mas não paralelo" de forma pura — seria necessário forçar `runtime.GOMAXPROCS(1)` no setup para ver o caso concorrente-sem-paralelismo (adicione `t.Setenv("GOMAXPROCS", "1")` ou `defer runtime.GOMAXPROCS(runtime.GOMAXPROCS(1))`).
4. **Amdahl's Law na prática:** a parte serial (fan-out, fan-in via WaitGroup) limita o speedup máximo. Com overhead de 50μs + trabalho paralelizável de 250μs, speedup máximo com infinitos workers é **300/50 = 6×** — nunca 24×.

---

## 8. Implicação para billing em escala

- **"Adicionei goroutines e não ficou mais rápido"** é um sintoma comum em code reviews. A resposta quase sempre é: "seu programa é concorrente mas não paralelo". Verifique `GOMAXPROCS` (deveria ser `NumCPU`), verifique que o trabalho é CPU-bound (não I/O esperando em serial), verifique o tamanho do chunk (muito pequeno → overhead domina).
- **I/O-bound vs CPU-bound define estratégia.** Para I/O-bound (maioria dos handlers de billing: DB, Kafka, HTTP), concorrência pura com `GOMAXPROCS` padrão é o suficiente — o scheduler entrelaça. Para CPU-bound (reconciliação, hashing, serialização em massa), você explicitamente desenha para paralelismo — chunks grandes, `runtime.NumCPU()` workers, zero contenção entre eles.
- **Amdahl é inescapável.** Se o seu "estágio final" é uma escrita serializada em banco, nenhum paralelismo resolve. Re-arquitete: sharded ledgers, eventual consistency, batching.

---

## 9. Leitura complementar

- *Concurrency is not Parallelism* — Rob Pike, [Heroku Waza 2012](https://go.dev/talks/2012/waza.slide) (talk fundador)
- *Go Concurrency Patterns* — Rob Pike, [Google I/O 2012](https://go.dev/talks/2012/concurrency.slide)
- *Amdahl's Law in the Multicore Era* — Hill & Marty, IEEE Computer 2008
- `runtime.GOMAXPROCS` — [godoc](https://pkg.go.dev/runtime#GOMAXPROCS)
- Módulo 03 (`03-go-runtime-internals/`) deste repositório — scheduler GMP, como `GOMAXPROCS` vira `P`

---

## Perguntas para reflexão

1. **Por que `ConcurrentSum` com W=8 e GOMAXPROCS=1 é pior que `SerialSum`?** (Dica: mesmo trabalho + overhead de context switches entre Gs + overhead de WG + agregação final.)
2. **Em que ponto `ParallelSum` deixa de escalar?** (Dica: W > NumCPU físico, ou quando o trabalho por chunk é menor que ~100 μs — overhead de goroutine domina.)
3. **Node.js é concorrente ou paralelo?** (Dica: event loop = concorrente single-threaded. `worker_threads` = paralelo.)
4. **Por que Amdahl é pessimista na prática?** (Dica: assume que a fração serial é fixa. Em realidade, pode-se re-arquitetar — sharding, batching — para reduzi-la. A lei dá o teto *dado* um design; mas designs podem mudar.)
5. **`GOMAXPROCS=1` impede todo paralelismo em Go?** (Dica: não — `runtime.LockOSThread` + cgo podem rodar em threads adicionais; o netpoller também. Mas Go-puro é single-threaded sob GOMAXPROCS=1.)
