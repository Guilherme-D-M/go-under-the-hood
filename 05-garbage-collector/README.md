# Módulo 05 — Garbage Collector

> Em qualquer serviço de billing operando em bilhões de req/s, a **causa número um** de regressão de latência na cauda (p99, p99.9, p99.99) não é rede, não é disco, não é contenção de lock — é **o GC**. O GC do Go é concorrente e de pausa curta, mas ainda paga-se CPU durante a marcação, ainda existem STW brevíssimos no início/fim do ciclo, e a própria taxa em que o GC dispara condiciona a pressão de alocação que chega no cache L1/L2 do seu hot path.

Este módulo cobre o garbage collector do Go **como máquina de estados**: como o algoritmo tri-color abstrato resolve o problema de rastrear objetos vivos enquanto o mutator (seu código) continua rodando; como o *write barrier* híbrido (Dijkstra + Yuasa) mantém a invariante de correção; como o **Pacer** decide *quando* disparar GC; e como os knobs `GOGC` e `GOMEMLIMIT` são as alavancas que um engenheiro de plataforma usa em produção.

O objetivo não é saber recitar fases do GC — é **ler um `gctrace`** e, dado heap 4 GiB, p99 de 12 ms e CPU de GC em 18%, saber qual botão mexer e em qual direção.

---

## 1. Por que o GC importa em billing / alta escala

Alocar no heap tem três custos — o primeiro é o único óbvio:

1. **Custo de alocação** — `runtime.mallocgc` percorre mcache/mcentral/mheap, arredonda para size class, zera a memória. Fast path é ~10 ns; slow path (refill) é ordens de grandeza mais caro.
2. **Custo de varredura (scan) no próximo GC** — o objeto será marcado pelos workers de marcação concorrente. Quanto maior e mais rico em ponteiros, mais caro. Objetos sem ponteiros (noscan) são muito mais baratos: o GC nem precisa percorrer seus campos.
3. **Custo de pressão — frequência do GC** — cada alocação aproxima o heap do trigger point do próximo ciclo. Uma função que aloca 1 KiB por request a 100 k req/s gera 100 MiB/s de lixo. Com `GOGC=100` e heap live-set de 500 MiB, isso significa **um ciclo de GC a cada 5 segundos** em regime. O serviço gasta ~20-25% de CPU só em GC work.

Em sistemas de cobrança/autorização, a **cauda latência é regulada**:

- SLO típico de autorização de cartão: **p99 < 100 ms**, **p99.9 < 300 ms**.
- Um GC STW de 2 ms já consome 2% do orçamento p99.
- Um GC STW de 50 ms (que acontece em serviços com heap grande mal ajustado) **torra o SLO inteiro** numa única request.
- A 100 k req/s, **se o GC pausa 10 ms, até 1000 requests pararam simultaneamente** — e elas precisam terminar no mesmo orçamento.

Por isso, a engenharia de GC em Go para billing é uma disciplina completa: saber quanto o heap mora vivo (steady-state live set), prever como a taxa de alocação muda com carga, e escolher `GOGC`/`GOMEMLIMIT` para dar pressão CPU previsível em troca de cauda estável.

---

## 2. O algoritmo tri-color abstrato

Proposto por Dijkstra, Lamport et al. (1978) para formalizar mark-and-sweep concorrente. A ideia é particionar todo objeto do heap em um de três **estados lógicos**:

```
                        ┌───────────────────┐
                        │      WHITE        │
                        │ não alcançado     │
                        │ candidato a coleta│
                        └─────────┬─────────┘
                                  │ (descoberto por um ponteiro vindo de grey/root)
                                  ▼
                        ┌───────────────────┐
                        │       GREY        │
                        │ alcançado, filhos │
                        │ ainda não scanned │
                        └─────────┬─────────┘
                                  │ (worker scaneia, enfileira filhos white → grey)
                                  ▼
                        ┌───────────────────┐
                        │      BLACK        │
                        │ alcançado + todos │
                        │ filhos processados│
                        └───────────────────┘

 Início do ciclo: todos os objetos são WHITE, raízes (stacks, globals) são pintadas GREY.
 Fim do ciclo:    tudo vivo é BLACK; tudo ainda WHITE é lixo → sweep.
```

**Algoritmo serial em pseudocódigo:**

