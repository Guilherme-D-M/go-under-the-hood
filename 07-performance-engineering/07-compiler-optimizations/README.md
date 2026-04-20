# 07-07 — Otimizações do compilador Go

> "The compiler is smarter than you about microarchitecture. You are smarter than the compiler about intent." — paráfrase do que qualquer performance engineer experiente vai dizer.

O compilador Go (`cmd/compile`) não é um LLVM nem um Hotspot. Não auto-vetoriza agressivamente, não faz profile-guided loop unrolling, não especializa generics por tipo concreto no binário final (com exceções em 1.21+). **Mas** faz quatro otimizações essenciais, cada uma com efeito de **10–100%** no hot path, e saber lidar com elas — forçar, inspecionar, evitar matar — é o que separa o júnior do sênior em billing engines.

As quatro:

1. **Inlining** — corpo da função é "colado" no caller, eliminando `CALL`/`RET`.
2. **Bounds Check Elimination (BCE)** — acessos `a[i]` com `i` provadamente in-range não emitem check.
3. **Dead Code Elimination (DCE)** — código sem efeito observável é removido.
4. **Common Subexpression Elimination (CSE)** — expressão repetida é computada uma vez.

Este sub-experimento mede as duas primeiras (inlining e BCE), documenta as duas últimas, e mostra como **inspecionar** o que o compilador fez via `-gcflags=-m`, `-gcflags=-S`, `-gcflags=-d=ssa/check_bce/debug=1`.

---

## 1. Inlining

### 1.1. Como o compilador decide

Cada função é analisada no mid-stack inliner. O **orçamento** default é ~80 nós de SSA (Static Single Assignment) — uma métrica aproximada de complexidade sintática. Cada operação (add, load, call, if) conta alguns nós; chamadas de método via interface contam ~57 (praticamente todo o orçamento, por isso raramente inlinam).

**O que inibe inline:**

- Loops (`for`) — cada iteração é um bloco adicional; alguns loops simples ainda inlinam.
- `defer` em loop — bumps catastrófico no orçamento.
- `recover()` — desativa inline da função inteira.
- `go` statements — inline dentro do closure pode mas não é sempre feito.
- Funções variadic com número variável de args — geralmente não.
- Métodos via interface — em geral não (resolução dinâmica).
- `//go:noinline` — diretiva explícita que força OFF.

**O que favorece:**

- Corpo curto, único return.
- Helpers pequenos (1–5 linhas): praticamente sempre inlinam.
- Métodos com value receiver em struct pequena.

### 1.2. Inspecionando

```bash
go build -gcflags="-m" ./...                # decisões principais
go build -gcflags="-m=2" ./...              # decisões + razão de rejeição
go build -gcflags="-m -m" ./...             # equivalente
```

Saída típica:

```
./file.go:12:6: can inline square
./file.go:20:6: inlining call to square
./file.go:35:6: cannot inline processBatch: function too complex: cost 127 exceeds budget 80
./file.go:42:6: cannot inline handler: contains defer (in a loop)
```

### 1.3. Efeito na performance

O benefício do inline não é só "evitar o CALL" (que custa 1-2 ns). O benefício real é **habilitar outras otimizações**: quando o corpo está inlinado, o compilador vê tudo num único escopo e pode:

- Escape analysis mais precisa (vars que antes escapariam agora ficam na stack).
- BCE cross-procedure.
- CSE entre chamador e função chamada.
- Register allocation melhor (sem ABI boundary).

Por isso o overhead de **desativar** o inline (com `//go:noinline`) em função trivial pode ser **10–30%**, não os "2 ns do CALL". O ganho de um call direto inlinado vs o mesmo direto não-inlinado não é linear — depende do contexto do chamador.

### 1.4. Forçando com PGO

Desde Go 1.21, o compilador aceita um perfil de produção (`default.pgo`) e usa-o para **inlining dirigido**: funções que aparecem com > 0.1% do tempo no perfil são inlinadas mesmo acima do orçamento default. Ganho típico: 2–14% (Go team). Custo: operacional (coletar e versionar o profile).

---

## 2. Bounds Check Elimination (BCE)

### 2.1. O custo do bounds check

