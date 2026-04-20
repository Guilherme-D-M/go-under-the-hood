# 01-02 — Cache Lines, Acesso Sequencial e False Sharing

Três experimentos que tornam o hardware **mensurável**:

1. **Acesso sequencial vs aleatório** em arrays grandes — prova que a latência não é só "buscar da RAM", é "quão bem o prefetcher consegue antecipar o próximo acesso".
2. **Stride crescente** — mostra o degrau exato de performance quando ultrapassamos o tamanho da cache line (64B).
3. **False sharing** — duas goroutines, contadores independentes, mas na mesma cache line → performance desaba.

---

## Como rodar

```bash
# Da raiz do repo
make bench MOD=01-cpu-and-hardware/02-cache-lines

# Ou diretamente
cd 01-cpu-and-hardware/02-cache-lines
go test -bench=. -benchmem -count=5 -cpu=1,2,4,8
```

---

## Resultados medidos

**Ambiente:** devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · Intel Core i7-13700F (24 threads, L1d 48KB, L2 2MB, L3 30MB).

```
BenchmarkSequentialAccess_L1-24         820 ns/op   40.0 GB/s
BenchmarkSequentialAccess_L3-24     242 µs/op       34.7 GB/s
BenchmarkSequentialAccess_RAM-24    7.92 ms/op      17.0 GB/s

BenchmarkRandomAccess_L1-24             846 ns/op   38.7 GB/s     (quase igual sequencial — tudo em L1)
BenchmarkRandomAccess_L2-24          10.3 µs/op     25.4 GB/s
BenchmarkRandomAccess_L3-24          1.49 ms/op      5.6 GB/s     (6× mais lento que sequencial)
BenchmarkRandomAccess_RAM-24          133 ms/op      1.0 GB/s     (17× mais lento — latência de RAM crua)

BenchmarkStride_1-24                 2.22 ms/op                   (8M elementos, 0.27 ns/elem)
BenchmarkStride_8-24                  287 µs/op                   (1 elem por cache line, 0.27 ns/elem)
BenchmarkStride_64-24                57.7 µs/op                   (0.44 ns/elem)
BenchmarkStride_4096-24              1.33 µs/op                   (0.65 ns/elem — TLB miss domina)

BenchmarkFalseSharing-24              155 ms/op                   (2 goroutines, mesma cache line)
BenchmarkNoFalseSharing-24           36.2 ms/op                   (padding — 4.3× mais rápido)
```

### O que os números dizem

1. **Sequencial em RAM entrega 17 GB/s**; random entrega **1 GB/s**. A diferença **~17×** não é "CPU mais rápida", é o **prefetcher de hardware** trabalhando. Perder localidade é perder ~94% da banda.
2. **L1 → RAM random**: a latência por elemento vai de ~1ns (L1) a ~80ns (RAM) — **~80× por acesso**.
3. **Stride 4096 (32KB)** = 0.65 ns/elemento vs 0.27 ns/elemento em stride 8. Cada acesso cruza uma página (4KB) e provoca TLB miss. Mesmo que o dado esteja em cache, o custo de tradução de endereço domina.
4. **False sharing**: duas goroutines rodando em cores diferentes, incrementando contadores independentes, **4.3× mais lentas** quando os contadores caem na mesma cache line. Isso é o protocolo MESI matando o seu paralelismo silenciosamente.

Esse é o "fato de hardware" que motiva praticamente toda otimização de baixo nível em Go: GC, escape analysis, `sync.Pool`, layout de struct — tudo é, em última análise, luta pela cache.

> Nota: os mesmos benchmarks rodados nativamente em Windows no mesmo hardware produzem números muito próximos (L1/L2/L3 ~±5%, false sharing 4.1×). Este experimento **não** é sensível ao SO — o hardware domina.

---

## Perguntas para reflexão

1. Por que `BenchmarkSequentialAccess` é mais rápido que `BenchmarkRandomAccess_Small` mesmo ambos cabendo em L1? (dica: prefetcher de hardware)
2. Se eu aumentar o array além de L3, a diferença sequential vs random diminui ou aumenta? Por quê?
3. No false sharing, se eu rodar com `GOMAXPROCS=1`, o que acontece? Por quê?
4. Em `structs` do seu código em produção, como detectar se há false sharing sem medir?
