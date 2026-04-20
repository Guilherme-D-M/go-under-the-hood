# 07-01 — pprof: CPU, Heap, Goroutine

Este sub-experimento não tem benchmark — ele tem um **workflow**. O objetivo é que você, depois de rodá-lo, saiba responder, com dedos na memória:

1. Como expor os endpoints pprof em um serviço HTTP Go sem reescrever nada.
2. Como capturar um profile de CPU em produção com overhead aceitável.
3. Como ler um flame graph em 15 segundos.
4. A diferença entre `inuse`/`allocs` e `objects`/`space` — as quatro combinações que resolvem 95% dos diagnósticos de memória.
5. O fluxo de comparação com `-base` — o segredo para provar que sua "otimização" realmente otimizou.

O arquivo [`main.go`](./main.go) sobe um servidor com três endpoints patologicamente construídos — um para cada sintoma. É um laboratório de doenças.

---

## 1. Como rodar

```bash
cd 07-performance-engineering/01-pprof-cpu-memory
go run main.go

# em outro terminal:
# Gere carga em cada sintoma:
curl "http://localhost:6060/hot?iters=200000"       # CPU hot
curl "http://localhost:6060/alloc?n=500"            # allocation pressure
curl "http://localhost:6060/leak?n=100"             # goroutine leak
```

O processo escuta em `:6060` (porta convencional para `net/http/pprof`). Para encerrar, `Ctrl+C` — o servidor trata `SIGINT`/`SIGTERM` e faz `Shutdown` limpo do `http.Server`.

> **Porta `6060`.** É a porta idiomática para pprof, documentada desde os primeiros exemplos do `net/http/pprof`. Em produção, **nunca** exponha pprof ao público — use `127.0.0.1:6060` e acesse via `kubectl port-forward` ou SSH tunnel. Dump do heap de uma aplicação via `/debug/pprof/heap` pode conter chaves, tokens, payloads de usuário em memória.

---

## 2. Os endpoints expostos

Ao importar `_ "net/http/pprof"` (import side-effect), o pacote registra automaticamente no `http.DefaultServeMux`:

| Rota | Handler | Finalidade |
|------|---------|-----------|
| `/debug/pprof/` | index | menu HTML listando tudo |
| `/debug/pprof/cmdline` | cmdline | args com que o processo subiu |
| `/debug/pprof/profile?seconds=N` | CPU profile | captura N segundos, retorna `.pb.gz` |
| `/debug/pprof/heap` | heap | snapshot do heap |
| `/debug/pprof/goroutine` | goroutine | stack traces de todas as Gs |
| `/debug/pprof/block` | block profile | precisa `SetBlockProfileRate(N)` antes |
| `/debug/pprof/mutex` | mutex profile | precisa `SetMutexProfileFraction(N)` antes |
| `/debug/pprof/trace?seconds=N` | execution trace | arquivo para `go tool trace` |
| `/debug/pprof/allocs` | allocs sample | idêntico ao heap, mas com `-alloc_*` |
| `/debug/pprof/threadcreate` | thread creations | raro de usar |

> **O import side-effect** é a forma canônica de registrar esses handlers no `DefaultServeMux` sem escrever uma linha no seu handler. Se você usa um mux customizado (gin, chi, echo), precisa importar `runtime/pprof` e registrar manualmente ou expor um segundo listener só para pprof.

---

## 3. Workflow: CPU profile

### Captura

```bash
# 30 segundos de CPU profile enquanto /hot roda sob carga
# gera arquivo cpu.prof localmente
go tool pprof http://localhost:6060/debug/pprof/profile?seconds=30
```

Durante os 30 segundos, gere carga:

```bash
# terminal separado
while true; do curl -s "http://localhost:6060/hot?iters=200000" > /dev/null; done
```

Após a captura, o `pprof` entra em prompt interativo:

```
(pprof) top10
Showing nodes accounting for 27580ms, 97.45% of 28300ms total
Dropped 92 nodes (cum <= 141.50ms)
      flat  flat%   sum%        cum   cum%
   15820ms 55.90% 55.90%    15820ms 55.90%  main.primeSieve
    4560ms 16.11% 72.01%     4560ms 16.11%  main.factorial
    3200ms 11.31% 83.32%    22580ms 79.79%  main.hotHandler
...
```

- **`flat`**: tempo **na** função (sem contar filhos).
- **`cum`**: tempo acumulado (a função + tudo que ela chama).
- Função com `flat` alto e `cum` similar = leaf hot spot; otimize-a diretamente.
- Função com `flat` baixo e `cum` alto = "despachante" que chama muito trabalho em baixo; desça no call graph.

### Flame graph

```
(pprof) web    # abre flame graph no navegador (precisa graphviz instalado)
```

Leitura em 15 segundos:

- O **eixo horizontal** é tempo acumulado (não ordem temporal; é proporção).
- O **eixo vertical** é profundidade de stack — topo = main; folhas = onde a CPU está realmente.
- Barras largas na folha são os **hot spots**.
- Torres altas sem base larga = código que chama muitas funções mas não gasta tempo em nenhuma (talvez overhead de dispatch).

