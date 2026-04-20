# Módulo 01 — CPU e Hardware

> Todo programa Go, no final, é uma sequência de instruções x86/ARM executadas por uma CPU com múltiplos níveis de cache, unidades de execução especulativas e centenas de instruções em voo simultaneamente. Ignorar isso é deixar 10-100x de performance na mesa.

Este módulo estabelece o modelo mental de hardware que sustenta todos os módulos seguintes. Sem ele, otimizações de GC, scheduler e memória viram receita de bolo sem entendimento.

---

## 1. Arquitetura: Von Neumann vs Harvard

| | Von Neumann | Harvard |
|---|---|---|
| **Memória** | Única (código + dados) | Separada |
| **Barramento** | Compartilhado | Dedicados |
| **Exemplo moderno** | CPUs mainstream (x86, ARM application) | DSPs, microcontroladores |

Na prática, **CPUs modernas são híbridas**: *L1 cache* é dividido em **L1i** (instruções) e **L1d** (dados), emulando Harvard no nível mais rápido da hierarquia; os níveis inferiores (L2, L3, RAM) são unificados, ao estilo Von Neumann.

**Implicação para Go:** código "quente" (loops apertados) deve caber em L1i. Bibliotecas gigantes com muita indireção (interfaces, closures profundas) podem evictar L1i e matar throughput silenciosamente.

---

## 2. Pipeline de Instruções

Uma instrução passa por estágios em paralelo com outras:

```
Ciclo 1:  [ F ] [   ] [   ] [   ] [   ]
Ciclo 2:  [ D ] [ F ] [   ] [   ] [   ]
Ciclo 3:  [ E ] [ D ] [ F ] [   ] [   ]
Ciclo 4:  [ M ] [ E ] [ D ] [ F ] [   ]
Ciclo 5:  [ W ] [ M ] [ E ] [ D ] [ F ]
```

Estágios clássicos (5-stage RISC): **F**etch → **D**ecode → **E**xecute → **M**emory → **W**riteback.

CPUs modernas (Intel, AMD, Apple Silicon) têm pipelines de **14-20+ estágios**, execução **out-of-order**, **superscalar** (múltiplas instruções por ciclo), e janelas de reordenação (ROB) com 300+ micro-ops em voo.

**Implicação:** quando o pipeline "trava" (stall) — por cache miss, branch miss, dependência de dados —, você paga em ciclos desperdiçados. Otimizar código é, em última análise, manter o pipeline cheio.

---

## 3. Cores Físicos vs Lógicos (SMT / Hyper-Threading)

- **Core físico:** unidade de execução real (ALU, FPU, L1, L2).
- **Core lógico (thread SMT):** mesmo hardware, mas com 2 conjuntos de registradores arquiteturais. Permite que o core mantenha utilização alta mesmo quando uma thread está stalled.

Numa CPU Intel com "8 cores / 16 threads": são 8 cores físicos, cada um com 2 hyper-threads.

**Ganho típico de SMT:** 15-30% em cargas mistas. Cargas CPU-bound compute-heavy podem ter **ganho zero ou negativo** (contenção por ALU/FPU).

**Em Go:** `runtime.NumCPU()` retorna o número de cores **lógicos**. `GOMAXPROCS` default usa esse valor. Para benchmarks determinísticos, considere fixar `GOMAXPROCS=NumCores_Físicos`.

---

## 4. Hierarquia de Cache

Latências aproximadas em uma CPU x86 moderna (Skylake/Zen):

| Nível | Tamanho típico | Latência | Nota |
|-------|---------------|----------|------|
| Registro | ~32 × 64 bits | 0 ciclos | acesso em paralelo com a execução |
| L1 (d/i) | 32-48 KB cada | ~4 ciclos (~1 ns) | por core |
| L2 | 256 KB - 1 MB | ~12 ciclos (~4 ns) | por core |
| L3 | 8-64 MB | ~40 ciclos (~15 ns) | compartilhado entre cores |
| RAM DDR4/5 | 16+ GB | ~100-300 ciclos (~60-100 ns) | |
| NVMe SSD | | ~10-100 μs | |
| SATA SSD / HDD | | ~100 μs - 10 ms | |

**Regra de ouro:** L1 é ~100x mais rápido que RAM. Código "cache-friendly" (acesso sequencial, dados pequenos, alinhados) pode ser ordens de magnitude mais rápido que "cache-unfriendly" (pointer chasing, acesso aleatório).

### Cache Line (64 bytes)

A unidade mínima de transferência entre cache e RAM é a **cache line** — tipicamente **64 bytes** em x86/ARM.

Ler 1 byte de RAM traz 64 bytes para o cache. Se você itera por um array e acessa elementos espaçados por >64 bytes, cada acesso é um cache miss.

```go
type Foo struct {
    a uint64    // 8 bytes
    b uint64    // 8 bytes
    // totaliza 16 bytes → 4 Foos por cache line
}

type Bar struct {
    a uint64
    _ [56]byte  // padding
    b uint64
    _ [56]byte  // padding
    // 128 bytes → 1 Bar ocupa 2 cache lines
}
```

### Cache Coherence: MESI

Em sistemas multi-core, cada core tem seu próprio L1/L2. Como garantir que, se o core 0 escreve numa variável, o core 1 vê a mudança?

**Protocolo MESI** — cada cache line em cada core está em um de 4 estados:

- **M** (Modified) — modificado aqui, ainda não escrito à RAM, única cópia válida.
- **E** (Exclusive) — só este core tem a cópia, consistente com RAM.
- **S** (Shared) — múltiplos cores têm cópia, consistente com RAM.
- **I** (Invalid) — cópia obsoleta.

Quando o core 0 escreve em uma linha **S**, ele manda um `invalidate` para os outros cores, que marcam sua cópia como **I**. O core 0 vai para **M**. Os outros cores, ao lerem de novo, sofrem um **coherence miss** e precisam buscar a linha de volta (do L3 ou de onde ela estiver).

Essa coordenação custa **dezenas de ciclos** — e é a raiz do **false sharing**.

---

## 5. False Sharing — o assassino silencioso da concorrência

**Situação:** duas variáveis `A` e `B`, acessadas por goroutines em cores diferentes, caem na mesma cache line. Mesmo que `A` e `B` sejam **logicamente independentes**, o hardware trata a cache line como unidade — então escrever em `A` invalida a cópia da linha no cache do core que estava trabalhando em `B`, forçando-o a buscá-la de novo.

Resultado: concorrência "paralela" que na verdade serializa via coherence traffic.

**Solução clássica:** padding para que variáveis independentes fiquem em cache lines separadas.

O pacote `sync` do Go usa essa técnica internamente. Veja, por exemplo, [sync.Pool](https://github.com/golang/go/blob/master/src/sync/pool.go) com `poolLocalInternal` + padding.

Este módulo tem um experimento prático em [02-cache-lines](./02-cache-lines/) demonstrando isso.

---

## 6. Branch Prediction e Speculative Execution

CPUs modernas não esperam saber se um `if` é verdadeiro ou falso antes de continuar — elas **adivinham** (preditor de branches) e executam especulativamente. Se acertam, ganham dezenas de ciclos. Se erram, descartam o trabalho e pagam **15-20 ciclos de penalidade**.

O clássico exemplo: iterar um array e fazer `if arr[i] > threshold`. Se `arr` está **ordenado**, o preditor acerta 99%+ das vezes. Se está **aleatório**, ele erra ~50% — e o loop fica 2-3x mais lento, mesmo fazendo exatamente a mesma quantidade de "trabalho".

> O ataque **Spectre** (2018) explorou essa execução especulativa para ler memória que o programa logicamente nem acessaria. Mitigações custam performance.

Experimento prático em [03-branch-prediction](./03-branch-prediction/).

---

## 7. SIMD e Vetorização

**SIMD** (Single Instruction, Multiple Data) — uma instrução opera em múltiplos dados em paralelo. Extensões comuns:

- **SSE/SSE2** — 128 bits (4 × float32)
- **AVX/AVX2** — 256 bits (8 × float32)
- **AVX-512** — 512 bits (16 × float32)
- **ARM NEON** — 128 bits

O compilador Go **vetoriza pouco automaticamente**. Para performance máxima em hot paths, usa-se assembly escrito à mão (arquivos `.s`), exemplo: `crypto/sha256`, `math/big`. Para billing engines, relevante em validação em massa, hashing, serialização binária.

Exploração (opcional) em [04-simd-and-vectorization](./04-simd-and-vectorization/).

---

## 8. NUMA — Non-Uniform Memory Access

Servidores com múltiplos sockets (2-8 CPUs) têm memória fisicamente conectada a cada socket. Acessar RAM do **seu** socket é rápido; acessar RAM de **outro** socket atravessa o interconnect (QPI/UPI/Infinity Fabric) e é 1.5-3x mais lento.

**Relevante para billing em produção:** servidores de alta escala são frequentemente 2-socket. Má distribuição de threads/memória → latência variável e imprevisível.

O Go não tem suporte NUMA-aware nativo. Em produção, usa-se `numactl` no Linux para fixar processo a um socket, ou arquiteturas que processam dados localmente (sharding por NUMA node).

---

## Experimentos Práticos

| # | Diretório | O que demonstra |
|---|-----------|-----------------|
| 01 | [01-cpu-pipeline](./01-cpu-pipeline/) | Dependência de dados vs paralelismo de instruções |
| 02 | [02-cache-lines](./02-cache-lines/) | Sequential vs random access, false sharing |
| 03 | [03-branch-prediction](./03-branch-prediction/) | Sorted vs unsorted array processing |
| 04 | [04-simd-and-vectorization](./04-simd-and-vectorization/) | Quando o compilador Go vetoriza (pouco) |

---

## Recursos

- *What Every Programmer Should Know About Memory* — Ulrich Drepper, 2007 ([paper](https://people.freebsd.org/~lstewart/articles/cpumemory.pdf))
- *Computer Architecture: A Quantitative Approach* — Hennessy & Patterson, 6ª ed.
- [Intel 64 and IA-32 Architectures Optimization Reference Manual](https://www.intel.com/content/www/us/en/developer/articles/technical/intel-sdm.html)
- [Agner Fog — Software Optimization Resources](https://www.agner.org/optimize/)
- [When Zero Cost Abstractions Aren't Zero Cost — Chandler Carruth](https://www.youtube.com/watch?v=rHIkrotSwcc)

---

## Próximo Módulo

→ [02-os-fundamentals](../02-os-fundamentals/) — subir um nível: processos, threads, syscalls, memória virtual.
