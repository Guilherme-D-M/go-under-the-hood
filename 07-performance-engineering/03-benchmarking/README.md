# 07-03 — Benchmarking rigoroso

> Benchmark é literatura científica em miniatura. Se seu bench não pode ser revisado por um par e reproduzido, é folclore.

Este sub-experimento contém cinco benchmarks emparelhados que cobrem os erros mais comuns em Go: crescimento de slice sem prealoc, concatenação de string com `+=`, reuso de `bytes.Buffer`. Os números serão dramáticos (10-100× entre versões); o **objetivo pedagógico** é que você, ao olhar para o `benchstat`, saiba traduzir `ns/op` e `allocs/op` em impacto de produção.

---

## 1. Como rodar

```bash
cd 07-performance-engineering/03-benchmarking

# Rodar todos, 10 runs, 3s cada — padrão que serve bem
go test -bench=. -benchmem -count=10 -benchtime=3s

# Gerar arquivos para comparação posterior
go test -bench=. -benchmem -count=10 -benchtime=3s > baseline.txt

# Mudança no código → novo arquivo
go test -bench=. -benchmem -count=10 -benchtime=3s > tuned.txt

# Comparação estatística
benchstat baseline.txt tuned.txt
```

### Por que `-count=10` e `-benchtime=3s`

- **`-count=1`** (default implícito) → *um único run*. Qualquer diferença <10% entre runs está dentro do ruído térmico + scheduler + cache da máquina. Não permite teste estatístico.
- **`-count=10`** → 10 amostras. `benchstat` calcula média, desvio e Welch's t-test. Você vê um *p-value* e um marcador `~` quando a diferença não é estatisticamente significante.
- **`-benchtime=1s`** (default) → o framework escolhe `b.N` para durar ~1s. Benchmarks de 5 ns/op executam 200M iterações; o timer do Go tem resolução ~20 ns e o efeito do `ns/op` fica confiável. Para benchmarks **longos por iteração** (ex: `json.Marshal` de 10 KB = ~30 μs/op), 1s = ~33k iterações — mais que suficiente. Para iterações **muito curtas e sensíveis a cache**, `-benchtime=3s` ou `5s` reduz variância.

### Fixar CPU para reduzir ruído (Linux)

```bash
# Antes de rodar, pin no core 0 (evita migração entre cores, e
# evita NUMA cross-socket se a máquina for dual-socket)
taskset -c 0 go test -bench=. -benchmem -count=10

# Desligar CPU frequency scaling (governor "performance")
sudo cpupower frequency-set -g performance

# Desligar hyperthread vizinho (se fizer diferença — em geral não)
echo 0 | sudo tee /sys/devices/system/cpu/cpu1/online
```

No devcontainer deste repo, o governor já é "performance" no container rodando no WSL2. `taskset` funciona no Linux nativo e é o hábito para tirar variabilidade extra.

---

## 2. Fontes de variabilidade — o que vai sujar seu número

| Fonte | Impacto típico | Mitigação |
|-------|---------------|-----------|
| CPU frequency scaling | 15-40% | Governor `performance`; desabilita turbo |
| Turbo boost | Degrau após ~30s | `echo 1 > /sys/.../intel_pstate/no_turbo` |
| ASLR (randomização de layout) | ~1-5% run-a-run | Negligível com `-count=10` |
| NUMA cross-socket | 20-50% em duas dies | `taskset` ou `numactl --cpunodebind` |
| Hyperthread vizinho ocupado | 10-30% | Pin em core dedicado ou reboot com HT off |
| GC do próprio benchmark | Pausas ~100μs a ms | Benchmark curto o suficiente; `GOGC=off` se isolar dos allocs |
| Thermal throttle | Degrau após minutos | `-count` baixo por execução; intervalos |
| Browser/chat em background | 2-5% aleatório | Fechar aplicações; máquina dedicada |

Em produção, a realidade tem **todas** essas variabilidades — seu microbench não vai refletir 1:1. Mas os **ratios** (10×, 100×) se preservam.