### Lista anotada

```
(pprof) list primeSieve
Total: 28.30s
ROUTINE ======================== main.primeSieve
    15.82s     15.82s (flat, cum) 55.90% of Total
         .          .     45:    for i := 2; i < len(sieve); i++ {
    12.30s     12.30s     46:        if !sieve[i] {
     2.12s      2.12s     47:            continue
         .          .     48:        }
     1.40s      1.40s     49:        for j := i * i; j < len(sieve); j += i {
         .          .     50:            sieve[j] = true
         .          .     51:        }
```

Agora você vê a **linha exata** onde a CPU queima — o `sieve[i]` do if está dominando, provavelmente cache miss.

---

## 4. Workflow: Heap profile

### Inuse vs allocs

```bash
# O que está vivo AGORA em memória?
go tool pprof http://localhost:6060/debug/pprof/heap
(pprof) top
# → alocações retidas

# Quem alocou mais desde o início do processo?
go tool pprof -alloc_space http://localhost:6060/debug/pprof/heap
(pprof) top
# → pressão sobre GC

# Por quantidade de objetos (não bytes)
go tool pprof -alloc_objects http://localhost:6060/debug/pprof/heap
(pprof) top
# → útil para achar hot allocs pequenos em número
```

### Quando usar cada um

| Problema | Flag |
|---|---|
| OOM, heap crescendo sem parar | `-inuse_space` |
| Muitos objetos retidos, mas tamanho OK | `-inuse_objects` (pode indicar fragmentação ou cache leak) |
| GC comendo CPU | `-alloc_space` |
| Hot path com muitas allocs pequenas | `-alloc_objects` |

### Exemplo com `/alloc`

Gere carga:

```bash
for i in {1..500}; do curl -s "http://localhost:6060/alloc?n=500" > /dev/null; done
```

Profile:

```bash
go tool pprof -alloc_objects http://localhost:6060/debug/pprof/heap
(pprof) top
Showing nodes accounting for 250000, 98.82% of 252990 total
     flat  flat%   sum%        cum   cum%
   250000 98.82% 98.82%     250000 98.82%  main.allocHandler
(pprof) list allocHandler
         .          .     72:    n, _ := strconv.Atoi(r.URL.Query().Get("n"))
         .          .     73:    for i := 0; i < n; i++ {
   250000     250000     74:        bufs = append(bufs, make([]byte, 1024))
```

Cada requisição com `n=500` faz 500 allocações de 1 KiB, e o profile mostra exatamente a linha.

---

## 5. Workflow: Goroutine profile

### Captura

```bash
go tool pprof http://localhost:6060/debug/pprof/goroutine
(pprof) top
(pprof) traces        # lista stacks únicos
```

Ou diretamente como texto:

```bash
curl -s "http://localhost:6060/debug/pprof/goroutine?debug=1" | less
```

Gere carga no endpoint `/leak`:

```bash
for i in {1..5}; do curl -s "http://localhost:6060/leak?n=100" > /dev/null; done
```

E então:

```bash
curl -s "http://localhost:6060/debug/pprof/goroutine?debug=1" | head -50
# você verá ~500 goroutines todas paradas em chan receive
```

O padrão de stack repetido ("200 goroutines em `runtime.gopark` via `chan recv` em `main.leakHandler:line`") é a assinatura clássica de leak. Causa: goroutine esperando em canal que nunca será enviado (o endpoint não tem goroutine consumidora).

---

## 6. Workflow: comparar dois profiles com `-base`

O padrão ouro para provar uma otimização. Sem comparação contra baseline, "mais rápido" é narrativa.

```bash
# 1. Capture o profile BEFORE
go tool pprof -output before.prof http://localhost:6060/debug/pprof/profile?seconds=30
# (mude o código, recompile, reinicie)

# 2. Capture AFTER
go tool pprof -output after.prof http://localhost:6060/debug/pprof/profile?seconds=30

# 3. Compare: mostra delta (after - before)
go tool pprof -base before.prof after.prof
(pprof) top
# → funções com flat negativo = ficaram mais rápidas
#   funções com flat positivo = ficaram mais lentas
```

O mesmo funciona com heap:

```bash
go tool pprof -base heap_before.prof heap_after.prof
```

Em diagnóstico de leak ao longo do tempo:

```bash
# primeira coleta, t=0
curl -s http://localhost:6060/debug/pprof/heap > heap_t0.prof
# espera 10 minutos de uso
curl -s http://localhost:6060/debug/pprof/heap > heap_t1.prof
go tool pprof -base heap_t0.prof heap_t1.prof
# → mostra apenas o que cresceu nesse intervalo
```

Essa é a técnica mais poderosa de diagnóstico de memory leak em produção: profile delta.

---

## 7. Leitura rápida de flame graph

