# 05-02 — As Quatro Fases do GC em Detalhe

> Pausas STW em Go moderno (1.20+) são **sub-milissegundo em 99% dos serviços**. Isso não é mágica: é a combinação de um coletor mark-sweep concorrente tricolor com hybrid write barrier e duas STWs curtas que delimitam um longo intervalo onde o mutator e o GC rodam em paralelo. Este sub-experimento abre o coletor em suas quatro fases, quantifica o que cada uma faz, e lê um `gctrace` linha a linha.

---

## 1. Visão geral

Cada ciclo de GC em Go tem quatro fases, nomeadas no próprio código-fonte ([`runtime/mgc.go`](https://github.com/golang/go/blob/master/src/runtime/mgc.go)):

```
┌─────────────────────┐   ┌─────────────────────┐   ┌─────────────────────┐   ┌─────────────────────┐
│ 1. Sweep termination│   │ 2. Mark setup (STW) │   │ 3. Concurrent mark  │   │ 4. Mark termination │
│    (STW)            │──►│    - habilita WB    │──►│    + sweep do anterior│──►│    (STW)            │
│    - finaliza sweep │   │    - scan roots STW │   │    - rescan stacks   │   │    - flush assist   │
│    do ciclo anterior│   │                     │   │    - drain mark queue│   │                     │
└─────────────────────┘   └─────────────────────┘   └─────────────────────┘   └─────────────────────┘
   dezenas µs típico         dezenas µs típico         ~0.5-5 ms típico         dezenas µs típico
                                                     (cresce com heap)
```

Após a fase 4, o coletor entra em **sweep concorrente** — memória varrida sob demanda conforme o mutator aloca (`mcentral.cacheSpan`). Não é uma "fase" no sentido estrito; é um estado.

**STW total acumulado por ciclo** no Go 1.20+: tipicamente **50-500 µs**, tempo concorrente varia de **1 ms a vários ms**.

---

## 2. Fase 1 — Sweep termination (STW)

**Objetivo:** garantir que qualquer span do ciclo anterior ainda não varrido seja processado antes de iniciar o novo ciclo.

**Por que STW:** o novo ciclo vai remarcar o heap inteiro; é preciso que a fronteira entre "ciclo N-1 terminou" e "ciclo N começou" seja consistente para todas as goroutines.

**O que acontece:**

1. Todas as goroutines são suspensas em safe-points.
2. Qualquer span no estado "need to sweep" é finalizado (geralmente zero em regime estável — sweep concorrente acompanha).
3. Coloca flags de transição.

**Duração típica:** dezenas de microssegundos. Em heaps grandes com muito sweep pendente (ex.: após `runtime.GC()` forçado em heap de 10 GB), pode chegar a 1 ms.

---

## 3. Fase 2 — Mark setup / scan roots (STW)

**Objetivo:** iniciar a nova fase de marcação a partir de um snapshot consistente das raízes (stacks, globals, finalizers, registers).

**O que acontece:**

1. Todas as goroutines já estão suspensas (vinda da fase 1).
2. Habilita **write barriers**: a partir daqui, todo `ptr = &obj` no mutator é interceptado.
3. Scan das raízes:
   - Globals (BSS + data) — iterados por info de tipo.
   - Stacks das goroutines — todas são escaneadas, usando stack maps gerados pelo compilador.
   - Finalizers pendentes.
4. Objetos apontados pelas raízes são marcados **cinza** (na fila de trabalho).
5. Unpause goroutines → mutator retoma, mas agora com write barrier ativo.

**Duração típica:** dezenas de µs em serviços com poucos goroutines e pouco global state; pode chegar a **centenas de µs a ms** em processos com **dezenas de milhares de goroutines** (cada stack é uma raiz que precisa ser scaneada).

> Em Go 1.14+, o scan de stacks foi movido para a fase concorrente (stack scanning é feito goroutine-a-goroutine, em paralelo com mark). A "fase 2 STW" atual é essencialmente o setup: habilitar WB, scan de globals curto, transição de estado. Por isso as STWs modernas são tão pequenas.

---

## 4. Fase 3 — Concurrent mark (+ sweep do ciclo anterior rodando em paralelo)

**Objetivo:** percorrer o grafo de objetos alcançáveis a partir das raízes, marcando cada um, **sem parar o mutator**.

**O que acontece:**

1. Goroutines de **mark workers** rodam em paralelo com o mutator. Por padrão, o runtime dedica ~25% do throughput de CPU às mark workers (`gcBackgroundUtilization`).
2. Stack scanning é feito goroutine-a-goroutine em paralelo.
3. Cada mark worker drena a **mark queue**: tira um objeto cinza, marca ele preto, enfileira seus filhos como cinza.
4. **Write barriers ativos**: qualquer mutação do tipo `ptrField = ptr` durante essa fase é interceptada pelo **hybrid write barrier** (ver §6), garantindo que o grafo não perca objetos.
5. **GC assist**: goroutines do mutator que alocam rápido demais pagam o "pedágio" marcando objetos — `gcAssistAlloc` em `runtime/mgcmark.go`. Isso mantém o pacer em feedback estável (ver 05-04).
6. Em paralelo, **sweep concorrente do ciclo anterior** pode ainda estar ocorrendo.

**Duração:** **a única fase com duração dominante**. Em heaps de centenas de MiB a GiB, varia de 0.5 ms a dezenas de ms dependendo de:
- Tamanho do live heap (objetos a marcar).
- Densidade de ponteiros (maps com muitos entries intensivos).
- Contenção de CPU com o mutator.

**A fase 3 é concorrente** — o throughput do mutator é reduzido (~25% para mark workers + assist), mas **a latência de qualquer goroutine individual é mínima** se ela não alocar muito.

---

## 5. Fase 4 — Mark termination (STW)

**Objetivo:** finalizar marcação e transicionar para sweep. Garantir que a mark queue esteja vazia e o heap inteiro esteja em estado preto/branco consistente.

**O que acontece:**

1. STW global.
2. Drena qualquer item remanescente da mark queue (os write barriers podem ter enfileirado objetos ainda cinzas).
3. Finaliza stats, contabiliza live heap, atualiza o pacer para o próximo target.
4. Desabilita write barrier.
5. Transiciona o estado do heap de "marking" para "sweeping".
6. Unpause.

**Duração típica:** dezenas de µs. Ocasionalmente picos se a mark queue estava grande no momento da transição.

---

## 6. Write barriers: o que garante correção concorrente

Marcação concorrente com mutator rodando tem um perigo: o mutator pode reorganizar ponteiros de tal jeito que um objeto **alcançável** não seja marcado.

Exemplo clássico ("lost object"):

```
Antes do mark, heap:
  A (preto) ──► B (branco) ──► C (branco)

Mutator faz:
  A.ptr = C   (A agora aponta direto para C)
  B.ptr = nil (B esquece de C)

GC continua:
  A foi marcado preto; GC não vai revisitar A.
  B (branco) → não será marcado.
  C → como A.ptr mudou durante mark, GC precisa saber.
  ▶ Sem write barrier, C ficaria branco e seria coletado erradamente.
```

### Hybrid write barrier (Go 1.8+)

O runtime Go usa uma combinação **Dijkstra (insertion) + Yuasa (deletion)**, chamada *hybrid*:

- **Dijkstra (insertion)**: quando `slot = ptr` acontece durante mark, marca `ptr` como cinza (é uma nova aresta; o destino deve ser visto).
- **Yuasa (deletion)**: adicionalmente marca o **valor antigo** de `slot` como cinza (para garantir que objetos ainda referenciáveis via outra aresta não se percam).

Na prática Go **não precisa do Dijkstra** para objetos já no heap durante mark concorrente — usa Yuasa sozinho após stack scan. Mas durante janelas específicas (stacks sem scan recente), usa ambos. Por isso o nome "hybrid".

**Impacto do write barrier:** cada atribuição `struct.ptr = ...` durante mark concorrente custa ~5-15 ns extra (inline fast path, slow path chama `runtime.wbBufFlush`). Desliga automaticamente fora da fase mark.

Código: [`runtime/mwbbuf.go`](https://github.com/golang/go/blob/master/src/runtime/mwbbuf.go), [`runtime/mgcmark.go`](https://github.com/golang/go/blob/master/src/runtime/mgcmark.go) (`gcmarknewobject`).

---

## 7. Interpretando `GODEBUG=gctrace=1`

Exemplo de linha:

```
gc 12 @0.543s 3%: 0.018+1.4+0.034 ms clock, 0.43+0.12/1.2/0.30+0.82 ms cpu, 45->47->20 MB, 46 MB goal, 0 MB stacks, 0 MB globals, 24 P
```

Campo a campo:

| Token                | Significado                                                    |
|----------------------|----------------------------------------------------------------|
| `gc 12`              | 12º ciclo desde o start do processo                            |
| `@0.543s`            | tempo desde start quando o ciclo começou                       |
| `3%`                 | CPU-fraction acumulada gasta em GC (vs tempo total do processo)|
| `0.018+1.4+0.034 ms clock` | `sweep_term + mark_conc + mark_term` em wall clock         |
| `0.43+0.12/1.2/0.30+0.82 ms cpu` | STW1 CPU + (assist/dedicated/idle) concurrent + STW2 CPU |
| `45->47->20 MB`      | `live_before → peak_during → live_after`                       |
| `46 MB goal`         | heap target que o pacer estimou pra este ciclo                 |
| `0 MB stacks`        | memória em stacks das goroutines                               |
| `0 MB globals`       | scanned globals                                                |
| `24 P`               | número de P (processors) ativos                                |

**Red flags operacionais:**

- **CPU fraction > 20%**: GC comendo CPU demais — considerar aumentar `GOGC` ou `GOMEMLIMIT`.
- **STW termination > 10 ms**: heap enorme + muitos objetos → considerar reduzir allocação.
- **live_after ≫ live_before**: retenção inesperada (leak suspeito ou cache crescendo).
- **peak ≫ goal**: pacer undershoot — comum com bursts de alocação; investigar se `GOMEMLIMIT` está ativo e funcional.

---

## 8. Timeline ASCII — mutator vs GC

```
Mutator (G1..Gn)
│████████████████░░░░░░░░░░░░░░░░░░░░░░░░░░██████████████  ← throughput
│                ├─ STW1 ─┤                  ├─ STW2 ─┤
│                         ├──── mark conc ──┤
│                    (goroutines continuam, mas assist e write barrier ativos)
└────────────────────────────────────────────────────────► tempo
  alocando          sweep          concurrent            sweep
  steady-state      termination    mark + sweep prev    concurrent
                    (STW)          (paralelo com mutator)
```

---

## 9. Como rodar

```bash
make test MOD=05-garbage-collector/02-gc-phases
# ou
cd 05-garbage-collector/02-gc-phases
go test -v -run=TestObserveGCPhases

# Com trace do GC para ver fases:
GODEBUG=gctrace=1 go test -v -run=TestObserveGCPhases 2>&1 | tail -30

# Benchmark alocando em paralelo:
go test -bench=BenchmarkAllocDuringGC -benchmem -count=5

# Trace binário para visualização no go tool trace:
go test -bench=BenchmarkAllocDuringGC -trace=trace.out -count=1
go tool trace trace.out
```

---

## 10. O que os testes medem

### `TestObserveGCPhases`

Aloca ~100 MB em lixo curto-vivo, força `runtime.GC()`, lê `runtime.ReadMemStats().PauseNs` e reporta:

- Total de STW cumulativo nos últimos N ciclos.
- Wall-clock vs STW (revela o quanto é concorrente).
- `GCCPUFraction` — fração acumulada de CPU em GC.

### `BenchmarkAllocDuringGC`

Aloca continuamente enquanto o GC roda em background. Mede o **throughput hit** do mutator durante mark concorrente vs momentos sem GC (via `GOGC=off` como controle).

### Caveat: medição de pausas GC é ruidosa

- `PauseNs` é o mais confiável (reporta STW exato do último ciclo), mas é um array circular de 256 entradas — ciclos velhos são sobrescritos.
- Wall-clock via `time.Since` em torno de `runtime.GC()` inclui schedule delays.
- CPU scaling, outras cargas na máquina, cooldown entre runs — tudo afeta.
- **Regra**: rodar `count=5` e olhar medianas, não min/max.

---

## 11. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkAllocDuringGC-24        139.1 ns/op    8.5% gcCPU    607 gcCycles/bench    1 KB/op  1 alloc/op
BenchmarkAllocDuringGC_NoGC-24   399.5 ns/op    0.0% gcCPU      0 gcCycles/bench    1 KB/op  1 alloc/op
```

### Leitura — o resultado contra-intuitivo

**Com GC ativo: 139 ns/op. Sem GC (GOGC=off): 399 ns/op. GC é 2.9× MAIS RÁPIDO.**

Isso inverte a intuição de "GC custa trabalho, desligar é mais rápido". Por quê?

1. **Sem GC, o heap cresce sem parar.** Cada alocação busca uma nova página no `mheap`, eventualmente tocando memória nunca tocada antes → **page fault** + **TLB miss** por página nova. Esse overhead de "tocar memória fresca" custa ~200-300 ns/op no nosso benchmark.
2. **Com GC ativo, o alocador reutiliza páginas.** Após o GC coletar, o mcache tem slots livres em páginas já mapeadas e quentes no TLB → alocação é pointer-bump de ~100 ns.
3. **8.5% gcCPU = o GC rouba 8.5% da CPU**, mas o restante roda ~3× mais rápido em memória reutilizada. Net gain positivo.

**Moral:** "desligar o GC para ir mais rápido" é tentador e quase sempre errado. O GC não é apenas custo — é reciclagem que mantém o allocador eficiente. `GOGC=off` só faz sentido em processos curtos (build tools, CLIs que rodam em segundos) onde a retenção é irrelevante.

---

## 12. Implicação para billing / alta escala

- **SLA de latência p99.9 < 50 ms** é viável em Go para handlers que alocam conservadoramente — o GC contribui no máximo 1 ms de pausa por ciclo em heaps de até 1 GiB.
- **Operações síncronas sob lock**: evitar alocação pesada durante lock, pois assist pode ser ativado e multiplicar latência.
- **Stack scanning** é proporcional ao número de goroutines — pools de 100k goroutines pagam caro; migrar para worker pools reduz overhead.
- **Finalizers** são scaneados como raízes; seu uso excessivo estende a fase 2 STW.
- **Write barrier overhead** é invisível no profile simples; aparece em `runtime.gcWriteBarrier` em CPU profiles — se for > 5% do total, o código tem muita mutação de ponteiros durante mark.

---

## 13. Perguntas para reflexão

1. Por que stack scanning foi movido para a fase concorrente no Go 1.14? (Dica: STW proporcional ao número de goroutines era o bottleneck.)
2. O que acontece com um objeto criado **durante** a fase 3? Ele é marcado? (Dica: `gcmarknewobject` — novos objetos nascem marcados como alive.)
3. Como o hybrid write barrier evita o "lost object problem" do exemplo em §6? Trace a execução.
4. `GCCPUFraction` reporta "1%" — é bom ou ruim? (Dica: depende da sua tolerância a memória — baixo CPU + heap crescente pode indicar GOGC alto demais.)
5. Por que `runtime.GC()` em benchmark distorce resultados? (Dica: força sweep termination + mark completo fora do pacer; o próximo ciclo pode ter comportamento atípico.)

---

## Referências

- [`runtime/mgc.go`](https://github.com/golang/go/blob/master/src/runtime/mgc.go) — orquestração do ciclo
- [`runtime/mgcmark.go`](https://github.com/golang/go/blob/master/src/runtime/mgcmark.go) — mark workers, assist
- [`runtime/mwbbuf.go`](https://github.com/golang/go/blob/master/src/runtime/mwbbuf.go) — write barrier buffer
- [Go GC Guide](https://go.dev/doc/gc-guide)
- [Go 1.5 concurrent GC design doc (Austin Clements)](https://docs.google.com/document/d/16Y4IsnNRCN43Mx0NZc5YXZLovrHvvLhK_h0KN8woTO4/)
- [Hybrid write barrier proposal (Go 1.8)](https://github.com/golang/proposal/blob/master/design/17503-eliminate-rescan.md)
