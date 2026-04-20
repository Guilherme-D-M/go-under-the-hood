# 06-05 — Atomic Operations: LOCK XADD, CAS e hot-reload patterns

Operações atômicas em Go são o primitivo de mais baixo nível expostas ao programador sem `unsafe`. Um único `atomic.Int64.Add(1)` compila para uma instrução `LOCK XADD` em x86 — custo da ordem de 5-10 ns mesmo sob contenção, sem park/wake do scheduler. Este experimento cobre os três usos canônicos: **contador**, **CAS loop**, e **hot-reload de ponteiro para config/state struct**.

---

## 1. Sequencial consistency por default

Diferente de C++ (que oferece `memory_order_relaxed`, `acquire`, `release`, `acq_rel`, `seq_cst`), Go garante **seq_cst** para **todas** as operações atômicas. Implicações:

- Cada operação age como uma barreira de memória completa (em ARM requer `DMB ISH`, em x86 o próprio `LOCK` prefix já faz).
- Código é mais simples — sem "memory order dance" de C++.
- Performance é um pouco pior em arquiteturas weakly-ordered (ARM, POWER) onde `relaxed` seria suficiente.

Para billing/payments rodando em cluster x86-64, o custo é marginal. Para código rodando em ARM servers (Graviton, Ampere), é mensurável — mas **correção vale mais que nanossegundos**.

---

## 2. Tipos e operações (Go 1.19+)

```go
atomic.Int32   atomic.Int64   atomic.Uint32   atomic.Uint64
atomic.Uintptr atomic.Bool
atomic.Pointer[T any]   // generic — tipo-seguro
atomic.Value            // interface{}-based; requer tipo consistente
```

Métodos comuns:

| Método | O que faz | Custo típico x86 |
|--------|-----------|------------------|
| `Load()` | read atômico | ~1-2 ns |
| `Store(v)` | write atômico | ~5 ns (MOV + MFENCE no SC) |
| `Add(d)` | read-modify-write, retorna novo | ~5-10 ns (LOCK XADD) |
| `Swap(v)` | RMW, retorna antigo | ~5-10 ns (LOCK XCHG) |
| `CompareAndSwap(o, n)` | RMW condicional, retorna bool | ~5-10 ns (LOCK CMPXCHG) |

---

## 3. `atomic.Value` vs `atomic.Pointer[T]`

### `atomic.Value` (desde Go 1.4)

```go
var v atomic.Value
v.Store(&Config{Feature: true})
cfg := v.Load().(*Config)
```

- Armazena `any` internamente (via `unsafe.Pointer` + `runtime._type`).
- **Limitação:** após o primeiro `Store`, todos os subsequentes **devem** ter o mesmo tipo dinâmico. Caso contrário, panic.
- 1 alloc no primeiro Store (para registrar o tipo).
- Type assertion no Load (`v.Load().(*Config)`) = runtime check = ~5-10 ns overhead.

### `atomic.Pointer[T]` (Go 1.19+)

```go
var p atomic.Pointer[Config]
p.Store(&Config{Feature: true})
cfg := p.Load()   // já é *Config, zero overhead de type assertion
```

- Generic → tipo estaticamente conhecido.
- Sem alloc de registro de tipo.
- Sem type assertion.
- **Preferido** em código novo.

> **Hot-reload clássico:** servidor lê `*Config` a cada request. Admin envia SIGHUP → goroutine carrega novo YAML, `p.Store(&newConfig)`. Requests em flight terminam com o config antigo; próximos pegam o novo. **Lock-free, racionamento-free.**

---

## 4. O padrão CAS loop

CAS (Compare-And-Swap) é a primitiva de toda estrutura lock-free. O padrão:

```go
for {
    old := state.Load()
    new := transform(old)
    if state.CompareAndSwap(old, new) {
        break   // sucesso
    }
    // falhou — outra G ganhou. Repete com valor novo.
}
```

### Exemplo: saturating counter

```go
const maxVal = 10000
var counter atomic.Int64

func increment() bool {
    for {
        old := counter.Load()
        if old >= maxVal { return false }
        if counter.CompareAndSwap(old, old+1) { return true }
    }
}
```

### Custo: quase livre se baixa contenção, alto sob alta contenção

Se 2 Gs competem:
- G1 lê old=5, calcula new=6, CAS(5→6) sucesso.
- G2 leu old=5, calcula new=6, CAS(5→6) FALHA (agora é 6). Retry.

Cada retry custa 1 Load + 1 CAS. Sob contenção alta (N Gs em um counter hot), a taxa de retry cresce quadraticamente — para contador muito quente, **shard o estado por core** (ver padrão em `runtime/metrics` do Go).

### ABA problem

```
G1: lê ptr=X, prepara op CAS(X → Y)
G2: libera X, aloca Z, escreve Z em ptr
G3: libera Z, aloca X de novo, escreve X em ptr
G1: CAS(X → Y) SUCEDE — mas Z existiu no meio!
```

Em Go, **quase nunca vai dar problema** porque:
1. O GC só libera memória quando não há mais referências vivas. Enquanto G1 tem `old := state.Load()`, esse ponteiro está vivo e não volta à pool.
2. Padrões canônicos de lock-free em Go são raros — a comunidade prefere channels para orquestração e mutex+atomic para hot paths.

