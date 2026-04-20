# 02-02 — Context Switching: Kernel vs Goroutine

> Um context switch do kernel custa 1-5 μs — salva registradores, potencial flush de TLB, cache cold na volta. Um switch goroutine↔goroutine no Go custa 100-300 ns. É **10-50× mais barato** porque nunca sai de userspace.

Este experimento mede o custo real de um handoff entre goroutines em três regimes: canal unbuffered (o caminho mais comum), mutex+cond (handoff via primitiva de sincronização do `sync`), e yield direto com `runtime.Gosched()`.

---

## Anatomia de um context switch

### Context switch no kernel (thread↔thread)

Gatilhos típicos: quantum do scheduler expirou (~10 ms), syscall bloqueante (`read`, `futex`), signal, preempção por prioridade.

Fluxo em Linux x86-64:

```
Thread A executando em ring 3
   │
   ├─ timer interrupt (APIC) OU syscall
   │
   ▼
Entra em ring 0
   │
   ├─ salva registradores (RIP, RSP, RBP, RFLAGS, segment regs...) em pt_regs
   ├─ entrega para o scheduler (CFS): pick next task
   ├─ se é outra thread do MESMO processo:
   │    · troca stack pointer
   │    · restaura registradores da B
   ├─ se é outra thread de OUTRO processo:
   │    · troca CR3 (page table root)
   │    · invalida entradas não-global do TLB (PCID reduz custo)
   │    · ainda: cache L1/L2 "cold" para o processo novo
   │
   ▼
Sai para ring 3 (thread B)
```

### Custos medidos em literatura

- **Switch intra-processo (só registradores + stack):** ~1-2 μs em hardware moderno.
- **Switch inter-processo (registradores + CR3 + TLB):** ~3-10 μs efetivos, porque os primeiros milhares de acessos pós-switch serão misses.
- **KPTI** (mitigação Meltdown): adiciona ~200-500 ns por switch ao trocar page table kernel/user.
- Veja Brendan Gregg, *Systems Performance*, cap. 6, para medições reais com `perf sched`.

### Context switch goroutine↔goroutine

O runtime Go **nunca sai** para o kernel para trocar goroutines. Fluxo em `runtime/proc.go`:

```
goroutine A roda no M (thread do SO)
   │
   ├─ A chama `chan <- v` (send em canal sem buffer, sem receiver pronto)
   │   ou `runtime.Gosched()`, ou faz syscall bloqueante
   │
   ▼
runtime.gopark / runtime.mcall:
   · salva PC/SP/BP da A em `A.sched` (gobuf)
   · marca A como Gwaiting
   · chama schedule() ─► findrunnable() ─► pega B da runqueue local do P
   · carrega PC/SP/BP de B do `B.sched`
   ▼
goroutine B roda (mesma thread M, mesmo P)
```

Custo observado: **100-300 ns**. Isto inclui:

- Salvar ~4 registradores em `gobuf` (não o arquivo inteiro de registradores — o compilador garante safepoints em pontos convencionais).
- Pop de uma runqueue lock-free (work-stealing deque de Chase-Lev).
- Branch preditor + cache já estão quentes, pois é a mesma thread.

Ou seja: **nenhum TLB flush, nenhuma troca de CR3, nenhum salvamento de estado FPU/SSE/AVX** (preservado apenas nos pontos onde o código os usou). É quase literalmente um `longjmp` com um scheduler.

### O netpoller + park/unpark

Quando uma goroutine faz `conn.Read()`, internamente o runtime:

1. Tenta o read non-blocking.
2. Se retorna `EAGAIN`, o runtime chama `gopark` + registra o fd em epoll/kqueue/IOCP.
3. A goroutine some da runqueue. A thread M não bloqueia — pega a próxima goroutine.
4. `sysmon` ou uma thread dedicada chama `epoll_wait`; quando o fd fica pronto, o runtime chama `goready` → a goroutine volta para a runqueue.

Resultado: **uma única thread** pode servir milhares de conexões. Isso é o módulo 02-05 e o módulo 03.

---

## O experimento

Três benchmarks que exercitam switch cooperativo:

1. **`BenchmarkChannelPingPong`** — duas goroutines se revezam com um canal unbuffered. Cada iteração causa 2 switches (A→B + B→A). A medida ns/op dividida por 2 dá o custo de um switch "puro" via canal.
2. **`BenchmarkMutexCondPingPong`** — mesmo ping-pong, mas usando `sync.Cond.Signal` + `sync.Mutex`. Compara custo de um primitivo "clássico" vs canal.
3. **`BenchmarkRuntimeGosched`** — chama `runtime.Gosched()` em loop apertado. Com goroutine única e GOMAXPROCS>1, mede só o overhead do `schedule()` sem alternância real.

---

## Como rodar

```bash
make bench MOD=02-os-fundamentals/02-context-switching

# ou
cd 02-os-fundamentals/02-context-switching
go test -bench=. -benchmem -count=5 -cpu=1,2,4
```