O SVG gerado por `(pprof) web` é interativo. Os padrões visuais:

| Padrão | Diagnóstico |
|--------|-------------|
| Uma barra larga na base (leaf) | Hot spot óbvio, otimize aquela função |
| Vários dedos finos subindo juntos | Dispatch overhead (interface, virtual calls) |
| Torre alta e fina | Deep call chain sem trabalho real — talvez logger |
| Blocos `runtime.*` dominando | GC pressure (`gcBgMarkWorker`) ou scheduler overhead |
| `syscall.*` largo | I/O bloqueante — provavelmente bloqueando Gs |
| `runtime.mallocgc` grande | Muitas allocs — rode heap profile |
| `runtime.futex` + `sync.*` | Mutex contention — rode block/mutex profile |

**Padrões que enganam:**

- `runtime.findRunnable` aparecendo frequente **não** é bug — é scheduler fazendo o trabalho quando não há goroutine rodável. CPU ociosa.
- `runtime.memclrNoHeapPointers` grande em % pode ser `make([]T, N)` que zera slice — indica alocação, não necessariamente bug.

---

## 8. Anatomia do main.go deste experimento

O código deste módulo é minimalista mas instrutivo. Destaques:

**Import side-effect do pprof:**

```go
import _ "net/http/pprof"
```

Isso, e **nada mais**, registra `/debug/pprof/*` no `http.DefaultServeMux`.

**Habilitando block e mutex profiling:**

```go
runtime.SetBlockProfileRate(10_000)    // captura eventos ≥ 10 μs
runtime.SetMutexProfileFraction(1)     // captura todos os eventos de contenção
```

Em produção você ajusta os rates; o defaults (zero) desativam completamente.

**Graceful shutdown:**

```go
srv := &http.Server{Addr: ":6060"}
go func() { srv.ListenAndServe() }()
<-ctx.Done()              // SIGINT ou SIGTERM
srv.Shutdown(shutdownCtx) // drena conexões abertas
```

Sem isso, `Ctrl+C` aborta requisições em vôo. Em billing, abortar request significa transação em estado indefinido — o shutdown gracioso é obrigatório.

---

## 9. Cheat sheet para emergências

Você recebe um alerta: "P99 do /charge subiu de 15ms para 80ms, serviço sem restart, volume estável". Fluxo:

1. **Goroutine profile**: cresceu? → leak suspect.
   ```bash
   curl -s http://service:6060/debug/pprof/goroutine?debug=1 | head
   ```
2. **CPU profile 30s**: algo novo no topo?
   ```bash
   go tool pprof http://service:6060/debug/pprof/profile?seconds=30
   ```
3. **Block profile**: algo bloqueando ≥ ms?
   ```bash
   go tool pprof http://service:6060/debug/pprof/block
   ```
4. **Heap inuse**: cresceu?
   ```bash
   go tool pprof http://service:6060/debug/pprof/heap
   ```
5. **Execution tracer** 5s: timeline revela GC STW ou scheduler starvation?
   ```bash
   go tool trace <(curl -s http://service:6060/debug/pprof/trace?seconds=5)
   ```

Se nada apontar, o problema está fora do serviço (rede, banco, dependência). pprof só vê o processo.

---

## 10. Perguntas para reflexão

1. Por que `net/http/pprof` expõe em `DefaultServeMux` e não no seu? Consequência prática em frameworks que **não** usam `DefaultServeMux`?
2. O CPU profile default é 100 Hz. Você dobra para 500 Hz. O que ganha? O que perde? (Dica: resolução vs overhead, e a diretiva `SIGPROF`.)
3. Dois profiles de 30s cada, capturados em momentos diferentes. O `-base` mostra `+5%` em uma função que o código não mudou. Como o profile é estatístico — esse 5% é real? (Dica: `p-value` em amostras pprof é anti-idiomático, mas `-count` em `benchstat` sim.)
4. Você roda um serviço com `runtime.SetBlockProfileRate(1)`. Qual o impacto em P99? (Dica: captura stack em **todo** gopark, inclusive channels internos do runtime.)
5. Num flame graph, `runtime.mallocgc` aparece com `flat=12%`. Seu instinto é reduzir alocação. Mas `runtime.gcBgMarkWorker` tem `flat=2%`. Existe desalinhamento? (Dica: `mallocgc` é alocação imediata; `gcBgMarkWorker` é o coletor rodando em background.)

---

## 11. Referências

- [go.dev/blog/pprof](https://go.dev/blog/pprof) — o tutorial original de Russ Cox.
- [`runtime/pprof/pprof.go`](https://github.com/golang/go/blob/master/src/runtime/pprof/pprof.go) — implementação.
- [`net/http/pprof`](https://pkg.go.dev/net/http/pprof) — package docs.
- [`google/pprof`](https://github.com/google/pprof) — UI e CLI.
- Brendan Gregg, *Flame Graphs* — página canônica com exemplos.
- Julia Evans, *Profiling Go with pprof* — intro visual e acessível.