---

## 3. Os benchmarks desta subpasta

### 3.1. Slice append: grow vs prealloc

```go
func BenchmarkSliceAppendGrow(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        var s []int
        for i := 0; i < sliceTargetLen; i++ {
            s = append(s, i)
        }
        sinkIntSlice = s
    }
}

func BenchmarkSliceAppendPrealloc(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        s := make([]int, 0, sliceTargetLen)
        for i := 0; i < sliceTargetLen; i++ {
            s = append(s, i)
        }
        sinkIntSlice = s
    }
}
```

**O que se ganha:**

- Sem prealloc: cap cresce em potências de 2 (approx). Para `sliceTargetLen = 1000`: 1→2→4→8→16→32→64→128→256→512→1024 → **10 allocs** e 9 `memcpy`s.
- Com prealloc: **1 alloc**, 0 memcpy.

**Números esperados (devcontainer, Go 1.24):**

```
BenchmarkSliceAppendGrow-N          ~2000-5000 ns/op    ~9-11 allocs/op    ~16000 B/op
BenchmarkSliceAppendPrealloc-N      ~500-1500  ns/op    1 allocs/op        ~8000 B/op
```

Razão típica: 3-10× mais rápido, 10× menos allocs. **Em billing:** cada handler que constrói um slice de tamanho previsível está jogando 3-10× de latência fora.

### 3.2. String concat: `+=` vs `strings.Builder`

```go
func BenchmarkStringConcatOperator(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        var s string
        for i := 0; i < stringConcatIters; i++ {
            s += "abc"
        }
        sinkString = s
    }
}

func BenchmarkStringsBuilder(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        var bld strings.Builder
        bld.Grow(stringConcatIters * 3) // pré-aloca se soubermos o tamanho final
        for i := 0; i < stringConcatIters; i++ {
            bld.WriteString("abc")
        }
        sinkString = bld.String()
    }
}
```

**Por que `+=` é desastre em loop:**

Strings em Go são **imutáveis**. Cada `s += "abc"` aloca um novo buffer de `len(s)+3`, copia os bytes antigos, copia "abc", e descarta o antigo. É **O(N²)** em bytes alocados.

Para `stringConcatIters = 1000`:

- `+=`: ~500k bytes alocados, ~1000 allocs.
- `strings.Builder` com `Grow`: 1 alloc, ~3000 bytes.

**Números esperados:**

```
BenchmarkStringConcatOperator-N     ~200_000-500_000 ns/op   ~1000 allocs/op   ~500000 B/op
BenchmarkStringsBuilder-N           ~1000-3000       ns/op   1 allocs/op       ~3000 B/op
```

Razão típica: **100-500×** mais rápido. É a otimização com o maior ROI do livro.

### 3.3. Reuso de `bytes.Buffer`

```go
func BenchmarkBytesBufferReuse(b *testing.B) {
    b.ReportAllocs()
    var buf bytes.Buffer
    for b.Loop() {
        buf.Reset()
        for i := 0; i < bufWrites; i++ {
            buf.WriteString("hello-world ")
        }
        sinkBytes = buf.Bytes()
    }
}

func BenchmarkBytesBufferFresh(b *testing.B) {
    b.ReportAllocs()
    for b.Loop() {
        var buf bytes.Buffer
        for i := 0; i < bufWrites; i++ {
            buf.WriteString("hello-world ")
        }
        sinkBytes = buf.Bytes()
    }
}
```

O **`Reset()`** não libera o backing array — apenas zera o cursor interno. Um `Buffer` reutilizado converge para o tamanho máximo já visto e nunca mais aloca.

Um `bytes.Buffer` novo por iteração passa pelo growth em potências de 2 toda vez. É `O(n log n)` em allocs por iteração (cada growth é uma alloc).

**Números esperados:**

```
BenchmarkBytesBufferReuse-N         ~300-800   ns/op   0-1 allocs/op     ~0 B/op (amortizado)
BenchmarkBytesBufferFresh-N         ~2000-5000 ns/op   4-7 allocs/op     ~4000 B/op
```