Todo acesso `a[i]` em Go compila para:

```
CMP  i, len(a)
JAE  panicIndex
MOV  [a+i*8], ...
```

O `CMP+JAE` custa ~0.5 ns se a CPU prediz (`JAE` quase nunca taken em código correto → predictor acerta). Se há 100 M acessos por segundo, é 50 ms de CPU só em checks — **5%** do wall clock.

### 2.2. Quando o compilador elimina

Padrões provados seguros:

```go
// 1. Loop canônico: i < len(a)
for i := 0; i < len(a); i++ {
    a[i] = ...      // provado: i sempre < len(a)
}

// 2. range
for i, v := range a { ... }  // range é seguro por construção

// 3. Indexação após check manual
if i < len(a) {
    _ = a[i]       // provado pelo if
}

// 4. Hint idiom: tocar a[len-1] primeiro
_ = a[len(a)-1]    // se passou do panic, len>=1
for i := 0; i < len(a); i++ {
    _ = a[i]       // BCE aplicada
}
```

### 2.3. Quando o compilador NÃO elimina

```go
// 1. Acesso com índice externo
func sum(a []int, idxs []int) int {
    var s int
    for _, i := range idxs {
        s += a[i]    // i não é provável < len(a) pelo compilador
    }
    return s
}

// 2. Aritmética complexa no índice
a[i*2+3]              // possível overflow; compilador geralmente conservador

// 3. Slice passado por parâmetro e depois re-indexado
func doubleTouch(a []int) {
    _ = a[10]
    _ = a[20]         // o compilador não sabe se len >=21
}
```

### 2.4. Inspecionando

```bash
go build -gcflags="-d=ssa/check_bce/debug=1" ./... 2>&1 | grep IsInBounds
```

Saída:

```
./file.go:42:8: Found IsInBounds     ← bounds check RESIDUAL (não eliminado)
./file.go:50:8: IsInBounds eliminated ← eliminado
```

Zero `Found IsInBounds` no hot path = loops limpos.

### 2.5. Hint pattern

```go
// ANTES: bounds check no a[i], a[j]
func dotProduct(a, b []float64) float64 {
    var s float64
    for i := 0; i < len(a); i++ {
        s += a[i] * b[i]  // b[i] tem bounds check (b pode ser mais curto que a)
    }
    return s
}

// DEPOIS: com hint
func dotProduct(a, b []float64) float64 {
    if len(a) > len(b) {
        a = a[:len(b)]    // ou retorne erro
    }
    _ = b[len(a)-1]       // prova: b[0..len(a)-1] todos válidos
    var s float64
    for i := 0; i < len(a); i++ {
        s += a[i] * b[i]  // BCE em AMBOS
    }
    return s
}
```

Ganho típico: 10–30% em loop apertado. Não é o dobro — é significante mas não transformador. Prefira refatorar para `range` ou aceitar o check quando o loop é raro.

---

## 3. Dead Code Elimination (DCE)

O compilador remove código cujos resultados não são observáveis. Em prática:

```go
const enableLegacy = false

func process(x int) {
    if enableLegacy {
        legacyPath(x)    // compilador remove: bloco inteiro é unreachable
    }
    modernPath(x)
}
```

DCE funciona sobre **const booleans** mas não sobre `var` (o compilador precisa ser conservador).

### 3.1. A armadilha em benchmarks

```go
func BenchmarkPure(b *testing.B) {
    for b.Loop() {
        compute(42)   // resultado descartado. Compilador PODE eliminar.
    }
}
```

Se `compute(42)` é inlinável e pura (sem side effect), o compilador prova que a chamada é "dead" e remove. Bench roda em ~0.3 ns. Você comemora, publicar como regressão fix, e é mentira.

**Fix canônico:** sink global.

```go
var sink int

func BenchmarkCorrect(b *testing.B) {
    for b.Loop() {
        sink = compute(42)   // resultado escapa do frame → preservado
    }
}
```

---

## 4. Common Subexpression Elimination (CSE)

```go
// ANTES do CSE (conceitual)
x := a + b
y := (a + b) * 2

// DEPOIS
t := a + b
x := t
y := t * 2
```

