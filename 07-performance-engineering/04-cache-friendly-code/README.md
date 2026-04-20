# 07-04 — Cache-friendly code: AoS, SoA, e travessia de matriz

> "The memory wall hasn't moved in 20 years. CPUs got 1000× faster, DRAM got 3× faster. The gap you don't close with caches, you pay in stalls." — folclore de otimização que é quase literal.

Este sub-experimento mede **como a disposição dos dados na memória determina o throughput de código que, escrito de outro jeito, parece idêntico**. Três pares de benchmarks:

1. **AoS vs SoA**: mesma agregação (somar um campo numérico em N registros) sob dois layouts (array-of-structs vs struct-of-arrays).
2. **Row-major vs Column-major**: percorrer uma matriz 1024×1024 de `int64` por linha versus por coluna.
3. **Cache-line-aware struct**: demostrar que colocar campos relacionados no mesmo cache line paga dividendos. Oposto de false sharing (ver módulo 01-02).

Os ratios esperados são **5-20×** — não são "micro-otimizações". São **decisões de data design** que determinam se seu ledger processa 1 M registros/s ou 50 k/s.

---

## 1. Recap: a hierarquia de memória

Reproduzindo resumidamente do módulo 01 porque é o contexto obrigatório:

| Nível | Tamanho típico | Latência (ciclos) | Throughput |
|---|---|---|---|
| Registro | ~256 bytes (todos os GP + vectores) | 0 | pipeline-bound |
| L1d (dados) | 32–64 KiB por core | ~4 | 1 load/ciclo |
| L2 | 256 KiB – 1 MiB | ~12 | ~1 load/2 ciclos |
| L3 (LLC) | 4–64 MiB **compartilhada** | ~40 | ~1 load/6 ciclos |
| DRAM | GiB | **~200–300** | limitado por bus |

Unidade de transferência entre L1 e RAM: **cache line = 64 bytes**. Qualquer load de 8 bytes traz 64 bytes, estejam ou não "alinhados". Se o seu próximo load é nos 56 bytes seguintes daqueles 64, **é grátis** — já está no L1. Se é em outros 64 bytes a ≥ 4 KiB de distância, é cache miss.

**Consequência para design de dados:** a pergunta certa não é "quantos bytes ocupa?", é **"qual a densidade de trabalho útil por cache line carregada?"**.

---

## 2. AoS vs SoA

### 2.1. Array-of-Structs (AoS)

Layout natural para OOP. Um `[]Transaction` onde `Transaction` tem 10 campos:

```go
type Transaction struct {
    ID        uint64   // 8
    Amount    int64    // 8
    MerchantI uint32   // 4
    StatusCod uint32   // 4
    Timestamp int64    // 8
    Currency  [3]byte  // 3
    _         [5]byte  // pad
    FeePerc   float32  // 4
    _         [4]byte  // pad
    TaxID     uint64   // 8
    UserID    uint64   // 8
    CardHash  uint64   // 8
    // total alinhado: 72 bytes → arredondado para 80
}
```

Memória: `|T0|T1|T2|...|TN|`, contíguo. Cada `T` ocupa 80 bytes = **1.25 cache lines**.

**Caso ideal de AoS:** processar um registro por vez, tocando vários campos. Exemplo: `handleTransaction(tx Transaction)` que usa `tx.Amount`, `tx.MerchantID`, `tx.Status` — estão próximos; 1 load traz tudo.

**Caso pessimal de AoS:** iterar N registros e tocar **um único** campo (ex: `sum += tx[i].Amount`). Você paga 80 bytes de banda de memória por **8 bytes úteis**. **Eficiência: 10%.**

### 2.2. Struct-of-Arrays (SoA)

Transpõe o layout:

```go
type TransactionsSoA struct {
    IDs        []uint64
    Amounts    []int64
    MerchantID []uint32
    Status     []uint32
    Timestamp  []int64
    // ...
}
```