Razão: **5-15×**. O mesmo vai valer para `bytes.Buffer` dentro de handlers HTTP que serializam response — é por isso que todo framework sério faz pooling de buffers.

---

## 4. Armadilhas clássicas que este pacote ilustra

### 4.1. Compilador elimina o corpo

```go
func BenchmarkBadBench(b *testing.B) {
    for b.Loop() {
        compute(10)  // resultado descartado → pode ser DCE
    }
}
```

Se `compute` for inlinável e o compilador provar que o resultado não é observado, a chamada some. O bench roda em ~0.3 ns/op, você comemora, e é mentira.

**Fix:** guarde em um `sink` global (como todos os benches desta pasta fazem).

```go
var sink int

func BenchmarkGoodBench(b *testing.B) {
    for b.Loop() {
        sink = compute(10)  // escape para global → compilador preserva
    }
}
```

### 4.2. Setup dentro da medida

```go
func BenchmarkBuggy(b *testing.B) {
    for b.Loop() {
        data := generateLargeInput() // inclui isso na medida → ruído
        process(data)
    }
}

// correto:
func BenchmarkCorrect(b *testing.B) {
    data := generateLargeInput()
    b.ResetTimer()                    // zera tempo, incluindo alocs, pós-setup
    for b.Loop() {
        process(data)
    }
}
```

`b.ResetTimer()` é essencial quando o setup é significativo. Alternativa mais robusta: `b.Loop()` tem a propriedade especial de **não** contar alocações fora do loop quando o setup é feito antes do primeiro `b.Loop()` — mas vale fazer explícito.

### 4.3. Trabalho variável por iteração

```go
func BenchmarkVariable(b *testing.B) {
    for i := 0; b.Loop(); i++ {
        process(i)  // cost cresce com i?
    }
}
```

Se `process` tem custo dependente de `i`, a média mistura diferentes complexidades. Fixe a entrada, ou use `b.Run("n=10", ...)` + `b.Run("n=1000", ...)` com subtests.

### 4.4. Cache frio vs cache quente

Rodando o mesmo bench 1000×, os dados ficam em L1. Em produção, cada chamada vem com cache frio. Não há fix universal — é uma **limitação** de microbenchmarks. Mitigação: teste também com entradas grandes o suficiente para não caber em L1 (>32 KiB para L1d típica, >256 KiB para L2).

---

## 5. Lendo a saída do `benchstat`

```
$ benchstat baseline.txt tuned.txt
goos: linux
goarch: amd64

name                   old time/op    new time/op    delta
SliceAppendGrow-24       3.42µs ± 3%    0.89µs ± 2%   -73.98%  (p=0.000 n=10+10)
StringConcatOperator-24  412µs  ± 4%   2.1µs  ± 1%    -99.49%  (p=0.000 n=10+10)

name                   old alloc/op   new alloc/op   delta
SliceAppendGrow-24       16.0kB ± 0%    8.19kB ± 0%   -48.80%  (p=0.000 n=10+10)
```

Colunas:

- `old time/op`, `new time/op`: média ± coeficiente de variação em %. Queremos CoV pequeno (<5%); se é 15%, rode de novo com `-count=20`.
- `delta`: diferença percentual.
- `(p=0.000 n=10+10)`: p-value do t-test e número de amostras de cada lado.

**Regras de leitura:**

- `p=0.000` e |delta|>5% → diferença real, publicar.
- `p=0.000` e |delta|<1% → real mas micro — valer depende do contexto.
- `p=0.31` → ruído, *não publicar* como melhoria.
- Se `~` aparece (em vez de p-value) → insignificante estatisticamente.

---

## 6. Gerando profile a partir do benchmark

