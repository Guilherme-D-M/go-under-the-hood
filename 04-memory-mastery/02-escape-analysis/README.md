# 04-02 — Escape Analysis em 10 Casos Canônicos

> Se você só for ler um sub-experimento deste repositório, que seja este. Escape analysis é o mecanismo que, sozinho, explica 80% das diferenças entre um serviço de billing que faz 100k req/s com `GOMEMLIMIT` estável e um que faz 30k req/s com GC a 15% de CPU.

Cada caso abaixo isola **um padrão sintático** que o compilador Go trata de forma característica. O arquivo [`escape_analysis.go`](./escape_analysis.go) contém as funções; [`escape_analysis_test.go`](./escape_analysis_test.go) mede o custo em allocs/op.

---

## Como rodar

```bash
# Ver as decisões do compilador (duas vezes -m → verbose)
go build -gcflags="-m -m" ./...

# Versão enxuta, só os escapes
go build -gcflags="-m" ./... 2>&1 | grep -E "escapes|moved to heap|leaking"

# Medir o custo em allocs/op
go test -bench=. -benchmem -count=5

# Gerar e inspecionar o profile de alocação
go test -bench=BenchmarkCaseReturnPointer -memprofile=mem.prof
go tool pprof -alloc_objects mem.prof
# (pprof) top
# (pprof) list caseReturnPointer
```

### Como ler `-gcflags="-m"`

| Mensagem | Significado |
|---|---|
| `escapes to heap` | valor precisou ir ao heap (alguma condição de fuga disparou) |
| `moved to heap: x` | variável local promovida ao heap porque seu endereço escapa |
| `x does not escape` | um ponteiro passado mas confinado ao frame — OK, fica na stack |
| `leaking param: x` | param cujo endereço escapa via algum caminho (retorno, campo) |
| `leaking param: x to result ~r0 level=0` | o param escapa **como valor de retorno** (o chamador decide) |
| `inlining call to F` | F foi inlinada — pode mudar decisões de escape no call site |
| `can inline F` | F é candidata, pode ser inlinada em chamadores |

> `-gcflags="-m -m"` (duas vezes) faz o compilador explicar *por que* cada decisão foi tomada — útil quando a mensagem simples não é óbvia.

---

## Os 10 casos

### Caso 1 — Retorno de ponteiro para local

```go
func caseReturnPointer() *Point {
    p := Point{X: 1, Y: 2}
    return &p
}
```

O endereço de `p` precisa sobreviver ao frame. Clássico.

**Output esperado:**
```
escape_analysis.go: moved to heap: p
```

**Benchmark:** `1 allocs/op`, `16 B/op` (Point = 2 × int64, classe de tamanho 16).

> **Idiomático mesmo assim.** Retornar `*T` de construtor é padrão em Go — o custo de 1 alloc é aceitável se o objeto viver por várias operações. O anti-padrão é fazer isso em hot loop onde o objeto vive 3 nanossegundos.

---

### Caso 2 — Armazenamento em variável global

```go
var globalPointer *Point

func caseStoreInGlobal(p *Point) {
    globalPointer = p
}
```

Variável global reside no BSS; qualquer ponteiro guardado nela vive indefinidamente.

**Output esperado:**
```
escape_analysis.go: leaking param: p
escape_analysis.go: moved to heap: &Point{...}    // no caller
```

**Benchmark:** `1 allocs/op`, `16 B/op`.

---

### Caso 3 — Interface com valor concreto

```go
func caseInterfaceBoxing() stringer {
    return namedPoint{Name: "origin", Pt: Point{}}
}
```

`interface{}` é `{typeptr, dataptr}`. Para um valor que não cabe em 1 word, o runtime precisa do valor em endereço estável → heap.

**Output esperado:**
```
escape_analysis.go: namedPoint{...} escapes to heap
```

**Benchmark:** `1 allocs/op`, `32 B/op` (namedPoint = string + Point = 32B).

> **Otimização do runtime (`convT32`, `convT64`, `convTstring` em `runtime/iface.go`):** para valores que cabem em 1 word e são conhecidos estáticamente, o runtime usa um pool especial. `interface{}(int(0))`, `interface{}(true)` etc. podem não alocar em certas versões. Na dúvida, meça.

---

### Caso 4 — Closure capturando variável por referência

```go
func caseClosureEscapes() func() int {
    count := 0
    return func() int { count++; return count }
}
```

