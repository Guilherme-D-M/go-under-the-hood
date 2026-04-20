# 06-04 — Sync Primitives: escolhas e anti-padrões

Este experimento mede o custo real de `sync.Mutex`, `sync.RWMutex`, `sync.Pool` e `sync.Once` em cenários realistas, e mostra **quando cada um é a escolha errada**. Cada um deles parece trivial na superfície; todos têm falhas de uso comuns em código de produção.

---

## 1. Mutex vs RWMutex — a falácia do "RW é sempre melhor para reads"

### Implementação mental

- **Mutex:** um `int32` state word + semáforo. Op = 1 CAS (fast path) ou park/wake (slow path).
- **RWMutex:** 3 campos atômicos (`readerCount`, `readerWait`), 1 Mutex interno (para writers), 2 semáforos. Op de read = 2 atomic ops + check; op de write = lock interno + coordenação de drain.

### A regra real

| Cenário | Vencedor |
|---------|----------|
| Reads > 90% **e** seção crítica > 1 μs | **RWMutex** |
| Seção crítica curta (< 100 ns), qualquer mix | **Mutex** (overhead de RWMutex não compensa) |
| Writes > 10% | **Mutex** (RWMutex paga bookkeeping sem retorno) |
| 1 reader, 1 writer, turno rígido | **Mutex** (não há paralelismo real) |
| Protege um único cache line ou contador | **Atomic** (nenhum mutex ganha) |

> **Anti-padrão comum:** trocar `Mutex` por `RWMutex` "para otimizar reads" sem medir — muitas vezes **piora** a performance em 20-50%.

### Por que RWMutex é mais caro "por read" do que Mutex uncontended

- `RWMutex.RLock`: `atomic.AddInt32(&rw.readerCount, 1)` + check de sign bit + possível `runtime_SemacquireRWMutexR`. São **~25-30 ns** mesmo no caminho feliz.
- `Mutex.Lock`: 1 CAS, **~15-20 ns** uncontended.

RWMutex só vira vantagem quando **múltiplos readers concorrem simultaneamente** e há algo substancial a fazer dentro da seção crítica.

---

## 2. `sync.Pool` — a ferramenta mal entendida

### Não é um object pool clássico

Objetos em `sync.Pool`:
- **Não** têm destrutor/`Close` chamado.
- **Não** são validados antes do `Get`.
- **Podem** desaparecer a qualquer momento (cada GC evicta a geração anterior via victim cache).
- **Podem** ser compartilhados entre goroutines de Ps diferentes (via `shared` + victim).

### Quando é ouro

- Buffers temporários em hot path: `*bytes.Buffer`, `[]byte` para serialização JSON/protobuf.
- Structs temporárias de intermediate state: `*jsonEncoder`, `*httpRequest` (padrões de framework).
- Qualquer "alocação de curta duração com shape similar" que aparece > 1M/s.

### Quando é bug

- Conexões DB, sockets, file handles — exigem lifecycle management.
- Structs com estado residual sujo — se você esquecer de "resetar" no `Put`, o próximo `Get` recebe estado corrompido.
- Taxa de alocação baixa (< 100k/s) — overhead do Get/Put mata o ganho.

### O padrão canônico

```go
var bufPool = sync.Pool{
    New: func() any { return new(bytes.Buffer) },
}

func process(data []byte) string {
    buf := bufPool.Get().(*bytes.Buffer)
    buf.Reset()           // CRÍTICO — estado residual
    defer bufPool.Put(buf)
    buf.Write(data)
    return buf.String()
}
```

Sem o `Reset`, você pode ter lixo da chamada anterior. Sem o `Put`, perde o ganho.

---

## 3. `sync.Once` vs atomic.Bool guard manual

### Once — o caminho feliz é 1 atomic load

```go
func (o *Once) Do(f func()) {
    if o.done.Load() == 0 { o.doSlow(f) }
}
```

Depois da primeira chamada, cada `Do` subsequente é **uma leitura atômica** (~1-2 ns). Difícil bater.

### A tentação do "eu faço na mão"

```go
var initialized atomic.Bool
var config *Config

func Init() {
    if initialized.Load() { return }
    // PROBLEMA: race condition aqui. Duas Gs podem passar o Load
    // antes de qualquer uma setar Store(true) → f() roda duas vezes.
    config = loadConfig()
    initialized.Store(true)
}
```

Erro clássico. A correção exige double-checked locking com `Mutex`, que é **exatamente** o que `sync.Once` implementa. Reimplementar raramente vale.

### Quando atomic sozinho funciona

Se você só precisa de "pelo menos uma vez" (idempotente, sem estado) e pode tolerar execuções redundantes concorrentes, `atomic.Bool` é suficiente e ~2× mais rápido no *fast path inicial*. Mas para "exatamente uma vez", **use Once**.

---

## 4. Como rodar

