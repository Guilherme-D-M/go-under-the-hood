# 05-03 — Tuning de `GOGC`

> Se você só fosse mexer em **um** knob de GC em produção, seria `GOGC`. Ele é a alavanca primária que regula a relação entre **memória usada** e **CPU gasta em GC**. Este sub-experimento mede o custo real dessa alavanca com benchmarks que variam `GOGC` via `debug.SetGCPercent`.

---

## 1. O que `GOGC` significa

`GOGC` é o **percentual de crescimento tolerado do heap** entre o live set medido e o target do próximo GC:

```
heap_target = live_heap × (1 + GOGC/100)
```

| GOGC | Multiplicador | Tradução |
|------|---------------|----------|
| 25 | 1.25× | Agressivo — GC dispara a cada 25% de crescimento. Heap bem compacto, muita CPU. |
| 50 | 1.5× | Intermediário para latência-crítico. |
| 100 | **2×** (default) | Equilíbrio clássico — ~25% CPU em GC em workloads típicas. |
| 200 | 3× | Relaxa. Menos ciclos, heap maior. |
| 500 | 6× | Para batch ou workloads com RAM sobrando. |
| `-1` (`off`) | ∞ | GC desligado — usar só em tooling/CLIs de curta duração. |

### Por que o default é 100?

A escolha histórica do Go foi um compromisso entre:

- **Memória**: duplicar o heap é "aceitável" para a maioria das aplicações.
- **CPU**: em 2×, o GC concorrente tem ~25% da CPU disponível para acompanhar a taxa de alocação. Acima disso vira pressão no mutator (assist).
- **Latência**: 2× é pequeno o suficiente para que o live set não cresça demais antes do GC terminar, mantendo pausas curtas.

Para serviços de billing típicos com live set 200-500 MiB, `GOGC=100` é quase sempre o ponto de partida certo.

---

## 2. Trade-offs em produção

### Memória ↔ CPU

O trade é **direto**: reduzir `GOGC` → mais GCs → menos memória em uso simultâneo → mais CPU gasto. Aumentar `GOGC` → o inverso.

```
                      memória usada
                           ▲
                           │                    ● GOGC=500
                           │               ●
                           │          ●  GOGC=200
                           │     ●
                           │  ●  GOGC=100  (default)
                           │●
               GOGC=25-50  ●
                           └────────────────────► CPU em GC (%)
```

### Latência ↔ throughput

- **GOGC baixo (25-50)** — cada ciclo varre menos heap (menor live set no momento do mark), pausas STW mais curtas em **absoluto**, mas **frequência** maior. p99 costuma ser melhor, throughput cai.
- **GOGC alto (200+)** — menos ciclos, mas cada ciclo é **mais caro** (heap maior para varrer). p99 pode ter spikes piores, throughput melhor em regime.

Para billing/autorização (latência-crítico), o padrão é **GOGC ligeiramente mais baixo que 100** (ex.: 50-75), combinado com `GOMEMLIMIT` para evitar explosão caso um endpoint batch pegue carga.

Para batch jobs / relatórios (throughput-crítico), `GOGC=200-500` com RAM grande.

---

## 3. Decision tree

```
                      ┌─ quanto custa 1 GiB a mais de RAM vs 1% a mais de CPU? ─┐
                      │                                                         │
             RAM muito cara                                              RAM barata
                (embedded / edge)                                 (servidores dedicados)
                      │                                                         │
                      ▼                                                         ▼
                GOGC 25-50                                              GOGC 200-500
                      │                                                         │
                      └─ é latência-crítico? ──────────────────────────┐
                                                                        │
                                                                       sim: cap com GOMEMLIMIT
                                                                        │
                                                       GOGC 50-100 + GOMEMLIMIT = 1.5-2× live set

   É batch curto? (CLI, cron job, migration tool) → GOGC=off
```

**Regra empírica para billing:**

1. Deploy inicial com `GOGC=100`, `GOMEMLIMIT=<80% do cgroup limit>`.
2. Observe `gc/cpu-fraction` em Prometheus.
3. Se > 20% consistentemente → aumentar GOGC ou aumentar GOMEMLIMIT.
4. Se < 10% e há RAM sobrando → aumentar GOGC (menos CPU desperdiçada).
5. Ajuste com a_b testing; meça p99.9 e custo de infra conjuntamente.

---

## 4. Como rodar

```bash
go test -bench=. -benchmem -count=5

# Com trace para ver frequência real
GODEBUG=gctrace=1 go test -bench=BenchmarkAllocationUnderGOGC -run=^$ -count=1

# Apenas um valor de GOGC:
go test -bench=BenchmarkAllocationUnderGOGC/gogc=50 -benchmem -count=5
```

### Por que mudar GOGC via `debug.SetGCPercent` dentro do benchmark?

