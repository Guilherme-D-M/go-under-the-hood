# 06-03 — Select Statement: `selectgo`, fairness e o custo por caso

`select` é o primitivo de **multiplexação** do Go. Parece simples (syntactic sugar sobre `switch`), mas sob o capô é o mecanismo mais sofisticado do runtime de channels: um protocolo de lock multi-canal anti-deadlock, um shuffle aleatório para fairness, e duas passagens de tentativa (poll não-bloqueante + parking em N waitqueues). Este experimento mede o custo por case e prova a aleatoriedade da escolha.

---

## 1. O que o compilador gera

Para cada `select`, o compilador (`cmd/compile/internal/walk/select.go`) gera:

1. Um array `[]scase` — uma struct por case (channel pointer + elemento + direção send/recv).
2. Um array de ordens auxiliares: `pollorder` (randomizado) e `lockorder` (por endereço de hchan).
3. Uma chamada a `runtime.selectgo(cas0 *scase, order0 *uint16, ncases int)`.

```go
// runtime/select.go (simplificado)
type scase struct {
    c    *hchan          // canal do case (nil se default)
    elem unsafe.Pointer  // destino do recv ou origem do send
}

func selectgo(cas0 *scase, order0 *uint16, ncases int) (int, bool) {
    cases := (*[]scase)(unsafe.Pointer(&cas0))[:ncases:ncases]
    pollorder := order0[:ncases:ncases]
    lockorder := order0[ncases : ncases*2 : ncases*2]

    // 1) Shuffle pollorder usando fastrandn(i+1) — Fisher-Yates parcial.
    for i := 1; i < ncases; i++ {
        j := fastrandn(uint32(i + 1))
        pollorder[i] = pollorder[j]
        pollorder[j] = uint16(i)
    }

    // 2) Ordena lockorder por endereço de hchan (heap sort para evitar alloc).
    //    Evita deadlock em multi-lock: ordem total consistente entre todas as Gs.

    // 3) Adquire todos os locks em lockorder.

    // 4) PASS 1 — poll não-bloqueante: visita cases em pollorder, testa se algum
    //    está pronto (buffer tem espaço/elemento, peer parkado, closed etc.).
    //    Se achou → executa, libera locks, retorna.

    // 5) Se há `default`, libera locks, retorna o índice do default.

    // 6) PASS 2 — parking: cria um sudog para CADA case, enfileira em
    //    cada c.sendq ou c.recvq. Libera todos os locks. gopark.

    // 7) Quando alguma G externa acorda este select (goready),
    //    desenfileira os sudogs dos OUTROS cases (cleanup crítico!).
    //    Retorna o índice do case que ganhou.
}
```

### Por que a ordem aleatória

Se `pollorder` fosse fixo (ex: índice textual), um `select` em loop tight com canais sempre prontos sempre escolheria o primeiro. Isso:

- **Causaria starvation**: cases posteriores nunca selecionados.
- **Tornaria o comportamento frágil**: uma troca na ordem textual mudaria a semântica de throughput.

O shuffle garante **fairness probabilística**: se K cases estão prontos, cada um tem probabilidade 1/K de ser escolhido a cada iteração. Não é estritamente uniforme em distribuições de longo prazo (o shuffle é parcial), mas é suficiente para eliminar viés sistemático.

### Por que lockorder por endereço

Multi-channel select exige adquirir o `lock` interno de **cada** `hchan` envolvido. Se a ordem de aquisição variasse entre goroutines, surgiriam ciclos de lock (classic deadlock). Ordenando por endereço (critério totalmente ordenado globalmente), todas as goroutines seguem a mesma sequência → sem ciclos → sem deadlock.

---

## 2. O custo por case — O(n)

Cada case paga:

- **Poll pass 1**: 1 check do estado do canal (closed? buffer ready? peer parkado?). ~2-5 ns por case.
- **Lock**: adquire/libera o `hchan.lock`. O `lockorder` minimiza contenção mas não elimina o custo (~5-10 ns por lock).
- **Pass 2 (se parkar)**: aloca 1 sudog, enfileira em sendq/recvq. Ao acordar, percorre novamente para desenfileirar dos N-1 cases perdedores. O(N) fixo.

