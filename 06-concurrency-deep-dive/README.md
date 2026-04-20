# 06 — Concurrency Deep Dive

> "Do not communicate by sharing memory; instead, share memory by communicating." — Rob Pike
>
> Em billing engines, **cada** handler, **cada** worker, **cada** consumer Kafka é um primitivo concorrente. Race conditions, deadlocks e goroutine leaks não são bugs acadêmicos — são o modo como serviços de faturamento falham em produção às 3 da manhã, com receita parada e postmortem no dia seguinte. Este módulo é o mais denso do repositório: cobre o vocabulário diário de Go concorrente — channels, mutexes, atomics, select, memory model — e o que está sob cada um deles no runtime.

Os experimentos deste módulo assumem que você já digeriu o scheduler GMP (módulo 03) e escape analysis (módulo 04). A interação entre os três é onde vive o comportamento real em produção.

---

## 1. Concorrência vs Paralelismo

A distinção não é semântica — é arquitetural. Rob Pike, no keynote *Concurrency is not Parallelism* (2012):

- **Concorrência** é a *composição* de computações independentemente executáveis. É uma propriedade do **design**.
- **Paralelismo** é a **execução simultânea** (possivelmente relacionada) dessas computações. É uma propriedade do **runtime**.

Um programa concorrente pode rodar em um único core (entrelaçando via scheduler); um paralelo exige, por definição, N cores. Go faz os dois: o modelo `go f()` expressa concorrência, o scheduler GMP (módulo 03) distribui para `GOMAXPROCS` OS threads quando há hardware disponível.

> **Por que importa em billing.** Uma pipeline que processa 1 bilhão de transações/dia pode ser concorrente sem ser paralela (single-threaded com `async I/O` + event loop, estilo Node.js) ou paralela sem ser concorrente no design (SIMD, GPU kernels). Go permite que você desenhe em termos de goroutines (concorrência limpa) e deixe o runtime decidir quando extrair paralelismo. **Saber onde está cada camada é a diferença entre escalar e não escalar.**

### Modelos concorrentes — os três grandes

| Modelo | Comunicação | Exemplos | Trade-off |
|--------|-------------|----------|-----------|
| **Shared memory + locks** | Memória comum, mutexes para exclusão | C/C++/Java threads, pthreads | Máximo controle; alta chance de race/deadlock |
| **CSP — Communicating Sequential Processes** | Channels (passagem de mensagens síncrona) | Go, occam | Composicionalidade; mais fácil de raciocinar |
| **Actor model** | Mailboxes assíncronas, atores isolados | Erlang, Akka, Elixir | Isolamento total; overhead por mensagem |

Go adota **CSP** como primitivo canônico mas **expõe** shared memory (`sync.Mutex`, `sync/atomic`) porque CSP puro é ineficiente para contadores, caches e estruturas lock-free. A combinação gera o *Go pragmatismo*: use channels para orquestrar, use mutex/atomic para dados compartilhados quentes.

---

## 2. CSP — o paper de Hoare

Tony Hoare publicou *Communicating Sequential Processes* em 1978 (CACM). A ideia central:

1. Processos são **sequenciais** — cada um tem seu próprio flow de controle.
2. **Não compartilham memória** diretamente.
3. Comunicam via **canais nomeados**, sincronizando em cada send/recv.

Go mapeia:

- Processos CSP → **goroutines** (lightweight, ~2 KB stack inicial, multiplexadas sobre OS threads).
- Canais CSP → **`chan T`** (tipo first-class, primitivo do runtime).
- Sync send/recv CSP → **channel não-bufferizado** (rendezvous).

A diferença prática: em CSP puro, canais não têm buffer. Go adiciona channels bufferizados como **extensão pragmática** — um compromisso entre CSP e o produtor/consumidor clássico. Saber quando usar cada um é literatura técnica por si só (ver [`02-channels-internals/`](./02-channels-internals/)).

