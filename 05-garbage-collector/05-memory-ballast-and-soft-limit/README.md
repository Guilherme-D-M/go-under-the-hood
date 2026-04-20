# 05-05 — Memory Ballast (legado) e `GOMEMLIMIT` (moderno)

> Este sub-experimento documenta um **capítulo histórico** do tuning de GC em Go — o *memory ballast pattern* popularizado pela Twitch em 2019 — e mostra como o `GOMEMLIMIT` (introduzido em Go 1.19) substitui o hack de forma limpa. Para serviços de billing rodando em Go 1.19+, **use `GOMEMLIMIT`**. O ballast é documentado aqui porque base de código legada ainda usa.

---

## 1. O problema que ambos resolvem

Com `GOGC=100` e live set pequeno (digamos 100 MiB), o heap target é 200 MiB. Em um serviço aloquento (request handlers produzindo lixo), o heap chega a 200 MiB em segundos, o GC dispara, repetir. O padrão é:

- **Muitos ciclos por minuto** (ex.: 30-60 GCs/min).
- **Pausas curtas mas frequentes** — cada ciclo paga ~1 ms STW + ~15-20% CPU concurrent mark.
- **CPU total em GC**: tipicamente 20-30%.

Em caixas grandes com RAM sobrando (ex.: servidor com 64 GiB, processo usando 500 MiB), essa agressividade é **desperdício**. Você tem RAM. Gastar CPU constantemente em GC reduz throughput e piora latência de cauda sem ganho real — o serviço não ia estourar o cgroup, mas o GC continua se comportando como se estivesse no limite.

A pergunta é: **"como faço o Go ser mais lazy com GC quando eu tenho RAM sobrando?"**

---

## 2. Memory Ballast — o hack da Twitch (2019)

