# Módulo 03 — Go Runtime Internals

> O runtime do Go é um mini sistema operacional em userspace. Ele agenda goroutines sobre threads, gerencia stacks que crescem dinamicamente, integra I/O assíncrono num modelo síncrono e detecta loops que monopolizam o processador. Ignorar esse runtime é escrever Go como se fosse Java — e colher latência de cauda larga em billing.

Este é o **núcleo do plano de estudos**. Sem dominar o scheduler GMP, o netpoller e a preempção, qualquer otimização posterior (GC, memória, concorrência) é chute no escuro. Aqui conectamos o que foi estudado em [01-cpu-and-hardware](../01-cpu-and-hardware/) (cache, context switch físico) e [02-os-fundamentals](../02-os-fundamentals/) (threads, epoll, syscalls) com a máquina de execução real do Go.

---

## 1. O problema: por que o modelo 1:1 de C não escala

Linguagens como C, C++ e Java usam o modelo **1:1**: cada *thread* de aplicação é uma *kernel thread*. A tabela abaixo resume os custos (Linux x86-64 moderno):

| Métrica | Kernel thread (C/Java) | Goroutine (Go) |
|---|---|---|
| Stack inicial | 1-8 MB (mapeada lazy) | **2 KB** (cresce sob demanda) |
| Custo de criação | ~50-100 μs (`clone(2)` + setup) | **~300 ns** (alocação + enqueue) |
| Context switch | 1-5 μs (via kernel, TLB pollution) | **~200 ns** (swap de registradores, sem kernel) |
| Máximo prático | ~10k-100k por processo | **milhões** |
| Scheduler | CFS do kernel | Runtime do Go (userspace) |

**Cálculo de escala.** Um servidor de billing atendendo 1M de conexões simultâneas em modelo 1:1 precisaria de ~1-8 TB só de stacks. Inviável. O modelo **M:N** de Go multiplexa **M goroutines** (aplicação) sobre **N OS threads** (kernel), com N ≈ `GOMAXPROCS`. Resultado: 1M de conexões custa ~2 GB de stacks iniciais, e o scheduler do runtime não atravessa a barreira kernel/userspace a cada troca.