---

## 3. Channels — a anatomia de `hchan`

Toda operação sobre um canal vai parar em `runtime/chan.go`, manipulando a struct `hchan`. Campos principais (Go 1.24):

```
┌────────────────────────────────────────────────────────────────┐
│ hchan (alocada no heap via runtime.makechan)                   │
├────────────────────────────────────────────────────────────────┤
│ qcount    uint        // #elementos atualmente no buffer       │
│ dataqsiz  uint        // tamanho do buffer (cap do chan)       │
│ buf       unsafe.Ptr  // ring buffer de elementos              │
│ elemsize  uint16      // sizeof(T)                             │
│ closed    uint32      // 0 = aberto, 1 = fechado               │
│ elemtype  *_type      // tipo (para GC scan)                   │
│ sendx     uint        // índice do próximo send no buf         │
│ recvx     uint        // índice do próximo recv no buf         │
│ recvq     waitq       // fila de goroutines esperando recv     │
│ sendq     waitq       // fila de goroutines esperando send     │
│ lock      mutex       // mutex interno do hchan                │
└────────────────────────────────────────────────────────────────┘
```

**`waitq`** é uma lista duplamente ligada de `sudog`s (sudo-G): wrappers que embrulham uma goroutine parkada em um canal. Cada `sudog` tem ponteiro para o `g` (goroutine), o elemento que ela quer enviar/receber, e ponteiros de lista.

### O que acontece num send, passo a passo (`chansend` em `runtime/chan.go`)

```
func chansend(c *hchan, ep unsafe.Pointer, block bool) bool {
    // 1) Fast path lock-free: se chan não bufferizado e há recv parkado,
    //    pula o buffer e transfere direto (send → receiver goroutine).
    if !block && c.closed == 0 && full(c) { return false }

    lock(&c.lock)

    // 2) Se fechado → panic (NUNCA envie em chan fechado).
    if c.closed != 0 { unlock(&c.lock); panic("send on closed channel") }

    // 3) Há receiver parkado na recvq?
    if sg := c.recvq.dequeue(); sg != nil {
        // TRANSFERÊNCIA DIRETA: copia ep → sg.elem, acorda a goroutine.
        send(c, sg, ep, func() { unlock(&c.lock) })
        return true
    }

    // 4) Buffer tem espaço?
    if c.qcount < c.dataqsiz {
        // Escreve em buf[sendx], incrementa sendx (modular), qcount++.
        typedmemmove(c.elemtype, chanbuf(c, c.sendx), ep)
        c.sendx++; if c.sendx == c.dataqsiz { c.sendx = 0 }
        c.qcount++
        unlock(&c.lock)
        return true
    }

    // 5) Bloqueio: cria sudog, coloca em sendq, chama gopark.
    //    A goroutine é tirada do M e o scheduler pega outra G.
    mysg := acquireSudog()
    mysg.elem = ep
    mysg.g = getg()
    c.sendq.enqueue(mysg)
    gopark(chanparkcommit, unsafe.Pointer(&c.lock), waitReasonChanSend, ...)
    // Quando um receiver aparecer, ele vai:
    //   - copiar mysg.elem para seu slot destino
    //   - chamar goready(mysg.g) → G volta ao scheduler
}
```

A recepção (`chanrecv`) é o espelho: tenta `sendq`, depois buffer, depois parka na `recvq`.

### Unbuffered = "rendezvous síncrono"

Para `make(chan T)` (dataqsiz=0), **nunca há buffer**. O send só termina quando um receiver aparece. Implementação: ao enviar, se não há receiver em `recvq`, a goroutine vai direto para `sendq` e parka. Quando o receiver chega, copia elemento **direto da stack do sender para a stack do receiver** (sem passar por heap) e acorda o sender. **Esse "direct send" é uma otimização crucial** — sem ela, todo envio custaria 1 alloc + 1 copy.