A closure é retornada — o chamador pode invocá-la depois do retorno de `caseClosureEscapes`. `count` precisa de lifetime estendido → vai ao heap junto com o struct da closure.

**Output esperado:**
```
escape_analysis.go: moved to heap: count
escape_analysis.go: func literal escapes to heap
```

**Benchmark:** `1-2 allocs/op`, normalmente um alloc para o struct da closure (que contém `count` inline ou ponteiro para ele).

**Contra-exemplo — `caseClosureLocal`:** mesma sintaxe mas a closure é invocada e descartada no mesmo frame. Compiladores Go recentes conseguem manter tudo na stack.

**Benchmark esperado:** `0 allocs/op`.

> **Lição.** Não é "closure = escape". É "closure com lifetime além do frame = escape". O compilador é mais esperto do que a tribalidade sugere.

---

### Caso 5 — Slice crescendo além do cap conhecido

```go
func caseSliceGrowsUnknown(n int) []int {
    s := make([]int, 0, 4)
    for i := 0; i < n; i++ {
        s = append(s, i)
    }
    return s
}
```

`n` é parâmetro — o compilador não sabe em compile-time quantas vezes o `append` vai crescer o backing. E o retorno da função garante fuga para o caller de qualquer forma.

**Output esperado:**
```
escape_analysis.go: make([]int, 0, 4) escapes to heap
```

**Benchmark:** múltiplas allocs em geral (cap cresce 4 → 8 → 16 → 32...), dependendo de `n`. Com `n=32`, tipicamente **3-4 allocs/op**.

> **Otimização:** `make([]int, n)` com `n` **literal pequeno** pode ficar na stack. `make([]int, 0, knownLargeConst)` também, se o compilador provar que o append não cresce além. `s = s[:0]` com reuso de backing é o padrão zero-alloc em hot paths.

---

### Caso 6 — `fmt.Fprintln` com valor concreto

```go
func caseFmtBoxing(w io.Writer, p Point) {
    fmt.Fprintln(w, p)
}
```

A assinatura de `fmt.Fprintln(w io.Writer, a ...any)` exige cada argumento como `interface{}`. O `Point` concreto vira interface → box → heap.

**Output esperado:**
```
escape_analysis.go: p escapes to heap
escape_analysis.go: ... []interface{}{...} does not escape   // o slice variádico pode ficar na stack
```

**Benchmark:** `1-2 allocs/op` (o box do `Point`; `fmt` internamente pode alocar um `[]byte` de formatação).

> **Porque logging barato importa.** Este é o motivo de bibliotecas como `zerolog` e `zap` existirem: evitam o boxing generalizado do `fmt.Sprintf` via APIs tipadas. Em billing em produção, um `log.Printf("amount=%d", x)` em hot path é 2 allocs/call que vão parar no GC.

---

### Caso 7 — Stack frame acima do threshold

```go
func caseLargeStackFrame() byte {
    var frame BigFrame   // 64 KiB
    frame.Data[0] = 0xAB
    frame.Data[len(frame.Data)-1] = 0xCD
    return frame.Data[0] ^ frame.Data[len(frame.Data)-1]
}
```

Mesmo sem ponteiros fugindo, o compilador recusa frames acima de ~64 KB e aloca no heap.

**Output esperado:**
```
escape_analysis.go: moved to heap: frame
```

**Benchmark:** `1 allocs/op`, `65536 B/op` (próxima classe grande, ou large object se > 32 KiB).

> **Nota.** O threshold exato varia por versão (`MaxStackVarSize` em `cmd/compile/internal/ir`). Frames muito grandes também são ruins para growth da stack goroutine: é mais eficiente alocar explicitamente com `make([]T, N)` se você sabe que vai precisar de um buffer grande.

---

### Caso 8 — Envio de ponteiro por channel

```go
func caseSendToChannel(ch chan<- *Point) {
    p := &Point{X: 7, Y: 8}
    ch <- p
}
```

O receptor é potencialmente outra goroutine, em outra stack. O valor precisa estar em memória compartilhada.

**Output esperado:**
```
escape_analysis.go: &Point{...} escapes to heap
```

**Benchmark:** `1 allocs/op`, `16 B/op`.

> **Por que não passar Point por valor?** Envio por channel de struct por valor **copia o struct** para o buffer interno do channel — que é heap de qualquer forma. O custo de "alocação no heap vs cópia para buffer do channel" muda: o channel já paga pela memória. Medir sempre.

---

### Caso 9 — Goroutine capturando variável local

