# 03-01 — Goroutines Internals: a struct `g` e a stack que cresce

Três medidas que tornam as goroutines **tangíveis**:

1. **Custo de criação** — quantos nanossegundos custa disparar uma goroutine que faz trabalho trivial?
2. **Profundidade de recursão** — provar empiricamente que a stack cresce, indo muito além do que qualquer *kernel thread* permitiria sem estourar.
3. **Memória por goroutine** — quantos bytes de heap uma goroutine dormindo num channel consome?

O objetivo é desmistificar o "goroutines são baratas" com números concretos.

---

## 1. A struct `g` — o que é uma goroutine na memória

Declarada em [`runtime/runtime2.go`](https://github.com/golang/go/blob/master/src/runtime/runtime2.go). Abreviado:

```go
type g struct {
    stack        stack   // {lo, hi} — limites da stack atual
    stackguard0  uintptr // sentinela do prólogo p/ trigger de morestack
    stackguard1  uintptr

    m            *m      // M em que roda, ou nil
    sched        gobuf   // PC/SP salvos em context switches cooperativos
    syscallsp    uintptr
    syscallpc    uintptr

    atomicstatus atomic.Uint32 // _Grunnable / _Grunning / _Gwaiting / ...
    goid         uint64
    schedlink    guintptr     // linkagem em filas intrusivas

    waiting      *sudog       // cadeia de sudogs se está esperando em channel/mutex
    preempt      bool
    preemptStop  bool
    preemptShrink bool

    // ... mais de 40 outros campos (GC, profiling, debug)
}
```

Tamanho real: ~400 bytes em amd64 (varia com build tags). **Este é o overhead fixo por goroutine** — somado ao custo da stack.

### `gobuf` — a fotografia do contexto

```go
type gobuf struct {
    sp   uintptr
    pc   uintptr
    g    guintptr
    ctxt unsafe.Pointer
    ret  uintptr
    lr   uintptr
    bp   uintptr
}
```

Quando uma goroutine cede voluntariamente a CPU (via `gopark` em channel/mutex), o runtime salva apenas esses 7 uintptrs no `sched`. Restaurar = copiar de volta. É essa operação que chamamos de *switch cooperativo* — **não há syscall, não há pollution de TLB**. Ordem de **dezenas de nanossegundos**, contra microssegundos do context switch de kernel thread.

---

## 2. Stack dinâmica: `newstack` e `copystack`

Uma goroutine nasce com **2 KB** (constante `_StackMin` em `runtime/stack.go`). Evolução:

```
Criação                     2 KB      (g.stack.hi - g.stack.lo = 2048)
Após 1ª chamada profunda    4 KB      (morestack: dobra)
                            8 KB
                            16 KB
                            ...
Limite duro                 1 GB      (sai com "runtime: goroutine stack exceeds 1GB limit")
```

### O mecanismo, passo a passo

1. **Prólogo da função**: o compilador emite, em toda função não-folha, um teste de sobra da stack. Em amd64:

   ```asm
   CMPQ  SP, 16(R14)   ; R14 = g atual, offset 16 = stackguard0
   JLS   runtime.morestack_noctxt
   ```

2. Se o SP estourou a guarda (ou `preempt` foi setada — a mesma instrução resolve os dois casos), salta para `runtime.morestack`.

3. `runtime.newstack` (chamado por `morestack`):
   - Calcula **novo tamanho** (dobro do atual, até o limite).
   - Aloca via `stackalloc()`. Stacks pequenas (≤32 KB) saem de *caches* por tamanho; maiores, direto do alocador.
   - Chama `copystack`:
     - Copia bytes da stack antiga para a nova.
     - **Ajusta todos os ponteiros que apontam para a stack antiga** (registradores salvos, ponteiros em frames, defers) — para isso o compilador mantém *stack maps* por PC indicando onde estão ponteiros em cada frame.
   - Libera a stack antiga.
   - Retoma a goroutine no mesmo PC — do ponto de vista do código, nada aconteceu.

4. **Encolhimento** (`shrinkstack`): o GC mark-termination verifica se a stack usou menos de 1/4 de sua capacidade; se sim, aloca uma metade do tamanho e copia. **Não há encolhimento fora do GC.**

### Por que dobrar, não aumentar em passos fixos?

Dobrar garante **custo amortizado O(1) por chamada de função**: uma goroutine que atinge stack de 1 MB tocou `copystack` apenas ~9 vezes (2 KB → 4 KB → ... → 1 MB). Se aumentasse em passos de 2 KB, seriam 512 cópias. Mesma lógica de *growable slices*.

### Por que o SO não pode fazer isso?

A stack de uma kernel thread é contígua por design — o kernel aloca um VMA (virtual memory area) fixo com guarda. Crescer exigiria trocar de endereço, e o kernel não tem como "consertar" ponteiros internos da aplicação (não sabe nada sobre os frames). Por isso C/Java escolhem tamanhos grandes fixos (1-8 MB) e convivem com o desperdício.

Go transfere a responsabilidade para o runtime, que **conhece o layout dos frames** (via metadata do compilador) e pode relocar. Essa é uma das razões para Go ter seu próprio calling convention (a partir de 1.17, register-based ABI0→ABIInternal).

---

## 3. Estados e transições

| Estado | Como chegar | Quem retira |
|---|---|---|
| `_Gidle` | `malg()` — goroutine alocada do pool `gfree` | runtime, ao inicializar |
| `_Grunnable` | `newproc`, `ready`, fim de syscall, fim de I/O park | `schedule → execute` |
| `_Grunning` | `execute()` | Termina, faz syscall, parkea ou é preemptada |
| `_Gsyscall` | `entersyscall()` | `exitsyscall()` restaura a `_Grunning` ou `_Grunnable` |
| `_Gwaiting` | `gopark()` — channel, mutex, netpoller, timer | `goready()` do "par" |
| `_Gpreempted` | Sinal async 1.14+ | sysmon/scheduler re-enfileira |
| `_Gdead` | Função terminou, ou abortou | Volta ao pool `gfree` |

Transições são feitas via `casgstatus()` (CAS atômico) — qualquer mudança errada é detectada em runtime debug.

---

## Como rodar

```bash
make bench MOD=03-go-runtime-internals/01-goroutines-internals

# Ou:
cd 03-go-runtime-internals/01-goroutines-internals
go test -bench=. -benchmem -count=5
```

---

## Resultados medidos

Ambiente: devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkGoroutineCreation-24         292.4 ns/op    40 B/op    2 allocs/op
BenchmarkDeepRecursion/1000-24      35 551 ns/op                            (~35 ns/frame)
BenchmarkDeepRecursion/10000-24    259 835 ns/op                            (~26 ns/frame)
BenchmarkDeepRecursion/100000-24 4 250 929 ns/op                            (~42 ns/frame)
BenchmarkMemoryPerGoroutine-24    reports  7.4 bytes/goroutine no heap (ver nota)
```

### Leitura

1. **`BenchmarkGoroutineCreation` = 292 ns/op, 40 B/op, 2 allocs.** Inclui `newproc`, push na runq, wakeup, execução do trabalho trivial, e `WaitGroup.Done()`. Compare com `pthread_create`+`join` (~50-150 μs = **150-500× mais lento**).
2. **`BenchmarkDeepRecursion` é quase-linear** no número de frames (35-42 ns/frame), mesmo em 100k níveis (~1.6 MB de stack growth). Cada "dobra" do stack (via `morestack` → `copystack`) custa O(tamanho atual do stack), mas é amortizada. Numa thread C com `ulimit -s 8192`, 100k frames estouraria por muito.
3. **`BenchmarkMemoryPerGoroutine` = 7.4 bytes/goroutine (!).** Dois detalhes cruciais:

   **a)** `runtime.ReadMemStats().HeapInuse` mede **apenas objetos no heap** — stacks de goroutine vivem em **stack spans** separadas (reportadas em `StackInuse`). Os 7.4 bytes/goroutine são **só o overhead heap auxiliar** (principalmente o `sudog` que representa a goroutine esperando no canal).

   **b)** O stack real (2 KB inicial) está em `StackInuse`, não capturado aqui. Um experimento mais completo usaria ambos:
   ```go
   var m runtime.MemStats; runtime.ReadMemStats(&m)
   totalPerGoroutine := (m.HeapInuse + m.StackInuse) / numGoroutines
   ```

   Moral: quando você lê "goroutine custa 2 KB", isso é predominantemente `StackInuse`, não `HeapInuse`. Medir "custo de goroutine" exige olhar **as duas métricas**.

---

## Perguntas para reflexão

1. Por que `runtime.GC()` é chamado antes da medição em `BenchmarkMemoryPerGoroutine`? O que aconteceria sem ele?
2. Se a stack inicial fosse 512 B em vez de 2 KB, o que melhoraria? O que pioraria?
3. Em que cenário de produção em billing você esperaria ver `runtime: goroutine stack exceeds 1GB limit`?
4. Por que `BenchmarkDeepRecursion` não acusa `goroutine stack exceeds 1GB` em nenhuma das faixas testadas?
5. A função `recur(n int) int { return 1 + recur(n-1) }` aloca algo no heap? Verifique com `go build -gcflags="-m"`.
