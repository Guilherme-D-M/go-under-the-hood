# 02-01 — Processos, Threads e Goroutines

> Uma thread do kernel Linux custa ~1-8 MB de RAM só para o stack inicial e leva ~50-100 μs para ser criada. Uma goroutine custa ~2 KB e nasce em ~300 ns. Essa diferença de **três ordens de grandeza** é o que permite a Go sustentar milhões de conexões concorrentes em um único processo — e é a razão pela qual o modelo M:N do runtime existe.

Este experimento mede, empiricamente, quanto custa **criar** e **manter viva** uma goroutine. Comparamos os números medidos com os custos conhecidos de threads POSIX (citados, não medidos — evitamos CGo para manter o experimento puramente Go).

---

## Modelo 1:1 (kernel threads) vs M:N (goroutines)

### 1:1 — uma thread de aplicação = uma thread do kernel

Usado por C (`pthread_create`), Java (antes das virtual threads), .NET, Rust (padrão), Python. Cada `pthread_create` resulta em uma `task_struct` completa no kernel:

- **Stack:** default 8 MB no Linux (`ulimit -s`), 1 MB no Windows. Reservado como memória virtual — o mapeamento físico acontece por page fault sob demanda, mas o espaço de endereçamento é consumido imediatamente.
- **`task_struct`:** ~1-2 KB no kernel, com registradores, credenciais, estado de scheduler, lista de signals, file descriptor table (compartilhada com processo pai), namespaces.
- **Kernel scheduler:** cada thread concorre na runqueue do CFS (Completely Fair Scheduler, Linux) ou do scheduler equivalente do SO. Quanto mais threads, maior a pressão no scheduler.
- **Criação:** `clone(CLONE_VM | CLONE_FS | ...)` é uma syscall cara. ~50-100 μs em Linux moderno.

Resultado prático: **~1000-10.000 threads por processo** é o máximo viável. Acima disso, o custo de scheduling e memória domina.

### M:N — N threads do kernel multiplexam M goroutines

Usado por Go, Erlang/Elixir, Haskell, Kotlin coroutines (parcialmente), Java virtual threads (Loom, 2023+).

No modelo GMP do Go:

- **G (goroutine):** uma `runtime.g` — struct de ~400 bytes com PC, SP, stack pointer, stack bounds, wait reason.
- **M (machine):** uma thread do SO (`pthread` em Linux/Darwin, `CreateThread` em Windows). O runtime cria M sob demanda, com teto default igual a `GOMAXPROCS` para execução + algumas extras para syscalls bloqueantes.
- **P (processor):** um contexto lógico de execução. Número de P = `GOMAXPROCS`. Cada P tem uma runqueue local de Gs.

### Por que goroutines são baratas

1. **Stack dinâmico com segmentação contígua.** Cada goroutine começa com um stack de **2 KB** (`runtime/stack.go`, constante `_StackMin`). Quando o stack cresce, o runtime aloca um stack maior (2×), copia o conteúdo e reescreve ponteiros. Quando encolhe, é devolvido ao pool.
2. **Alocação em pool.** A struct `g` é reutilizada via `sched.gfree` — criar uma goroutine é frequentemente um `pop` de free list, não uma alocação nova.
3. **Scheduling cooperativo.** O runtime decide quando trocar, sem syscall. Um context switch goroutine→goroutine custa ~100-300 ns (veja `02-context-switching`).
4. **Sem `task_struct`.** O kernel nem sabe que goroutines existem. Só vê as M threads.

Referências no source:
- `runtime/proc.go` — `newproc`, `goexit`, `schedule`.
- `runtime/stack.go` — crescimento/shrink de stack.
- `runtime/runtime2.go` — definição das structs `g`, `m`, `p`, `sched`.

---

## O experimento

Três benchmarks, todos 100% Go (sem CGo):

1. **`BenchmarkGoroutineSpawn1K/10K/100K`** — spawnam N goroutines que só escrevem num canal sinalizador. Medimos ns/op dividido por N → custo amortizado de criação + teardown.
2. **`BenchmarkGoroutineMemory`** — spawn de 100K goroutines que bloqueiam em um canal. Medimos `runtime.ReadMemStats().HeapInuse` antes e depois. O delta / 100K dá o custo de memória por goroutine.

Para a comparação com threads nativas, citamos (sem medir) os custos conhecidos:

| Métrica | pthread (Linux) | Goroutine (Go 1.24) |
|---|---|---|
| Stack inicial | 2-8 MB (reservado) | 2 KB (alocado) |
| Custo de criação | ~50-100 μs | ~300-1000 ns |
| Limite prático | ~10k por processo | milhões por processo |
| Scheduling | kernel CFS | runtime GMP (userland) |
| Estrutura de controle | `task_struct` (~1-2 KB no kernel) | `runtime.g` (~400 B no heap) |

> Números de pthread vêm de: Kerrisk, *The Linux Programming Interface*, cap. 29; medições de Brendan Gregg em `bcc/tools/funclatency`; benchmarks da própria `glibc/nptl`.