### Regras que geram panic ou zero value

| Operação | Canal aberto | Canal fechado |
|----------|--------------|---------------|
| `ch <- v` | bloqueia ou envia | **panic**: "send on closed channel" |
| `v := <-ch` | bloqueia ou recebe | retorna zero value imediatamente |
| `v, ok := <-ch` | `ok=true`, v = valor | `ok=false`, v = zero value |
| `close(ch)` | fecha | **panic**: "close of closed channel" |
| `close(nil chan)` | — | **panic**: "close of nil channel" |
| `ch <- v` em `nil chan` | **bloqueia para sempre** | — |
| `<-ch` em `nil chan` | **bloqueia para sempre** | — |

> A semântica de nil chan é idiomática em `select` — desabilita um case dinamicamente sem reestruturar o switch.

---

## 4. `select` — multiplexação com fairness

`select` é mais do que syntactic sugar sobre channels. A implementação está em `runtime/select.go`, função `selectgo`. Fluxo:

1. **Compilador** transforma cada `case` em uma struct `scase` (enviado/recebido, ponteiro para o `hchan`, ponteiro para o elemento).
2. **Runtime** recebe um array `[]scase` e:
   - **Shuffle aleatório** dos índices via `fastrandn` — garante que se múltiplos cases estiverem prontos, a escolha é fair (não determinística).
   - **Tentativa 1 (pass 1):** lock de todos os canais (em ordem de endereço para evitar deadlock), checa se algum está pronto.
   - Se pronto, executa e retorna.
   - **Tentativa 2 (pass 2):** cria `sudog` em cada canal envolvido (enfileira em `sendq`/`recvq` de todos), chama `gopark`.
   - Quando a G acorda, desenfileira dos outros canais (cleanup crítico — senão leak de sudog), executa o case vencedor.

### Por que o lock em ordem de endereço

Como `select` pode envolver N canais, cada um com seu próprio mutex, a ordem de aquisição importa. O runtime ordena `scase` pelo endereço do `hchan` — protocolo anti-deadlock clássico: se todos os locks são sempre adquiridos na mesma ordem total, não há ciclo possível.

### `default` — o case que não parka

`select` com `default`:

```go
select {
case v := <-ch: ...
default: ...
}
```

O runtime só faz a **tentativa 1** (poll não-bloqueante). Se nenhum case está pronto, executa `default` e retorna. Útil para "non-blocking recv" em hot paths que não podem parkar.

---

## 5. `sync.Mutex` — da mentira para a verdade

Um mutex Go **parece** simples (`Lock/Unlock`), mas a implementação em `sync/mutex.go` é 200 linhas de estados sutis.

### State word

Mutex é, logicamente, um `int32`:

```
 31                        3 2 1 0
┌──────────────────────────┬─┬─┬─┐
│      waiter count        │S│W│L│
└──────────────────────────┴─┴─┴─┘
   (quantas Gs na fila)    │ │ └─ locked (0 = livre, 1 = travado)
                           │ └─── woken (acordado, impede novos wakeups)
                           └───── starving (modo fome — handoff direto)
```

### Fast path — CAS lock-free

```go
func (m *Mutex) Lock() {
    // 99% dos casos passam por aqui.
    if atomic.CompareAndSwapInt32(&m.state, 0, mutexLocked) { return }
    m.lockSlow()
}
```

Se o mutex estava em 0 (livre) e ninguém concorre, um único CAS → pronto. Custo: ~10-15 ns em x86 com o cache line já quente.

### Slow path — spinning + semaphore

Quando o CAS falha (mutex já travado):

1. **Spinning:** por até 4 iterações de `procyield(30)`, a G testa o state repetidamente. Razão: se o holder vai liberar em ~μs, parkar + acordar custa mais do que esperar.
2. **Semaphore sleep:** se ainda preso, chama `runtime_SemacquireMutex` (sob o hood, `sudog` + `gopark` + futex). A G deixa o OS thread.
3. Quando o holder faz `Unlock` → `runtime_Semrelease` → acorda uma G da fila.