```bash
cd 06-concurrency-deep-dive/04-sync-primitives

# Benchmarks isolados por categoria:
go test -bench=BenchmarkMutexVsRWMutex -benchmem -count=5 -cpu=1,4,8,16
go test -bench=BenchmarkSyncPool -benchmem -count=5
go test -bench=BenchmarkSyncOnce -benchmem -count=5

# Todos de uma vez:
go test -bench=. -benchmem -count=5

# Com race detector (devcontainer):
go test -race -bench=. -benchtime=1x
```

---

## 5. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkMutexReadHeavy-24         44.8 ns/op    (99% reads)
BenchmarkRWMutexReadHeavy-24       22.4 ns/op    ← 2× mais rápido (leituras paralelas)
BenchmarkMutexWriteHeavy-24        41.8 ns/op    (50% writes)
BenchmarkRWMutexWriteHeavy-24      21.3 ns/op    ← ver nota abaixo

BenchmarkSyncPool_WithPool-24      14.1 ns/op    0 B/op   0 allocs/op
BenchmarkSyncPool_WithoutPool-24    2.5 ns/op    0 B/op   0 allocs/op   ← Pool é mais lento? Ver nota.

BenchmarkSyncOnce-24                0.70 ns/op
BenchmarkAtomicGuard-24             0.53 ns/op
```

### Leitura

1. **RWMutex 2× mais rápido em read-heavy** (22.4 vs 44.8 ns). Esse é o caso canônico onde RWMutex vale — leituras paralelas pagam apenas atomic increment no RLock.
2. **Surpresa: RWMutex também ganha em write-heavy** (21.3 vs 41.8 ns). Em teoria, Mutex deveria vencer aqui por ter menos bookkeeping. Dois fatores explicam:
   - O "50% writes" do benchmark ainda tem 50% de reads em paralelo — RWMutex ainda se beneficia.
   - O overhead de Mutex sob contenção de 24 threads pode ser alto (starvation mode trava o fast path quando muitos waiters aparecem).
   - Para benchmark mais preciso, precisaria isolar 100% writes — mas ainda nesse caso o delta costuma ser <30%, bem menor que 2× do caso read-heavy.
3. **Pool "mais lento" que sem Pool?** Isso é o **anti-padrão didático**. O benchmark provavelmente aloca algo que o compilador mantém no stack (não escapa) — então "sem pool" é uma chamada trivial sem alocação real, e "com pool" paga overhead de Get/Put sem ganho. **Lição:** `sync.Pool` só ganha quando o objeto **realmente** escaparia para o heap. Para pequenas structs que ficam no stack via escape analysis, pool é pura piora.
4. **SyncOnce vs AtomicGuard: 0.70 vs 0.53 ns.** Basicamente equivalentes no hot path (ambos são um atomic load de um bool). Use `sync.Once` por clareza semântica — os 0.17 ns de "economia" do AtomicGuard nunca justificam perder a garantia exatly-once que Once provê.

**Moral prática:**

- **Read ratio > 80%:** RWMutex vale.
- **Read ratio 50-80%:** meça; depende da contenção.
- **Read ratio < 50%:** Mutex é seguro (RWMutex pode até ganhar mas por motivos não óbvios).
- **sync.Pool:** só use quando `pprof -alloc_space` mostra alocação significativa do objeto que você quer poolar.
- **sync.Once:** sempre prefira sobre guard atômico manual.

---

## 6. Leitura complementar

- [`sync/mutex.go`](https://github.com/golang/go/blob/master/src/sync/mutex.go) — starvation mode, state word
- [`sync/rwmutex.go`](https://github.com/golang/go/blob/master/src/sync/rwmutex.go) — writer-preferring
- [`sync/pool.go`](https://github.com/golang/go/blob/master/src/sync/pool.go) — per-P local + victim cache
- [`sync/once.go`](https://github.com/golang/go/blob/master/src/sync/once.go) — double-checked locking
- *Go 1.9 release notes* — starvation mode em Mutex
- *`sync.Pool` revisited* — Dmitry Vyukov, golang-dev thread

---

## Perguntas para reflexão

1. Por que `sync.Pool` **não** te dá controle sobre o tamanho máximo? (Dica: o GC é o "limitador" — pool shrinka no GC.)
2. Se você fizer `pool.Put(obj)` com `obj` em estado corrompido, por quê o bug pode ser "flaky" (aparece 1 em 1000)? (Dica: só aparece quando `Get` retorna **aquele** obj específico; o pool mistura entre Ps.)
3. Por que `sync.Mutex` não tem `TryLock` até Go 1.18? (Dica: decisão de design — TryLock incentiva busy-wait anti-idiomático.)
4. `RWMutex` pode "starvar" readers? (Dica: no design writer-preferring, uma cadeia constante de writers pode bloquear readers por tempo arbitrário.)
5. Qual o custo de `once.Do(f)` na **milésima** chamada? (Dica: 1 atomic Load, ~1 ns. Mais rápido que função vazia em alguns casos!)