**Implicação:** um `select` com 100 cases **não é** 100× mais lento que um `select` com 2 cases em termos de latência por iteração — mas o crescimento é aproximadamente linear. Para hot paths, mantenha o número de cases pequeno (≤ 4-8). Para fan-in de muitos canais, considere goroutines intermediárias que consolidam em menos canais.

---

## 3. `select` com `default` = non-blocking

```go
select {
case v := <-ch:
    use(v)
default:
    // canal não está pronto; continua sem bloquear
}
```

Implementação: o runtime detecta o case `default` e **pula o pass 2** (parking). Faz apenas o pass 1; se nenhum case real está pronto, retorna o índice do default. Custo ≈ O(n) do pass 1 sem alloc de sudog.

### Usos canônicos

- **Drenar canal sem bloquear**: `for { select { case v := <-ch: use(v); default: return } }`
- **Try-send sem bloquear**: `select { case ch <- v: default: /* buffer cheio → descartar ou log */ }`
- **Check de contexto em hot path**: `select { case <-ctx.Done(): return; default: }` — custa ~5-10 ns quando não cancelado.

**Armadilha:** `for select-default` em busy-loop é um anti-padrão. Queima CPU. Se precisa polling, use `time.Ticker`.

---

## 4. `select` com `time.After` — a goroutine vazada

```go
select {
case v := <-ch:
    use(v)
case <-time.After(5 * time.Second):
    log.Println("timeout")
}
```

**Problema subtil:** `time.After(d)` cria um **novo timer + canal** a cada chamada. Se o case do timer **não** for escolhido (ex: ch entregou antes), o timer **continua correndo** até expirar (5s depois) e então envia no canal — que ninguém lê. A goroutine do timer fica viva por até `d` tempo.

Em loops hot (ex: `for { select { case <-ch: ...; case <-time.After(1*time.Hour): } }`), isso acumula timers ociosos → pressão no GC, memory footprint crescente.

### Solução canônica

```go
t := time.NewTimer(d)
defer t.Stop()

select {
case v := <-ch:
    // Se o timer não foi usado, para e drena.
    if !t.Stop() {
        <-t.C
    }
    use(v)
case <-t.C:
    log.Println("timeout")
}
```

Desde **Go 1.23**, `time.After` e `Timer` foram parcialmente reformulados: timers não mais vazam se o canal não for consumido, porque o runtime GC-colleta o timer junto com a goroutine dona. Em **Go 1.24**, a correção é mais robusta ainda. Mas o padrão de `NewTimer + Stop` continua sendo a forma idiomática de código defensivo.

---

## 5. Padrões canônicos

### Fan-in: merge de múltiplos canais

```go
func fanIn[T any](chans ...<-chan T) <-chan T {
    out := make(chan T)
    var wg sync.WaitGroup
    for _, c := range chans {
        wg.Add(1)
        go func(c <-chan T) {
            defer wg.Done()
            for v := range c { out <- v }
        }(c)
    }
    go func() { wg.Wait(); close(out) }()
    return out
}
```

Alternativamente com `select` estático quando o número de canais é conhecido em tempo de compilação:

```go
for {
    select {
    case v := <-a: out <- v
    case v := <-b: out <- v
    case v := <-c: out <- v
    case <-done: return
    }
}
```

Se o número é dinâmico, a versão com goroutines + fan-in é preferível a `reflect.Select` (que funciona mas é 10-20× mais lento).

### Done-channel pattern — cancelamento hierárquico

```go
func worker(done <-chan struct{}) {
    for {
        select {
        case <-done:
            return
        case task := <-tasks:
            process(task)
        }
    }
}
```

O `done` é o canal de cancelamento global. Fechar `done` (não enviar — fechar!) acorda **todos** os receivers simultaneamente (broadcast). Padrão usado internamente por `context.Context.Done()`.

### Non-blocking send em channel de log

```go
select {
case logCh <- entry:
    // enfileirado
default:
    atomic.AddInt64(&logsDropped, 1)  // canal cheio → descarta + métrica
}
```

