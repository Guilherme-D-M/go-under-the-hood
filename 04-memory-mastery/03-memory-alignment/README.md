# 04-03 — Memory Alignment e Layout de Struct

> Dois structs com exatamente os mesmos campos podem diferir em **67% no tamanho em bytes** e em **40-60% no throughput de iteração**, por uma única razão: a ordem em que você declara os campos. Em um serviço que carrega dezenas de milhões de objetos por segundo em memória (carrinhos, transações, linhas de fatura), reordenar campos é grátis e rende mais que a maioria das otimizações de lógica.

Este experimento mede, em números reais, o custo da má declaração de struct — tanto em **bytes alocados** quanto em **ciclos gastos** percorrendo um slice do tipo.

---

## Como rodar

```bash
cd 04-memory-mastery/03-memory-alignment

# Layout de cada struct — offsets, sizes, alignof
go test -v -run=TestSizes

# Diferença em HeapAlloc para 1M de cada
go test -v -run=TestMemStatsDiff

# Custo de alocação e custo de iteração
go test -bench=. -benchmem -count=5
```

---

## Regra de ouro do alinhamento

Um tipo primitivo precisa estar em endereço múltiplo do seu tamanho (`int64` em múltiplo de 8, `int32` em múltiplo de 4, `int16` em múltiplo de 2). Isto é exigência arquitetural (ARMv8 estrito falha, x86-64 aceita desalinhado mas com penalidade). Para satisfazer, o compilador **insere bytes de padding** antes de campos que começariam desalinhados.

**Três padrões de padding:**

1. **Inter-field** — antes de um campo para alinhá-lo.
2. **Trailing** — depois do último campo, para que `[N]T` preserve o alinhamento do elemento seguinte.
3. **Entre arrays** — implícito no trailing acima.

**Único controle que o programador tem:** a **ordem** dos campos.

---

## Os dois layouts

Mesmos 3 `bool` e 2 `int64`. Ordem diferente.

### `BadLayout` — 40 bytes

```go
type BadLayout struct {
    B1   bool
    I64a int64
    B2   bool
    I64b int64
    B3   bool
}
```

| Offset | Campo | Tamanho | Padding | Motivo |
|---|---|---|---|---|
| 0 | `B1` | 1B | — | início |
| 1 | *(padding)* | — | 7B | alinhar `I64a` em múltiplo de 8 |
| 8 | `I64a` | 8B | — | |
| 16 | `B2` | 1B | — | |
| 17 | *(padding)* | — | 7B | alinhar `I64b` em múltiplo de 8 |
| 24 | `I64b` | 8B | — | |
| 32 | `B3` | 1B | — | |
| 33 | *(trailing)* | — | 7B | para que `[N]BadLayout` alinhe |
| **40** | | | **21B padding** | **= 52% de waste** |

### `GoodLayout` — 24 bytes

```go
type GoodLayout struct {
    I64a int64
    I64b int64
    B1   bool
    B2   bool
    B3   bool
}
```

| Offset | Campo | Tamanho | Padding | Motivo |
|---|---|---|---|---|
| 0 | `I64a` | 8B | — | |
| 8 | `I64b` | 8B | — | |
| 16 | `B1` | 1B | — | |
| 17 | `B2` | 1B | — | |
| 18 | `B3` | 1B | — | |
| 19 | *(trailing)* | — | 5B | para `[N]GoodLayout` alinhar |
| **24** | | | **5B padding** | **= 21% de waste** |

**Economia:** `(40 - 24) / 40 = 40% menos memória` por struct — sem mudar um único campo.

---

## Impacto mensurável

### (1) Alocação

Alocar 1M de cada:

- `BadLayout × 1M`  ≈ **40 MB** (ou mais, pela próxima classe do alocador)
- `GoodLayout × 1M` ≈ **24 MB**

Isso afeta:
- **GC work**: menos bytes vivos = scan mais rápido.
- **Working set**: cabe mais em L3 / RAM sem swap.
- **Classe de tamanho**: `sizeof(Bad)=40` → classe 48B (waste adicional 20%); `sizeof(Good)=24` → classe 24B (match exato).

### (2) Iteração (cache density)

Uma cache line de 64B cabe:
- **BadLayout**: 1.6 structs por linha (40B cada) — na prática **1** útil por linha (não split)
- **GoodLayout**: 2.6 structs por linha (24B cada) — na prática **2** úteis por linha

Somar `I64a` de cada elemento num slice de 1M:
- **BadLayout**: ~1M cache lines tocadas
- **GoodLayout**: ~500k cache lines tocadas

