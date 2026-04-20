# 01-04 — SIMD e Auto-Vetorização

> **TL;DR: o compilador Go vetoriza pouquíssimo automaticamente.** Para performance SIMD real em hot paths, o padrão no ecossistema Go é escrever assembly à mão (`.s`) ou usar packages como `golang.org/x/sys/cpu` para detecção de features e delegação condicional.

---

## O que é SIMD

**SIMD** = *Single Instruction, Multiple Data*. Uma única instrução opera sobre um vetor de valores em paralelo, dentro de registradores largos:

| Extensão | Largura | Operações comuns |
|----------|---------|------------------|
| SSE2 (obrigatório em x86-64) | 128 bits | 4 × float32, 2 × float64, 16 × int8, etc. |
| AVX / AVX2 | 256 bits | 8 × float32, 4 × float64, 32 × int8 |
| AVX-512 | 512 bits | 16 × float32, 8 × float64, 64 × int8 |
| ARM NEON | 128 bits | 4 × float32, 2 × float64 |
| ARM SVE / SVE2 | 128-2048 bits (variável) | semelhante, escalável |

**Ganho teórico em hot loops bem encaixados:** até 8-16× com AVX2/AVX-512. Na prática: 2-6× tipicamente.

---

## Por que Go vetoriza pouco

O compilador Go prioriza:

- **Tempo de compilação baixo** — vetorização é análise custosa (dependência, alinhamento, aliasing).
- **Binários previsíveis** — mesmo código, mesmo assembly, em todas as máquinas. Sem cpu-dispatching automático.
- **Simplicidade do backend** — o backend SSA do Go não tem auto-vectorizer real (comparado a LLVM, GCC, ICC).

O compilador **emite** algumas instruções SIMD (movimentação de memória em `copy`, `memclr`, comparação de strings/slices), mas **não** auto-vetoriza loops aritméticos típicos que GCC/Clang vetorizam trivialmente.

### O que o compilador Go *faz* emitir:

- `runtime.memmove` — usa SSE/AVX internamente (via assembly em `runtime/memmove_amd64.s`).
- `bytes.Equal`, `bytes.Compare`, `strings.IndexByte` — assembly escrito à mão.
- `math/bits` — intrinsics mapeadas para `POPCNT`, `BMI2`, etc.
- `crypto/aes`, `crypto/sha256`, `crypto/*` — assembly AVX/AES-NI.
- `hash/crc32` — assembly com `PCLMULQDQ` e paralelo em múltiplos pipelines.

### O que o compilador Go **não** auto-vetoriza:

- `for i := range slice { dst[i] = a[i] + b[i] }` — loop aritmético trivial.
- Reduções (`sum += a[i]`, `max = max(max, a[i])`).
- Produto escalar, matrix multiply, DSP filters, etc.

Se você precisa disso, as opções são:

1. **Escrever assembly** em `.s` (trabalhoso, específico por arquitetura).
2. **Usar packages que fizeram isso** (`gonum/floats`, `klauspost/reedsolomon`, `minio/simdjson-go`).
3. **Aceitar escalar** se o hot path não for crítico.

---

## O experimento

Somamos elemento a elemento dois arrays de `float32`:

```go
for i := range c {
    c[i] = a[i] + b[i]
}
```

Em GCC com `-O2 -mavx2`, isso vira ~2 instruções AVX (load 8 floats, add 8 floats, store 8 floats) por iteração, processando 8 elementos de uma vez.

Em Go, o compilador emite código escalar: `MOVSS` (load 1), `ADDSS` (add 1), `MOVSS` (store 1) por iteração.

Comparamos:

1. **ScalarLoop** — código Go natural. O compilador emite escalar.
2. **Call to AssemblyVec** (opcional, se quisermos demonstrar) — função em `.s` usando AVX2.

Neste módulo ficamos na versão escalar + inspeção do assembly. A escrita de `.s` fica fora de escopo (o módulo 07 toca brevemente assembly escrito à mão para hot paths específicos).

## Observação empírica

**Ambiente:** devcontainer Linux · Go 1.24.5 · Intel Core i7-13700F.

```
BenchmarkVectorAdd-24      25.4 µs/op    ~10 GB/s
BenchmarkDotProduct-24     26.6 µs/op    ~10 GB/s
```

Inspecionando o assembly (`go test -gcflags="-S" ...`), o loop de `VectorAdd` contém:

```asm
ADDSS   (R9)(CX*4), X0    ; escalar: 1 float32 por vez
MOVSS   X0, (AX)(CX*4)
```

É `ADDSS` (*Add Scalar Single*), não `VADDPS` (*Add Packed Single* — 8 floats por vez em AVX2). O compilador **não vetorizou**. No caso específico deste experimento estamos limitados pela banda de memória do L2 (~12-15 GB/s em i7-13700F), então vetorizar nem ajudaria muito aqui — mas o mesmo loop com dados em L1 e aritmética mais pesada (ex.: `a*b + c*d`) deixaria de 2-4× de performance na mesa.

---

## Como rodar e inspecionar

```bash
# Rodar benchmark
make bench MOD=01-cpu-and-hardware/04-simd-and-vectorization

# Ver o assembly emitido (procure ADDSS vs ADDPS ou VADDPS)
go build -gcflags="-S" ./01-cpu-and-hardware/04-simd-and-vectorization 2>&1 | grep -A 5 "VectorAdd"

# Comparar com o que gonum/floats faz (tem assembly manual)
go doc -all gonum.org/v1/gonum/floats
```

---

## Quando vale escrever SIMD manual em Go

- Hot path **mensurado** com pprof como gargalo e na ordem de % relevante do tempo total.
- Operação **vetorizável** (sem depêndencias entre iterações, sem branches por iteração).
- Trabalho por iteração **pequeno** (senão o overhead de setup cancela o ganho).
- Dados **alinhados** ou com custo baixo de desalinhamento.

Exemplos no mundo real onde faz diferença:

- **Hashing / checksums** em pipelines de ingestão (ex.: cálculo de CRC para validação de transação).
- **Compressão / descompressão** (lz4, zstd nativo usam SIMD).
- **Serialização binária** massiva (ex.: decodificar milhões de protobuf/msgpack).
- **simdjson-like parsing** — JSON a 2-4 GB/s usando AVX2.

Para **billing engines**, geralmente o gargalo não é SIMD-shaped — é I/O, serialização, locking, alocação. Mas vale conhecer o teto.

---

## Referências

- [Go compiler optimizations wiki](https://github.com/golang/go/wiki/CompilerOptimizations)
- [Go runtime source: memmove, memclr](https://github.com/golang/go/tree/master/src/runtime)
- [simdjson-go](https://github.com/minio/simdjson-go) — parser JSON SIMD em Go
- [gonum.org/v1/gonum/floats](https://pkg.go.dev/gonum.org/v1/gonum/floats) — operações vetoriais com assembly manual
- *Scalar vs Vector: Go Compiler and the State of Auto-Vectorization* — posts de blog vários
