# 01-01 — CPU Pipeline e Instruction-Level Parallelism (ILP)

> Por que `a += b; c += d` é quase tão rápido quanto `a += b`? Porque a CPU executa as duas operações **em paralelo**, mesmo em código aparentemente serial.

Este experimento mostra empiricamente o **ILP** — paralelismo de instruções — que CPUs modernas extraem de código escalar. Entender ILP é entender por que certas otimizações "óbvias" (menos código = mais rápido) **não** se traduzem em menos tempo.

---

## O que é ILP

Uma CPU moderna não executa uma instrução por ciclo. Ela tem:

- **Múltiplas portas de execução** (Intel Skylake: 4 ALU, 2 AGU, 2 load, 1 store, 2 FP, etc.) → até 4-8 micro-ops **despachadas** por ciclo.
- **Execução out-of-order** — instruções executam quando seus operandos ficam prontos, não na ordem escrita.
- **Reorder Buffer (ROB)** — 200-700 micro-ops "em voo" simultaneamente (Golden Cove: ~512, Zen 4: ~320).
- **Register renaming** — remove falsas dependências (WAR, WAW) usando pool de registradores físicos (~300 no Golden Cove).

O que **limita** o ILP:

- **Dependência de dados real (RAW — read-after-write):** se a instrução 2 precisa do resultado da instrução 1, ela espera.
- **Dependência de controle:** branch prediction errado → flush do pipeline.
- **Dependência de recurso:** duas instruções precisando da mesma porta.

---

## O experimento

Duas funções que fazem **a mesma quantidade de trabalho** mas com dependências diferentes.

```go
// Cadeia de dependência linear — cada iteração depende da anterior.
//
//   s = s + a[0]
//   s = s + a[1]  ← depende de s
//   s = s + a[2]  ← depende de s
//   ...
//
// A CPU não consegue executar iterações em paralelo.
func SumSerial(a []int64) int64 {
    var s int64
    for _, v := range a {
        s += v
    }
    return s
}

// Quatro acumuladores independentes — sem dependência entre ramos.
//
//   s0 += a[0]   s1 += a[1]   s2 += a[2]   s3 += a[3]
//   s0 += a[4]   s1 += a[5]   ...
//
// A CPU executa os 4 ramos em paralelo.
func SumILP4(a []int64) int64 {
    var s0, s1, s2, s3 int64
    i := 0
    for ; i+3 < len(a); i += 4 {
        s0 += a[i]
        s1 += a[i+1]
        s2 += a[i+2]
        s3 += a[i+3]
    }
    s := s0 + s1 + s2 + s3
    for ; i < len(a); i++ {
        s += a[i]
    }
    return s
}
```

Mesmo **número de somas**, mesma **quantidade de memória lida**. A diferença é só **como a CPU pode agendar**.

---

## Como rodar

```bash
make bench MOD=01-cpu-and-hardware/01-cpu-pipeline
```

## Resultados medidos

**Ambiente:** devcontainer Linux · Go 1.24.5 · Intel Core i7-13700F (24 threads).

**Small (16 KB, dentro do L1 — gargalo é a CPU):**

```
BenchmarkSmallSerial-24    408 ns/op    40.1 GB/s    (baseline)
BenchmarkSmallILP2-24      347 ns/op    47.2 GB/s    (1.17× mais rápido)
BenchmarkSmallILP4-24      320 ns/op    51.2 GB/s    (1.28× — ótimo)
BenchmarkSmallILP8-24      360 ns/op    45.5 GB/s    (saturou, piora levemente)
```

**Large (8 MB, dentro do L3 — gargalo é a banda de memória):**

```
BenchmarkLargeSerial-24    227 µs/op    36.9 GB/s
BenchmarkLargeILP2-24      199 µs/op    42.2 GB/s
BenchmarkLargeILP4-24      187 µs/op    44.7 GB/s    (1.21× — limitado)
BenchmarkLargeILP8-24      205 µs/op    41.0 GB/s
```

### Leitura

1. **ILP ajuda mais quando a CPU é o gargalo.** No caso small (tudo em L1), ILP4 é 1.29× mais rápido que o serial. No large, onde estamos batendo no teto de banda do L3 (~45 GB/s), o ganho cai para 1.17×.
2. **A aceleração satura.** 8 acumuladores não melhora sobre 4 — a CPU já estava extraindo ILP internamente (register renaming, out-of-order) do serial, e as portas de execução se tornam o limite.
3. **O serial já tem ~40 GB/s** (não 8 GB/s que seria "1 add por ciclo"). Isso é a CPU **out-of-order** trabalhando: mesmo uma cadeia de dependência se beneficia de loads em paralelo, prefetch e renaming. O escalar puro teórico seria muito pior — mas nunca vemos ele, porque CPUs modernas nunca são "puramente escalar".

> **Moral:** você ganha ILP de graça em muita coisa, mas não em tudo. Dependências de dados longas (redução serial, hash em cadeia, crypto sequencial) é onde escrever com múltiplos acumuladores desbloqueia performance que a CPU não conseguiu achar sozinha.

---

## Implicação para billing / alta escala

- **Hot loops agregando métricas** (somar valores, contar transações) — múltiplos acumuladores podem dobrar ou quadruplicar o throughput com **zero mudança de algoritmo**.
- **Serialização binária/CRC** — implementações state-of-the-art (ex.: Go `hash/crc32` em assembly) exploram ILP explicitamente com múltiplos pipelines paralelos.
- **SIMD + ILP juntos** — cada instrução SIMD já processa 4-16 elementos; se você ainda desdobrar o loop para manter múltiplas SIMDs em voo, ganha mais um fator.

---

## Referências

- Agner Fog — *The microarchitecture of Intel, AMD and VIA CPUs* ([agner.org](https://www.agner.org/optimize/))
- "A Case for Unified Pipelining" — Hennessy & Patterson, Cap. 3
- [uiCA — uops.info Code Analyzer](https://uica.uops.info/) — simula throughput de loops na microarquitetura