### Starvation mode (Go 1.9+)

O modo padrão é **unfair**: ao acordar, uma G compete com goroutines novas que chegam e podem pegar o lock primeiro (porque já estão spinning). Isso é bom para throughput (evita context switch desnecessário) mas pode causar **starvation**.

Solução: se uma G espera > 1 ms, o mutex entra em *starvation mode*:

- No `Unlock`, o mutex é **transferido diretamente** para a G na cabeça da fila (handoff), sem competir.
- Novas Gs chegando **não** pegam o lock; vão direto para a fila.
- Sai de starvation quando uma G pega o lock e era a última ou esperou < 1 ms.

> **Moral em billing:** mutex Go nunca causa starvation indefinida, mas **pode** ter caudas de 1-2 ms de latência. Para SLOs de p99 < 500 μs em hot paths, mutex é perigoso. Prefira atomic ou sharding.

---

## 6. `sync.RWMutex` — o perigo dos readers

Reader-writer locks permitem N readers simultâneos **ou** 1 writer. Implementação (`sync/rwmutex.go`):

```
readerCount: +1 em RLock (atomic), -1 em RUnlock
readerWait:  contador para Writer esperando drenar readers
w:           Mutex serializando writers
```

O truque: **writer-preferring.** Quando um writer chama `Lock`:

1. Adquire `w` (mutex de writers).
2. Faz `atomic.Add(&readerCount, -rwmutexMaxReaders)` — torna o contador **negativo**, sinalizando a readers chegando "há writer esperando, vá parkar em vez de prosseguir".
3. Espera `readerWait` drenar.

Sem isso, um fluxo contínuo de readers starvaria o writer indefinidamente.

### Custo oculto

`RWMutex` tem **3 campos atômicos**, `1 mutex`, `2 semaphores`. Um `RLock` faz no mínimo 1 atomic add + 1 atomic load; `RUnlock` idem. Para workloads com **muitos writers** (> 10% writes) ou **seções críticas curtas** (< 100 ns), o overhead de bookkeeping pode deixar `RWMutex` **mais lento** que `Mutex`.

> Regra pragmática: use `RWMutex` só quando readers > 90% **e** seção crítica > 1 μs. Caso contrário, `Mutex` ou atomic.

---

## 7. `sync.WaitGroup` — o contador compacto

```go
type WaitGroup struct {
    state atomic.Uint64    // [counter:32 | waiters:32]
    sema  uint32
}
```

O truque de engenharia: **um único uint64 atômico** codifica duas uint32. `Add(delta)` faz `atomic.Add` no high32 (counter). `Wait()` incrementa low32 (waiters) e parka em `sema`. Quando `counter → 0`, o último `Done` acorda todos os waiters com `runtime_Semrelease(sema, handoff=false, skipframes=0)`.

### Regras sagradas

1. **`Add(n)` antes do `go`**, não dentro. Se `Add` rodar depois, `Wait` pode achar counter=0 prematuramente.
2. **Nunca reuse uma WG** com waiters ativos — resultado indefinido (possível `panic: sync: WaitGroup is reused before previous Wait has returned`).
3. **`Done` = `Add(-1)`** — mesmo primitivo, sem mágica.

---

## 8. `sync.Once` — a garantia de "exatamente uma vez"

```go
type Once struct {
    done atomic.Uint32   // 0 ou 1
    m    Mutex
}

func (o *Once) Do(f func()) {
    if o.done.Load() == 0 { o.doSlow(f) }  // fast path: 1 atomic load
}

func (o *Once) doSlow(f func()) {
    o.m.Lock()
    defer o.m.Unlock()
    if o.done.Load() == 0 {    // double-check sob o lock
        defer o.done.Store(1)
        f()
    }
}
```