O compilador reconhece expressões idênticas sem efeito colateral e calcula uma vez. Útil em loops com aritmética repetida:

```go
for i := 0; i < n; i++ {
    a[i] = (x*x + y*y) + float64(i)   // x*x + y*y é CSE'd para fora do loop
}
```

**Limitação:** só funciona se nenhum dos operandos muda no caminho. Qualquer store que possa alias `x` ou `y` (via ponteiro indireto) bloqueia o CSE. Para floats, a ordem de ops pode mudar o resultado (precisão IEEE), então CSE é mais conservativo em floats que em ints.

Raramente precisa pensar explicitamente em CSE — o compilador é bom nisso.

---

## 5. Inspecionando o assembly gerado

Quando precisa saber **exatamente** o que saiu:

```bash
# Asm de um arquivo
go tool compile -S optimizations_test.go 2>/dev/null | less

# Do arquivo compilado:
go build -gcflags="-S" . 2>&1 | less

# Do pacote via test, filtrando função específica
go test -gcflags="-S" -bench=BenchmarkInlinable -run=^$ 2>&1 | grep -A 20 "square STEXT"
```

**O que procurar:**

- `CALL ...` ou `CALL runtime.foo` → função **não** foi inlinada.
- `panicIndex` ou `runtime.panicIndex` → **bounds check ativo** nessa linha.
- `runtime.mallocgc` ou `runtime.newobject` → **heap alloc** escondida.
- `runtime.writeBarrier` → ponteiro sendo gravado em heap (custo de GC).

**Padrão bom (hot loop de soma em int64):**

```
MOVQ    (AX)(CX*8), BX      ; load a[i]
ADDQ    BX, DX              ; sum += a[i]
INCQ    CX                  ; i++
CMPQ    CX, SI              ; i < len(a)?
JLT     loop                ; continua
```

5 instruções por iteração, sem `CALL`, sem `panicIndex`. É o "nirvana" do hot loop.

---

## 6. Diretivas do compilador

```go
//go:noinline                 // desativa inline
//go:nosplit                  // desativa stack check (runtime only)
//go:norace                   // ignora race detector nesta função
//go:linkname local remote    // linka símbolo de outro pacote (hack)
//go:nocheckptr               // desativa check ptr em operações unsafe
//go:noescape                 // declaração sem corpo; promete que ponteiros não escapam
```

Das seis, em código de aplicação você realmente usa **duas**: `//go:noinline` (em benchmarks, para forçar o custo real do CALL) e excepcionalmente `//go:linkname` (para acessar internals da stdlib em libs de observabilidade).

---

## 7. Rodando este experimento

```bash
cd 07-performance-engineering/07-compiler-optimizations

# Rodar benchmarks
go test -bench=. -benchmem -count=10 -benchtime=3s

# Ver decisões de inlining
go test -gcflags="-m" -run=^$ -bench=^$ 2>&1 | grep -E "inline|BOUNDS"

# Ver bounds checks remanescentes
go test -gcflags="-d=ssa/check_bce/debug=1" -run=^$ -bench=^$

# Assembly de uma função
go test -gcflags="-S" -run=^$ -bench=BenchmarkInlinable 2>&1 | less
```

---

## 8. Resultados medidos — surpresas importantes

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkInlinable-24                  0.73 ns/op    0 B/op    0 allocs/op
BenchmarkNoinline-24                   0.67 ns/op    0 B/op    0 allocs/op    ← IGUAIS!
BenchmarkBoundsCheck-24                868.8 ns/op   37 717 MB/s
BenchmarkBoundsCheckEliminated-24      868.2 ns/op   37 742 MB/s    ← IGUAIS!
```

### Leitura — contra-intuições do Go 1.24

**Nenhuma das otimizações "clássicas" aparece neste benchmark.** Por quê?

1. **Inline vs Noinline iguais (~0.7 ns):** o corpo do benchmark é tão trivial (`sink += square(x)`) que o compilador elimina o trabalho via DCE **em ambos os casos**. O `//go:noinline` preveniu o inline da função, mas a CPU moderna amortiza o CALL sobre múltiplas iterações — e se o trabalho dentro da função é 0, o caller "espera de graça". Para ver o custo real do CALL, precisaria trabalho útil não-dominado pelo memory system.

