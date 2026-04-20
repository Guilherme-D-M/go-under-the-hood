# 04-01 — Stack vs Heap: medindo a diferença em throughput

> Este experimento é **complementar ao 02-escape-analysis**. Enquanto aquele catalogou os padrões sintáticos que causam escape, este mede o **custo absoluto de alocação** — stack bump vs heap mallocgc — em cenários controlados, em várias faixas de tamanho e em chamadas encadeadas. Se o 02 mostra "por quê", aqui mostramos "quanto".

O fato central: uma alocação na stack custa **1-2 ns** (uma subtração no SP + zeroing de bytes, feito no prólogo da função). Uma alocação no heap custa **10-50 ns na fast path** (mcache lookup + bump no span da classe correta), e **ordens de magnitude mais na slow path** (refill do mcache a partir da mcentral com lock, ou, pior, novo span do mheap). **Toda alocação heap ainda paga GC depois.** O teste deste diretório é isolar essas diferenças em benchmarks limpos.

Fontes de referência:

- [`runtime/malloc.go`](https://github.com/golang/go/blob/master/src/runtime/malloc.go) — `mallocgc`, o core do alocador
- [`runtime/mcache.go`](https://github.com/golang/go/blob/master/src/runtime/mcache.go), [`mcentral.go`](https://github.com/golang/go/blob/master/src/runtime/mcentral.go), [`mheap.go`](https://github.com/golang/go/blob/master/src/runtime/mheap.go) — hierarquia do alocador
- [`runtime/sizeclasses.go`](https://github.com/golang/go/blob/master/src/runtime/sizeclasses.go) — as ~70 classes de tamanho
- O readme do módulo 04 (`../README.md`) contém o diagrama completo do pipeline de alocação

---

## 1. O que acontece numa alocação de stack

Quando o compilador prova "este valor não escapa", ele emite código que trata o valor como parte do **frame da função**:

```asm
SUBQ  $40, SP            ; reserva 40 bytes no frame
XORQ  AX, AX             ; zera os bytes (Go exige zero-init)
MOVQ  AX, 8(SP)
MOVQ  AX, 16(SP)
MOVQ  AX, 24(SP)
MOVQ  AX, 32(SP)
; ... uso normal do valor ...
ADDQ  $40, SP            ; libera na saída da função
RET
```

Custo: **um `SUBQ` na entrada, um `ADDQ` na saída**, e `N` stores de zero se a variável não for escrita imediatamente. Em CPUs modernas fora de contenção, isso é **~1 ciclo por operação**, ou seja, a alocação em si é essencialmente **grátis** (fica no mesmo custo do prólogo de função que já teríamos). A desalocação também — é o próprio `RET`.

**Zero pressão no GC.** Zero contenção com outras goroutines (cada goroutine tem sua stack). Zero metadata (não há header nem bitmap de liveness).

### O comentário importante sobre "zeroing"

Go exige que toda variável comece **zerada**. Para alocações muito grandes na stack (>64 KB tipicamente), o compilador promove ao heap — em parte porque zerar uma stack de 64 KB levaria μs, em parte para evitar frames gigantes que exigiriam `morestack` só para caber. Em heap, o zeroing pode ser amortizado pelo alocador (spans vêm do SO via `mmap` já zerados; apenas objects re-utilizados precisam de zeroing explícito).

---

## 2. O que acontece numa alocação de heap

```go
x := &T{...}    // se escape analysis decidiu "escapa"
```

O compilador emite, na prática:

```
runtime.newobject(type) -> ptr
runtime.typedmemmove(type, ptr, src)  // se há inicialização
```

`newobject` é um wrapper fino sobre `mallocgc`. A fast path:

```go
// Versão simplificada de mallocgc para objetos pequenos (≤ 32 KB)
func mallocgc(size uintptr, typ *_type, needzero bool) unsafe.Pointer {
    // 1) Calcula a classe de tamanho (lookup numa tabela constante).
    sizeclass := sizeClassFor(size)
    spc := makeSpanClass(sizeclass, typ.PtrBytes == 0 /*noscan*/)

    // 2) Pega o mcache do P atual (já estamos no M dono desse P).
    c := getg().m.p.ptr().mcache

    // 3) O mcache tem um span ativo para essa classe?
    s := c.alloc[spc]

    // 4) Fast path: há slot livre no span?
    freeIndex := s.allocCache.nextFreeIndex()
    if freeIndex < s.nelems {
        v := unsafe.Pointer(s.base() + freeIndex*size)
        s.allocCache.markUsed(freeIndex)
        // zera se necessário (objetos "dirty" reutilizados)
        if needzero { memclrNoHeapPointers(v, size) }
        return v
    }

    // 5) Slow path: refill do mcache da mcentral (com lock), ou mheap.
    return c.nextFree(spc)  // ...
}
```

A fast path custa **~10-20 ns**. A slow path (refill) pode custar **centenas de ns** porque:

- `mcentral.cacheSpan()` adquire `mcentral.lock` — contenção entre Ps que esvaziaram a mesma classe.
- Se a mcentral está vazia, `mheap.alloc()` entra em jogo — `mheap.lock` global, potencialmente `mmap` do SO.

### Custo por tamanho

| Alloc | Classe (B) | Fast path típico | Slow path (worst case) |
|---|---|---|---|
| 8 B | 8 | ~10 ns | 100-500 ns |
| 64 B | 64 | ~12 ns | 100-500 ns |
| 1 KB | 1024 | ~15 ns | 200-800 ns |
| 1 MB | large (mheap) | **N/A** — sempre slow | 1-10 μs (pode envolver `mmap`) |

> Objetos **> 32 KB** não usam mcache — vão direto ao mheap, com lock global. Em billing, evitar alocações "large object" em hot path é prioritário: allocar `[]byte` de 64 KB por request vira contenção severa em `mheap.lock`.

### O custo invisível: GC work

Cada objeto no heap paga, além da alocação:

1. **Scan durante o GC** — o marker precisa visitar o objeto para achar ponteiros nele. Custo ~50-100 ns por objeto scannado em amd64. Para noscan objects (sem ponteiros internos), é menor.
2. **Write barriers** — cada store de ponteiro num objeto heap durante GC concorrente passa por uma barreira (~5 ns extras por store).
3. **Espaço ocupado** — o trigger de GC é relativo ao heap vivo (`GOGC=100` dobra o heap antes de rodar). Mais objetos = GC mais frequente = mais CPU gasto em mark.

**1 M alocações pequenas em heap = 1 M objetos que o GC precisa escanear em cada ciclo**, até que morram. É a razão pela qual `sync.Pool`, byte buffers reutilizados e arena allocators aparecem em hot paths de billing.

---

## 3. Estratégia do experimento

Os benchmarks abaixo isolam a diferença stack vs heap **com o mesmo trabalho** — a única variação é o destino da alocação. Todos usam `b.ReportAllocs()` para que o valor "0 B/op, 0 allocs/op" apareça no stack case e "N B/op, 1 allocs/op" no heap case.

### `BenchmarkStackOnly` — struct local, retornado por valor

```go
type widget struct { a, b, c, d int64 }  // 32 B

//go:noinline
func makeWidgetStack() int64 {
    w := widget{a: 1, b: 2, c: 3, d: 4}
    return w.a + w.b + w.c + w.d
}
```

O compilador prova que `w` não escapa (não retornamos `&w`, não escrevemos em global, não passamos a goroutine). `w` fica no frame. Verifique:

```bash
go build -gcflags="-m" ./... 2>&1 | grep makeWidgetStack
# (não deve aparecer "moved to heap" nem "escapes to heap")
```

### `BenchmarkHeapForced` — mesmo struct, escapa via retorno de ponteiro

```go
//go:noinline
func makeWidgetHeap() *widget {
    w := widget{a: 1, b: 2, c: 3, d: 4}
    return &w  // escape: moved to heap
}
```

Idêntico em semântica lógica, mas `&w` força escape. Um `allocs/op = 1`, `B/op = 32` (classe de tamanho 32).

### `BenchmarkStackManyFields` vs `BenchmarkHeapManyFields`

Struct de **256 B** — ainda cabe na classe 256. Mede o custo de zeroing proporcional ao tamanho. Stack: cresce linear com tamanho (zera todos os bytes). Heap: custo fixo por alloc (fast path mcache) + zeroing proporcional.

### `BenchmarkStackDeep` vs `BenchmarkHeapDeep` — cadeia de chamadas

Simula um handler realista: 5 funções encadeadas, cada uma criando seu struct local. Na versão stack, todos vivem nos frames. Na versão heap, cada uma aloca — **5 allocs/op por operação do handler**, que em 100 k req/s significa **500 k objetos/s pressionando o GC**.

Este é o benchmark mais revelador: a diferença absoluta em ns/op não é só a soma de 5 × (heap - stack); o GC começa a rodar com mais frequência, e o benchmark longo passa a incluir **tempo de GC em pausas de utilizador** (mitigado por `-benchtime` longo, mas visível em `-trace`).

---

## Como rodar

```bash
make bench MOD=04-memory-mastery/01-stack-vs-heap

# Ou manualmente:
cd 04-memory-mastery/01-stack-vs-heap
go test -bench=. -benchmem -count=5

# Ver decisões de escape:
go build -gcflags="-m" ./... 2>&1 | grep -E "escapes|moved to heap|does not escape"

# Profile de alocação:
go test -bench=BenchmarkHeapDeep -memprofile=mem.prof
go tool pprof -alloc_objects mem.prof
# (pprof) top
# (pprof) list makeWidgetHeap

# Profile de CPU (incluindo GC):
go test -bench=BenchmarkHeapDeep -cpuprofile=cpu.prof
go tool pprof -focus=runtime cpu.prof
# (pprof) top — veja gcBgMarkWorker, scanobject, etc.
```

---

## Resultados medidos

Ambiente: devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkStackOnly-24               0.41 ns/op       0 B/op    0 allocs/op
BenchmarkHeapForced-24             10.65 ns/op      32 B/op    1 allocs/op     ← 26× mais lento
BenchmarkStackManyFields-24         0.41 ns/op       0 B/op    0 allocs/op
BenchmarkHeapManyFields-24         37.16 ns/op     256 B/op    1 allocs/op     ← 91× mais lento
BenchmarkStackDeep-24               2.79 ns/op       0 B/op    0 allocs/op
BenchmarkHeapDeep-24               57.28 ns/op     160 B/op    5 allocs/op     ← 21× mais lento
```

### Leitura

1. **Stack allocation é gratuita.** 0.41 ns/op = **menos de 1 ciclo de CPU** em média — é "pointer bump" puro. O compilador mata o próprio alloc porque o valor não escapa e nem é usado significativamente (inline + dead-code elim).
2. **Heap alloc pequeno = 10 ns, grande = 37 ns.** O alocador é rápido para objetos pequenos (size class fast path via mcache), mas ainda assim 10-90× pior que stack. Cada alocação vira futuro trabalho de GC.
3. **StackDeep (2.79 ns) vs HeapDeep (57.28 ns) = 21×.** O padrão "cadeia de 5 structs alocados no heap" — comum em parsers ou transformers — desperdiça 55 ns por operação **só no alocador**. A 100k req/s de billing, isso é 5.5 ms/s de CPU perdida **antes** do GC entrar em ação para limpar.
4. **O insight real não é tempo de alocação; é GC.** Cada `1 alloc/op` vira um objeto que o GC tem que escanear. Em produção, um parsers gerando 5 allocs/req × 100k req/s = 500k objetos/s pressionando o mark workers. É por isso que os módulos 05 (GC) e 07 (performance) gastam energia em `sync.Pool`, `strings.Builder`, pré-alocação — **para fazer o heap simplesmente não crescer**.

---

## Lições para billing

1. **Receivers de value types** (`func (m Money) Add(o Money) Money`) evitam escape em chamadas encadeadas; receivers por ponteiro fazem o `m` escapar em alguns padrões.
2. **Funções "builder" que retornam structs por valor** são preferíveis a "constructors" que retornam ponteiros, para tipos pequenos-médios. `func New() Widget` > `func New() *Widget` se `Widget ≤ 32 B`.
3. **Pre-alocação de slices/maps** (`make([]T, 0, N)` com `N` conhecido) é mais importante que parece: cada `growslice` é uma nova alloc + cópia + GC future work. O padrão zero-alloc é reutilizar backing via `s = s[:0]`.
4. **`sync.Pool` para objetos caros** (ex.: buffers de 4 KB de serialização) — mas cuidado: pools têm overhead próprio (Get/Put custa ~20 ns) e são **eviçtados a cada GC**. Só valem a pena quando o custo de alloc é >> 20 ns.
5. **Preferir `[]byte` pré-alocado + `append`** ao invés de `fmt.Sprintf` em hot paths. `strconv.AppendInt`, `strconv.AppendFloat` etc. escrevem em buffer sem alocar.

---

## Perguntas para reflexão

1. Por que uma alocação na stack de `[1024]byte` (1 KB zerada) provavelmente ainda é mais rápida que uma alocação heap de 8 B? (dica: sem lock, sem atomic, sem metadata; o zeroing de 1 KB em cache-hot é poucos ns)
2. Num benchmark que aloca 10 M objetos de 16 B no heap, quanto de tempo total é "alocação" e quanto é "GC"? Como descobrir? (dica: `go test -trace` + `go tool trace`; a seção "GC utilization")
3. Se um struct tem 40 B (classe 48) e o código inicializa apenas 3 campos de 8 B, o resto dos 24 bytes é zerado? (dica: sim, o alocador zera tudo; considere classe 32 se possível)
4. `sync.Pool` eliminaria o custo visto em `BenchmarkHeapDeep`? Quais cuidados são necessários? (dica: Put em defer, Get no início do handler; objetos podem ser coletados entre iterações)
5. Qual o custo em ns de `runtime.GC()` chamado manualmente com 1 M objetos vivos de 32 B? (dica: medir com `time.Now()` antes/depois; esperam-se ~10-100 ms, dominados por `scanobject`)