Não dá para alterar a env var `GOGC` no meio do processo — ela é lida uma vez, no startup. A API programática [`debug.SetGCPercent(p int) int`](https://pkg.go.dev/runtime/debug#SetGCPercent) tem o mesmo efeito, voltando ao valor anterior no return (usamos esse valor de volta para não vazar estado entre sub-benchmarks).

Ela também aceita `-1` para desabilitar o GC (equivalente a `GOGC=off`).

---

## 5. O que os benchmarks medem

Cada sub-benchmark aloca **10 000 slices de 1 KiB** por iteração — um cenário que simula request handler aloquento (serialização, decoding, buffers temporários). O objetivo não é otimizar a alocação (seria o papel de `sync.Pool`), e sim **medir o comportamento do GC** quando varia-se `GOGC`.

Cada benchmark reporta, via `b.ReportMetric`:

- **`gcCycles/op`** — número médio de ciclos de GC disparados por iteração do `b.Loop()`. Com GOGC baixo é alto; com GOGC alto é quase zero.
- **`liveMB/op`** — aproximação do live set ao fim da iteração.

### Caveat de medida

Contar ciclos de GC em microbenchmarks é **intrinsecamente flaky**:

1. O `b.Loop()` do Go 1.24 ajusta N dinamicamente, e o GC pode disparar entre iterações (fora do loop medido).
2. O Pacer tem histerese — benchmarks curtos podem não estabilizar em regime.
3. `runtime.GC()` chamado antes de medir estabiliza baseline mas pode distorcer se chamado várias vezes.
4. CPU cooldown entre sub-benchmarks afeta resultados.

Mitigação aqui:

- Sempre fazer `runtime.GC(); runtime.GC()` antes de `b.ResetTimer()`.
- Ler `NumGC` antes e depois do loop, não durante.
- `count=5` nas invocações + `benchstat` para ganho estatístico.
- Resultados aqui são **ordens de grandeza**, não precisão de benchmark de SLO.

---

## 6. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkAllocationUnderGOGC/gogc=50-24    1.96 ms/op    10.2 MB/op    10 002 allocs/op    6.67 gcCycles/op   1.87 liveMB
BenchmarkAllocationUnderGOGC/gogc=100-24   1.32 ms/op    10.2 MB/op    10 000 allocs/op    3.44 gcCycles/op   1.94 liveMB
BenchmarkAllocationUnderGOGC/gogc=200-24   0.90 ms/op    10.2 MB/op    10 000 allocs/op    1.59 gcCycles/op   4.94 liveMB
BenchmarkAllocationUnderGOGC/gogc=off-24   4.48 ms/op    10.2 MB/op    10 000 allocs/op    0.00 gcCycles/op   976.9 liveMB  ← heap solto
BenchmarkAllocationBaseline-24             1.39 ms/op                                        (≈ gogc=100)
```

### Leitura

**A curva de trade-off GOGC é impressionantemente clara:**

- `gogc=200` (**0.90 ms**) é 1.5× mais rápido que `gogc=100` (**1.32 ms**), que é 1.5× mais rápido que `gogc=50` (**1.96 ms**). GC **menos frequente** = **mais CPU para trabalho útil**.
- **Contra-intuição**: `gogc=off` (**4.48 ms**) é o **MAIS LENTO**, não o mais rápido! Por quê? Porque o heap cresce sem parar (vemos **977 MB liveMB** no final, vs ~2-5 MB nos outros), e cada alocação num heap gigante paga **custo crescente de cache misses e TLB pressure** no alocador. O "CPU poupada pelo GC" é comido pelo "CPU perdida em tocar heap enorme".
- **liveMB ≈ 2 MB para gogc=50/100** é porque o GC roda 3-7× durante o loop, coletando o lixo curto-vivo. Com `gogc=200` o heap dobra (4.94 MB — o Pacer espera mais antes de disparar). Com `off` o heap acumula indefinidamente.

**Lições práticas para billing:**

- **Se memória é abundante mas CPU é escassa** (servidor com muita RAM, carga CPU-bound): aumente GOGC para 200-500.
- **Se memória é apertada mas CPU folga** (container com limit agressivo): diminua para 50-80, ou use GOMEMLIMIT para fixar o teto.
- **`gogc=off` é viável apenas em processos curtos** (build tools, CLIs, scripts). Em serviços, o heap cresce até OOM.
- **Default GOGC=100 é um compromisso razoável**, mas nunca é ótimo — sempre vale medir com sua carga real.

---

## 7. Perguntas para reflexão

1. Por que `GOGC=off` é perigoso em serviços de longa duração, mas **idiomático** em ferramentas CLI/build? (Dica: duração do processo vs crescimento ilimitado de heap.)
2. Se o live set do seu serviço oscila entre 200 MiB e 2 GiB (ex.: caches que enchem durante o pico do dia), o `GOGC=100` resulta em targets muito diferentes a cada hora. É um problema? Como `GOMEMLIMIT` suaviza? (Dica: Pacer reage; GOMEMLIMIT dá um teto estável.)
3. Por que medir ciclos de GC em um benchmark curto é inerentemente ruidoso? Quais configurações ajudam? (Dica: `b.Loop()` ajusta N, pacer tem feedback, `count=5` + benchstat.)
4. `debug.SetGCPercent(-1)` e depois `debug.SetGCPercent(100)` — há algum "efeito acumulado" (heap muito grande) que o próximo GC sente? (Dica: sim — o primeiro ciclo após religar GC pode ser enormemente mais caro.)
5. Se você rodar o mesmo binário em dois pods do Kubernetes, um com limit=2GiB e outro com limit=4GiB, e ambos com `GOGC=100`, o comportamento é o mesmo até estourar memória? (Dica: sim — `GOGC` por si só não sabe do limite do cgroup. Usar `GOMEMLIMIT=<90% do limit>` alinha.)

---

## Referências

- [`runtime/debug.SetGCPercent`](https://pkg.go.dev/runtime/debug#SetGCPercent) — API programática.
- [Go GC Guide](https://go.dev/doc/gc-guide) — a seção "GOGC" cobre os trade-offs oficialmente.
- [Go 1.18 release notes — new pacer](https://go.dev/doc/go1.18#runtime) — mudanças que afetam como `GOGC` se comporta.