```go
func caseGoroutineCapture(done chan<- struct{}) {
    p := Point{X: 9, Y: 10}
    go func() {
        _ = p.X + p.Y
        done <- struct{}{}
    }()
}
```

A goroutine nova vive em outra stack, que pode ser re-escalonada para outra OS thread. Captura por referência → heap.

**Output esperado:**
```
escape_analysis.go: moved to heap: p
escape_analysis.go: func literal escapes to heap
```

**Benchmark:** `2+ allocs/op` (closure + `p` + `runtime.newproc` faz alocações internas para o `g`).

> **Padrão idiomático.** Passar a variável como parâmetro da goroutine (`go func(p Point) {...}(p)`) **copia por valor** e pode evitar o escape. Verifique com `-m`.

---

### Caso 10 — Retorno como interface

```go
func caseReturnAsInterface() stringer {
    return namedPoint{Name: "boxed", Pt: Point{X: 11, Y: 12}}
}
```

Variação do caso 3. Construtores `func New() io.Reader`, `func NewError() error` etc. geralmente custam 1 alloc pelo boxing.

**Output esperado:**
```
escape_analysis.go: namedPoint{...} escapes to heap
```

**Benchmark:** `1 allocs/op`, `32 B/op`.

> **Otimização clássica:** retornar `*structConcreta` em vez de `interfaceX` em APIs internas onde o tipo concreto é conhecido evita o boxing — ao custo de acoplar a API ao tipo. Em billing engines, a assinatura exata de hot paths é tratada como public interface e pensada por performance.

---

## Tabela resumo

| Caso | Função | Allocs esperadas | Por que escapa |
|---|---|---|---|
| 1 | `caseReturnPointer` | 1 × 16B | retorno de ponteiro para local |
| 2 | `caseStoreInGlobalAlloc` | 1 × 16B | store em global |
| 3 | `caseInterfaceBoxing` | 1 × 32B | boxing em interface |
| 4a | `caseClosureEscapes` | 1-2 | closure + captura retornadas |
| 4b | `caseClosureLocal` | **0** | closure confined → stack |
| 5 | `caseSliceGrowsUnknown(32)` | 3-4 | `append` crescendo + retorno |
| 6 | `caseFmtBoxing` | 1-2 | boxing em `...any` |
| 7 | `caseLargeStackFrame` | 1 × 64 KiB | frame acima do threshold |
| 8 | `caseSendToChannel` | 1 × 16B | cross-goroutine lifetime |
| 9 | `caseGoroutineCapture` | 2+ | goroutine + captura |
| 10 | `caseReturnAsInterface` | 1 × 32B | retorno em interface |
| — | `baselineNoEscape` | **0** | retorno por valor, fica em registradores |

> Números exatos dependem da versão do Go (1.24+) e do CPU; preencher com medidas reais após rodar os benchmarks.

---

## Resultados medidos