Memória: `|A0|A1|A2|...|AN|` num slice, `|M0|M1|M2|...|MN|` em outro, etc. Cada slice é **densamente empacotado**: iterar `Amounts` toca 8 bytes por registro; uma cache line de 64 bytes carrega **8 valores**.

**Eficiência em hot loop de uma métrica: 100%.** Banda de memória integralmente útil.

**Caso ideal de SoA:** analytics — somar, filtrar, agregar. Columnar storage (Parquet, Arrow) é exatamente SoA em disco.

**Caso pessimal de SoA:** quando você precisa processar "a transação inteira" e toca vários campos — agora cada campo é um slice diferente, você paga N cache misses por registro. AoS ganha aqui.

### 2.3. Regra de engajamento

- **Processamento "por registro"** (OLTP, APIs, serialização): AoS.
- **Processamento "por coluna"** (analytics, ETL, agregações): SoA.
- **Híbrido** (hot + cold fields): ver *hot/cold splitting* — coloque os campos mais acessados juntos, os raros em struct separado ou no fim.

Em billing na prática: o modelo de autorização é AoS (cada handler trata 1 transação de cada vez). O pipeline de ledger noturno (resolver milhões para computar total por merchant) é SoA, frequentemente implementado como DataFrames em memória ou ClickHouse em disco.

---

## 3. Row-major vs Column-major em matrizes

Go, como C, armazena slices 2D **row-major**: `m[i][j]` está em `m[i]` (slice, aponta para buffer contíguo) e `j` é o offset dentro desse slice. Matematicamente: `m[i][j]` está em endereço `base + i*width + j`.

Implicação: **iterar variando `j` no loop interno** (row-major traversal) acessa endereços contíguos → cada cache line traz 8 `int64`s.

```go
// ACCESS PATTERN AMIGÁVEL — row-major
for i := 0; i < rows; i++ {
    for j := 0; j < cols; j++ {
        sum += m[i][j]     // m[i][0], m[i][1], m[i][2]... contíguos
    }
}

// ACCESS PATTERN HOSTIL — column-major em matriz row-major
for j := 0; j < cols; j++ {
    for i := 0; i < rows; i++ {
        sum += m[i][j]     // m[0][j], m[1][j]... saltam rows*8 bytes
    }
}
```

Para uma matriz 1024×1024 de `int64`:
- Uma linha = 1024 × 8 = **8 KiB** (cabe em L1).
- A matriz inteira = **8 MiB** (não cabe em L1 nem L2; só parcialmente em L3).

**Row-major:** linhas são lidas sequencialmente → prefetcher reconhece o stride, pré-carrega próximas cache lines antes mesmo do load → **near-perfect** L1 hit rate. Aproximadamente **memória-bound no throughput de L1** (~50-100 GB/s em CPU moderna).

**Column-major em matriz row-major:** cada `m[i][j]` está a 8 KiB do anterior. A cada iteração do loop interno, cache miss novo. O prefetcher **não ajuda** — strides muito grandes derrotam ele. Você está efetivamente indo à DRAM a cada load. Throughput: dominado pela **latência** da memória, não pela banda. **5–30× mais lento** que row-major para a mesma matriz.

### 3.1. Por que tanto lamento

Este é o bug silencioso mais comum em código científico migrando de Fortran/MATLAB (column-major) para C/Go/Python numpy (row-major): você escreve "tranquilamente" uma multiplicação de matriz com loops `i, k, j` e toma 10× de pênalti por nunca ter pensado em qual índice está no loop interno.

**Fix defensivo:** sempre que escrever loops aninhados sobre matriz, **garanta que o índice interno é o `j`** (ou o equivalente que varia no dim mais "interno" do layout).

---

## 4. Alignment e padding

Struct em Go é alinhado ao **maior campo** por default. Campos são empacotados na ordem declarada — o compilador não reordena (diferente de Rust ou C++). Isso significa:

```go
type BadLayout struct {
    A bool   // 1 byte
    B int64  // 8 bytes → precisa de 7 bytes de pad antes
    C bool   // 1 byte
    D int64  // 8 bytes → mais 7 de pad
}
// Tamanho: 32 bytes
```

Reordenando:

```go
type GoodLayout struct {
    B int64  // 8
    D int64  // 8
    A bool   // 1
    C bool   // 1
    _ [6]byte // pad final para alinhar próximo struct em array
}
// Tamanho: 24 bytes (25% economia)
```

**Impacto real:** em `[]BadLayout` vs `[]GoodLayout`, você carrega 25% mais bytes por iteração com o primeiro. Para tipos hot como `Transaction`, isso é 20 vs 15 KiB por lote de 1000 registros — pode ser diferença entre caber ou não no L2.

### 4.1. Verificando com `go vet -fieldalignment`

```bash
go install golang.org/x/tools/go/analysis/passes/fieldalignment/cmd/fieldalignment@latest
fieldalignment -fix ./...
```

Reescreve structs para minimizar padding. **Caveat:** altera a ordem das tags, quebra APIs que dependem de ordem (raríssimo mas existe em reflection-based marshaling).

---

## 5. Os benchmarks

```bash
cd 07-performance-engineering/04-cache-friendly-code
go test -bench=. -benchmem -count=10 -benchtime=3s
```

Reportamos `B/op`, `allocs/op` e usamos `b.SetBytes()` para exibir throughput em GB/s — particularmente útil em benches de memória, onde **GB/s é a métrica certa**, não ns/op.

### 5.1. Leitura de GB/s

Para `int64` (8 bytes), uma matriz 1024×1024:

- Total de bytes processados por iteração: **8 MiB**.
- L1 hit sustentado dá ~50–100 GB/s.
- L3 hit dá ~20–30 GB/s.
- DRAM dá ~15–25 GB/s sustentado (bus teórico em DDR4 dual-channel ≈ 25 GB/s; DDR5 ≈ 50 GB/s).

**Seu número esperado:**

- `BenchmarkMatrixTraverseRowMajor` → 20–40 GB/s (L3/DRAM bound, mas ordenado).
- `BenchmarkMatrixTraverseColMajor` → 1–5 GB/s (latência-bound).

Ratio 10-30× é típico. Se você vir < 5×, a máquina tem prefetcher muito agressivo ou matriz pequena demais para o efeito se manifestar.

---