**Double-checked locking** clássico, mas com uma sutileza crítica: `done` é setado **depois** de `f()` retornar (via `defer`). Garante que outras Gs que passaram pelo `Load` == 0 e esperam no mutex só vão ver `done = 1` após `f` ter completado. Se `f` panickar, `done` permanece 0 — próxima chamada re-executa.

> Idiomático para inicialização lazy de recursos caros (banco, configs, clients).

---

## 9. `sync.Pool` — o NÃO-objeto-pool

Erro comum: usar `sync.Pool` como object pool clássico (conexões, handles, recursos caros). **Não é isso.** `sync.Pool` existe para **reduzir pressão sobre o allocator** em alocações de curta duração e alta frequência.

### Estrutura (simplificada)

```
Pool
├── local        → per-P (poolLocal[GOMAXPROCS])
│   ├── private  → 1 slot rápido (sem atomic — só o P owner toca)
│   └── shared   → poolChain (deque lock-free)
└── victim       → pools da geração GC anterior (cache de segunda chance)
```

### Get/Put

- **Get:** checa `local.private` → `local.shared` → `victim` → chama `New()`. Ordem escolhida para maximizar cache locality.
- **Put:** enfileira em `local.shared` do P atual.

### Integração com GC (o detalhe crítico)

Em **cada ciclo de GC**, o runtime chama `poolCleanup` que:

1. Move `victim` → (descarte, objetos viram garbage).
2. Move `local` → `victim`.
3. Zera `local`.

Consequência: **objetos no pool vivem 1-2 ciclos de GC.** Se seu workload tem `GC` a cada 100 ms, e você aloca 10 MB/s de objetos, o pool retém até 20 MB. Se for intermitente (GCs de 2 em 2s), o pool retém bem mais.

### Quando NÃO usar

1. **Recursos com lifecycle** (conexões DB, sockets, file handles) — precisam de `Close()`, retry, connection validation. Use `database/sql` ou pools dedicados (`sync.Pool` não chama destrutor).
2. **Objetos grandes heterogêneos** — o pool é **tipo-agnóstico**, você pode `Get()` um `*bytes.Buffer` pequeno e receber um de 1 MB que sobrou de outra op.
3. **Taxa de alocação baixa** — abaixo de ~1 M allocs/s, o overhead do pool (atomic ops, indireção) supera o ganho.

### Quando é ouro

Buffers temporários em serialização: `encoding/json`, `bytes.Buffer` para logging estruturado, `[]byte` de I/O. Exemplo canônico: `fmt` usa `sync.Pool` de `*pp` (printer state) internamente.

---

## 10. `sync/atomic` — sequência consistente, sempre

Go **simplifica** o mundo do memory ordering: todas as operações atômicas são **sequencialmente consistentes** (SC). É mais forte que C++ (que oferece relaxed/acquire/release/acq_rel/seq_cst como spectrum).

### Tipos (Go 1.19+)

```go
atomic.Int32   atomic.Int64   atomic.Uint32   atomic.Uint64
atomic.Uintptr atomic.Bool    atomic.Pointer[T]   // generic
atomic.Value   // "qualquer" tipo, via unsafe.Pointer; requer consistência de tipo
```

### Operações

| Método | Semântica |
|--------|-----------|
| `Load()` | leitura atômica (SC) |
| `Store(v)` | escrita atômica (SC) |
| `Add(delta)` | soma atômica, retorna novo valor |
| `Swap(new)` | troca atômica, retorna antigo |
| `CompareAndSwap(old, new)` | CAS: troca se igual a `old`, retorna `bool` |

### Limitações

- **Valores, não structs compostos.** Para swap atômico de um "estado completo", use `atomic.Pointer[Config]` — troca o **ponteiro**, não os dados internos.
- **Sem `atomic.Mul`/`Div`** — apenas Add. Operações compostas exigem CAS loop.
- **Alinhamento**: em 32-bit, `atomic.Int64` precisa estar 64-bit-aligned (primeira posição da struct, ou `//go:align`). Desde Go 1.19 com tipos atômicos tipados, isso é garantido.