A diferença não vem de computação — vem de quantas vezes a CPU espera a próxima linha de cache chegar.

---

## Resultados medidos

**Ambiente:** devcontainer Linux · Go 1.24.5 · i7-13700F.

```
=== TestSizes ===
BadLayout  size=40 align=8
GoodLayout size=24 align=8
→ redução de 40% no tamanho por struct (16 B economizados)

=== Benchmarks (devcontainer Linux · Go 1.24.5 · i7-13700F) ===
BenchmarkAllocBad-24        3 785 088 ns/op   41 943 104 B/op   1 allocs/op
BenchmarkAllocGood-24       2 127 860 ns/op   25 165 828 B/op   1 allocs/op
→ GoodLayout: 1.78× mais rápido para alocar, 40% menos memória

BenchmarkCacheSumBad-24     1 964 126 ns/op   21.4 GB/s
BenchmarkCacheSumGood-24    1 041 088 ns/op   24.2 GB/s
→ GoodLayout: 1.89× mais rápido para iterar (melhor localidade em cache)
```

### Leitura

**Dois ganhos simultâneos, pelo mesmo motivo (menos bytes):**

1. **Alocação 1.78× mais rápida** — o alocador Go trabalha com size classes. 40 B cai em size class 48 (uma categoria diferente de 24 B, que cai em 24). Slices `[]BadLayout` de 1M elementos custam **42 MB** vs **25 MB** — mais trabalho no `mheap`, mais páginas tocadas, mais TLB pressure.
2. **Iteração 1.89× mais rápida** — ao somar um campo `int64` atravessando a slice, cada `BadLayout` ocupa uma cache line parcial (40 B + 24 B de padding na próxima = 64 B pra 1 elemento). `GoodLayout` encaixa **~2.7 structs por cache line de 64 B**. Menos cache lines carregadas = menos miss rate.

**Moral pragmática:** reordenar campos é o refactor de performance mais **absurdamente barato** que existe em Go. Zero risco semântico (campos nomeados, sem impacto na API), ganho palpável em structs alocados em volume. Use `fieldalignment -fix ./...` em code review antes de qualquer struct ir para hot path.

---

## Como detectar automaticamente

```bash
# Install
go install golang.org/x/tools/go/analysis/passes/fieldalignment/cmd/fieldalignment@latest

# Rodar
fieldalignment ./...

# Output típico:
# struct of size 40 could be 24
```

Com `-fix`, a ferramenta reordena campos automaticamente. Usar em CI para structs críticos evita regressão.

**Atenção:** reordenar afeta binary serialization baseada em offset (raro, mas acontece — `unsafe`, encoding customizado, cgo). Para a imensa maioria dos structs aplicacionais, reordenar é seguro.

---

## Quando o layout *não* importa

- Struct alocado **1× por processo** (config, singleton): custo ~0.
- Struct com 1 ou 2 campos grandes (>=8B) e nenhum pequeno: padding é zero.
- Struct comunicando com FFI/C: layout é **ditado pela ABI externa**, não toca.
- `atomic.*` fields: podem **requerer** padding específico contra false sharing — que é o **inverso** do que este experimento minimiza.

---

## Relação com os outros módulos

- **[01-cpu-and-hardware/02-cache-lines](../../01-cpu-and-hardware/02-cache-lines/)** — por que a densidade no cache line importa (sequential vs random access).
- **[04-memory-mastery/02-escape-analysis](../02-escape-analysis/)** — escape + struct gordo = alloc gorda. Combinar.
- **[05-garbage-collector](../../05-garbage-collector/)** — structs menores aliviam o scan do GC.

---

## Perguntas para reflexão

1. Por que `bool` ocupa 1 byte em Go quando logicamente precisa só de 1 bit? O compilador Go poderia fazer bit-packing?
2. `unsafe.Alignof(T)` retorna o alinhamento **natural** do tipo. Como isso interage com a ABI do sistema operacional em chamadas via cgo?
3. Se um struct tem 1 campo `sync.Mutex` (8B) e 8 campos `bool`, qual o layout ideal? (dica: não mexer na `Mutex`, os booleans podem todos caber antes ou depois)
4. Em que situação **aumentar** o tamanho do struct (com padding manual) é desejável? (dica: false sharing em campos atômicos acessados por cores diferentes)
5. O Go poderia reordenar campos automaticamente pelo compilador? Por que não o faz? (dica: ABI estável, `unsafe.Offsetof`, `encoding/binary`)