Dica: rodar com `-cpu=1` força um único P. Nesse caso o switch é garantido inteiramente cooperativo (nenhuma chance de execução paralela). Com `-cpu=2+`, parte da "troca" pode acontecer em paralelo real, o que mascara o custo do switch — os números podem **baixar** em multi-core por isso.

---

## Resultados medidos

**Ambiente:** Linux devcontainer · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkChannelPingPong               270.4 ns/op   (135.2 ns/switch)   [GOMAXPROCS=1]
BenchmarkChannelPingPong-24            261.2 ns/op   (130.6 ns/switch)
BenchmarkMutexCondPingPong             228.4 ns/op   (114.2 ns/switch)   [GOMAXPROCS=1]
BenchmarkMutexCondPingPong-24          226.2 ns/op   (113.1 ns/switch)
BenchmarkRuntimeGosched                102.0 ns/op   (só schedule() puro) [GOMAXPROCS=1]
BenchmarkRuntimeGosched-24             104.7 ns/op
BenchmarkRuntimeGoschedWithBuddy       137.4 ns/op   (Gosched com 2ª goroutine runnable no P)
BenchmarkRuntimeGoschedWithBuddy-24    137.5 ns/op
```

### Leitura

- **Ping-pong em canal: ~130 ns/switch.** Esse é o número canônico de "goroutine context switch" em hardware moderno. Compare com ~1-5 μs de kernel thread context switch (via `sched_yield` ou preempção) — goroutines são **~10-40× mais baratas**.
- **Mutex+Cond: 113 ns/switch, marginalmente mais rápido que canal.** Surpresa? Não. `sync.Cond` tem menos bookkeeping que o canal (o canal precisa gerenciar ring buffer, select-capable waiters, `sudog` pools). Mas ambos ficam no caminho feliz **sem syscall** — o `futex` só é chamado sob contenção real entre threads distintas. Em billing pipelines unidirecionais, **canal é mais idiomático e a diferença de ~17ns é inexpressiva**.
- **`Gosched` puro: 102 ns.** É o overhead de entrar no scheduler, encontrar que não há trabalho melhor, e voltar. "Ceder" é barato quando não há ninguém para receber.
- **`GoschedWithBuddy`: 137 ns.** Com uma segunda goroutine runnable, `Gosched` realmente executa um switch completo (salvar contexto de G1, restaurar G2, executar um no-op, voltar). 35 ns a mais que o `schedule()` vazio — esse **delta é o custo real de switch sem passar pelo kernel**.
- **GOMAXPROCS=1 vs =24: essencialmente iguais.** Ping-pong é inerentemente serial; adicionar Ps não acelera e nem penaliza significativamente.

O gráfico mental: **goroutine switch = ~100-150 ns; thread switch = 1-5 μs**. É essa ordem de magnitude que permite Go processar 10M+ "trocas de tarefa" por segundo por core, algo impensável com threads de kernel.

---

## Implicação para billing / alta escala

- Canal unbuffered é o **primitivo mais barato** de sincronização no Go. Use-o sem medo para pipelines de pagamento.
- Mutex/RWMutex **não** fazem syscall em caminho feliz (uncontended) — eles usam CAS em userspace. Só caem em `futex_wait` sob contenção real. Por isso `sync.Mutex` em Go é tipicamente mais rápido que `pthread_mutex_t` padrão (que pode cair em futex mais cedo).
- `runtime.Gosched` é raramente necessário em código de produção — o scheduler é preemptivo (Go 1.14+, via signal-based async preemption). Útil em busy-loops controlados.
- Em um pipeline de processamento de pagamentos com 20 estágios, cada transação pode causar 20 switches de goroutine. A 200 ns/switch, isso é 4 μs de overhead de scheduling — aceitável se cada estágio faz trabalho real de ordens de μs, desastroso se os estágios são triviais (considere batch).

---

## Perguntas para reflexão

1. Por que `ChannelPingPong` com `-cpu=24` pode ser mais **lento** que com `-cpu=1`? (dica: work-stealing entre Ps, cache cold entre cores)
2. Se você usar canal com buffer de 1, o comportamento muda — melhora ou piora o ping-pong? Por quê?
3. No `BenchmarkRuntimeGosched`, se existem duas goroutines prontas, o que o scheduler faz? E se existe apenas uma?
4. Como `sync.Mutex` consegue ser "barato" sem syscall em caminho feliz? (dica: estado atômico `state int32`, futex só quando precisa esperar de verdade)

---

## Referências

- [runtime/proc.go](https://github.com/golang/go/blob/master/src/runtime/proc.go) — `gopark`, `goready`, `schedule`, `findrunnable`.
- [runtime/chan.go](https://github.com/golang/go/blob/master/src/runtime/chan.go) — `chansend`, `chanrecv`, direct handoff (`send`/`recv` com G pronta do outro lado).
- Dmitry Vyukov, [*Scalable Go Scheduler Design*](https://golang.org/s/go11sched).
- Brendan Gregg, *Systems Performance*, 2ª ed., cap. 6 (CPUs).
- [Linux futex(2)](https://man7.org/linux/man-pages/man2/futex.2.html) — base de todo lock no Linux, inclusive os do Go.
