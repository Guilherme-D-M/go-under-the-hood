# 07-05 — Padrões zero-alocação

> Alocação é o **imposto principal** de Go. O GC é brilhante, mas ele ainda custa — e a forma mais barata de pagar menos imposto é alocar menos. Este sub-experimento mede os quatro pontos onde a alocação entra silenciosamente e mostra como fechar cada porta.

Os quatro benchmarks comparados:

1. **Interface call vs direct call** — custo de itab + eventual boxing.
2. **Return value vs return pointer** — quando retornar ponteiro força escape.
3. **Slice reuse** — alocar uma vez, reset, repetir.
4. **Map pre-size** — `make(map[K]V, n)` vs `make(map[K]V)`.

---

## 1. Por que alocação é o gargalo

Uma alocação em Go passa por:

```
mallocgc(size, type, true)
   ├─ selecionar size class (classes de tamanho pré-definidas)
   ├─ obter span do mcache (per-P) ou mcentral (global)
   ├─ zero-fill a memória (se necessário)
   ├─ write barrier para GC (se ponteiro em struct)
   └─ retornar ponteiro
```

Custo típico: **20-50 ns** por chamada, dependendo da size class. Mas o **custo real** é:

1. **Pressão no mcache.** Uma vez que a subpool do P local esvazia, há lock no mcentral → contention.
2. **Pressão no GC.** Cada byte alocado conta para o heap target. Quanto mais aloca, mais o GC corre.
3. **Escape do call site.** Se a alocação é feita numa função chamada em loop, o call site herda o custo — e o compilador precisa garantir que tudo escape corretamente, bloqueando outras otimizações.

Uma função "pura" (0 allocs/op) roda indistinguível do código sem GC ativo. Uma com 1 alloc/op, em hot path de 100k QPS, adiciona 100k allocs/s — em 8 horas: 2.8 bilhões, cada um passando pelo GC mark. É aqui que billing em escala se ganha ou perde.

---

## 2. Interface call vs direct call

Chamar método em Go:

```go
// (a) Tipo concreto — direct CALL; inlinável
var h concreteHandler
h.Process(req)

// (b) Interface — indirect CALL via itab
var h Handler = concreteHandler{}
h.Process(req)
```

**Overhead de (b) sobre (a):**

- Load do itab (vindo do cache ou miss para L2 → 1-5 ns).
- Load do entrypoint da função no itab (~1 ns).
- `CALL` indireto (barato, mas não inlinável).
- **Pior caso**: se o valor concreto é maior que 1 word, passar como interface exige alocar cópia no heap (boxing) → +20-50 ns, +1 alloc.

### O benchmark

```go
type processor interface {
    Process(x int) int
}

type concrete struct{}

func (concrete) Process(x int) int { return x*2 + 1 }

func BenchmarkDirectCall(b *testing.B) {
    b.ReportAllocs()
    c := concrete{}
    var out int
    for b.Loop() {
        out = c.Process(42)
    }
    sinkInt = out
}

func BenchmarkInterfaceCall(b *testing.B) {
    b.ReportAllocs()
    var p processor = concrete{}
    var out int
    for b.Loop() {
        out = p.Process(42)
    }
    sinkInt = out
}
```

Resultado esperado:

```
BenchmarkDirectCall-N        ~0.3-1   ns/op   0 allocs/op   (inlinado)
BenchmarkInterfaceCall-N     ~2-5     ns/op   0 allocs/op   (itab dispatch)
```

O **direct call** é inlinado pelo compilador (o corpo é 1 instrução). O interface call **nunca é inlinado** em Go — o compilador não sabe em compile-time qual tipo concreto é passado, então a decisão de inlining é inviável sem type switches.

**Impacto real:** em billing que empilha 10 interfaces aninhadas (middleware, logger, metric wrapper, circuit breaker...), você paga 30-50 ns de dispatch só de setup.

---

## 3. Return value vs return pointer

Para structs pequenos (≤16-24 bytes), **retornar por valor é mais barato**:

```go
type Small struct { X, Y int64 }  // 16 bytes, 2 words

// (a) Retorna valor — pode ficar em registradores (RAX, RDX em amd64)
func MakeByValue() Small { return Small{X: 1, Y: 2} }

// (b) Retorna ponteiro — struct DEVE escapar para heap
func MakeByPointer() *Small { return &Small{X: 1, Y: 2} }
```

### Por que (b) aloca

O endereço retornado precisa apontar para memória válida após o frame de `MakeByPointer` ser desmontado. Stack do chamador? Não — o compilador não conhece o tamanho do caller. Heap? Sim, é o caso genérico. Escape analysis marca `Small{}` como "moved to heap".

### Por que (a) não aloca

