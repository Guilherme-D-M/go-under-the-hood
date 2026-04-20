# 05-04 — O GC Pacer: Quando Disparar Coleta

> O pacer do Go é um **controlador em feedback loop** que responde uma pergunta simples: "quando, exatamente, o próximo GC deve começar?" A resposta errada leva a dois problemas opostos — GC cedo demais desperdiça CPU; GC tarde demais deixa o heap explodir antes que a coleta consiga alcançar a taxa de alocação. O pacer mede, estima, e corrige.

Este sub-experimento mapeia o algoritmo, mostra o que mudou no refactor do Go 1.18, e mede o custo de **GC assist** — o mecanismo pelo qual goroutines que alocam rápido demais pagam o preço em latência individual.

---

## 1. O alvo: target heap size

A fórmula nuclear (simplificada):

```
heap_target = live_heap_after_last_gc × (1 + GOGC/100)
```

Com `GOGC=100` (default): `heap_target = 2 × live`.

Ou seja, o pacer tenta disparar o próximo GC quando o heap total atingir **o dobro do live set** medido no ciclo anterior. Durante o intervalo, a aplicação pode alocar livremente, acumulando garbage que será coletado no próximo ciclo.

### `GOMEMLIMIT` sobrescreve

Desde Go 1.19, `GOMEMLIMIT` impõe um teto **soft** no heap total. Quando ativo:

```
heap_target = min(
    live_heap × (1 + GOGC/100),        // pacer padrão
    GOMEMLIMIT × safety_margin         // respeitar o limit
)
```

Se o live set crescer ao ponto que `2 × live > GOMEMLIMIT`, o pacer efetivamente vira "coleta continuamente" — `GOGC` perde influência, `GOMEMLIMIT` manda. Pode-se atingir **CPU-starvation spiral** se o live set real exceder o limit. Mitigação: alarme que reduz live retention antes disso.

---

## 2. O loop de feedback

O pacer não é um oráculo. Ele estima:

1. **Taxa de alocação** (`allocation rate`) — bytes/segundo que o mutator produz.
2. **Taxa de scanning** (`scan rate`) — bytes/segundo que mark workers processam.
3. **Trigger point** — onde começar o mark para que ele termine **justo antes** do heap atingir o target.

### Invariante perseguido

```
trigger + (scan_work_remaining / scan_rate) × alloc_rate ≈ heap_target
```

Em texto: o pacer dispara o mark quando estima que, durante a janela concorrente de marcação, a alocação adicional somada ao live heap vai pousar próximo do target. Se estimou mal, tenta corrigir no próximo ciclo.

---

## 3. Pré-1.18 vs pós-1.18

### Pacer antigo (pré-1.18)

- Usava múltiplos PI controllers aninhados (allocation pacing, assist pacing, scan pacing).
- Tendência a **overshoot** — heap passava do target em cargas bursty.
- Comportamento sob `GOMAXPROCS` variável era mal definido.

### Pacer novo (Go 1.18+)

