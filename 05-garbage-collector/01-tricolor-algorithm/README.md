# 05-01 — O Algoritmo Tri-Color, passo a passo

> Este é o sub-experimento conceitual. Não há benchmarks — há um **grafo de 6 objetos**, um **walkthrough de estados**, um **race scenario** que prova por que write barriers são obrigatórios, e um `main.go` que aloca e força GC para que você veja o `gctrace` mudando em tempo real.

---

## 1. O problema que tri-color resolve

Em GC **mark-and-sweep serial** (não concorrente), a ideia é simples:

1. **Mark**: a partir das raízes (globals + stacks), faça DFS no grafo de objetos, marcando cada um que for alcançado.
2. **Sweep**: percorra todo o heap; qualquer objeto não marcado é lixo, libere.

Funciona perfeitamente — **desde que o mutator esteja pausado** durante o mark. O GC do Go 1.0 fazia exatamente isso, e as pausas chegavam a 500 ms.

O desafio: **como fazer mark com o mutator rodando em paralelo**, sem que o mutator "esconda" objetos vivos ou faça o GC colecionar objetos ainda alcançáveis?

A resposta é a **abstração tri-color de Dijkstra (1978)**, que estende mark-and-sweep com uma máquina de estados explícita.

---

## 2. Os três estados

| Cor | Significado | Fim do ciclo implica |
|-----|-------------|----------------------|
| **WHITE** | Ainda não foi alcançado pelo scan. Candidato a ser coletado. | Lixo → free |
| **GREY** | Foi alcançado, mas seus filhos **ainda não foram processados**. Está na workqueue. | Não pode sobrar grey no fim — seria bug |
| **BLACK** | Foi alcançado e **todos seus filhos já foram enfileirados/processados**. | Vivo → mantém |

A cada momento, todo objeto do heap está em **exatamente um** estado. A transição é monotônica: WHITE → GREY → BLACK. Nunca volta.

### A invariante fundamental (tri-color invariant)

> **Nenhum objeto BLACK aponta para um objeto WHITE.**

Equivalentemente: todo ponteiro BLACK→? aponta para GREY ou para outro BLACK. Objetos WHITE só podem ser alcançados a partir de GREY (ou não alcançados, caso em que são lixo).

Se essa invariante for mantida ao longo de toda a marcação, então no fim:

- BLACK = tudo vivo (nada vivo escapou, porque grey que apontasse para branco viraria grey também)
- WHITE = garantidamente inalcançável a partir de qualquer vivo → seguro liberar

---

## 3. Walkthrough — 6 objetos, passo a passo

Considere o seguinte grafo inicial (seta = ponteiro):

```
            ROOT (stack)
              │
              ▼
         ┌────A────┐
         │         │
         ▼         ▼
         B         C
         │         │
         ▼         ▼
         D         E
                   │
                   ▼
                   F

  Objetos: A, B, C, D, E, F   (F está ligado só via E)
  Todos começam WHITE.
  ROOT é a stack — não é um objeto no heap, mas aponta para A.
```

### Passo 0 — Início do ciclo

```
A: WHITE   B: WHITE   C: WHITE   D: WHITE   E: WHITE   F: WHITE
Workqueue (grey): []
```

O GC começa. Ele pinta as **raízes** de GREY — no nosso caso, A (alcançado pela stack).

### Passo 1 — Root shading

```
A: GREY    B: WHITE   C: WHITE   D: WHITE   E: WHITE   F: WHITE
Workqueue: [A]
```

### Passo 2 — Worker pega A

O worker desenfileira A, scaneia seus campos (A → B, A → C), pinta B e C como GREY, e finaliza A como BLACK:

```
A: BLACK   B: GREY    C: GREY    D: WHITE   E: WHITE   F: WHITE
Workqueue: [B, C]
```

Observe: **A aponta para B e C, que são GREY** — invariante preservada (BLACK não aponta para WHITE).

### Passo 3 — Worker pega B

B é scaneado: B → D. D vira GREY, B vira BLACK.

```
A: BLACK   B: BLACK   C: GREY    D: GREY    E: WHITE   F: WHITE
Workqueue: [C, D]
```

### Passo 4 — Worker pega C

C → E. E vira GREY, C vira BLACK.

```
A: BLACK   B: BLACK   C: BLACK   D: GREY    E: GREY    F: WHITE
Workqueue: [D, E]
```

### Passo 5 — Worker pega D

D não tem filhos (ou todos já foram processados). D vira BLACK diretamente.