## 6. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkSumAmountsAoS-24              3.00 ms/op    2 794 MB/s    0 B/op    0 allocs/op
BenchmarkSumAmountsSoA-24              242  µs/op   34 734 MB/s    0 B/op    0 allocs/op   ← 12.4× mais rápido
BenchmarkMatrixTraverseRowMajor-24     257  µs/op   32 622 MB/s    0 B/op    0 allocs/op
BenchmarkMatrixTraverseColMajor-24    2.57 ms/op    3 262 MB/s    0 B/op    0 allocs/op   ← 10× mais lento
```

### Leitura — dois resultados dramáticos

1. **SoA 12.4× mais rápido que AoS.** O struct `Transaction` tem 80 B. Cache line de 64 B cabe **0.8 transações** por linha — ler o campo `Amount` (8 B) de 1 transação carrega 64 B de dados **inúteis** (outros campos). Em SoA (`Amounts []int64`), cada cache line tem **8 Amounts contíguos** → 10× menos cache misses por elemento útil. O ganho numérico (12.4×) casa com a razão teórica de "utilização da cache line".
2. **Row-major 10× mais rápido que col-major.** Matriz `[1024][1024]int64` em Go é row-major (linhas contíguas em memória). Iterar coluna-por-coluna salta 8 KB (1024 × 8B) a cada acesso → cada acesso é uma cache line nova → TLB miss + L3 miss por iteração.
3. **Ambas medições batem 32-35 GB/s de throughput no caso favorável** — isso é essencialmente a banda do L3 da CPU. Cache-friendly code significa literalmente **chegar na banda de pico** do hardware.

**Implicação para billing:** se seu serviço processa 1M transações/s agregando alguns campos por batch, o layout AoS natural (`[]Transaction`) pode estar deixando 10× de throughput na mesa. **Para operações em massa sobre poucos campos, considere SoA.** Em Go isso geralmente significa refatorar para `type TransactionBatch struct { Amounts []int64; Currencies []string; ... }` em vez de `[]Transaction`.

---

## 7. Armadilhas de medição

1. **Warm-up.** O primeiro run sempre paga cache frio. `b.Loop()` do Go 1.24 internamente descarta os primeiros warmup iterations mas confirme que os seus dados (o slice inteiro) passam pelo menos uma vez antes do run cronometrado. Em nosso caso, o `init()` já faz isso.
2. **Prefetcher agressivo.** CPUs modernas (Intel 11th gen+, AMD Zen3+) têm prefetcher por stream multi-way. Um stride constante fixo (mesmo que grande) pode ser parcialmente previsto. Use strides variáveis (via `perm[]`) se quiser demonstrar o pior caso real.
3. **Matriz pequena cabe no L1/L2.** Para 128×128 int64 = 128 KiB, cabe em L2 inteira; a penalidade de column-major é atenuada porque você paga L2-latency, não DRAM-latency. 1024×1024 = 8 MiB é escolhido deliberadamente para estourar o L3 típico (4–32 MiB) em workloads reais.
4. **Auto-vetorização.** Go 1.24 ainda **não** auto-vetoriza (SIMD) agressivamente. Um loop de sum em `int64` gera `ADD` escalares. Em C com `-O3` ou em Go com código `asm` manual, os números mudam significativamente — não é o que esta comparação demonstra.
5. **DCE.** A soma final **precisa** ir para um sink global; senão o compilador pode provar que o trabalho é inobservável e eliminar o loop.

---

## 8. Perguntas para reflexão

1. Em SoA, você tem 10 `[]T` separados de tamanho N. O GC vê **10** objetos (vs 1 slice em AoS). Como isso afeta o mark time do GC? Para N=10 M, vale a preocupação?
2. Row-major ganha 20× em nossa matriz 1024×1024. Reduza para 64×64 (32 KiB, cabe em L1 inteira). O ratio muda para quanto? (Dica: ~1×. O efeito desaparece dentro do L1.)
3. Padding em struct: você elimina 8 bytes de pad renomeando campos. A struct ficou 12% menor. Em um benchmark hot loop você vê 5% de ganho. Explique a razão do ganho ser < 12%. (Dica: cache lines são discretas; nem todo byte economizado vira miss economizado.)
4. `go vet -fieldalignment` sugere reordenar seus structs. Em um struct exportado da API pública com JSON tags, é seguro aplicar? (Dica: JSON usa nomes; ordem não muda. Mas `encoding/binary` sim.)
5. Você escreve um ETL que agrega por `merchantID`. Os dados chegam como `[]Transaction` (AoS). Você ganha mais convertendo para SoA em memória antes de agregar, ou lendo o campo direto da AoS? (Dica: depende do ratio entre custo de conversão e número de passes.)

---

## 9. Referências

- Ulrich Drepper, *What every programmer should know about memory* (2007) — Bíblia do assunto, ainda atual no essencial.
- `runtime/malloc.go` — size classes do alocador, alignment default.
- `cmd/compile/internal/types/size.go` — regras de alignment de struct do compilador Go.
- Agner Fog, *Optimizing C++* — capítulos de memory layout e cache.
- Denis Bakhvalov, *Performance Analysis and Tuning on Modern CPUs* — livre online, moderno.
- módulo [01-cpu-and-hardware/02-cache-lines](../../01-cpu-and-hardware/02-cache-lines/) — false sharing e padding em `sync/atomic` contexts.
- módulo [01-cpu-and-hardware/06-false-sharing](../../01-cpu-and-hardware/) — contrapartida em concorrência.