### O padrão CAS loop

Para incrementar com lógica condicional (ex: saturating counter):

```go
for {
    old := counter.Load()
    if old >= maxValue { break }
    if counter.CompareAndSwap(old, old+1) { break }
    // CAS falhou — outra G ganhou a corrida; tente de novo.
}
```

### ABA problem

Em estruturas lock-free, CAS pode ser fooled por: valor X → Y → X novamente. O CAS sucede (encontrou X, grava X') mas a Y intermediária pode ter causado invariantes corruptas. Soluções: **versioned pointers** (`<ptr, counter>` atomic), **hazard pointers**, ou **epoch-based reclamation** (Go's GC dá isso "de graça" para estruturas `*T`, já que objetos não são reciclados enquanto alcançáveis).

---

## 11. Channels vs Mutex vs Atomic — qual usar?

Para o caso canônico de **contador incrementado por N goroutines**:

| Primitivo | Custo por op (aprox.) | Overhead | Quando preferir |
|-----------|----------------------|----------|-----------------|
| **`atomic.Int64.Add`** | ~5-10 ns | 1 LOCK prefix x86 | contadores, flags, stats |
| **`Mutex`** | ~20-30 ns uncontended; ~500-2000 ns sob contenção | state word + park/wake | seções críticas curtas (< 1 μs), múltiplos campos |
| **`chan T`** | ~80-200 ns | hchan + lock + sudog | orquestração, backpressure, pipelines |

> **Em billing:** um balance ledger global com 1000 QPS cabe em `atomic.Int64`. 100k QPS já pode exigir **sharded counters** (um por P, agregados periodicamente). Mutex para struct complexa (`BalanceSnapshot`). Channel para **handoff** entre estágios (ingress → validate → apply → audit).

---

## 12. Go Memory Model — happens-before

Russ Cox atualizou a spec em 2022; o ponto essencial:

> Uma operação de memória `A` *happens-before* `B` se o resultado de `A` é garantido visível para `B`.

### Garantias nativas

1. **Within a goroutine**: a ordem textual do código é preservada (single-thread).
2. **Inicialização**: `init()` de um pacote happens-before qualquer uso do pacote.
3. **Goroutine start**: `go f()` — o `go` statement happens-before a primeira instrução de `f`.
4. **Goroutine exit**: o fim de uma G **não** happens-before nada — você precisa sincronizar explicitamente (WG, channel).
5. **Channel send/recv**:
   - Um `ch <- v` happens-before o `<-ch` correspondente.
   - Em canal bufferizado, o k-ésimo recv happens-before o (k+C)-ésimo send (onde C = cap).
   - `close(ch)` happens-before qualquer recv que observar zero value.
6. **Mutex**: `Unlock()` happens-before o próximo `Lock()` que sucede.
7. **Atomic**: `Store(x)` happens-before `Load()` que retorna x. (SC garante isso.)
8. **Once**: `f` (dentro de `Do`) happens-before qualquer retorno de `Do`.

### O que **não** é garantido

Leituras/escritas sem sincronização são **data race**. A spec não garante ordenação, atomicidade, ou sequer que um read "veja o último valor" — o compilador pode:

- **Reordenar** instruções (dentro das regras de happens-before).
- **Cachear** em registrador (loop infinito clássico: `for !flag { }` sem atomic pode nunca terminar).
- **Fragmentar** escritas (um `int64` em 32-bit pode gerar **torn read**).

### Race detector

`go test -race`, `go build -race`, `go run -race`:

- Instrumenta cada read/write com chamada ao **ThreadSanitizer** (tsan) runtime.
- Mantém, por goroutine, um **vector clock**; para cada acesso, compara com o último acesso ao endereço.
- Se detecta read/write ou write/write sem happens-before conhecido → report.
- **Custo:** 5-10× CPU, 5-10× memória. **Nunca em produção**, sempre em CI.