**Ambiente:** devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkCaseReturnPointer-24          10.13 ns/op    16 B/op    1 allocs/op
BenchmarkCaseStoreInGlobal-24          10.34 ns/op    16 B/op    1 allocs/op
BenchmarkCaseInterfaceBoxing-24        15.82 ns/op    32 B/op    1 allocs/op
BenchmarkCaseClosureEscapes-24         21.80 ns/op    24 B/op    2 allocs/op
BenchmarkCaseClosureLocal-24            0.50 ns/op     0 B/op    0 allocs/op   ← não escapa
BenchmarkCaseSliceGrowsUnknown-24     106.9  ns/op   480 B/op    4 allocs/op
BenchmarkCaseFmtBoxing-24             112.2  ns/op    16 B/op    1 allocs/op
BenchmarkCaseLargeStackFrame-24         0.44 ns/op     0 B/op    0 allocs/op   ← SURPRESA: ver nota
BenchmarkCaseSendToChannel-24          35.03 ns/op    16 B/op    1 allocs/op
BenchmarkCaseGoroutineCapture-24      229.8  ns/op    32 B/op    1 allocs/op
BenchmarkCaseReturnAsInterface-24      15.17 ns/op    32 B/op    1 allocs/op
BenchmarkBaselineNoEscape-24            0.54 ns/op     0 B/op    0 allocs/op   ← referência
```

### Leitura

**Custo observado de escapar vs não escapar:** 10-230 ns/op vs 0.4-0.5 ns/op — **diferença de 20-500× em hot paths**. Cada alocação paga: GC scan, contenção no mcache, write barrier, e pressão futura de coleta.

**Casos mais caros (em ordem):**

1. **CaseGoroutineCapture — 230 ns.** O mais caro. Capturar variável em goroutine faz o runtime alocar a goroutine (48 B), o closure contexto, e sincronizar via `WaitGroup` (CAS + futex potencial). Na prática: evite `go func(){ use(x) }()` em hot paths — passe `x` como argumento explícito.
2. **CaseFmtBoxing — 112 ns.** `fmt.*` com valores concretos → boxing em `interface{}`. Além do alloc, há reflection + type switch + formatação. Substituto idiomático: `strconv.AppendInt/AppendFloat`.
3. **CaseSliceGrowsUnknown — 107 ns.** `append` sem capacidade pré-alocada cresce em potências (4→8→16→32...). São **4 allocs/op**: cada `growslice` descarta o buffer antigo. Sempre que souber o tamanho final, `make([]T, 0, N)`.

**Casos silenciosos (perigosos):**

- **CaseInterfaceBoxing (15.8 ns)** e **CaseReturnAsInterface (15.2 ns)** — 1 alloc para embrulhar o valor concreto numa interface. Trocando `func() interface{}` por genérico `func[T any]() T` evita o boxing.
- **CaseReturnPointer (10.1 ns)** e **CaseStoreInGlobal (10.3 ns)** — os dois clássicos. Retornar `&local` ou armazenar em var global → heap obrigatório.

### A surpresa do `LargeStackFrame` (0.44 ns)

O agente que escreveu este teste previu que um `[1<<16]byte` (64 KiB) causaria escape por "large stack frame". **Não causou.** Duas explicações possíveis (ambas educativas):

1. **O threshold mudou.** Em Go 1.24, o "large stack frame" trigger está em [`cmd/compile/internal/ir/cfg.go`](https://github.com/golang/go/blob/master/src/cmd/compile/internal/ir/cfg.go) — tipicamente 128 KB, não 64 KB. Para ver o escape, teste com `[1<<17]byte` (128 KiB) ou maior.
2. **Dead code elimination.** O benchmark retorna `arr[0]` sem fazer nada com ele. O compilador pode ter otimizado `make-array → return byte[0]` para `return 0`. Adicione um `runtime.KeepAlive(arr)` ou uso que force materialização para provar.

Moral: **`-gcflags="-m"` é profecia; benchmarks são fato.** Meça sempre — o compilador Go melhora a cada versão e heurísticas mudam.

---

## `go vet` e detecção estática

- **`go vet`** não tem, nativamente, um check de "vet=allocescape" em todas as versões — a análise de escape é do compilador, exposta apenas via `-gcflags="-m"`. Tools externas como `golangci-lint` agregam checks de perf.
- **`fieldalignment`** (`golang.org/x/tools/go/analysis/passes/fieldalignment`) — não é sobre escape, mas reduz tamanho de struct e indiretamente pressão de alloc.
- **`go build -gcflags="-m=3"`** (alto nível) — decisões mais verbosas.
- **`gcflags="-d=ssa/opt/debug=1"`** — debug das otimizações de SSA que habilitam/desabilitam escape.

---

## Fluxo de investigação recomendado

1. Escrever o código.
2. `go build -gcflags="-m" ./... 2>&1 | tee escape.log` — ver decisões.
3. `go test -bench=. -benchmem -memprofile=mem.prof` — medir.
4. `go tool pprof -alloc_objects mem.prof` → `top` → `list <func>` — ver onde está o custo em linhas de código.
5. Se surpreendido, `-gcflags="-m -m"` para justificativa detalhada.
6. Se ainda surpreendido: olhar o SSA com `-gcflags="-S"` (assembly) ou usar `go-escape-analyzer`.

---

## Perguntas para reflexão

1. No caso 4, por que o compilador consegue provar "no escape" na variante local mas não na retornada? (dica: alcançabilidade pós-return)
2. No caso 8, se mudarmos `ch chan<- *Point` para `ch chan<- Point`, a alocação some? Por quê? (dica: buffer interno do channel)
3. No caso 9, `go func(p Point) {...}(p)` (p como parâmetro) muda o resultado? Por quê? (dica: cópia vs captura por referência)
4. Em uma função de billing que recebe `*Invoice` e retorna `error`, onde costuma nascer o alloc? (dica: o error é frequentemente boxing de um struct concreto)
5. `sync.Pool` "resolve" o problema de alocação recorrente. Quando ele **não** ajuda? (dica: overhead do Get/Put, evictions entre GCs, memory retention)