```
mark():
    roots → paint GREY, push to workqueue
    while workqueue not empty:
        obj = pop()
        for each ptr in obj.fields:
            if *ptr is WHITE: paint GREY, push
        paint obj BLACK
sweep():
    for each obj in heap:
        if obj is WHITE: free obj
        else: reset to WHITE for next cycle
```

### A invariante de correção

O algoritmo só produz resultado correto se a seguinte invariante for mantida ao longo de toda a marcação:

> **Nenhum objeto BLACK pode apontar para um objeto WHITE.**

Intuição: se um BLACK (já-scaneado, considerado "terminado") tiver uma referência para um WHITE (considerado lixo), no fim do ciclo o WHITE será coletado — e o BLACK terá um ponteiro dangling. **Use-after-free.**

Em GC **stop-the-world**, manter essa invariante é trivial: o mutator está pausado, o rastreio roda de ponta a ponta sem mudanças no grafo. O problema aparece quando se deseja marcar **concorrentemente com o mutator**. É para isso que servem os *write barriers*.

### O cenário de violação (race)

```
  Worker GC                          Mutator (seu código)
  ─────────                          ────────────────────
  scan A  → A fica BLACK
  scan B  → B fica BLACK (aponta p/ C white)
                                     A.ref = B.ref   (copia ponteiro de C)
                                     B.ref = nil     (apaga o ref de C em B)
  (C não é alcançado por nenhum grey)
  ...
  sweep: C é WHITE → free(C)

  Depois do GC:
     A.ref aponta para memória livre → use-after-free
```

Sem barrier, **apenas uma troca de ponteiro** sob o nariz do GC basta para gerar um dangling. O write barrier é a solução.

---

## 3. Write barriers — a cola da corretude

Um **write barrier** é código injetado pelo compilador em **toda** atribuição de ponteiro em heap, na forma:

```go
// o que você escreve                 // o que o compilador gera
obj.field = ptr                       writebarrier(&obj.field, ptr)
                                      obj.field = ptr
```

O handler `writebarrier` garante que, independentemente do que aconteça na troca, a invariante tri-color seja preservada.

### Os dois estilos clássicos

- **Dijkstra (insertion barrier)**: ao inserir um ponteiro `ptr` em um campo, marca `*ptr` como GREY (se for WHITE). Garante que o alvo da escrita não seja "esquecido" pelo scan.
- **Yuasa (deletion barrier)**: ao sobrescrever um campo, marca o valor **antigo** como GREY antes da escrita. Protege contra o ponteiro antigo ser "escondido" do scan.

Cada estilo sozinho impõe restrições:
- Dijkstra puro exige **re-scan de stacks no final do ciclo** (as stacks escrevem ponteiros sem barrier no Go pré-1.8, por performance).
- Yuasa puro mantém alguns objetos vivos desnecessariamente até o próximo ciclo (floating garbage, mas mais simples).

### O barrier híbrido do Go (desde 1.8)

Go usa um **barrier híbrido** (Dijkstra + Yuasa) projetado por Rick Hudson para eliminar o **re-scan STW de stacks**, que era o maior contribuinte de pausa em 1.5-1.7:

```
writebarrier(slot, new_ptr):
    shade(*slot)       // Yuasa: valor antigo vira GREY
    shade(new_ptr)     // Dijkstra: valor novo vira GREY
    *slot = new_ptr
```

A combinação garante que, quando uma stack é scaneada **uma vez** no início do ciclo (quando a goroutine passa por um safepoint), ela pode ser considerada **BLACK permanentemente** até o fim do ciclo — qualquer novo ponteiro que ela insira em heap passa pelo barrier e shade apropriado acontece. Resultado: **sem re-scan STW no final**.