---

## 13. Armadilhas comuns (resumo — detalhes em `07-common-pitfalls/`)

1. **Goroutine leak:** G bloqueada em `<-ch` e ninguém envia. Detecta com `runtime.NumGoroutine()` em testes, `pprof` em produção (`/debug/pprof/goroutine`).
2. **Data race:** acesso concorrente sem sync. O race detector é a arma; usa em CI religiosamente.
3. **Deadlock:** ciclo de espera. Prevenção: ordem canônica de aquisição de locks. Detecção em runtime: Go detecta deadlock global (`all goroutines asleep`) mas não deadlocks parciais.
4. **Close de canal compartilhado:** múltiplas Gs chamando `close` → panic. Padrão: uma única "dona" fecha; outros só enviam/recebem. Ou `sync.Once.Do(func(){ close(ch) })`.
5. **Map concorrente:** `map` não é thread-safe. Write concorrente → runtime panic ("concurrent map writes"). Use `sync.RWMutex + map` ou `sync.Map` (otimizado para read-heavy, append-only).
6. **For-range com variável capturada em goroutine (pré Go 1.22):** `for i, v := range s { go func(){ use(v) }() }` capturava `v` por referência — todas as Gs viam a última iteração. Go 1.22+ corrigiu com variável de loop por iteração. Se você mantém código pré-1.22, cuidado.

---

## 14. Matriz de decisão rápida

Quando o senior em billing faz code review e você argumenta "mas eu usei X", ele quer ver este raciocínio explícito:

### Por característica do estado

| Estado | Primitivo recomendado | Justificativa |
|--------|----------------------|---------------|
| Contador inteiro (1 campo) | `atomic.Int64` | 1 LOCK XADD, escala até saturar cache line |
| Flag booleana | `atomic.Bool` | 1 atomic load/store |
| Ponteiro para config/state imutável | `atomic.Pointer[T]` | hot-reload lock-free |
| Múltiplos campos correlacionados | `sync.Mutex` | atomic agrupa só 1 word |
| Read-heavy (>90%) com seção > 1 μs | `sync.RWMutex` | só compensa com paralelismo real de readers |
| Handoff entre estágios | `chan T` (bufferizado pequeno) | ownership transfer + backpressure |
| Fan-out trabalhador | `chan T` + `sync.WaitGroup` | canal distribui, WG espera conclusão |
| Inicialização única | `sync.Once` | garantia + fast path 1 atomic load |
| Pool de buffers temp | `sync.Pool` | só se taxa > 100k allocs/s |

### Por latência SLO

| SLO | Primitivos aceitáveis | Primitivos a evitar |
|-----|----------------------|---------------------|
| p99 < 100 μs | atomic, mutex uncontended, canal bufferizado pequeno | RWMutex write-heavy, mutex starvation mode |
| p99 < 1 ms | + RWMutex read-heavy, mutex com contenção moderada | canal unbuffered (rendezvous), mutex com N > 16 disputando |
| p99 < 10 ms | + canal unbuffered, pipelines | — |
| Best-effort | qualquer | — |

> **Padrão observado em billing:** p99 < 500 μs em hot paths de autorização. Isso descarta qualquer coisa além de **atomic** + **mutex uncontended** + **canal com buffer bem dimensionado**. RWMutex costuma entrar como "otimização errada" em post-mortem.

---

## Índice de sub-experimentos

