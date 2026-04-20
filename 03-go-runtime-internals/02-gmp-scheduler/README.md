# 03-02 — GMP Scheduler: Work Stealing na prática

Este experimento torna o scheduler do Go **observável**. Rodamos um programa CPU-bound que desbalança deliberadamente a carga entre os Ps, e usamos `GODEBUG=schedtrace=1000,scheddetail=1` para ver o runtime rebalancear via *work stealing*. Também medimos o impacto direto de `GOMAXPROCS` no throughput.

O objetivo: internalizar que o scheduler **não é um timer que distribui round-robin** — é um algoritmo de três níveis (runnext → local → global/netpoll/steal) com uma heurística de spinning e fairness embutidas.

---

## 1. O loop do scheduler, em detalhe

A função central está em [`runtime/proc.go`](https://github.com/golang/go/blob/master/src/runtime/proc.go), `schedule()`. Quando uma M está sem G para rodar, ela chama `findRunnable()`:

```
findRunnable():
    // Fairness: a cada 61 schedticks, puxa do global queue primeiro.
    if p.schedtick % 61 == 0 && sched.runqsize > 0:
        return globrunqget(p, 1)

    // (1) runnext: slot "hot", prioridade sobre a runq.
    if gp := p.runnext.cas_to_zero(); gp != nil:
        return gp

    // (2) Runq local (256 slots, operação lock-free com CAS).
    if gp := runqget(p); gp != nil:
        return gp

    // (3) Runq global (sob lock).
    if sched.runqsize > 0:
        lock(&sched.lock)
        gp := globrunqget(p, 0)  // pega metade ou um batch
        unlock(&sched.lock)
        if gp != nil: return gp

    // (4) Netpoller — I/O completou em algum fd?
    if list := netpoll(0); !list.empty():
        injectglist(&list)
        return list.pop()

    // (5) Work stealing: 4 tentativas em Ps aleatórios.
    for i := 0; i < 4; i++:
        victim := allp[cheaprand() % gomaxprocs]
        if gp := runqsteal(p, victim, stealRunNextG=i>2); gp != nil:
            return gp

    // (6) Sem trabalho: dorme em epoll_wait ou futex.
    stopm()
```

### Por que roubar metade?

Quando um P ladrão rouba de uma vítima, ele pega **metade dos itens da runq** em uma passada. Por que não pegar **um**, que custa menos no CAS? E por que não pegar **todos**?

- **Um item** resolveria apenas o roubo imediato. Na próxima vez que o ladrão ficasse sem trabalho (imediato, se a vítima tem backlog grande), teria que roubar de novo — **CAS + memory barrier + cache traffic** em cada roubo. Pingue-pongue.
- **Todos os itens** inverteria o problema: a vítima fica sem trabalho, e no próximo tick ela é que vai roubar.
- **Metade** é o equilíbrio teórico (idêntico ao que *Cilk* e *Tokio* usam): equilibra a carga em uma passada e o próximo roubo só acontece se a carga real estiver desbalanceada.

Implementação: `runqgrab` em `runtime/proc.go` copia `n/2` entries com um CAS no índice `head` da runq da vítima.

### Spinning Ms

Antes de dormir, um M pode ficar **spinning** — em loop ativo procurando trabalho — por até ~10 μs (`_Nspins`). O runtime mantém o invariante:

```
sched.nmspinning <= GOMAXPROCS / 2
```

A razão é delicada: quando uma nova G fica runnable (via `newproc`, `ready` etc.), o runtime só precisa acordar um M dormindo **se não houver um M spinning** — o spinning vai encontrá-la naturalmente. Isso evita *wakeup storms*. Mas manter todos os Ms spinning queimaria metade da CPU sem trabalho real. O ponto ótimo está empiricamente em `GOMAXPROCS/2`.

Referência: `resetspinning` + `wakep` em `runtime/proc.go`.

---

## 2. Observabilidade: `schedtrace` e `scheddetail`

Rodando com `GODEBUG=schedtrace=1000` o runtime imprime uma linha a cada 1000 ms:

```
SCHED 1001ms: gomaxprocs=8 idleprocs=0 threads=10 spinningthreads=0 needspinning=0 idlethreads=1 runqueue=4 [21 3 0 0 1 0 2 17]
```

Interpretação:

- `gomaxprocs=8` — 8 Ps.
- `idleprocs=0` — nenhum P ocioso (todos com trabalho).
- `threads=10` — 10 Ms existem (8 em uso + sysmon + uma criada para uma syscall passada).
- `spinningthreads=0` — ninguém spinning agora.
- `runqueue=4` — global runq com 4 Gs.
- `[21 3 0 0 1 0 2 17]` — tamanho da runq local de cada P. **Desequilíbrio** aqui indica oportunidade de work stealing que ainda não ocorreu.

Com `scheddetail=1` adicional, imprime um snapshot completo: estado de cada G, M, P. Muito verboso; use em sessões curtas.

---

## 3. Como rodar o exemplo

```bash
cd 03-go-runtime-internals/02-gmp-scheduler

# 1) Só executar, observa o scheduler rebalancear:
GODEBUG=schedtrace=1000 go run .

# 2) Detalhe completo (verboso):
GODEBUG=schedtrace=1000,scheddetail=1 go run .

# 3) Com GOMAXPROCS forçado:
GOMAXPROCS=2 GODEBUG=schedtrace=1000 go run .

# 4) Via Makefile:
make sched MOD=03-go-runtime-internals/02-gmp-scheduler
```

O programa spawna um "producer" que enfileira trabalho num canal e múltiplos workers que consomem. O truque é que o producer é mais rápido que um único worker, então a runq do P hospedeiro se enche antes dos outros — forçando *stealing*.

---

## 4. Benchmark de throughput

```bash
go test -bench=. -benchmem -cpu=1,2,4,8
```

O benchmark `BenchmarkWorkStealing` varia `GOMAXPROCS` (via `-cpu`) e mede o throughput total (tasks/sec) de um pool de workers que processa itens de um canal.

### Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkWorkStealing         3 237 051 ns/op   ~3.1 M tasks/sec   [GOMAXPROCS=1]
BenchmarkWorkStealing-2       3 116 163 ns/op   ~3.2 M tasks/sec
BenchmarkWorkStealing-4       3 214 348 ns/op   ~3.1 M tasks/sec
BenchmarkWorkStealing-8       3 169 824 ns/op   ~3.2 M tasks/sec
```

**Observação brutal: zero ganho com paralelismo.** 3.1-3.2M tasks/seg independente de GOMAXPROCS=1 ou 8. Isso **não** é um bug — é o ponto pedagógico do benchmark.

### Por que não escala

O design deste benchmark é **propositalmente adversarial ao work-stealing**:

1. **Canal único compartilhado**: cada `<-ch` requer lock interno do runtime (futex sob contenção). Com 8 workers, 8 CPUs disputam o mesmo lock → serialização efetiva.
2. **Trabalho por task é trivial** (`i*i`): o custo dominante é a coordenação, não a computação. Se o trabalho fosse, digamos, 10 μs, o gráfico seria diferente.
3. **Work-stealing acontece**, mas entre workers que têm o **mesmo problema** (canal vazio) — roubar de outro worker também em `recv` é inútil.

### Moral didática — por que isso importa em billing

Em código real de billing, padrões que parecem paralelos podem não ser:

- **Pipeline de 20 estágios com canais entre cada par** → ótimo para correção, ruim para escala. Cada etapa é um ponto de contenção.
- **Um único `chan Transaction` alimentando 100 workers** → mesmo gargalo. Throughput limitado ao receiver mais lento.

Soluções em produção:
- **Sharded channels**: K canais, roteamento por hash(transaction_id). Reduz contenção por fator K.
- **Runq por worker + stealing**: cada worker tem sua fila local, só vai a outras filas quando vazia. É exatamente o que o scheduler Go faz internamente — e o que você deveria emular em userspace para hot paths.
- **Lock-free MPMC queues** (`go.uber.org/atomic`, ou `concurrent-queues` equivalentes): funcionam bem em cenários com alta taxa de enfileiramento.

> Se seu profiler em produção mostra que aumentar `GOMAXPROCS` não aumenta throughput, faça esse teste mental: **meus workers disputam um único primitivo de sincronização?** É quase sempre isso.

---

## 5. Leitura complementar

- `runtime/proc.go` — `findRunnable`, `runqget`, `runqsteal`, `wakep`, `resetspinning`
- `runtime/runtime2.go` — struct `p` com `runq [256]guintptr`, `runqhead`, `runqtail`
- Dmitry Vyukov — *Scalable Go Scheduler Design Doc*
- *Analysis of the Go Runtime Scheduler* — Neil Deshpande (Columbia, 2012)
- *Scheduling multithreaded computations by work stealing* — Blumofe & Leiserson, JACM 1999 (o paper que inspirou o algoritmo)

---

## Perguntas para reflexão

1. Por que a runq local é de **256 slots** e não 64 ou 1024? (dica: `runq` é um array fixo inline na struct `p`, não cresce — quando lota, metade vai para global runq).
2. Se todos os seus workers ficam CPU-bound em loops sem chamadas de função (Go ≤ 1.13), o que acontecia? E após 1.14?
3. `GOMAXPROCS=1` desliga o work stealing? E o netpoller?
4. Por que o `schedtick % 61` e não um valor par? (hash anti-padronização).
5. Num servidor com **LLC** (last-level cache) compartilhada entre cores, roubar metade de outro P pode pagar caro em cache miss. Qual seria uma heurística melhor em CPUs NUMA grandes?