A Twitch documentou em [um post famoso](https://blog.twitch.tv/en/2019/04/10/go-memory-ballast-how-i-learnt-to-stop-worrying-and-love-the-heap-1/) uma solução ingenuamente elegante:

```go
func main() {
    // Aloca 10 GiB, NUNCA usa. Fica vivo porque é referenciado pelo global (ou
    // por um local que não é finalizado).
    ballast := make([]byte, 10<<30)
    _ = ballast

    runServer()
}
```

### Por que funciona

O Pacer computa `heap_target = live_heap × (1 + GOGC/100)`. Se `live_heap` inclui 10 GiB de ballast permanente + 500 MiB de dados reais = 10.5 GiB, então com `GOGC=100` o `heap_target = 21 GiB`. O GC só vai disparar quando o heap **de verdade** (incluindo ballast) encostar nos 21 GiB — o que significa que os 500 MiB reais podem crescer para ~10.5 GiB de dados "reais" antes do próximo ciclo.

Resultado: **frequência de GC cai drasticamente**. Em produção, a Twitch reportou redução de GCs de ~8/seg para ~1/min, latências de cauda melhoraram 30-50%.

### Por que é um hack

1. **Mente para o alocador.** O ballast não é dado real, só existe para confundir o Pacer.
2. **Aparenta usar muita memória.** Monitoramento de infraestrutura vê 10 GiB RSS — mas quase todos são zeros "inchados". A página pode ser zero-fill e não residente, mas RSS reportado pode ser enganoso.
3. **Não compõe bem com cgroups/limits.** Se você colocar o processo num cgroup com limit=12 GiB, o ballast come quase tudo. Se aumentar carga, você estoura.
4. **Frágil a mudanças no runtime.** O tamanho do ballast é um número mágico que você precisa ajustar por serviço.

---

## 3. `GOMEMLIMIT` — a solução oficial (Go 1.19+)

Em Go 1.19, a [proposal #48409](https://github.com/golang/go/issues/48409) de Michael Knyszek adicionou um **soft memory limit** ao runtime:

```bash
GOMEMLIMIT=20GiB ./billing-service
```

Ou programaticamente:

```go
import "runtime/debug"
debug.SetMemoryLimit(20 << 30)
```

O runtime passa a considerar esse limite ao calcular quando disparar GC. A lógica (simplificada):

```
heap_target_from_gogc    = live_heap × (1 + GOGC/100)
heap_target_from_memlim  = memlimit - non_heap_memory   // aprox
effective_trigger        = min(heap_target_from_gogc, heap_target_from_memlim)
```

Em regime com bastante RAM sobrando, o `GOGC` dita: `heap_target = 2 × live`. Se o `live` crescer até aproximar de `GOMEMLIMIT`, o `GOMEMLIMIT` passa a ditar, **apertando** o trigger para evitar estouro.

### Semântica exata

- **Soft**: se a aplicação genuinamente precisar de mais memória, o runtime **pode ultrapassar** o limit para evitar OOM do processo. Não é hard cap — é meta.
- **Inclui mais que heap**: o runtime tenta manter heap + stacks + metadata + off-heap gerenciado abaixo. Memórias que o runtime não conhece (ex.: `syscall.Mmap`, cgo) **não são contabilizadas**.
- **Interage com GOGC**: o menor dos dois triggers ganha.

### Uso idiomático em Kubernetes

```yaml
resources:
  limits:
    memory: 4Gi
env:
  - name: GOMEMLIMIT
    value: "3686MiB"    # ~90% do limit — deixa folga para non-heap
  - name: GOGC
    value: "100"
```

Aqui `GOMEMLIMIT = 90% do cgroup memory limit` é o padrão prático. Com 10% de folga para stacks, metadata, kernel buffers. Se o processo bate no `GOMEMLIMIT`, o GC aperta — evita OOMKilled.

**Substituto completo do ballast.** Mesma intenção, sem mentir para o alocador.

---

## 4. Interação `GOGC` × `GOMEMLIMIT`

Ambos são ativos. O efeito combinado:

| Situação | Quem dita | Comportamento |
|----------|-----------|---------------|
| Live set pequeno, RAM sobrando | `GOGC` | GC normal, heap 2× live, CPU ~25% |
| Live set cresce, aproxima do limit | `GOMEMLIMIT` | GC começa a disparar mais cedo |
| Live set ≈ GOMEMLIMIT | `GOMEMLIMIT` (**thrashing**) | GC quase contínuo, 40-60% CPU |
| Live set ≫ GOMEMLIMIT | `GOMEMLIMIT` (estouro soft) | GC alivia, runtime permite passar do limit para não morrer |

### Gotchas

- **GOMEMLIMIT muito apertado** (e.g., limit = 1.1 × live set) → **thrashing**. GC dispara continuamente, a aplicação mal aloca. Usuário vê CPU em 100%, latência péssima. Regra: `GOMEMLIMIT` ≥ 2× live set medido. Se isso não cabe na caixa, a caixa está subdimensionada.
- **GOMEMLIMIT sem GOGC=off também**: em cenários batch onde você quer GOMEMLIMIT como único driver, setar `GOGC=off` + `GOMEMLIMIT=N` faz com que o GC só dispare pelo limit. Útil em batch processor onde latência não importa.
- **Hard cap ≠ GOMEMLIMIT**: se o cgroup tem limit=4GiB e `GOMEMLIMIT=5GiB`, o cgroup mata o processo (OOMKilled) antes do Go fazer nada. Sempre: `GOMEMLIMIT < cgroup memory.limit_in_bytes`.

---

## 5. Como rodar os benchmarks

```bash
go test -bench=. -benchmem -count=5

# Ver GC acontecendo
GODEBUG=gctrace=1 go test -bench=BenchmarkWithBallast -run=^$ -count=1
GODEBUG=gctrace=1 go test -bench=BenchmarkWithMemoryLimit -run=^$ -count=1
```

Os três benchmarks comparam:

1. **`BenchmarkWithoutBallast`** — workload genuíno, GOGC=100 default.
2. **`BenchmarkWithBallast`** — mesmo workload, após alocar um ballast de 100 MiB.
3. **`BenchmarkWithMemoryLimit`** — mesmo workload, sem ballast, com `debug.SetMemoryLimit(200 MiB)`.

Todos reportam **`numGC/op`** via `b.ReportMetric`, que é a métrica de interesse — quantos ciclos de GC cada iteração disparou em média.

### Caveat de medida

Os mesmos cuidados do sub-experimento 03:

- `b.Loop()` ajusta iterações, pacer tem histerese, ciclos podem contar "entre" iterações de benchmarks.
- `runtime.GC()` antes de medir estabiliza baseline.
- Com `count=5` + `benchstat`, a tendência (menos ciclos com ballast) deve emergir claramente mesmo com ruído.
- Ballast de 100 MiB é **pequeno** intencionalmente (para o benchmark rodar rápido). Em produção real, ballast seria multi-GiB.

---

## 6. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F · ballast 100 MiB · GOMEMLIMIT 200 MiB.

```
BenchmarkWithoutBallast-24    42.6 µs/op   270 KB/op   705 allocs/op    2.1 liveMB    0.102 numGC/op
BenchmarkWithBallast-24       33.9 µs/op   270 KB/op   705 allocs/op  166.7 liveMB    0.003 numGC/op   ← 40× menos GC
BenchmarkWithMemoryLimit-24   45.0 µs/op   270 KB/op   705 allocs/op    1.6 liveMB    0.103 numGC/op
```

### Leitura

1. **Ballast = 40× menos GC cycles** (`0.102 → 0.003 numGC/op`). Ao manter 100 MiB constantemente "vivos", o Pacer só dispara GC quando o heap dobra sobre o ballast — ou seja, quando atinge ~200 MiB. Com allocs de 270 KB/op, o heap cresce bem devagar até lá.
2. **Ballast é 20% mais rápido aqui** (33.9 vs 42.6 μs) porque o throughput ganho por não rodar GC excede o overhead de tocar memória residual. Em cargas reais, o ganho é proporcional à quantidade de GC evitada.
3. **GOMEMLIMIT=200MiB se comporta como sem-ballast** neste benchmark (`0.103 numGC/op`). Por quê? Porque o live set real é tão pequeno (**1.6 MB**) que o limit nunca é tocado — o Pacer ainda dispara GC pelo critério clássico GOGC=100. Para GOMEMLIMIT fazer diferença aqui, precisaríamos:
   - Um limite mais agressivo (ex.: `GOMEMLIMIT=50MiB`) → forçaria GC antes do crescimento
   - Um workload que realmente pressiona o limit
4. **Por que não usar ballast em produção moderna?** Porque reserva RAM estaticamente, não adapta a mudanças de carga, e perde a vantagem de GOMEMLIMIT de ser **responsivo ao limit do cgroup**. Em Go 1.19+, **use GOMEMLIMIT**, calibrado entre 80-95% do limit do container.

**Moral:** ballast (hack clássico) e GOMEMLIMIT (mecanismo oficial) atacam o mesmo problema — "GC dispara cedo demais quando meu live set real é pequeno" — mas GOMEMLIMIT é a forma correta pós-1.19.

---

## 7. Migração ballast → GOMEMLIMIT

Se você herdou um serviço com ballast de 10 GiB e quer migrar:

1. Determine o live set real (sem o ballast) via `/memory/classes/heap/objects:bytes` de `runtime/metrics`.
2. Calcule quanto heap você quer tolerar antes de GC: tipicamente 5-10× o live set real se RAM for abundante.
3. Remova o `ballast := make([]byte, ...)` do `main`.
4. Defina `GOMEMLIMIT` no deploy (env var ou `debug.SetMemoryLimit`).
5. Observe `gc/cpu-fraction` e GC count — devem ser iguais ou melhores.

---

## 8. Perguntas para reflexão

1. Por que o ballast funciona mesmo nunca sendo **lido**? O GC não "percebe" que o ballast é inútil? (Dica: GC rastreia alcançabilidade, não utilidade semântica. Um ponteiro vivo é vivo, ponto.)
2. Se seu cgroup tem limit=4 GiB e você esquece `GOMEMLIMIT`, o que acontece quando o live set cresce para 3.5 GiB? (Dica: o Go não sabe do cgroup, o kernel mata o processo — OOMKilled. Classic outage.)
3. Em um serviço com picos diários (8h: 200 MiB, 14h: 2 GiB, 22h: 100 MiB), GOMEMLIMIT deveria ser calibrado para qual valor? Ballast teria o mesmo problema? (Dica: GOMEMLIMIT é um teto; ballast é um piso. Teto é mais flexível.)
4. `debug.SetMemoryLimit(math.MaxInt64)` tem algum efeito? (Dica: efetivamente desabilita o limit — comportamento volta a ser puramente GOGC. É o default.)
5. Por que, quando `GOMEMLIMIT` fica justo com o live set, a CPU de GC pode virar 50%+ mesmo sem o processo alocar mais rápido do que antes? (Dica: thrashing — cada alocação pequena já toca no limit, dispara GC, repetir.)

---

## Referências

- [Twitch blog — Go memory ballast](https://blog.twitch.tv/en/2019/04/10/go-memory-ballast-how-i-learnt-to-stop-worrying-and-love-the-heap-1/) — o post original
- [Proposal #48409 — Soft memory limit for the Go runtime](https://github.com/golang/go/issues/48409) — design do `GOMEMLIMIT`
- [Go 1.19 release notes — GOMEMLIMIT](https://go.dev/doc/go1.19#runtime) — entrada oficial
- [`runtime/debug.SetMemoryLimit`](https://pkg.go.dev/runtime/debug#SetMemoryLimit) — API programática
- [Go GC Guide — A note about virtual memory](https://go.dev/doc/gc-guide) — seção sobre GOMEMLIMIT em contexto