| # | Pasta | Foco | Status |
|---|-------|------|--------|
| 01 | `01-concurrency-vs-parallelism/` | Ver seção 1 deste README | Coberto no README principal |
| 02 | [`02-channels-internals/`](./02-channels-internals/) | `hchan`, send/recv, buffered vs unbuffered, benchmarks channel vs mutex vs atomic | ✅ |
| 03 | `03-select-statement/` | `selectgo`, ordem aleatória, fairness | Coberto no README principal |
| 04 | [`04-sync-primitives/`](./04-sync-primitives/) | Mutex, RWMutex, Pool, Once — benchmarks e anti-padrões | ✅ |
| 05 | [`05-atomic-operations/`](./05-atomic-operations/) | atomic.Int64, CAS, atomic.Pointer, atomic.Value | ✅ |
| 06 | `06-memory-model/` | Happens-before, race detector | Coberto no README principal |
| 07 | [`07-common-pitfalls/`](./07-common-pitfalls/) | Leaks, deadlocks, races — reprodução e detecção | ✅ |

> Os sub-diretórios não materializados (01, 03, 06) seriam duplicação desta prosa densa. O conteúdo teórico está aqui; os experimentos focam no que gera número.

---

## Leitura complementar

### Source code do runtime
- [`runtime/chan.go`](https://github.com/golang/go/blob/master/src/runtime/chan.go) — `hchan`, `chansend`, `chanrecv`, `closechan`
- [`runtime/select.go`](https://github.com/golang/go/blob/master/src/runtime/select.go) — `selectgo`, ordem por endereço, fairness
- [`runtime/sema.go`](https://github.com/golang/go/blob/master/src/runtime/sema.go) — semáforo genérico usado por mutex/WG/channel
- [`sync/mutex.go`](https://github.com/golang/go/blob/master/src/sync/mutex.go) — starvation mode
- [`sync/rwmutex.go`](https://github.com/golang/go/blob/master/src/sync/rwmutex.go) — writer-preferring
- [`sync/pool.go`](https://github.com/golang/go/blob/master/src/sync/pool.go) — victim cache
- [`sync/atomic/doc.go`](https://github.com/golang/go/blob/master/src/sync/atomic/doc.go) — SC spec

### Specs e papers
- [Go Memory Model](https://go.dev/ref/mem) — leitura obrigatória
- *Communicating Sequential Processes* — C.A.R. Hoare, CACM 1978
- *The Implementation of Functional Programming Languages* — S. L. P. Jones (para contexto histórico de CSP)
- *Go scheduler* — Dmitry Vyukov (design doc)

### Talks
- *Concurrency is not Parallelism* — Rob Pike
- *Advanced Go Concurrency Patterns* — Sameer Ajmani (GopherCon)
- *The Go Memory Model* — Russ Cox

---

## Perguntas para reflexão

1. **Por que o select shuffle é aleatório e não round-robin?** (Dica: pense em workloads adversariais onde um case específico domina e você quer fairness probabilística.)
2. **Sob qual circunstância `Mutex` pode superar `atomic.Int64` para um contador?** (Dica: quando a seção crítica faz mais de uma operação sobre o mesmo cache line.)
3. **Por que `sync.RWMutex` não é "sempre melhor" que `sync.Mutex` para workloads read-heavy?** (Dica: bookkeeping de readers + write starvation prevention.)
4. **Como o escape analysis interage com canais?** (Dica: enviar `*T` é alocação obrigatória no heap; ver módulo 04 caso 8.)
5. **Em um pipeline de 3 estágios com canais não-bufferizados, qual é o pior-caso de latência em função do tempo por estágio?** (Dica: rendezvous custa o tempo do estágio mais lento; paralelismo zero.)
6. **Por que `sync.Pool` *não é* substituto para pool de conexões DB?** (Dica: eviction em cada GC; sem destrutor; sem validação.)
7. **Race detector pode dar falso positivo?** (Dica: não — se reporta, há happens-before quebrado, mesmo que "na prática nunca aconteça".)
8. **Qual o custo amortizado de `go f()` em Go 1.24?** (Dica: ~200 ns — goroutine inicial + sudog + runqueue push. Comparar com pthread_create: ~10 μs.)