Reescrita descrita em [proposal 44167](https://github.com/golang/proposal/blob/master/design/44167-gc-pacer-redesign.md) (Michael Knyszek). Principais mudanças:

1. **Um único controlador** em vez de vários aninhados — matemática mais estável.
2. **Separation of concerns**: o pacer decide **quando** começar (trigger) e quanto assist cada goroutine deve fazer (assist ratio); o runtime executa.
3. **Steady-state analysis formal**: fórmulas do paper garantem convergência sob carga constante.
4. **Overshoot reduzido** em ~80% nos cenários pathological do benchmark set do runtime.

Código: [`runtime/mgcpacer.go`](https://github.com/golang/go/blob/master/src/runtime/mgcpacer.go).

---

## 4. GC assist — o pedágio do mutator rápido

### Problema

Se o mutator aloca **muito mais rápido** que os mark workers conseguem scanear, o heap pode estourar antes do mark terminar → OOM ou panic. A solução do Go é elegante: **forçar as próprias goroutines que alocam muito a ajudar no mark**.

### Mecânica

Cada goroutine mantém um contador de "assist credit" em bytes. Toda alocação:

1. Debita `size` do credit.
2. Se o credit fica negativo, a goroutine é **obrigada a ajudar** — precisa marcar objetos proporcionais à dívida antes de continuar.
3. A ajuda gera credit positivo que pode ser usado para alocações futuras sem pagar novamente.

O **ratio assist/alloc** é calculado pelo pacer a partir da razão `scan_work_remaining / alloc_budget_remaining`. Se o mark está atrasado, cada byte alocado "custa" mais assist work.

### Custo prático

- **Goroutines bem comportadas** (alocam pouco em steady state) raramente disparam assist — ganham credit gratuito com background workers.
- **Goroutines alocando em loop apertado** pagam caro — cada `make([]byte, N)` pode bloquear alguns µs marcando objetos.
- **Assist aparece como latência** no p99/p99.9 de handlers que alocam muito.

**Implicação de SLO:** se seu p99.9 de billing pula de 5 ms para 50 ms durante ciclos de GC, quase sempre é assist. A mitigação é reduzir alocação no hot path (sync.Pool, reuso de buffers) — mais do que mexer em `GOGC`.

---

## 5. `GODEBUG=gcpacertrace=1`

Linha exemplo (Go 1.21+):

```
pacer: H_m_prev=80000000 h_t=+1.000000e+000 H_T=160000000 h_a=+1.055392e+000 H_a=164462720 h_g=+0.972390e+000 H_g=157782528 u_a=+2.4xx...
```

Tradução:

| Campo      | Significado                                                       |
|------------|-------------------------------------------------------------------|
| `H_m_prev` | live heap ao fim do ciclo anterior                                |
| `h_t`      | trigger ratio (fração de crescimento para disparar)               |
| `H_T`      | heap absoluto no qual o mark começou                              |
| `h_a`      | actual growth ratio — quanto cresceu antes do mark terminar       |
| `H_a`      | heap absoluto no pico                                             |
| `h_g`      | goal ratio — pacer refinando estimativa                           |
| `H_g`      | heap goal para próximo ciclo                                      |
| `u_a`      | assist utilization (fração da CPU do mutator gasta em assist)     |

**O que olhar:**

- `h_a > h_t` consistente → overshoot, pacer estimando mal; carga bursty.
- `u_a > 0.10` → goroutines gastando > 10% do tempo em assist; bottleneck de GC.
- `H_g` oscilando entre extremos → live set instável.

---

## 6. Como rodar

```bash
make bench MOD=05-garbage-collector/04-gc-pacer
# ou
cd 05-garbage-collector/04-gc-pacer
go test -bench=. -benchmem -count=5

# Com trace do pacer (Go 1.21+):
GODEBUG=gcpacertrace=1,gctrace=1 go test -bench=BenchmarkPacerAssist -run=^$ -count=1 2>&1 | head -40

# Trace binário para visualizar no tool trace:
go test -bench=BenchmarkPacerAssist -trace=trace.out -count=1
go tool trace trace.out  # aba "Goroutine analysis" mostra GC assist
```

---

## 7. O que o benchmark mede

### `BenchmarkPacerAssist_Fast`

Aloca **rápido** em loop apertado — cada iteração aloca 4 KiB, sem delay. O pacer percebe que o mutator está a frente do mark; ratio assist/alloc cresce; goroutines começam a pagar pedágio via assist. Latência individual sobe.

### `BenchmarkPacerAssist_Slow`

Aloca **devagar** — mesma quantidade total, mas com pausas pequenas entre alocações (simulando handler que faz I/O). Mark workers de background acompanham; assist raramente dispara. Latência individual fica plana.

### O que comparar

- **ns/op** — tempo por alocação inclui o custo de assist quando ele dispara.
- **gcAssistNs** (via `runtime.ReadMemStats`) — não é campo direto, mas podemos inferir via `GCCPUFraction` e número de ciclos.
- **tail latency** — difícil capturar em microbenchmark; o efeito é mais claro em benchmarks de latência com histograma (fora do escopo deste experimento).

### Caveat de medição

- Assist é estatístico — algumas iterações pagam, outras não. `-count=5 -benchmem` + benchstat é essencial.
- Com `b.Loop()`, o framework ajusta N dinamicamente; o overhead de assist pode ser amortizado em chunks grandes de iterações.
- CPU steal / background processes distorcem.

---

## 8. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkPacerAssist_Fast-24    10 098 ns/op    9.9% gcCPU    470 gcCycles   24.5 ms stw   64 KB/op   16 allocs/op
BenchmarkPacerAssist_Slow-24    16 018 ns/op    7.1% gcCPU    300 gcCycles   11.3 ms stw   64 KB/op   16 allocs/op
BenchmarkPacerAssist_NoGC-24    23 616 ns/op    0.0% gcCPU      0 gcCycles    0.0 ms stw   64 KB/op   16 allocs/op
```

### Leitura

1. **Fast é mais rápido que Slow (10μs vs 16μs)** — o `busySleep` adicionado ao Slow inflaciona o tempo, mas o interessante está nos metadata.
2. **Fast gera mais GC (470 ciclos vs 300)** — alocar rápido força o Pacer a disparar mais frequentemente, porque o heap cresce acima do target GOGC antes do próximo tick.
3. **Fast tem 9.9% gcCPU vs Slow 7.1%** — a alocação "rápida" pressiona o assist: quando o mutator aloca mais que a thread background consegue marcar, goroutines alocadoras pagam trabalho de marcação proporcional (como "dízimo de CPU" ao GC).
4. **NoGC (GOGC=off): 23.6μs/op — MAIS LENTO que ambos com GC.** Mesmo fenômeno do sub-experimento 02-gc-phases: heap crescente → TLB misses → alocação fica cara. Assist paga ~9% de overhead mas preserva ~60% em velocidade de alocação pela localidade preservada.

**Moral do Pacer:** o assist é um imposto que seu código aplicativo paga quando aloca mais rápido que o GC consegue marcar. Para reduzir: **alocar menos** (zero-alloc patterns), **aumentar GOGC** (mais heap headroom), ou **aumentar GOMEMLIMIT** (força GC agressivo sob pressão real, deixa folga em cargas baixas).

---

## 9. Implicação para billing / alta escala

- **Handlers que serializam JSON grandes** (decoding de payload + marshalling de resposta) são alocadores ativos — se não bufferados, entram em modo assist sob carga.
- **Mitigação por ordem de impacto:**
  1. **sync.Pool** para buffers reutilizáveis (serializers, encoders).
  2. **Pré-alocação** em APIs batch — um `make([]X, 0, known)` em vez de growth orgânico.
  3. **GOMEMLIMIT** para amarrar teto e fazer o pacer convergir antes de explodir RAM.
  4. **GOGC** para ajustar frequência base — mas secundário se os 3 anteriores não foram feitos.
- **p99.9 spikes periódicos (~30s)**: provável assist ativado em ciclos GC maiores — correlacionar com `gc X @Ys` no gctrace.
- **Grafana dashboard de GC**: `go_gc_duration_seconds{quantile="1"}` (p100 via runtime metrics) + `rate(go_memstats_gc_cpu_fraction[5m])`.

---

## 10. Perguntas para reflexão

1. Por que simplesmente "rodar GC mais cedo" não resolve overshoot? (Dica: mais CPU em mark reduz CPU do mutator; é um trade que o pacer calibra.)
2. Se `GOMEMLIMIT` estiver exatamente igual ao live set, o que acontece? (Dica: GC fica em loop continuous; CPU-starvation; Go 1.20+ tem 50% cap de CPU em GC para evitar.)
3. Por que o Go **não** aumenta automaticamente o número de mark workers sob carga? (Dica: haveria contenção com o mutator; a solução foi assist, proporcional à pressão.)
4. O refactor do pacer em 1.18 mudou comportamento observável em benchmarks? Quais tipos de carga se beneficiaram mais? (Dica: allocation bursts de tamanho heterogêneo.)
5. Em um serviço com `GOGC=50`, `GOMEMLIMIT=2GiB` e live set = 800 MiB, qual o target? Qual a frequência esperada de GC? (Dica: `min(1.5 × 800, 0.9 × 2048) = min(1200, 1843) = 1200 MiB` target; GC a cada ~400 MiB de novo alloc.)

---

## Referências

- [`runtime/mgcpacer.go`](https://github.com/golang/go/blob/master/src/runtime/mgcpacer.go) — código do pacer
- [Go GC Pacer Redesign (proposal 44167)](https://github.com/golang/proposal/blob/master/design/44167-gc-pacer-redesign.md) — Michael Knyszek, 2021
- [Go Runtime Metrics](https://pkg.go.dev/runtime/metrics) — API tipada para obter métricas de GC/pacer
- [Sharkfund: A Deep Dive into Go's Garbage Collector](https://tip.golang.org/doc/gc-guide) — seção "The pacer"
- [GopherCon 2022 — Let's Talk About the Pacer (M. Knyszek)](https://www.youtube.com/watch?v=We3yJNN1Tmc)