Em amd64 ABI, valores de até 16 bytes podem ser retornados em até 2 registradores. Zero toques em memória. O chamador recebe o valor "montado" em registradores e decide onde armazenar.

Para structs grandes (> ~24 bytes), o compilador passa por memória de qualquer forma — a diferença desaparece ou se inverte.

### O benchmark

```go
type Small struct {
    X, Y int64
}

func MakeByValue() Small         { return Small{X: 1, Y: 2} }
func MakeByPointer() *Small      { return &Small{X: 1, Y: 2} }

var sinkSmall Small
var sinkSmallPtr *Small

func BenchmarkReturnValue(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        sinkSmall = MakeByValue()
    }
}

func BenchmarkReturnPointer(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        sinkSmallPtr = MakeByPointer()
    }
}
```

Resultado esperado:

```
BenchmarkReturnValue-N       ~0.5-1  ns/op   0 allocs/op   0 B/op
BenchmarkReturnPointer-N     ~8-15   ns/op   1 allocs/op   16 B/op
```

**Idioma clássico em billing:** retornar `(Invoice, error)` em vez de `(*Invoice, error)` quando o `Invoice` é pequeno. Zero alloc no happy path. Ponteiro faz sentido quando (a) o struct é grande, ou (b) o nil é semanticamente distinto de "zero value".

---

## 4. Slice reuse

Se você usa um slice temporário dentro de um handler e descarta ao fim, reusar entre iterações (via `sync.Pool` ou via struct-field) é zero-alloc.

```go
// (a) Slice novo por iteração
func BenchmarkSliceFresh(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        buf := make([]int, 0, 100)
        for i := 0; i < 100; i++ {
            buf = append(buf, i*2)
        }
        sinkIntSlice = buf
    }
}

// (b) Slice reusado: declarado fora, Reset via reslice a [:0]
func BenchmarkSliceReuse(b *testing.B) {
    b.ReportAllocs()
    buf := make([]int, 0, 100)
    for b.Loop() {
        buf = buf[:0]  // zera comprimento, preserva cap
        for i := 0; i < 100; i++ {
            buf = append(buf, i*2)
        }
        sinkIntSlice = buf
    }
}
```

Resultado esperado:

```
BenchmarkSliceFresh-N      ~200-500   ns/op   1 allocs/op   800 B/op
BenchmarkSliceReuse-N      ~100-300   ns/op   0 allocs/op   0 B/op
```

**Limitação:** `buf = buf[:0]` preserva o backing array mas **não libera referência aos elementos antigos** se forem ponteiros. Em `[]*User`, cada entrada antiga ainda está em `buf[:cap]` e é scanada pelo GC. Para slices de ponteiros, fazer `for i := range buf { buf[i] = nil }` antes do `[:0]` é opcional paranoia.

---

## 5. Map pre-size

```go
// (a) Map sem hint — cresce internamente
func BenchmarkMapGrow(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        m := map[int]int{}
        for i := 0; i < 1000; i++ {
            m[i] = i
        }
        sinkMap = m
    }
}

// (b) Map com hint de tamanho
func BenchmarkMapPresize(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        m := make(map[int]int, 1000)
        for i := 0; i < 1000; i++ {
            m[i] = i
        }
        sinkMap = m
    }
}
```

### Por que o hint importa

Um map em Go é uma hashmap de buckets. Sem hint, o mapa começa com **1 bucket** (8 slots) e faz *rehash incremental* conforme cresce. Cada rehash realoca o array de buckets e reinsere tudo. Para N=1000:

- Sem hint: ~7-10 rehashes.
- Com hint `1000`: **1** alocação do array de buckets pré-dimensionado.

Resultado esperado:

```
BenchmarkMapGrow-N          ~100_000 ns/op   ~40 allocs/op
BenchmarkMapPresize-N       ~40_000  ns/op   ~4 allocs/op
```

Razão: 2-3×. Menor que prealloc de slice porque maps têm overhead intrínseco (hash, collisions). Ainda assim significante em hot paths que constroem maps de pedidos por cliente, por exemplo.

---

## 6. Padrões combinados em um handler real

Um handler de billing que processa um payload típico:

```go
func (h *Handler) Authorize(req *AuthorizeRequest) (AuthorizeResult, error) {
    // ANTI-PADRÕES:
    lineItems := []LineItem{}                      // (1) vai crescer
    for _, raw := range req.Items {
        lineItems = append(lineItems, parse(raw))  // (2) allocs em cada parse
    }
    tags := map[string]string{}                    // (3) map sem presize
    for k, v := range req.Metadata {
        tags[k] = normalize(v)
    }
    result := &AuthorizeResult{...}                // (4) retorno de ponteiro forçando escape
    return result, nil
}

// FIX:
func (h *Handler) Authorize(req *AuthorizeRequest) (AuthorizeResult, error) {
    lineItems := make([]LineItem, 0, len(req.Items))   // prealloc
    buf := h.bufPool.Get().(*bytes.Buffer)              // pool para parse
    defer h.bufPool.Put(buf)
    for _, raw := range req.Items {
        lineItems = append(lineItems, parseInto(raw, buf))
    }
    tags := make(map[string]string, len(req.Metadata))  // presize
    for k, v := range req.Metadata {
        tags[k] = normalize(v)
    }
    return AuthorizeResult{...}, nil                    // return by value
}
```

Redução realista em hot path: de ~20 allocs/req para ~2-3.

---

## 7. Verificando as decisões do compilador

```bash
# Ver decisões de escape e inlining
go test -gcflags="-m -m" ./... 2>&1 | grep -E "escape|inline|moved"

# Ver bounds check elimination residuais
go test -gcflags="-d=ssa/check_bce/debug=1" ./...

# Gerar profile de allocs
go test -bench=. -memprofile=mem.prof
go tool pprof -alloc_objects mem.prof
(pprof) list BenchmarkReturnPointer
# → aponta a linha exata onde está a alloc
```

---

## 8. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkDirectCall-24           0.56 ns/op       0 B/op    0 allocs/op
BenchmarkInterfaceCall-24        0.82 ns/op       0 B/op    0 allocs/op   ← 47% overhead por itab dispatch
BenchmarkReturnValue-24          0.66 ns/op       0 B/op    0 allocs/op
BenchmarkReturnPointer-24       10.64 ns/op      16 B/op    1 allocs/op   ← 16× mais lento + 1 alloc!
BenchmarkSliceFresh-24         146.2  ns/op     896 B/op    1 allocs/op
BenchmarkSliceReuse-24          44.5  ns/op       0 B/op    0 allocs/op   ← 3.3× mais rápido, zero alloc
BenchmarkMapGrow-24          37 340  ns/op   74 456 B/op   22 allocs/op
BenchmarkMapPresize-24       10 160  ns/op   36 992 B/op    6 allocs/op   ← 3.7× mais rápido, 4× menos allocs
```

### Leitura

1. **Direct vs Interface: 0.82/0.56 = 1.47×.** Menor que a regra de ouro "3-10×" porque o itab dispatch do Go moderno é extremamente otimizado e a CPU prediz o branch target corretamente em hot loops. Em contextos frios (primeira chamada, target imprevisível), a diferença sobe.
2. **ReturnValue vs ReturnPointer: 16×.** Esse é o caso mais dramático do experimento. Retornar um struct de 16B via valor = zero alloc; via pointer = heap alloc + GC futuro. **Para structs pequenos (<3 words), sempre retorne valor.**
3. **SliceReuse vs Fresh: 3.3× gain, zero alloc.** Truque: `buf = buf[:0]` mantém o capacity — reuso sem crescimento. Requer cuidado em `[]*T` (ver pergunta de reflexão #3).
4. **MapPresize vs Grow: 3.7×.** `make(map[K]V, 1000)` reserva buckets antecipadamente; sem ele, o map faz rehash e cresce incrementalmente. Em serialização/deserialização JSON onde você conhece o número de chaves, sempre pre-size.

---

## 9. Perguntas para reflexão

1. Por que o compilador inlina `(concrete).Process` mas não `processor.Process`? (Dica: resolução estática vs dinâmica do tipo.)
2. Você muda `Small` para ter 40 bytes (5 int64). `MakeByValue` ainda é mais rápido que `MakeByPointer`? Em que ponto inverte? (Dica: ABI de return, SSE/spill para stack.)
3. `buf = buf[:0]` em `[]*User` retém as entradas antigas. Prova via `runtime.ReadMemStats`. Qual o impacto real?
4. Map com pre-size `N` mas com `N*1.5` inserções: o que o runtime faz? (Dica: hint é dica; rehash ainda pode acontecer.)
5. Um bench mostra `Interface: 3 ns, 0 allocs`. Outro bench com a mesma função: `Interface: 8 ns, 1 alloc`. O que mudou entre eles? (Dica: boxing depende se o valor é escondido em registrador ou não — passar por outra função pode forçar escape.)

---

## 10. Referências

- `runtime/malloc.go` — implementação de `mallocgc` e size classes.
- `runtime/iface.go` — `convT*`, itab, boxing.
- `runtime/map.go` — buckets, rehash, size hint.
- `cmd/compile/internal/escape/escape.go` — escape analyzer.
- Dave Cheney, *Inlining optimisations in Go* — panorama do inliner.
- Felix Geisendörfer, *Go's escape analysis in practice*.