2. **BCE com/sem hint iguais (~869 ns):** o compilador Go 1.24 **já elimina o bounds check** em `for i := 0; i < len(a); i++` sem precisar da hint `_ = a[len(a)-1]`. A "dica" é redundante em padrões canônicos. A hint **só ajuda** em loops indexados de forma não-trivial (ex.: `a[f(i)]` onde `f(i)` não é monotonic).

3. **Como verificar que o BCE realmente ocorreu:**
   ```bash
   go build -gcflags="-d=ssa/check_bce/debug=1" ./... 2>&1 | grep check_bce
   # Nenhum "bounds check" → BCE eliminou.
   ```

**Moral:** benchmarks sintéticos mentem sobre otimizações de compilador. Para medir inlining real, use **pprof** em código de produção e compare `top` entre `//go:noinline` aplicado e não. Para BCE, use flag `-d=ssa/check_bce/debug=1` (verificação estática), não benchmark (o ganho é micro e amortizado em loops frios).

Isso **não invalida** as otimizações — apenas mostra que, em Go moderno, elas são agressivas o bastante para serem invisíveis em micro-benchmarks. **Elas estão ativas; você só não as vê pela lente errada.**

---

## 9. Armadilhas

1. **Over-optimization com `//go:noinline` em produção.** Nunca use. É só para benchmarks demonstrarem o custo real; em produção o inline é sempre desejável.
2. **`_ = a[len(a)-1]` em slice possivelmente vazio** → panic em runtime se `len(a)==0`. Proteja com `if len(a) == 0 { return 0 }` antes.
3. **DCE silencioso em benches de float.** `float64 + float64` **não é puro** para o compilador (NaN, ordem IEEE); isso ajuda no CSE mas também bloqueia DCE. Para `int`, DCE é agressivo. Use sink global **sempre**.
4. **BCE sumir após refactor.** Extrair um loop para função nova **pode** perder o contexto que o compilador usava para eliminar o check. Meça antes e depois; `-gcflags=-d=ssa/check_bce/debug=1` mostra a regressão.
5. **Inline budget com generics.** Generics (Go 1.18+) geram uma única instantiação runtime-typed por default; inline delas é **mais restrito** que funções typed. Hot paths generics podem ter custo surpresa — meça.

---

## 10. Perguntas para reflexão

1. Você adiciona logs `log.Debugf("iter=%d", i)` em um hot loop. Medidas caem 40%. Você esperava 5%. Por quê? (Dica: formatação cria interface boxing → escape → alloc; **e** `log.Debugf` não é elegível a inline.)
2. `//go:noinline` desabilita inline de **uma** função. O caller ainda é inlinável? (Dica: sim. A diretiva afeta apenas a função anotada.)
3. Como PGO afeta inline? Um benchmark microbench rodando com PGO vai medir a mesma coisa que sem? (Dica: não — PGO muda thresholds; mesmo sem hot callsite no bench, globais do binário diferem.)
4. Escape analysis e inline estão correlacionados: uma função inlinada **pode** ter suas allocs promovidas para stack. Dê um exemplo onde a decisão muda. (Dica: closure que retorna ponteiro para var local — inlinada pode ir para stack; não inlinada sempre escapa.)
5. Você vê `runtime.panicIndex` no assembly de um loop que "tinha certeza" era BCE. Diagnóstico: a função foi modificada em refactor para aceitar um índice externo. Como restaurar o BCE sem voltar o refactor?

---

## 11. Referências

- `cmd/compile/internal/inline/` — o inliner e seu orçamento.
- `cmd/compile/internal/ssa/prove.go` — o passe SSA que elimina bounds checks.
- `cmd/compile/internal/ssa/deadcode.go` — DCE.
- `cmd/compile/internal/ssa/cse.go` — CSE.
- `go.dev/doc/pgo` — Profile-Guided Optimization.
- David Chase, *Mid-stack inlining in the Go compiler* (GopherCon 2019).
- Dave Cheney, *Inlining optimisations in Go*.
- Felix Geisendörfer, *Go's escape analysis in practice*.
- `GODEBUG=inlfuncswithclosures=1` — fine-tuning de inline budget para closures.