O pano de fundo formal é a tese de Dmitry Vyukov (2012, [design doc](https://golang.org/s/go11sched)), que substituiu o scheduler antigo do Go 1.0 (um *global run queue* protegido por mutex — que serializava tudo) pelo modelo GMP que existe hoje.

---

## 2. Goroutines — a struct `g`

Uma goroutine é, em última análise, uma instância da struct `g` declarada em [`runtime/runtime2.go`](https://github.com/golang/go/blob/master/src/runtime/runtime2.go). Campos críticos:

- `stack.lo`, `stack.hi` — limites da stack atual (cresce/encolhe).
- `stackguard0` — sentinela verificada no prólogo de toda função para detectar *stack overflow* iminente e disparar `morestack`.
- `m` — ponteiro para a M em que a goroutine está rodando (nil se não está).
- `sched` — **`gobuf`** contendo PC e SP salvos em pontos de switch.
- `atomicstatus` — estado (`_Gidle`, `_Grunnable`, `_Grunning`, `_Gwaiting`, `_Gsyscall`, `_Gdead`, etc.).
- `goid` — id para debug/traces (não é API pública).

### Stack de 2 KB que cresce

A goroutine nasce com uma stack de **2 KB** (constante `_StackMin` em `runtime/stack.go`). Quando o prólogo de uma função detecta que o SP cruzaria o `stackguard`, ele chama `runtime.morestack`, que:

1. Aloca uma nova stack com **o dobro do tamanho** (duplicação até o limite de 1 GB).
2. Copia os frames existentes para a nova stack (`copystack`).
3. **Ajusta todos os ponteiros internos** para a nova stack (o compilador emite metadata por frame para permitir isso).
4. Retoma a execução.

Assim, uma goroutine que ficou idle a vida toda consome 2 KB; uma que recursa pesadamente pode usar megabytes temporariamente. No GC subsequente, a stack pode **encolher** se usar consistentemente menos da metade.

Detalhes em [01-goroutines-internals](./01-goroutines-internals/).

---

## 3. O modelo GMP

Três entidades coordenadas por ponteiros recíprocos:

```
   +---------+      +---------+      +---------+
   |   G     |      |   G     |      |   G     |         (goroutines: milhares/milhões)
   +----+----+      +----+----+      +----+----+
        |                |                |
        +---- local runq --------+        |
                                 v        |
        +---------------+    +---+---+    |
        |   P (idx 0)   |    | P (1) |    |  ... até GOMAXPROCS
        | - runq[256]   |    |       |    |
        | - runnext     |    |       |    |
        | - mcache      |    |       |    |
        +-------+-------+    +---+---+    |
                |                |        |
                v                v        v
           +----+----+      +----+----+
           |    M    |      |    M    |   (OS threads: ~N = GOMAXPROCS + alguns em syscall/parked)
           | g0 sched|      | g0 sched|
           +----+----+      +----+----+
                |                |
                v                v
        +-------+------+  +------+------+
        | kernel thread|  | kernel thread|  (Linux: clone; macOS: pthread; Windows: CreateThread)
        +--------------+  +--------------+
```

### G — Goroutine

Unidade de trabalho. Pequena, barata, milhões por processo.

### M — *Machine* (OS thread)

Uma *kernel thread* gerenciada pelo runtime. Cada M tem:

- Uma goroutine especial `g0` com stack grande (~8 KB em sistemas padrão, até 32 KB) usada para **executar o próprio código do scheduler** — só goroutines normais rodam sobre g0, nunca o contrário.
- Um ponteiro para o P ao qual está acoplada (ou `nil` se está "ociosa" ou em syscall sem P).
- TLS (thread-local storage) com ponteiro para a M corrente — é assim que `getg()` funciona em assembly.

Um M só executa Gs enquanto está acoplado a um P. Se perde o P (por syscall bloqueante ou preempção), vai para um pool ocioso.

### P — *Processor* (escalonador lógico)

Este é o componente central — ele **não é um core de CPU**; é uma abstração do scheduler que detém o direito de executar código Go. Existem exatamente `GOMAXPROCS` Ps. Cada P possui:

- **`runq`** — fila local circular de até **256 Gs** prontas para rodar.
- **`runnext`** — slot único "hot" com prioridade sobre a runq (última G acordada tende a ter cache quente).
- **`mcache`** — cache de alocação local (bypass do mutex central do `mheap`).
- Buffers de GC (assist credit, write barrier buffer).
- Timers locais (desde Go 1.14).

**Por que P existe.** O scheduler 1.0 tinha uma única runq global sob mutex — não escalava. Dividir a runq em N Ps transforma a maior parte do agendamento em operação **lock-free local**, e só recorre a estruturas globais (via CAS) quando há desbalanceamento.

### Estados de uma goroutine

| Estado | Significado |
|---|---|
| `_Gidle` | Recém-alocada, ainda não inicializada. |
| `_Grunnable` | Pronta para rodar, está numa runq (local ou global). |
| `_Grunning` | Executando agora em alguma M. |
| `_Gsyscall` | Em syscall bloqueante — M foi entregue ao kernel, P pode ser desacoplado. |
| `_Gwaiting` | Parkeada (channel send/recv sem par, mutex, netpoller, timer). |
| `_Gpreempted` | Foi pausada por preempção async (1.14+). |
| `_Gdead` | Terminou ou está no pool de reuso (gfree). |
| `_Gcopystack` | Stack sendo copiada/redimensionada; intocável. |

Transições válidas vivem em `runtime.casgstatus` e são instrumentadas para debug.

---

## 4. O algoritmo do scheduler

Todo M, após terminar a goroutine atual, cai na função [`schedule()`](https://github.com/golang/go/blob/master/src/runtime/proc.go) em `runtime/proc.go`. Simplificado:

```
func schedule() {
    g := findRunnable()   // bloqueia até achar alguma
    execute(g)            // restaura PC/SP e salta; nunca retorna
}

func findRunnable() *g {
    // (1) A cada 61 schedticks, dá uma olhada na global runq — justiça.
    if p.schedtick % 61 == 0 && globrunqsize > 0 {
        return globrunqget(...)
    }

    // (2) runnext do P — o slot hot.
    if p.runnext != 0 { return p.runnext }

    // (3) runq local.
    if g := runqget(p); g != nil { return g }

    // (4) runq global (com lock).
    if globrunqsize > 0 { return globrunqget(...) }

    // (5) netpoller — goroutines I/O prontas?
    if list := netpoll(0); !list.empty() { return list.pop() }

    // (6) Work stealing: escolhe 4 Ps aleatórios, tenta roubar metade de cada.
    for i := 0; i < 4; i++ {
        victim := allp[random()]
        if g := runqsteal(p, victim); g != nil { return g }
    }

    // (7) Não achou nada — vira "idle M", possivelmente bloqueia em epoll_wait.
    stopm()
}
```

Pontos sutis:

- **"A cada 61 ticks" checa a global queue** — evita starvation de Gs que vivem só na global (ex.: resultado de `go f()` numa M sem P local).
- **Work stealing rouba metade**, não uma ou todas. Metade amortiza o custo da sincronização (cada roubo custa CAS + memory barrier) sem criar pingue-pongue: a próxima vez que a vítima rodar, ela ainda tem trabalho, e o ladrão não precisa roubar de novo em seguida.
- **M "spinning"** — antes de dormir, um M procura trabalho ativamente por ~10μs. O runtime mantém no máximo `GOMAXPROCS/2` Ms spinning (ajustado por `sched.nmspinning`), para acelerar *handoff* quando chega trabalho novo — mas sem queimar CPU sem propósito.

Detalhes em [02-gmp-scheduler](./02-gmp-scheduler/).

---

## 5. Preempção — cooperativa e assíncrona

### Cooperativa (≤ Go 1.13)

Até Go 1.13, a preempção acontecia **apenas no prólogo de funções**: o compilador emite, em toda função não-folha, uma verificação do `stackguard`. Se `g.preempt` estava setado (sinalizado pelo sysmon após 10ms de execução), o prólogo chamava `runtime.morestack`, que verificava o flag e trocava de goroutine.

**Falha.** Código como:

```go
for i := 0; i < 1e18; i++ {
    // puro cálculo, sem função chamada
}
```

**nunca** atingia o prólogo e **monopolizava o P**. Isso provocava latência de cauda em produção (o GC precisa de *stop the world* cooperativo — um único loop tight atrasa a janela de pausa de milissegundos para segundos).

### Assíncrona (Go 1.14+)

Via signal. O sysmon envia **`SIGURG`** à thread; o handler é instalado pelo runtime e, ao receber o sinal, salva PC/SP atuais num `gobuf` e força a goroutine ao estado `_Gpreempted`. O scheduler ganha controle.

Detalhes no *design doc* [Non-cooperative goroutine preemption](https://github.com/golang/proposal/blob/master/design/24543-non-cooperative-preemption.md). Relevância para billing: **tight loops não bloqueiam mais o GC**, pausas voltaram a ordem de ms. Pode ser desativada (para debug) com `GODEBUG=asyncpreemptoff=1`.

---

## 6. Integração com o Netpoller

O netpoller é a ponte entre o runtime Go e o mecanismo de I/O multiplexado do SO (`epoll` no Linux, `kqueue` no BSD/macOS, IOCP no Windows). Fonte: [`runtime/netpoll_epoll.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll_epoll.go).

Fluxo de um `conn.Read(buf)` em Linux:

1. O fd está marcado `O_NONBLOCK` pelo runtime (não pela aplicação).
2. `read(2)` retorna imediatamente com `EAGAIN`.
3. O runtime registra o fd em `epoll` (caso ainda não esteja) com interest em EPOLLIN.
4. **Parkeia a goroutine** (`gopark`) — G vai para `_Gwaiting`. A M fica livre para rodar outra goroutine do mesmo P.
5. Em pontos do scheduler (`findRunnable` passo 5, sysmon, idle M), o runtime chama `netpoll()` que invoca `epoll_wait` com timeout 0.
6. Para cada fd pronto, recupera a goroutine associada e a coloca em runq.
7. Eventualmente ela é escolhida por `schedule()`, seu `read` é retomado, dados são lidos de verdade.

O resultado prático é que **código síncrono tem semântica assíncrona**: um servidor HTTP com um goroutine por conexão consegue servir 100k conexões com dezenas de threads reais. Não há a inversão de controle de callbacks/promises.

Módulo dedicado: `04-netpoller` (**a ser criado** neste módulo).

---

## 7. Sysmon — o daemon invisível

O **sysmon** é uma thread especial criada no startup do runtime, que **não tem P** e roda um loop independente em [`runtime.sysmon()`](https://github.com/golang/go/blob/master/src/runtime/proc.go). Funções:

1. **Polling do netpoller** — se ninguém chamou `netpoll` em 10ms, ele chama, para garantir progresso de I/O.
2. **Preempção async de Gs longas** — verifica se alguma G está rodando há mais de **10 ms** sem ceder; se sim, envia `SIGURG` à M que a hospeda.
3. **Retomar Ps presos em syscall** — se um M bloqueou num `read` de disco por mais de 20 μs, o P é **desacoplado** (`handoffp`) e entregue a outra M, ou vai para o pool de Ps ociosos. Quando a syscall terminar, o M tenta readquirir um P; se não conseguir, coloca a G na global runq e entra no pool de Ms ociosos.
4. **Forçar GC** — se faz mais de 2 minutos desde o último GC, dispara um ciclo (proteção contra programas longos com baixíssima alocação).
5. **Retornos de memória** — chama `scavenger` para devolver páginas não usadas ao SO.

Sysmon dorme entre 20 μs e 10 ms dependendo da carga (backoff exponencial quando idle).

---

## 8. GOMAXPROCS e o drama dos containers

`GOMAXPROCS` controla **quantos Ps existem** — ou seja, o paralelismo real máximo de código Go.

- Default em Go 1.24: **`runtime.NumCPU()`**, que retorna o número de CPUs lógicas visíveis ao processo.
- Em Linux, `NumCPU()` lê `sched_getaffinity(2)` — respeita **CPU pinning** (ex.: `taskset`), mas **ignora cgroup quotas** (ex.: `--cpus=2` do Docker).

### O problema do container

Cenário real: um billing service em Kubernetes com `resources.limits.cpu: "2000m"` rodando num node de 64 vCPUs.

- `runtime.NumCPU()` retorna **64** (vê todos os cores do host).
- `GOMAXPROCS` default = 64.
- O scheduler cria 64 Ps, roda 64 goroutines em paralelo.
- O **cgroup CFS** (Linux Completely Fair Scheduler) **throttla** o processo agressivamente ao ultrapassar a quota: período de 100ms, quota de 200ms-CPU. Quando atinge a quota, **todas as threads param** até o próximo período.
- Sintoma: latência de cauda horrível (p99 pula de 1ms para 100ms), CPU observada bem abaixo do limite, GC com pausas multi-segundo.

### Correção

- **Go 1.25+** (proposta [#73193](https://github.com/golang/go/issues/73193)) planeja tornar o default cgroup-aware. **Go 1.24 não é.**
- Solução atual: biblioteca [`uber-go/automaxprocs`](https://github.com/uber-go/automaxprocs), que lê `/sys/fs/cgroup/cpu.max` (v2) ou `/sys/fs/cgroup/cpu.cfs_*` (v1) e ajusta `GOMAXPROCS` no `init()`.
- Alternativa manual: `GOMAXPROCS=2` via env var no Deployment.

**Em billing** este é um dos bugs operacionais mais comuns — vale memorizar.

---

## Experimentos Práticos

| # | Diretório | O que demonstra |
|---|-----------|-----------------|
| 01 | [01-goroutines-internals](./01-goroutines-internals/) | Custo de criação, crescimento de stack, memória por goroutine |
| 02 | [02-gmp-scheduler](./02-gmp-scheduler/) | Work stealing visível via `schedtrace`, throughput vs `GOMAXPROCS` |
| 03 | 03-stack-growth (a ser criado) | `morestack`/`copystack` via benchmarks e `go tool trace` |
| 04 | 04-netpoller (a ser criado) | Servidor TCP com goroutine-per-conn, observação de epoll |
| 05 | [05-runtime-tracing](./05-runtime-tracing/) | Uso de `runtime/trace` + `go tool trace` para debug de produção |

---

## Recursos

**Papers & Design docs**

- Dmitry Vyukov — *Scalable Go Scheduler Design Doc* (2012): [golang.org/s/go11sched](https://golang.org/s/go11sched)
- *Non-cooperative goroutine preemption* (2019): [design/24543](https://github.com/golang/proposal/blob/master/design/24543-non-cooperative-preemption.md)
- Ousterhout — *Scheduler Activations: Effective Kernel Support for the User-Level Management of Parallelism* (1992) — fundação do modelo M:N.

**Fontes oficiais do runtime (Go master)**

- `runtime/proc.go` — `schedule`, `findRunnable`, `execute`, `handoffp`, `sysmon`
- `runtime/runtime2.go` — structs `g`, `m`, `p`, `gobuf`, `schedt`
- `runtime/stack.go` — `newstack`, `copystack`, `morestack`
- `runtime/netpoll.go` + `netpoll_epoll.go` — integração de I/O
- `runtime/preempt.go` — preempção assíncrona

**Talks & leituras**

- "The Go scheduler" — Dmitry Vyukov (GopherCon 2014)
- "Scaling the Go Scheduler" — Michael Knyszek (GopherCon 2022)
- "Understanding Real-World Concurrency Bugs in Go" — Tu et al., ASPLOS 2019
- Ardan Labs — *Scheduling In Go* (série de 3 posts): [part 1](https://www.ardanlabs.com/blog/2018/08/scheduling-in-go-part1.html)
- *Go: Asynchronous Preemption* — Vincent Blanchon

**Ferramentas de observação**

```bash
# Ver scheduler em ação (a cada 1000ms)
GODEBUG=schedtrace=1000 ./binary

# Ver detalhado (um snapshot de Ps + filas)
GODEBUG=schedtrace=1000,scheddetail=1 ./binary

# Desliga preempção async (para debug)
GODEBUG=asyncpreemptoff=1 ./binary

# Gera execution trace
go test -trace trace.out -bench . && go tool trace trace.out
```

---

## Próximo Módulo

→ [04-memory-mastery](../04-memory-mastery/) — onde o runtime decide alocar: stack vs heap, escape analysis, `sync.Pool`, padding manual.