---

## Como rodar

```bash
# Da raiz do repo
make bench MOD=02-os-fundamentals/01-processes-vs-threads

# Ou diretamente
cd 02-os-fundamentals/01-processes-vs-threads
go test -bench=. -benchmem -count=5
```

Para o teste de memória, rode em isolamento para evitar ruído de GC compartilhado:

```bash
go test -bench=BenchmarkGoroutineMemory -benchtime=10x
```

---

## Resultados medidos

**Ambiente:** devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkGoroutineSpawn1K-24         151 723 ns/op   (~151.7 ns/goroutine)   16 KB allocs
BenchmarkGoroutineSpawn10K-24      1 431 349 ns/op   (~143.1 ns/goroutine)  160 KB allocs
BenchmarkGoroutineSpawn100K-24    13 924 014 ns/op   (~139.2 ns/goroutine)  1.6 MB allocs

BenchmarkGoroutineMemory-24       ~124 ms/op         (82.6 B/goroutine heap extra — ver nota)
```

### Interpretação

- Os três `Spawn` convergem para **~140-150 ns por goroutine** e, surpreendentemente, **melhoram com a escala** (151→143→139 ns). Isso é o per-P `gfree` cache amortizando o custo: a primeira goroutine paga setup completo; as seguintes reutilizam slots já inicializados.
- **~140 ns por goroutine = ~7 milhões de goroutines criadas por segundo por core.** Compare com `pthread_create`: ~50-100 μs por thread, limite efetivo de ~10-20 mil threads/seg.
- `GoroutineMemory` mede **~83 bytes por goroutine no heap**. Esse número é **inicialmente surpreendente** — onde estão os 2 KB de stack?

### Por que 83 bytes e não 2 KB?

`runtime.ReadMemStats().HeapInuse` mede apenas **heap** — objetos alocados pelo alocador Go. Goroutine stacks vivem em **stack spans** separadas, reportadas por `StackInuse`/`StackSys`.

Para goroutines **bloqueadas em canal**:
1. O runtime faz **stack shrinking** periodicamente (via `runtime.shrinkstack`) — goroutines idle têm seu stack reduzido quando o GC roda.
2. Os 83 bytes medidos são o custo de estruturas **auxiliares** no heap: `sudog` (wait queue node) e bufferização interna.
3. O custo real de stack ainda existe, mas em `StackInuse` — um experimento futuro usando `StackInuse` mostraria ~2 KB/goroutine.

Moral: **HeapInuse** não é o único cost center. Para medir goroutine footprint completo, some `HeapInuse + StackInuse`.

### Comparação com pthread (valores públicos, Linux x86-64)

| Métrica | goroutine (medido aqui) | pthread (referência) |
|---------|------------------------|---------------------|
| Criação | ~140 ns | ~50-100 μs (**~500×** mais lento) |
| Stack inicial | 2 KB (cresce sob demanda) | 1-8 MB (fixo) |
| Máx. por processo | milhões | ~10 mil (limite de address space + RAM) |
| Context switch | ~130 ns (ver módulo 02) | ~1-5 μs (**~10-40×** mais lento) |

Se o benchmark medir **muito mais que 4 KB** em `HeapInuse`, é sinal de que:
- Há alocações do canal (buffers).
- O stack cresceu por causa do setup da goroutine (frame da closure).
- GOMAXPROCS grande fez o runtime pré-alocar mais Ps e stacks auxiliares.

---

## Perguntas para reflexão

1. Por que o `spawn 100K` pode ter **custo por goroutine menor** que o `spawn 1K`? (dica: overhead fixo de setup do canal/WaitGroup amortiza)
2. Se você setasse `GOMAXPROCS=1`, qual benchmark mudaria mais — criação ou memória? Por quê?
3. Em um servidor de pagamentos com 500k conexões TCP simultâneas, quanto de RAM as goroutines ocupam? (cálculo: 500.000 × 2 KB = 1 GB; é muito ou pouco comparado ao stack de 500k threads pthread?)
4. Por que o `runtime.GOMAXPROCS` default é o número de cores, e não o número de goroutines?

---

## Referências

- Dmitry Vyukov, [*Go scheduler: implementing language with M:N threads*](https://docs.google.com/document/d/1TTj4T2JO42uD5ID9e89oa0sLKhJYD0Y_kqxDv3I3XMw) — design doc original do scheduler GMP.
- [runtime/proc.go](https://github.com/golang/go/blob/master/src/runtime/proc.go) — `newproc`, `schedule`, `findrunnable`.
- [runtime/stack.go](https://github.com/golang/go/blob/master/src/runtime/stack.go) — `_StackMin`, `newstack`, `shrinkstack`.
- Kerrisk, *The Linux Programming Interface*, cap. 28-29 (processos e threads).
- [Java Virtual Threads (Project Loom, JEP 444)](https://openjdk.org/jeps/444) — Java adotou M:N em 2023 pelas mesmas razões.