```
A: BLACK   B: BLACK   C: BLACK   D: BLACK   E: GREY    F: WHITE
Workqueue: [E]
```

### Passo 6 — Worker pega E

E → F. F vira GREY, E vira BLACK.

```
A: BLACK   B: BLACK   C: BLACK   D: BLACK   E: BLACK   F: GREY
Workqueue: [F]
```

### Passo 7 — Worker pega F

F sem filhos. F vira BLACK.

```
A: BLACK   B: BLACK   C: BLACK   D: BLACK   E: BLACK   F: BLACK
Workqueue: []
```

### Passo 8 — Mark termination + sweep

Workqueue vazia. A marcação terminou. O sweep percorre o heap:

- Todo objeto BLACK → resetado para WHITE (para o próximo ciclo), **mantido**.
- Todo objeto WHITE → liberado.

No nosso exemplo, todos estão BLACK → nada é coletado. Correto: todos eram alcançáveis a partir da raiz.

### Variação — um objeto morre

Suponha que durante o mark, **o mutator não mexe no grafo** mas havia um objeto G totalmente desligado desde antes:

```
G: WHITE  (não aparece em nenhum ponteiro)
Workqueue nunca descobre G.
Fim do ciclo: G continua WHITE → sweep libera G.
```

---

## 4. O problema: mutator concorrente

Tudo acima assumiu que o **grafo não muda durante o mark**. Em GC concorrente, o grafo muda o tempo todo — o mutator está rodando, atribuindo ponteiros.

Vamos reproduzir o race clássico. Retomando o ponto após o **Passo 4**:

```
A: BLACK   B: BLACK   C: BLACK   D: GREY    E: GREY    F: WHITE
Workqueue: [D, E]
```

Agora o mutator faz:

```go
// Mutator: move F de E para A (direto), e remove de E
A.newField = E.child  // A.newField = ponteiro para F
E.child = nil         // E não aponta mais para F
```

**Sem write barrier**, o GC não sabe de nada. O worker continua:

- Passo 5: pega D → BLACK. Workqueue: [E].
- Passo 6: pega E → scaneia campos. E.child agora é **nil** (mutator apagou). E vira BLACK **sem ter enfileirado F**.
- Workqueue vazia. Mark termina.

Estado final:
```
A: BLACK (com ponteiro para F via newField)
B, C, D, E: BLACK
F: WHITE   ← ainda!
```

**Sweep libera F.** Mas A ainda aponta para ele. **Use-after-free.**

Esse é o cenário que o write barrier evita.

---

## 5. Write barrier na prática

Com o barrier híbrido do Go, a atribuição `A.newField = E.child` **não** é feita diretamente — o compilador insere:

```go
// Pseudo-código do que o compilador gera:
writebarrier(&A.newField, E.child)   // shade tanto o antigo (A.newField, era nil) quanto o novo (E.child = ponteiro para F)
A.newField = E.child
```

O `shade(F)` pinta F de GREY. F entra na workqueue. Quando o worker processar F, F vira BLACK. Sweep não libera. Invariante preservada.