Clássico em billing: preferível perder um log a parar o hot path porque o coletor ficou lento.

---

## 6. Como rodar

```bash
cd 06-concurrency-deep-dive/03-select-statement

# Benchmarks completos:
go test -bench=. -benchmem -count=5

# Só o teste de aleatoriedade:
go test -run=TestSelectRandomness -v

# Comparar select vs if manual:
go test -bench=BenchmarkSelectVsIf -benchmem -count=5
```

---

## 7. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkSelectTwoCases-24           50.6 ns/op    0 B/op   0 allocs/op
BenchmarkSelectNCases/n=2-24         51.3 ns/op
BenchmarkSelectNCases/n=4-24         99.3 ns/op     ← ~2× n=2
BenchmarkSelectNCases/n=8-24        232.3 ns/op     ← ~4.5× n=2
BenchmarkSelectNCases/n=16-24       603.3 ns/op    ← ~12× n=2  (super-linear!)
BenchmarkSelectVsIf/select-24        27.4 ns/op
BenchmarkSelectVsIf/if-24            27.5 ns/op    ← essencialmente idêntico
```

### Leitura

1. **Crescimento super-linear em N.** De n=2 para n=16 o custo multiplica por ~12×, não 8× como esperaria ser linear. O `selectgo` tem múltiplas passes (pass-1 para procurar pronto, pass-2 para enqueue em waitqueues), e o **lockorder** (para evitar deadlock ao adquirir locks de todos os canais) é O(N log N). Em N grande, a constante se torna dominante.
2. **Select com 1 case + default ≈ if explícito** (27.4 vs 27.5 ns). O compilador Go reconhece o padrão `select { case x := <-ch: ...; default: ... }` e gera código equivalente a `if try_recv() { ... } else { ... }` — mesma operação atômica no hchan, sem overhead adicional. **Não substitua select por if manual** achando que é mais rápido; não é.
3. **Trade-off prático:** evite `select` com >10 canais em hot paths. Para fan-in massivo, prefira **merge goroutines** (cada canal de entrada drenado por uma goroutine que encaminha para um canal único). O custo fixo de uma goroutine (~300ns criação + ~130ns/switch) amortiza se cada canal tem alta taxa.

---

## 8. Leitura complementar

- [`runtime/select.go`](https://github.com/golang/go/blob/master/src/runtime/select.go) — `selectgo`, comentários doutrinários
- [`cmd/compile/internal/walk/select.go`](https://github.com/golang/go/blob/master/src/cmd/compile/internal/walk/select.go) — lowering do AST
- *Go Concurrency Patterns* — Rob Pike, Google I/O 2012
- *Advanced Go Concurrency Patterns* — Sameer Ajmani, GopherCon 2013
- [`time.After` source](https://github.com/golang/go/blob/master/src/time/sleep.go) — para entender o vazamento histórico e a correção em Go 1.23+

---

## Perguntas para reflexão

1. **Por que `select` é O(n) e não O(1)?** (Dica: cada case precisa ser testado no pass 1, e se nenhum está pronto, um sudog é enfileirado em cada canal — cleanup O(n) ao acordar.)
2. **Em que cenário `reflect.Select` é aceitável?** (Dica: número de cases conhecido só em runtime, N pequeno, não é hot path. Custo: ~10× o select estático por alocação de `SelectCase` slice.)
3. **`select {}` sem cases, o que faz?** (Dica: bloqueia a goroutine para sempre — `select` vazio é `gopark` eterno. Idiomatic para "main que só espera eventos assíncronos".)
4. **Por que o shuffle é Fisher-Yates parcial e não Fisher-Yates completo?** (Dica: a versão parcial é O(n) amortizada dentro do loop de poll — não precisa shuffle perfeito, só "suficientemente imprevisível".)
5. **Como `time.After` em Go 1.24 não vaza goroutine?** (Dica: o timer em si não cria goroutine separada — é gerenciado por uma heap global de timers processada pelo `timerproc`. O "vazamento" era de memória do timer + canal até expirar; agora o runtime reclama mais cedo se o canal não é consumido.)