Implementação: [`runtime/mbarrier.go`](https://github.com/golang/go/blob/master/src/runtime/mbarrier.go) — função `gcWriteBarrier` (chamada do código gerado) e `writebarrierptr` (helper Go). O código gerado para cada `*p = q` é uma chamada condicional: só faz o trabalho se `writeBarrier.enabled` estiver true (o flag é armado durante a fase de mark concorrente).

**Custo do barrier:** ~10-20 ns por escrita de ponteiro durante a fase de mark. Fora do ciclo, a verificação do flag é ~1 ns (branch prediction quase perfeita). Em hot paths que fazem muitas atribuições de ponteiro durante um GC, o write barrier pode virar bottleneck mensurável.

---

## 4. Fases do GC no Go

O GC do Go opera em **quatro fases** principais, mais o sweep (que é lazy e concorrente):

| # | Fase | Tipo | Duração típica | O que acontece |
|---|------|------|----------------|----------------|
| 1 | **Sweep termination** | STW | 10-50 µs | Finaliza qualquer sweep em progresso do ciclo anterior. |
| 2 | **Mark setup** | STW | 10-100 µs | Ativa write barrier global (`writeBarrier.enabled = true`), enfileira roots (globals, stacks via scan em safepoints). |
| 3 | **Concurrent mark** | concorrente | ms-segundos | GC workers (até ~25% dos GOMAXPROCS, ajustável via `GOGC`) rodam em paralelo com a app, consumindo a workqueue de grey objects. *Mutator assist:* se o mutator alocar rápido demais, ele é forçado a fazer parte do trabalho de marcação para não atrasar o ciclo. |
| 4 | **Mark termination** | STW | 10-100 µs (tail: ms) | Drena write barrier buffers remanescentes, completa marcação, desabilita write barrier, computa estatísticas do pacer. |
| 5 | **Concurrent sweep** | concorrente (on-demand) | amortizado | Sweep de spans WHITE acontece preguiçosamente durante alocação do próximo ciclo — cada alloc pode pagar um pouco de sweep. Isso distribui o custo em vez de concentrar numa fase. |

### Duração das pausas ao longo das versões

| Go version | STW típico | Nota |
|------------|------------|------|
| 1.0 (2012) | ~500 ms | Stop-the-world puro, mark-and-sweep serial |
| 1.4 | ~200 ms | Melhorias no scan, ainda STW |
| 1.5 (2015) | ~10 ms | **Concurrent mark/sweep**, Dijkstra insertion barrier, re-scan STW de stacks |
| 1.8 (2017) | **< 1 ms** | **Hybrid barrier** — remove o re-scan STW de stacks |
| 1.12 | < 500 µs | Mark termination mais rápido, melhor paralelização |
| 1.14 (2020) | < 500 µs + preempção assíncrona | Sinais SIGURG forçam safepoints, evitando stalls |
| 1.18 (2022) | < 500 µs + **Pacer redesenhado** | Menos overshoot/undershoot |
| 1.19 (2022) | + **GOMEMLIMIT** | Soft memory cap — substitui memory ballast |
| 1.21+ | < 500 µs (p99) | Estável, evolução incremental |

> **Caveat:** esses números são mediana. A **cauda** (p99.9 de STW) pode ser maior: stacks grandes de goroutines, finalizers, GC assist pathológico. Sempre meça o seu sistema com `runtime/metrics` (campo `/gc/pauses:seconds`).

---

## 5. O Pacer — quando disparar GC

O Pacer é o subsistema do runtime que decide o **quando** do GC. O objetivo conceitual do Pacer é:

> Disparar o ciclo de GC cedo o suficiente para que ele **termine antes do heap atingir o target**, mas tarde o suficiente para **não gastar CPU à toa**.

### Target de heap

Com `GOGC=100` (padrão):

```
heap_target = live_heap × (1 + GOGC/100)
            = live_heap × 2
```

Se o live set estável é 400 MiB, o heap alvo é 800 MiB — o GC deve terminar antes do heap chegar lá. Em prática o Pacer dispara o GC **antes** disso (em ~triggerRatio × heap_target) para ter margem para completar durante a marcação concorrente.

### O loop de controle

O Pacer é um controlador com feedback. Entre ciclos, ele mede:

- **Taxa de alocação do mutator** (bytes alocados / tempo desde último GC)
- **Taxa de scan do GC** (bytes scaneados / CPU-time gasta em marcação)
- **Duração real do último ciclo**

Com essas variáveis, ele estima o **trigger point** (fração do heap alvo em que dispara o próximo ciclo) para aterrissar no target sem overshoot. Em Go 1.18, Michael Knyszek reescreveu o Pacer ([proposal #44167](https://github.com/golang/go/issues/44167)) para reduzir oscilações e melhorar comportamento perto de `GOMEMLIMIT`. Código: [`runtime/mgcpacer.go`](https://github.com/golang/go/blob/master/src/runtime/mgcpacer.go).

### Mutator assist

Se o mutator aloca muito rápido e o GC não vai terminar antes do heap estourar o target, o runtime **penaliza a alocação**: cada `mallocgc` carrega uma **dívida de scan** proporcional ao tamanho alocado. Ao passar de certo limite, o mutator é forçado a fazer scan de sua cota antes de continuar. Isso faz com que **alocações em rajada** pareçam mais lentas (latência por-request visivelmente pior) — um sintoma clássico de Pacer sob stress.

---

## 6. `GOGC` — a alavanca primária

`GOGC` é o **percentual de crescimento tolerado** antes de disparar o próximo GC:

| GOGC | heap_target / live | Comportamento |
|------|---------------------|---------------|
| 50 | 1.5× | Mais ciclos de GC, menos memória, mais CPU em GC. Bom para caixas com pouca RAM. |
| 100 (default) | 2× | Equilíbrio — usa ~25% de CPU em GC, heap 2× steady. |
| 200 | 3× | Menos ciclos, mais memória, menos CPU em GC. Bom para batch jobs. |
| 500+ | 6×+ | Quase nunca dispara — para workloads muito alocantes com RAM sobrando. |
| `off` (-1) | ∞ | **Desabilita GC completamente.** Só para programas curtos ou ferramentas. |

**Trade-off clássico:** memória ↔ CPU. GOGC baixo = gasta mais CPU em GC, heap fica menor. GOGC alto = gasta menos CPU, heap fica maior.

**Como ajustar em produção:**

1. Comece em `GOGC=100` (default).
2. Meça `gc/cpu-fraction` e `gc/pauses:seconds` via `runtime/metrics`.
3. Se CPU de GC > 25% e há RAM sobrando → aumente GOGC.
4. Se memória está pressionada mas CPU sobra → diminua GOGC.
5. **Em billing/latência-crítico:** prefira GOGC mais alto + `GOMEMLIMIT` para evitar STWs frequentes.

Detalhes no [sub-experimento 03](./03-gc-tuning-gogc/).

---

## 7. `GOMEMLIMIT` (Go 1.19+) — o limite soft

`GOMEMLIMIT` é um **limite soft** no total de memória que o runtime do Go tenta manter abaixo, incluindo:

- heap alocado
- stacks de goroutines
- metadados do runtime (spans, mcentral, etc.)
- memória off-heap gerenciada (e.g., bitmaps de GC)

Quando o uso se aproxima de `GOMEMLIMIT`, o Pacer **aperta o trigger** — dispara GC mais cedo do que `GOGC` sozinho faria. Isso permite que o operador diga "você pode usar até 4 GiB, se encostar nisso, faça GC mais agressivo".

**Uso típico:**

```bash
GOMEMLIMIT=3750MiB ./billing-service
# Combina com GOGC:
GOGC=100 GOMEMLIMIT=3750MiB ./billing-service
```

Ou em código:

```go
import "runtime/debug"
debug.SetMemoryLimit(3750 * 1024 * 1024)
```

O **menor** dos dois triggers (o calculado por GOGC e o imposto por GOMEMLIMIT) ganha — ou seja, eles compõem como **AND**: o GC dispara quando *qualquer um* dos dois criteria dita.

### Gotchas

- **Limite muito apertado** (heap live set ~= GOMEMLIMIT): o runtime entra em **GC thrashing** — dispara GC constantemente, gasta 40-60% de CPU em GC, performance cai dramaticamente. Regra: `GOMEMLIMIT` ≥ 2× live set medido.
- **Limite muito frouxo**: efetivamente não faz nada. Use `GOGC` primariamente nesse caso.
- **Não é um limite duro (hard).** Se a aplicação realmente precisar mais memória, o runtime pode ultrapassar — o GOMEMLIMIT é uma meta, não um kill switch. Para hard cap, use cgroups ou OOM killer.

Detalhes no [sub-experimento 05](./05-memory-ballast-and-soft-limit/).

---

## 8. Memory ballast (legado pré-1.19)

Antes de `GOMEMLIMIT`, a Twitch famosamente publicou o [*Go memory ballast*](https://blog.twitch.tv/en/2019/04/10/go-memory-ballast-how-i-learnt-to-stop-worrying-and-love-the-heap-1/) pattern:

```go
func main() {
    // Aloca 10 GiB "artificialmente" no início.
    // Nada usa — fica vivo porque o global retém a referência.
    // Efeito: o Pacer computa heap_target contra live_set = 10 GiB,
    // então GC dispara bem mais tarde, ciclos muito menos frequentes.
    ballast := make([]byte, 10<<30)
    _ = ballast

    runServer()
}
```

**Por que funcionava:** com GOGC=100 e live set real de 500 MiB + ballast de 10 GiB = live set de 10.5 GiB, o heap_target vira 21 GiB. O GC praticamente nunca dispara em carga normal (tudo que aloca cabe dentro dos 21 GiB). Em troca, o processo **aparenta** usar 10 GiB permanentemente — o que é ok se você tem RAM sobrando e quer reduzir CPU/latência de GC.

**Por que é legado:** GOMEMLIMIT faz a mesma coisa **cleanly**, sem mentir para o alocador, sem manter memória viva desnecessariamente. A mesma intenção ("não faça GC frequente enquanto eu estiver abaixo do limite") é expressa diretamente em `GOMEMLIMIT=21GiB GOGC=100`.

Cobrimos o pattern no sub-experimento 05 **por razão histórica e pedagógica** — e também porque legado de serviços antigos ainda usa o hack.

---

## 9. Observabilidade do GC

### `GODEBUG=gctrace=1`

A forma mais barata de ver o GC em ação. Cada linha é um ciclo:

```
gc 12 @2.104s 3%: 0.021+1.8+0.015 ms clock, 0.51+0.72/1.7/0.00+0.38 ms cpu, 32->34->17 MB, 34 MB goal, 0 MB stacks, 0 MB globals, 24 P
```

Interpretação:

- `gc 12` — número do ciclo
- `@2.104s` — tempo desde início do programa
- `3%` — fração de CPU gasta em GC desde o início
- `0.021+1.8+0.015 ms clock` — STW sweep termination + concurrent mark + STW mark termination (wall clock)
- `0.51+0.72/1.7/0.00+0.38 ms cpu` — mesma partição em CPU-time (soma sobre todos os Ps)
- `32->34->17 MB` — heap no início do ciclo → no fim do mark → live set após sweep
- `34 MB goal` — o target que o Pacer calculou
- `24 P` — número de GOMAXPROCS

### `GODEBUG=gcpacertrace=1`

Mais verboso; mostra decisões do Pacer ciclo a ciclo (assist ratios, trigger ratio, etc). Útil quando GOMEMLIMIT está em jogo.

### `runtime/metrics` (programático)

```go
import "runtime/metrics"

samples := []metrics.Sample{
    {Name: "/gc/cycles/total:gc-cycles"},
    {Name: "/gc/cpu-fraction:dimensionless"},
    {Name: "/gc/heap/live:bytes"},
    {Name: "/gc/pauses:seconds"}, // histograma!
}
metrics.Read(samples)
```

Esses devem ser exportados como Prometheus metrics em qualquer serviço de produção.

### `runtime.ReadMemStats` (legado, mais pesado)

Snapshot completo. **Bloqueia** — não use em hot path. Ok para benchmarks (com `runtime.GC()` antes para estabilizar baseline).

---

## 10. Sub-experimentos

| # | Diretório | Demonstra | Status |
|---|-----------|-----------|--------|
| 01 | [`01-tricolor-algorithm/`](./01-tricolor-algorithm/) | Estados tri-color, cenário de race sem barrier, walkthrough com 6 objetos, `gctrace` lido linha a linha | **implementado** |
| 02 | `02-gc-phases/` | STW vs concurrent, medição de pausas via `runtime/metrics`, leitura de traces | planejado |
| 03 | [`03-gc-tuning-gogc/`](./03-gc-tuning-gogc/) | Benchmarks comparando GOGC=50/100/200/off, custo CPU vs frequência GC, ciclos observados | **implementado** |
| 04 | `04-gc-pacer/` | O loop de controle do Pacer, mutator assist em rajada, gcpacertrace | planejado |
| 05 | [`05-memory-ballast-and-soft-limit/`](./05-memory-ballast-and-soft-limit/) | Pattern Twitch, GOMEMLIMIT moderno, interação GOGC×GOMEMLIMIT | **implementado** |

---

## 11. Como rodar

```bash
# Ver GC ao vivo num programa didático
GODEBUG=gctrace=1 go run ./05-garbage-collector/01-tricolor-algorithm/

# Pacer verbose
GODEBUG=gctrace=1,gcpacertrace=1 go run ./05-garbage-collector/01-tricolor-algorithm/

# Benchmarks GOGC
cd 05-garbage-collector/03-gc-tuning-gogc
go test -bench=. -benchmem -count=5

# Benchmarks memory ballast / GOMEMLIMIT
cd 05-garbage-collector/05-memory-ballast-and-soft-limit
go test -bench=. -benchmem -count=5

# Atalhos
make gctrace MOD=05-garbage-collector/01-tricolor-algorithm
make bench   MOD=05-garbage-collector/03-gc-tuning-gogc
```

---

## Recursos

### Talks

- **"Getting to Go: The Journey of Go's Garbage Collector"** — Rick Hudson (ISMM 2018) — leitura obrigatória, conta a história das decisões de design.
- "The Journey of Go's GC" — Rick Hudson (GopherCon 2015)
- "Go memory ballast: How I learnt to stop worrying and love the heap" — Ross Engers (Twitch blog + talk)

### Posts oficiais

- [Getting to Go: GC journey](https://go.dev/blog/ismmkeynote) — ISMM keynote escrito
- [A Guide to the Go Garbage Collector](https://go.dev/doc/gc-guide) — documento de referência oficial
- [Proposal #44167 — Smarter scavenging / new pacer (Go 1.18)](https://github.com/golang/go/issues/44167)
- [Proposal #48409 — Soft memory limit (GOMEMLIMIT, Go 1.19)](https://github.com/golang/go/issues/48409)

### Source do Go

- [`runtime/mgc.go`](https://github.com/golang/go/blob/master/src/runtime/mgc.go) — orquestração principal do ciclo GC
- [`runtime/mbarrier.go`](https://github.com/golang/go/blob/master/src/runtime/mbarrier.go) — write barrier híbrido
- [`runtime/mgcmark.go`](https://github.com/golang/go/blob/master/src/runtime/mgcmark.go) — marcação concorrente e assist
- [`runtime/mgcpacer.go`](https://github.com/golang/go/blob/master/src/runtime/mgcpacer.go) — o Pacer
- [`runtime/mgcsweep.go`](https://github.com/golang/go/blob/master/src/runtime/mgcsweep.go) — sweep concorrente
- [`runtime/mheap.go`](https://github.com/golang/go/blob/master/src/runtime/mheap.go) — integração com o alocador

### Papers clássicos

- Dijkstra, Lamport, Martin, Scholten, Steffens — *On-the-Fly Garbage Collection: An Exercise in Cooperation* (1978)
- Yuasa — *Real-time garbage collection on general-purpose machines* (1990)
- Hudson, Moss — *Incremental Collection of Mature Objects* (1992)

---

## Perguntas para reflexão

1. Por que o barrier híbrido (Dijkstra + Yuasa) elimina o **re-scan STW de stacks** que existia no Go 1.5-1.7? (Dica: quando uma stack é scaneada uma vez, qualquer ponteiro novo que ela insira passa pelo barrier — a stack pode ser considerada "black" para o resto do ciclo.)
2. Num serviço de billing com live set de 400 MiB, `GOGC=100`, taxa de alocação 200 MiB/s — quantos GCs por segundo você espera? (Dica: heap_target = 800 MiB; tempo para chegar lá a 200 MiB/s = 2 s → ciclo a cada ~2 s.)
3. Se você define `GOMEMLIMIT=500MiB` mas o live set real é 400 MiB, o que vai acontecer? (Dica: thrashing — GC dispara quase continuamente tentando segurar heap baixo; CPU vira ~60% GC.)
4. O write barrier está **sempre** ativo, ou só durante a fase de mark? Qual o custo fora da fase? (Dica: há um flag `writeBarrier.enabled` checado em cada escrita — fora da fase é uma única leitura + branch previsto.)
5. Por que o sweep é **concorrente e preguiçoso** em vez de acontecer em uma fase dedicada? (Dica: distribui custo no tempo — cada `mallocgc` paga um pouquinho de sweep, evitando um bloqueio longo.)
6. Por que alocar objetos sem ponteiros (ex.: `[]byte`) é dramaticamente mais barato de GC do que alocar structs com ponteiros, mesmo de tamanho idêntico? (Dica: noscan spans — o GC nem percorre os campos.)

---

## Próximo Módulo

→ [06-concurrency-deep-dive](../06-concurrency-deep-dive/) — a outra metade do runtime: channels, sync, memory model, pitfalls. Juntos, GC + concorrência definem 90% dos bugs de latência em produção.