```bash
# CPU profile do bench vencedor
go test -bench=BenchmarkSliceAppendGrow -benchtime=10s -cpuprofile=cpu.prof
go tool pprof cpu.prof
(pprof) top
(pprof) list BenchmarkSliceAppendGrow

# Heap profile
go test -bench=BenchmarkSliceAppendGrow -benchtime=10s -memprofile=mem.prof
go tool pprof -alloc_objects mem.prof

# Escape analysis — confirme que o slice do prealloc NÃO escapa se esperado
go test -gcflags="-m" -bench=none 2>&1 | grep -E "escape|moved"
```

Profile a partir de bench é a melhor forma de estudar código isolado — sem ruído de servidor.

---

## 7. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkSliceAppendGrow-24            3172 ns/op   25208 B/op    12 allocs/op
BenchmarkSliceAppendPrealloc-24        1142 ns/op    8192 B/op     1 allocs/op   ← 2.8× mais rápido, 12× menos allocs
BenchmarkStringConcatOperator-24     205546 ns/op 1602950 B/op   999 allocs/op
BenchmarkStringsBuilder-24             2496 ns/op    3072 B/op     1 allocs/op   ← 82× mais rápido, 999× menos allocs
BenchmarkStringsBuilderNoGrow-24       3564 ns/op    8440 B/op    11 allocs/op   (sem Grow: 1.4× pior)
BenchmarkBytesBufferReuse-24            498 ns/op       0 B/op     0 allocs/op
BenchmarkBytesBufferFresh-24           1600 ns/op    8128 B/op     7 allocs/op   ← 3.2× mais rápido com reuso
```

### Leitura

1. **StringsBuilder vs `+=`: 82×.** Concatenação 1000× com `+=` produz **999 strings intermediárias** (cada iteração aloca uma nova string por imutabilidade). O Builder usa buffer interno que cresce geometricamente, amortizando para **1 alloc**.
2. **Slice prealloc: 2.8× gain, 12× fewer allocs.** `append` sem capacity conhecida dobra o buffer a cada estouro (growslice). Em 1000 appends são ~12 growths. Com `make([]int, 0, 1000)`: zero crescimentos.
3. **Buffer reuse: 3.2× gain, zero allocs amortizadas.** Após warmup (onde o buffer cresce até o tamanho típico), iterações seguintes só fazem `Reset()` (bump pointer). Em hot path de serialização, essa é a diferença entre pagar GC ou não.
4. **StringsBuilder sem Grow (3564 ns)** perde para o com Grow (2496 ns) por 43%. Se você sabe o tamanho aproximado, `.Grow(n)` antes dos Write elimina os 11 growths intermediários.

**Moral:** o `benchmem` é o oráculo. Cada `allocs/op > 0` em hot path é um candidato a otimização — e o ganho absoluto é tipicamente na ordem de grandeza que importa (não 5%, mas 3-100×).

---

## 8. Perguntas para reflexão

1. `benchstat` reporta `+2%` com `p=0.002`. Publicar como regressão? (Dica: significância estatística ≠ significância prática.)
2. Um bench roda em 3.5 ns/op mas o `-count=10` mostra CoV de 18%. Como você reduz ruído sem mentir sobre o resultado?
3. `strings.Builder` com `.Grow(n)` antecipado: quando o `.Grow` é contraproducente? (Dica: `n` superestimado reserva memória demais.)
4. `bytes.Buffer` reutilizado cresce para 10 MiB em um pico, depois só é usado para mensagens de 1 KiB. O que acontece? (Dica: o backing array nunca encolhe; é memória retida.)
5. Você mede um handler com `-count=10`, cada run 3s, total 30s. Em produção o handler roda 8 horas. Seu número é representativo? (Dica: cache quente + pressão GC acumulada + thermal.)

---

## 9. Referências

- `testing/benchmark.go` — implementação de `B`, `b.Loop`, `b.ReportAllocs`.
- `golang.org/x/perf/cmd/benchstat` — comparação estatística.
- Dave Cheney, *Writing benchmarks in Go* — guia canônico.
- *How to write benchmarks in Go* — go.dev/blog (Jordan Brown).
- Brendan Gregg, *Systems Performance* — cap. de métodos para experimentos controlados.