Mas em C/C++ ou estruturas manuais com `unsafe`, ABA é real. Solução: **versioned pointers** (`<ptr, version uint64>` em uma word de 128 bits) ou **hazard pointers** (protocolos de reclamação).

---

## 5. Como rodar

```bash
cd 06-concurrency-deep-dive/05-atomic-operations

# Benchmarks (incluindo contador não-atômico propositalmente errado):
go test -bench=. -benchmem -count=5 -cpu=1,2,4,8,16

# Rodar o teste de race: confirma que o "NonAtomic" é UB.
# Esperado: o race detector reporta "DATA RACE" no BenchmarkNonAtomicAddRaceProof.
go test -race -run=TestNonAtomicIsRace -v

# Só o hot-reload benchmark:
go test -bench=BenchmarkAtomicValue -benchmem -count=5
```

---

## 6. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkAtomicAdd-24             12.78 ns/op    0 B/op   0 allocs/op
BenchmarkNonAtomicAdd-24           1.39 ns/op    0 B/op   0 allocs/op   # WRONG — race detector pega
BenchmarkAtomicCAS-24             36.60 ns/op    0 B/op   0 allocs/op   (CAS loop sob contenção)
BenchmarkAtomicPointerLoad-24      0.025 ns/op   0 B/op   0 allocs/op   ← essencialmente grátis
BenchmarkAtomicPointerStore-24     7.17 ns/op    0 B/op   0 allocs/op
BenchmarkAtomicValueLoad-24        0.064 ns/op   0 B/op   0 allocs/op
BenchmarkAtomicValueStore-24       5.27 ns/op    0 B/op   0 allocs/op
```

### Leitura

1. **Atomic vs non-atomic Add:** 12.78 ns vs 1.39 ns = **9.2× de overhead** para a correção. Parece caro? Considere: não-atômico está **errado** sob concorrência (detectado pelo `-race`), e 12.78 ns/op = **78 milhões de incrementos/segundo** por core. Em counters de métricas, isso nunca é o gargalo.

2. **Atomic CAS loop (36.6 ns)** é ~3× mais caro que AtomicAdd porque o loop de CAS retenta sob contenção real (24 threads disputando). Em cenários lock-free, esse é o preço real da coordenação.

3. **Atomic Load = quase-grátis (0.025 ns Pointer, 0.064 ns Value).** Isso não é erro de medição — é o compilador + CPU reconhecendo que um atomic load em x86 é apenas um `MOV` ordinário (x86 é forte o suficiente para não precisar de barrier explícito). O benchmark amortiza sobre muitas iterações e o resultado é menos de 1 ciclo por op. **Implicação:** em padrões de "hot-reload de config via `atomic.Pointer[T]`", **ler o ponteiro em cada request é literalmente grátis** — zero razão para cachear localmente.

4. **Atomic Store = 5-7 ns** (mais caro que load porque exige barreira de memória visível a outros cores — um `MOV` com `LOCK` prefix em x86). Ainda assim, rodar hot-reload de config 1000×/s é 7 μs/s = 0.0007% de uma CPU. Negligível.

**Implicação para billing em escala:**

- **Counter de métricas em hot path:** `atomic.Int64.Add` sem medo.
- **Config hot-reload:** `atomic.Pointer[Config]` + swap atômico, readers puros sem lock.
- **Feature flags:** `atomic.Bool` lido diretamente em cada request.
- **Stats agregadas multi-core:** considere `sharded counters` com um counter por core + leitura-soma, para evitar ping-pong da cache line única.

---

## 7. Leitura complementar

- [`sync/atomic/doc.go`](https://github.com/golang/go/blob/master/src/sync/atomic/doc.go) — spec das garantias
- [`sync/atomic/value.go`](https://github.com/golang/go/blob/master/src/sync/atomic/value.go) — implementação de `atomic.Value`
- *Lock-Free Programming* — Jeff Preshing (blog series canônica)
- *The Art of Multiprocessor Programming* — Herlihy & Shavit (livro-bíblia)
- *Go Memory Model* — Russ Cox (para entender por que Go é SC e não relaxed)

---

## Perguntas para reflexão

1. Por que `atomic.Pointer[T]` é estritamente superior a `atomic.Value` em Go 1.19+? (Dica: type-safety + zero overhead + sem restrição de tipo fixo.)
2. Qual a diferença entre `LOCK XADD` e um simples `XADD` em x86? (Dica: prefixo `LOCK` serializa o cache line; sem ele, outro core pode ver estado intermediário.)
3. Se você usar `atomic.Value.Store(diferentType)` na segunda chamada, o que acontece? (Dica: panic em runtime — `runtime/asm_amd64.s: fatal error: sync/atomic: store of inconsistently typed value`.)
4. O padrão hot-reload com `atomic.Pointer` é safe até quando? (Dica: até o número de Gs lendo + escrevendo saturar o cache line; aí vira contention point. Alternativa: shard por endpoint.)
5. Em ARM64, qual o custo de `atomic.Int64.Load` vs x86-64? (Dica: ARM precisa de `DMB ISH` para SC, custa mais; `-a` ops também custam mais.)