Detalhe: o barrier não precisa correr sempre — só durante a fase de mark. Fora dela, a função `writebarrier` é uma no-op (governada por `writeBarrier.enabled` em [`runtime/mbarrier.go`](https://github.com/golang/go/blob/master/src/runtime/mbarrier.go)). O custo fora do ciclo é ~1 ns (check + branch previsto). Durante o ciclo, ~10-20 ns por escrita.

### Por que "híbrido"?

- **Dijkstra (insertion) sozinho**: o barrier shade o **novo** valor inserido. Protege do cenário acima. **Mas**: exige re-scan de stacks no final (stacks são escritas sem barrier). Era o que Go fazia até 1.7, e o re-scan era STW — ~100ms para apps grandes.
- **Yuasa (deletion) sozinho**: shade o **antigo** valor antes de sobrescrever. Não exige re-scan de stacks, mas pode manter **floating garbage** (objetos que acabaram de ficar inalcançáveis no meio do ciclo mas são preservados até o próximo).
- **Híbrido (Go 1.8+)**: faz **os dois** — shade antigo **e** novo. O custo é 2 shades por escrita em vez de 1, em troca da eliminação completa do re-scan STW. Trade vencedor: pausas caíram de ~100ms para ~1ms.

Código exato em [`runtime/mbarrier.go`, função `wbBufFlush` e `shade`](https://github.com/golang/go/blob/master/src/runtime/mbarrier.go).

---

## 6. Lendo o `gctrace` do `main.go`

Ao rodar `GODEBUG=gctrace=1 go run .`, cada linha é um ciclo. Anatomia:

```
gc 5 @0.312s 2%: 0.012+0.91+0.021 ms clock, 0.29+0.18/0.87/0.00+0.50 ms cpu, 12->13->7 MB, 14 MB goal, 0 MB stacks, 0 MB globals, 24 P
```

Decomposto:

| Campo | Valor | Significado |
|-------|-------|-------------|
| `gc 5` | 5 | número do ciclo desde início |
| `@0.312s` | 312 ms | tempo desde início do programa |
| `2%` | 2% | CPU acumulado gasto em GC |
| `0.012+0.91+0.021 ms clock` | 0.012 ms STW sweep termination + 0.91 ms mark concorrente + 0.021 ms STW mark termination (wall clock) |
| `0.29+0.18/0.87/0.00+0.50 ms cpu` | STW_sweep_cpu + assist_cpu/bg_cpu/idle_cpu + STW_mark_cpu (soma em todos os Ps) |
| `12->13->7 MB` | 12 MB heap ao **início** do mark → 13 MB ao **fim** do mark → 7 MB de live set pós-sweep |
| `14 MB goal` | heap target calculado pelo Pacer |
| `0 MB stacks` | stacks de goroutines escaneadas |
| `0 MB globals` | globals escaneados |
| `24 P` | GOMAXPROCS |

**O que olhar em produção:**

1. Frequência (delta de `@...s` entre ciclos) — indica pressão de alocação.
2. `...%` CPU — se > 25%, o GC está gastando mais do que o esperado.
3. Pausa total = soma dos STWs (primeiro e terceiro número do "clock") — alvo < 1 ms.
4. Diferença entre `goal` e o heap final — se `goal` é muito maior, live set cresceu rápido (Pacer fez overshoot ou há leak).

---

## 7. Rodando o experimento

```bash
# Visão básica
GODEBUG=gctrace=1 go run .

# Com decisões do Pacer
GODEBUG=gctrace=1,gcpacertrace=1 go run .

# Forçando GC mais frequente para ver efeito
GOGC=10 GODEBUG=gctrace=1 go run .

# Desabilitando GC (veja heap crescer sem controle)
GOGC=off go run .
```

Observações esperadas:

- Com `GOGC=100` (default) o programa dispara ~10-20 GCs durante sua execução.
- Com `GOGC=10` (muito agressivo), você verá **muito mais ciclos**, pausas somadas maiores, heap menor.
- Com `GOGC=off`, nenhum ciclo — heap cresce monotonicamente até você quit o programa.

O programa é intencionalmente simples: cria árvores, descarta, cria de novo. Isso **produz lixo de curta duração** — cenário típico de RPC handlers em billing.

---

## 8. Perguntas para reflexão

1. No Passo 6 do walkthrough sem barrier, se o worker processasse E **antes** do mutator reorganizar os ponteiros, haveria bug? (Dica: pense em ordem temporal — o bug depende do mutator intervir no meio.)
2. Se um objeto nasce **durante** a fase de mark (o mutator aloca algo novo), de que cor ele começa? (Resposta: BLACK — "alocação preta". Evita que objetos novinhos sejam liberados só porque não foram scaneados.)
3. Por que o barrier não é usado em **escritas na stack**? (Dica: stacks são scaneadas inteiras em safepoints; barrier em stack seria overhead desnecessário. É parte do design que permite pausas curtas.)
4. Em um GC generacional (que Go **não** implementa), o que mudaria no algoritmo tri-color? (Dica: gerações + cross-generational barrier — Go prefere não pagar essa complexidade.)
5. Se você tivesse que projetar GC para billing (latência-crítico), escolheria concorrente (Go) ou compactador (JVM G1)? Quais trade-offs?

---

## Referências

- Dijkstra et al., *On-the-Fly Garbage Collection: An Exercise in Cooperation* (1978) — o paper original.
- [Rick Hudson, "Getting to Go"](https://go.dev/blog/ismmkeynote) — design do GC do Go, bem contado.
- [`runtime/mgc.go`](https://github.com/golang/go/blob/master/src/runtime/mgc.go) — orquestração do ciclo.
- [`runtime/mbarrier.go`](https://github.com/golang/go/blob/master/src/runtime/mbarrier.go) — o barrier híbrido.
- [Go GC Guide](https://go.dev/doc/gc-guide) — referência oficial, ótimo para consulta.
