# 07 — Performance Engineering

> "Premature optimization is the root of all evil." — Donald Knuth, 1974. A frase é tão citada que virou álibi para escrever código lento. A sentença completa, que quase ninguém cita, diz: *"We should forget about small efficiencies, say about 97% of the time; yet we should not pass up our opportunities in that critical 3%."* Em billing engines, o **3% crítico** é a hot path de autorização de transação, o loop interno do ledger, o handler de `POST /charge`. É para esse 3% que este módulo existe.

Performance em Go não é mágica e não é folclore. É **método científico aplicado a binários**: formule uma hipótese sobre onde está o gargalo, meça com o profiler certo, faça uma única mudança, meça de novo, aceite ou rejeite. Repita até cobrir o SLO. O que diferencia o sênior do júnior em times de pagamentos não é saber a flag mais obscura de `gcflags` — é saber **qual profile responder qual pergunta**, saber **quando o compilador mente** via `-gcflags=-m`, e ter calibrada a intuição de quando uma otimização de 5 ns vale 2 semanas de trabalho (resposta: quando roda em 100k QPS sobre 200 máquinas e derruba 8 máquinas de produção).

Este módulo é o ponto onde os cinco módulos anteriores (CPU, SO, runtime, memória, GC, concorrência) se encontram em uma disciplina prática única. Você não vai aprender nada conceitualmente novo aqui — vai aprender a **aplicar** o que já sabe com o rigor que produção exige.

---

## 1. O método científico da performance

A tentação do iniciante é "melhorar o código olhando": trocar um loop, eliminar uma alocação visível, reescrever um algoritmo por outro mais "moderno". Dá errado 80% das vezes porque Go é uma linguagem onde a intuição falha de forma espetacular em três camadas simultâneas:

1. **CPU caches e pipeline.** Uma função que "parece" equivalente à outra pode ter 10× a vazão porque o pattern de acesso à memória é mais amigável à L1 (ver módulo 01). O compilador Go não é um compilador auto-vetorizante agressivo — você não ganha SIMD de graça; mas ganha inlining, BCE e register allocation, e ter ou não ter essas otimizações muda o perfil drasticamente.
2. **Branch prediction.** Um `if` em um hot loop que alterna previsível↔imprevisível muda o IPC do core. Um predicado que o branch predictor acerta 99% das vezes custa ~0.5 ns; acertando 50%, o `pipeline flush` deixa o mesmo `if` em 8-12 ns.
3. **Decisões do inliner e do escape analyzer.** Uma refatoração que você acha inócua (extrair função de 20 linhas) pode passar a função do outro lado do threshold de inlining (~80 nós de SSA), perder a inlinagem, e de tabela perder também a BCE que a inlinagem permitia, e de tabela promover uma variável que antes ficava em registrador para o heap. Três mudanças de performance a partir de uma refatoração cosmética.

O **único** antídoto é o loop científico:

```
┌─────────────┐    ┌──────────────┐    ┌──────────┐    ┌─────────┐
│ Profile     │───▶│ Hypothesize  │───▶│ Change   │───▶│ Measure │
│ (pprof/trc) │    │ (1 problema) │    │ (mínima) │    │ (stat)  │
└─────────────┘    └──────────────┘    └──────────┘    └────┬────┘
       ▲                                                    │
       └────────────────────────────────────────────────────┘
```

Cada rodada investiga **uma** hipótese. Se você mudar três coisas e a latência P99 cai 20%, você não sabe qual das três foi responsável, e as outras duas podem até ter regressões escondidas pela mudança vencedora. É a diferença entre engenharia e sorte.

### Por que o profiler é indispensável — caso real de billing

Um time de faturamento diagnosticou latência em handler de `POST /authorize` como "GC pressure" porque viram spikes em `runtime.gcBgMarkWorker` no pprof. Otimizaram alocações: P99 manteve-se em 45 ms. Depois de uma semana frustrante, olharam o execution tracer: cada requisição passava 30 ms esperando em uma goroutine bloqueada em `sync.Mutex` contentado por um logger. O GC era **sintoma**, não causa. A lição: CPU profile responde "onde a CPU está rodando?"; block profile responde "onde as goroutines estão esperando?". São perguntas diferentes, e usar o profile errado custa sprints.

---

## 2. Os cinco profiles do pprof

O pacote `runtime/pprof` (+ `net/http/pprof` como fachada HTTP) expõe cinco profiles. Dominar cada um é requisito básico — cada um responde a uma pergunta distinta e **não substitui** os outros.

| Profile | Pergunta respondida | Como ativar | Overhead típico |
|---------|---------------------|-------------|-----------------|
| **CPU** | "Onde a CPU está gastando ciclos?" | `runtime.StartCPUProfile` / `-cpuprofile` | ~1-3% (sampling 100 Hz) |
| **Heap (inuse)** | "O que está retido em memória agora?" | `pprof.Lookup("heap")` | Zero em runtime; paga no dump |
| **Heap (allocs)** | "Quem alocou mais desde o início?" | `heap` com `-alloc_objects` | Idem |
| **Goroutine** | "Quantas Gs há e onde estão paradas?" | `pprof.Lookup("goroutine")` | Congela brevemente para snapshot |
| **Block** | "Onde goroutines gastaram tempo bloqueadas?" | `runtime.SetBlockProfileRate(1)` | **Mensurável** (~5-15% dependendo do rate) |
| **Mutex** | "Quem contentou qual mutex?" | `runtime.SetMutexProfileFraction(1)` | Similar ao block |

### CPU profile — sampling, não tracing

O CPU profile é **estatístico**. Uma vez ativo, o sistema operacional (via `SIGPROF` no Linux) interrompe o processo 100 vezes por segundo (padrão) e o runtime Go registra em que função cada OS thread estava executando. Depois de 30 segundos, você tem 3000 amostras × N_threads. Funções que aparecem em 30% das amostras estão consumindo 30% da CPU.

- **Vantagem:** overhead baixíssimo (~1%). Pode rodar em produção quase sempre.
- **Limitação:** invisível para código que espera. Goroutine em `<-ch` não gasta CPU, não aparece.
- **Flame graph:** cada "torre" é uma stack; largura = tempo de CPU proporcional. Empilhe da esquerda pra direita na raiz até as folhas. Folhas largas = hot spots.

### Heap profile — inuse vs allocs

Dois modos independentes:

- **`-inuse_space`** (default): bytes **vivos agora**. Para caçar retenção / leak.
- **`-inuse_objects`**: objetos vivos. Bom para identificar tipos que acumulam em cache.
- **`-alloc_space`**: bytes **alocados desde sempre**. Para pressure de GC.
- **`-alloc_objects`**: objetos alocados desde sempre. Para hot paths de alocação.

> **Regra prática.** Se o problema é "OOM subindo" → `-inuse_*`. Se o problema é "GC roubando CPU" → `-alloc_*`. Confundir os dois é o erro mais comum em diagnósticos.

### Goroutine profile

`pprof.Lookup("goroutine").WriteTo(w, 1)` com `debug=1` dá um dump textual com stack trace de cada goroutine. Em produção, se `runtime.NumGoroutine()` sobe sem limite, abra o profile e procure pelo padrão dominante de stack: é quase sempre um `<-ch` em canal sem ninguém para enviar (leak), ou um `http.Get` sem timeout travado.

### Block profile — off por default por um motivo

Para cada `gopark` (qualquer bloqueio: canal, `sync.Mutex`, `select`, I/O), o runtime pode registrar stack + duração. O overhead de capturar stack **em toda** operação bloqueante é proibitivo — por isso o default é `0` (desligado). Liga-se com:

```go
runtime.SetBlockProfileRate(1_000_000)  // 1 ns — captura todos
runtime.SetBlockProfileRate(1)          // ignora eventos < 1 ns (ou seja, todos passam)
```

Na prática você roda com rate ~`10_000` (eventos ≥ 10 μs) para um sampling sem quebrar o mundo.

### Mutex profile

Similar ao block, mas só para `sync.Mutex` e `sync.RWMutex`. Registra a **espera** no lock, não o tempo segurando. Liga com `runtime.SetMutexProfileFraction(N)` — captura 1 a cada N eventos.

> Em billing, estes dois profiles (block + mutex) são os que mais rendem diagnóstico. Latência de cauda é quase sempre espera — não CPU.

---

## 3. Execution tracer — o timeline do runtime

O `runtime/trace` é uma ferramenta **diferente em natureza** do pprof. Onde o pprof agrega ("funções mais chamadas"), o tracer **grava a ordem temporal** de todo evento do scheduler: cada `go`, cada `gopark`, cada `goready`, cada STW do GC, cada `syscall enter/exit`, cada evento de rede.

```go
trace.Start(f)
// ... carga controlada ...
trace.Stop()
// go tool trace trace.out → abre UI web
```

A UI do `go tool trace` exibe:

- **Proc timeline**: cada P (até `GOMAXPROCS`) como uma linha horizontal; blocos coloridos = goroutine rodando; gaps = idle.
- **Goroutine view**: seleciona uma G e mostra o histórico de estados (running → blocked on chan → runnable → running).
- **GC events**: marca STW start/stop, concurrent mark, sweep.
- **Net poller events**: quando a G desbloqueou por um evento de rede.

**Quando o tracer ganha do pprof:**

1. Investigando por que P99 é 50ms mas P50 é 2ms — o tracer mostra a cauda (GC STW? scheduler starvation?).
2. Entendendo sub-utilização — um handler com 8 cores mas tracer mostrando só 2 Ps ativos = falta de paralelismo.
3. Debugging de bugs de ordenação em cancelamento de contexto.

**Quando perde:**

- Overhead alto (5-20%): inviável rodar continuamente em produção.
- Dump gigante: 30 segundos de tracer com 8 cores = ~200 MB. Não dá para coletar semanas.

Regra prática: pprof como monitor contínuo; tracer como investigação pontual.

---

## 4. Benchmarking rigoroso

Um benchmark mal feito mente com confiança. Dois cenários típicos:

1. O compilador elimina o corpo inteiro do loop porque o resultado não é observado (dead code elimination).
2. A variabilidade entre runs é maior que a diferença que você está medindo — a mudança parece melhorar, mas está dentro do ruído.

### Harness mínimo correto em Go 1.24

```go
func BenchmarkThing(b *testing.B) {
    b.ReportAllocs()
    var out Result
    for b.Loop() {              // Go 1.24: substitui for i := 0; i < b.N; i++
        out = hotPath()
    }
    sink = out                  // evita DCE: "sink" é var global
}

var sink Result
```

- **`b.Loop()`** (Go 1.24): substitui o padrão `for i := 0; i < b.N; i++`. Mais idiomático, e o framework do testing cuida internamente do `b.N`.
- **`b.ReportAllocs()`**: força reporte de `allocs/op` e `B/op`. Habitue a sempre chamar.
- **`b.SetBytes(n)`**: quando relevante (parsers, codecs), informa quantos bytes por iteração; o framework reporta MB/s.
- **`sink` global**: o compilador só garante que não vai eliminar um valor que **escape** o frame. Atribuir a variável global é a forma canônica.
- **`runtime.KeepAlive(x)`**: alternativa quando o valor não pode ser atribuído (ex: efeito colateral em método).

### Flags indispensáveis

```bash
# Rodar um bench específico com 10 repetições, 3 segundos cada
go test -bench=BenchmarkThing -benchmem -count=10 -benchtime=3s

# Gerar cpu profile do benchmark
go test -bench=BenchmarkThing -cpuprofile=cpu.prof

# Comparar antes vs depois com benchstat
go test -bench=. -count=10 > old.txt
# ... mudança ...
go test -bench=. -count=10 > new.txt
benchstat old.txt new.txt
```

**Por que `-count=10` e `-benchtime=3s`:**

- `-count=1` dá **um** número. Qualquer diferença < 10% entre runs é plausivelmente ruído (scheduler do SO, frequência da CPU, garbage collection do próprio benchmark).
- `-count=10` dá 10 amostras → o `benchstat` calcula média, desvio, e faz um **Welch's t-test** entre as duas distribuições. Você vê um `p=0.002` ou um `(statistically insignificant)` explícito.
- `-benchtime=3s` força cada run a durar ao menos 3s — bench muito curto (padrão 1s) em função de 5 ns/op roda bilhões de vezes e introduz ruído de timer.

### Fontes de variabilidade que você precisa eliminar

| Fonte | Efeito | Mitigação |
|-------|--------|-----------|
| **CPU frequency scaling** | 15-40% de oscilação | `cpupower frequency-set -g performance` (Linux) |
| **Turbo boost** | Degrau quando passa 30s de carga | Desliga BIOS ou `echo 0 > intel_pstate/no_turbo` |
| **ASLR** | Mudança de layout a cada run | Negligível se `-count=10+` |
| **Vizinhos NUMA** | Cross-socket cache miss | `taskset -c 0-7` fixa em 1 nó |
| **GC do próprio bench** | Pausas periódicas | `GOGC=off` só se benchmark isolado de alocação |
| **Browser/Slack em bg** | Roubo de P | Fechar; idealmente dedicar máquina |

No devcontainer Linux deste repo, os dois primeiros já estão controlados. O restante é hábito.

### Armadilhas clássicas do benchmark

1. **DCE silencioso.** `for b.Loop() { compute(x) }` sem usar `compute(x)` → o compilador remove a chamada, o bench roda em 0.3 ns. **Sempre** guarde o resultado em `sink`.
2. **Alocação no setup vazando para dentro da medida.** Criar um `[]byte` enorme dentro do `for` se a intenção era reusar. Coloque o setup **antes** do `b.Loop()` e, se necessário, chame `b.ResetTimer()`.
3. **Trabalho variável por iteração.** Se `compute(x)` depende de `i`, o bench mistura complexidades. Fixe a entrada.
4. **Cache quente.** Um bench que lê sempre os mesmos 64 bytes tem L1 100% hit; em produção o hit rate é 70%. O número do bench é otimista em 5-10×. Para caches, rode com vários tamanhos de entrada para ver o "knee".

---

## 5. Padrões zero-alocação

A **única** otimização de Go que rende consistentemente é **tirar alocações do hot path**. Não porque alocar é caro em si (um `mallocgc` em Go é ~20-50 ns), mas porque:

1. Cada alloc é um fragmento que o GC vai varrer.
2. Cada alloc sobe a pressão no `mcache` local (per-P), podendo causar contention no `mcentral` global.
3. Cada alloc eventualmente volta ao `mheap`, e o conjunto disso define o heap target do GC, que por sua vez define **quantas vezes** o GC roda — afetando pause, CPU, tudo.

Uma função que faz 0 allocs/op roda sob GC indistinguível de função pura. Uma que faz 1 alloc/op, em 100k QPS, gera 100k allocs/s. Em 8h, isso são 2.8 bilhões de allocs — cada um passando pelo GC mark. É aqui que se ganha ou perde latência de cauda.

### Os padrões canônicos

| Situação | Anti-padrão | Padrão zero-alloc |
|---|---|---|
| Construir slice de tamanho ~conhecido | `var s []T; s = append(s, ...)` | `s := make([]T, 0, expectedLen)` |
| Concatenar strings em loop | `s += "x"` | `var b strings.Builder; b.WriteString("x")` |
| Formatar bytes reutilizáveis | `fmt.Sprintf(...)` por request | `strconv.AppendInt(buf, n, 10)` |
| Buffer temporário | `buf := make([]byte, N)` | `buf := bufPool.Get().(*[]byte)` |
| Struct pequena de retorno | `return &Result{...}` | `return Result{...}` (retornar valor) |
| Chamar função via interface | `h.Handle(req)` (iface) | `h := concreteHandler{}; h.Handle(req)` |
| Coletar chaves de mapa | `keys := []string{}; ...append` | `keys := make([]string, 0, len(m))` |
| Log estruturado quente | `log.Printf("amt=%d", n)` | `slog`/`zerolog`/`zap` tipado |

### Preallocation com `make([]T, 0, N)`

Um `append` em slice sem cap pré-alocada tem o custo assintótico amortizado O(1), mas **cada** realoc é uma alocação nova + memcopy. Para N=1000 com growth em potências de 2: 4, 8, 16, 32, ..., 1024 → ~10 allocs + ~2000 bytes copiados. Com `make([]T, 0, 1000)`: **1** alloc, zero cópias.

### `strings.Builder` vs `s += "x"`

`s += "x"` em loop de N iterações é **O(N²)** em bytes alocados: cada `+=` copia a string inteira para um novo buffer (strings são imutáveis). `strings.Builder` mantém um `[]byte` internamente e cresce geometricamente; é **O(N)** amortizado. Em strings de ~1KB concatenadas 1000 vezes, a diferença é de ordens de magnitude.

### `sync.Pool` — reuso de efêmeros

Pool mantém um conjunto de objetos que podem ser reusados entre goroutines. O runtime faz três coisas não óbvias:

1. **Per-P local pool**: evita contention. Cada P tem sua subpool.
2. **Victim cache**: objetos no pool sobrevivem **um** GC cycle; depois são varridos. Evita retenção indefinida.
3. **Statless**: não há GC explícito do pool; depende do ciclo natural.

**Quando usar:** buffers `[]byte` de parsing, `bytes.Buffer`, structs grandes efêmeras (requests JSON, response builders).

**Quando NÃO usar:**

- Objetos com custo de alloc desprezível (~10 ns) — o Get/Put custa similar.
- Objetos grandes e de tamanho variável — o pool retém o tamanho máximo que passou por ele.
- Objetos com estado que precisa ser zerado manualmente e você esqueceu `Reset` — bug semântico clássico.

### Receivers: value vs pointer

Para structs pequenas (`<= 2-3 words`, ~16-24 bytes), **value receiver** pode ser mais rápido:

- Não sofre deref (indireção).
- Não força escape do receiver (às vezes o struct concretiza em registradores).
- Thread-safe por default (cópia).

Para structs grandes, **pointer receiver** evita cópia. E se o método **muta** o receiver, tem que ser pointer — ponto.

Regra prática no time de billing: consistência no tipo. Se 3 métodos são value e 2 são pointer, a interface `AnyMethod(T)` vai exigir `*T` para satisfazer os pointer — troque todos para pointer.

---

## 6. Otimizações do compilador — o que Go faz e o que não faz

O compilador Go (`cmd/compile`) é consciente de performance mas **não** é um Hotspot / LLVM de otimização agressiva. Conhecer suas heurísticas é essencial.

### Inlining

Funções cujo corpo tem **menos que ~80 nós de SSA** são candidatas a inline. "Nós de SSA" é aproximadamente proporcional ao número de operações — um loop `for` conta como várias; chamar outra função via interface conta como 57 (quase todo o orçamento), matando inline na maioria dos casos.

**Vantagens do inline:**

- Sem overhead de `CALL`/`RET` (~1-2 ns).
- **Habilita** outras otimizações: BCE, register allocation cross-procedure, escape analysis mais precisa.

**Controle:**

- `//go:noinline` acima da função **força desativação**. Útil em benchmarks para forçar o custo real.
- Não há `//go:inline` que force inline (o compilador decide). Há `//go:nosplit`, `//go:systemstack`, etc., mas são para o runtime.
- Para investigar: `go build -gcflags="-m=2" ./...` mostra decisões.

```
can inline F with cost 42
cannot inline G: function too complex: cost 94 exceeds budget 80
```

### Bounds check elimination (BCE)

Cada acesso `a[i]` em Go gera, por segurança, uma comparação `i < len(a)`. Se a CPU prediz corretamente, custa ~0.5 ns; se falha, muito mais. O compilador consegue **eliminar** o check quando prova que é sempre seguro.

Padrões que o compilador prova:

```go
// BCE-friendly
for i := 0; i < len(a); i++ { a[i] = ... }   // i < len(a) provado no header
for i, v := range a { _ = v; _ = i }          // range é seguro por construção

// Hint manual para casos complexos
_ = a[len(a)-1]                               // "prova" que len(a)>=1
for i := 0; i < len(a); i++ {
    a[i] = a[i] + 1                           // sem bounds check
}
```

Verificar: `go build -gcflags="-d=ssa/check_bce/debug=1"` — lista cada bounds check remanescente.

### Dead code elimination (DCE)

Código cujos resultados não são observáveis é removido. Por isso o `sink` global em benchmarks. Também por isso, `if false { ... }` é zero-custo — o corpo nem vai para o binário.

### Common subexpression elimination (CSE)

`x + y` calculado duas vezes com mesmos operandos e sem efeito colateral: o compilador reaproveita. Úteis em hot loops com aritmética repetida; raramente precisa pensar explicitamente.

---

## 7. O custo real de interface dispatch

Chamar um método via interface tem dois custos hidden:

1. **Load de itab + indirect call** (~2-5 ns em x86 moderno).
2. **Possível boxing** se o valor concreto é passado onde uma interface é esperada — 1 alloc.

```go
// (a) Call concreto: direto, pode inlinar
func (h concreteHandler) Handle(r *Request) { ... }
h := concreteHandler{}
h.Handle(req)                // direct CALL, inlinável

// (b) Call via interface: itab lookup
var h Handler = concreteHandler{}
h.Handle(req)                 // load h.itab, load itab.Handle, indirect CALL
```

Ordens de grandeza:

- Function inline: 0 ns (some literalmente).
- Direct call: 1-2 ns.
- Interface call: 3-6 ns.
- Interface call + boxing (se converter um struct grande para interface na call site): 3-6 ns + ~10-50 ns do `mallocgc`.

Em billing: hot path que passa por 10 interfaces aninhadas (caso típico em frameworks) tem 30-60 ns só de dispatch. Em um handler de 200 ns total, são 15-30% do custo. Por isso que times de alta escala escrevem handlers "fatos" onde a árvore de chamadas é concreta e inlinável, e deixam interfaces só no boundary onde a abstração vale a pena.

---

## 8. Lock-free programming — quando vale a pena

Go expõe `sync/atomic` (e `atomic.Int64`, `atomic.Pointer[T]` desde 1.19). Operações atomic são implementadas como instruções da CPU (`LOCK XADD`, `LOCK CMPXCHG` em x86; `LDAXR/STLXR` em ARM64). **Não há syscall, não há scheduler, não há park.**

### Compare-and-swap (CAS)

```go
var counter atomic.Int64
for {
    old := counter.Load()
    new := old + 1
    if counter.CompareAndSwap(old, new) {
        break
    }
    // outra goroutine avançou — retry
}
```

Esse é o primitivo de toda estrutura lock-free. Em Java, `sun.misc.Unsafe.compareAndSwap` faz o mesmo; em Rust, `std::sync::atomic::AtomicU64::compare_exchange`.

### O problema ABA

Se a goroutine 1 lê `A`, é preemptada, goroutine 2 muda para `B` e de volta para `A`, goroutine 1 acorda e vê `A`, faz CAS — "funciona" mas o estado real mudou e perdeu um update.

Em contadores simples isso não importa (o valor numérico é tudo). Em estruturas de ponteiros (linked lists lock-free), é crítico: a tag costuma ser um "version counter" embutido no ponteiro (tagged pointers). Go não tem isso nativo — implementar lock-free list em Go é armadilha para o curioso.

### Quando lock-free ganha

1. **Contador de métrica.** `atomic.Int64.Add(1)` = 5-15 ns. Mutex = 20 ns descontentado, ~500 ns contentado.
2. **Flag de shutdown.** `atomic.Bool.Store(true)` + `atomic.Bool.Load()` em checks periódicos.
3. **Pointer publish-once.** `atomic.Pointer[Config].Store(newConfig)` para reload.

### Quando lock-free perde

1. **Estado complexo.** Mantenha `sync.Mutex`. A janela crítica absorve múltiplas operações.
2. **Lista/mapa concorrente.** Use `sync.Map` (é lock-free **internamente** para leituras predominantes) ou `sync.RWMutex + map`.
3. **Queue multi-produtor/multi-consumidor.** Channels são quase sempre melhor em Go — o scheduler + hchan já é otimizado.

**Regra empírica:** se você está pensando em escrever CAS loop, pare e escreva com mutex. Meça. Só vá para lock-free se o mutex estiver provadamente no caminho crítico.

---

## 9. PGO — Profile-Guided Optimization

Desde Go 1.21 (GA em 1.22+), o compilador aceita um perfil de CPU de produção como input. O arquivo `default.pgo` ao lado de `main.go` é detectado automaticamente:

```bash
# Em produção, colete um CPU profile "representativo"
curl http://prod:6060/debug/pprof/profile?seconds=60 > default.pgo

# Build usa o profile
go build -o billing-engine .
```

O compilador usa o perfil para:

- **Inlining dirigido.** Funções que aparecem com frequência no profile (hot) são inlinadas mesmo acima do threshold padrão.
- **Branch hints.** Ramos do `if` que o perfil mostra serem tomados 95% das vezes ficam no fast path (fall-through no código gerado).
- **Layout de código.** Funções hot agrupadas no binário → melhor hit rate em iCache.

Ganhos típicos reportados (Go team, blog post de lançamento): 2-14%, em workloads reais. Raramente regride. O custo é operacional: você precisa coletar o profile em produção e versioná-lo junto com o código.

> **Em billing, PGO rende 5-8% consistentemente.** Não é bala de prata, mas é "grátis" depois que o pipeline está montado.

---

## 10. Anti-padrões e seus fixes

| Anti-padrão | Sintoma | Fix |
|---|---|---|
| `fmt.Sprintf` em hot path | 1-3 allocs/call, 100-300 ns | `strconv.AppendInt/Float` em buffer reusado |
| `string(bytes)` em loop | 1 alloc/call | `unsafe.String(&b[0], len(b))` *(com cuidado)* ou bytewise |
| `map[K]V` com growth implícita | 5-10 allocs enquanto cresce | `make(map[K]V, expectedLen)` |
| `chan T` com cap 0 em hot path | ~100 ns/op por rendezvous | `cap=16+` se padrão produtor-consumidor |
| `sync.Mutex` em struct pequeno sem contenção | Aloc do state word | Se só 1 G acessa, nem precisa de mutex |
| Interface em hot loop | +3-6 ns/call + possível boxing | Concrete types ou generics |
| Goroutine por item | Alloc + schedule (~500 ns) | Pool de workers com canal |
| `defer` em loop apertado | ~30-50 ns/defer | Fora do loop, ou sem defer |
| `log.Println` em handler | Alloc + IO bloqueante | Logger estruturado com buffer |
| `time.Now()` em tight loop para métrica | Syscall em alguns kernels | `time.Since` sobre um início cacheado |

### `defer` custo real

O `defer` clássico em Go tinha ~50-100 ns de overhead (heap-alloc do registro `_defer`). **Go 1.14+** introduziu "open-coded defer": se o compilador prova que há no máximo 8 defers no frame e nenhum em loop, o defer fica zero-alloc e baixíssimo overhead (~5 ns). Defers em loop ainda vão para o caminho lento.

> **Para billing em hot path:** `defer mu.Unlock()` em função curta = OK (open-coded). `for i := range items { defer cleanup(i) }` = catástrofe (heap defers empilham).

---

## 11. Tabela-resumo: qual profile para qual pergunta

| Pergunta | Profile primário | Complemento |
|---|---|---|
| "Onde a CPU está?" | CPU profile | flame graph |
| "Por que o heap cresce?" | Heap (inuse) | goroutine (leaks) |
| "Por que o GC roda tanto?" | Heap (allocs) | GC trace `GODEBUG=gctrace=1` |
| "Por que a P99 é alta?" | Block profile | Execution tracer |
| "Por que o throughput é baixo com CPU ociosa?" | Block + Mutex | Execution tracer |
| "Por que mais 8 cores não ajudou?" | Execution tracer | Goroutine |
| "Meu microbench regride pós-refactor" | benchstat | `-gcflags=-m` (inlining) |
| "Latência imprevisível" | Execution tracer | GC trace |

---

## 12. Índice de sub-experimentos

| # | Tema | Status |
|---|------|-------|
| [01-pprof-cpu-memory](./01-pprof-cpu-memory/) | Ativar pprof em serviço HTTP, capturar cpu/heap/goroutine, comparar com `-base` | **Pronto** |
| 02-execution-tracer | Captura de trace, leitura da UI, interpretação de GC STW | *Coberto no README principal* |
| [03-benchmarking](./03-benchmarking/) | `b.Loop()`, `benchstat`, prealloc vs grow, `strings.Builder`, buffer reuse | **Pronto** |
| 04-cache-friendly-code | Row-major vs column-major, false sharing | *Coberto no módulo 01* |
| [05-zero-allocation-patterns](./05-zero-allocation-patterns/) | Interface vs direct, value vs pointer return, slice reuse, map presize | **Pronto** |
| [06-object-pooling-sync-pool](./06-object-pooling-sync-pool/) | `sync.Pool` para `*bytes.Buffer` e `[]byte`, uso sob `RunParallel` | **Pronto** |
| 07-compiler-optimizations | Inlining, BCE, DCE, CSE, escape — **investigar via `-gcflags=-m`** | *Coberto no README principal + módulo 04* |

---

## 13. Referências

### Oficial

- [go.dev/blog/pprof](https://go.dev/blog/pprof) — Russ Cox, tutorial clássico de pprof.
- [go.dev/blog/execution-traces-2024](https://go.dev/blog/execution-traces-2024) — runtime/trace 2024 (baixo overhead).
- [go.dev/doc/pgo](https://go.dev/doc/pgo) — Profile-Guided Optimization.
- `runtime/pprof/pprof.go` — implementação do profiler.
- `runtime/trace/trace.go` — execution tracer.
- `testing/benchmark.go` — `b.Loop`, `b.ReportAllocs`, `b.SetBytes`.

### Dave Cheney

- [High Performance Go Workshop](https://dave.cheney.net/high-performance-go-workshop/dotgo-paris.html) — o material canônico; cobre benchmark rigor, profiler, escape.
- *Five things that make Go fast* — slide deck clássico.
- *Performance without the event loop* — por que Go não precisa de async/await.

### Papers/Talks

- *Linux System Profiling and Performance Testing* — Brendan Gregg, USENIX.
- *Profiling and Optimizing Cgo Programs* — Emmanuel Odeke, GopherCon.
- *The Economics of Go Performance* — talk de Felix Geisendörfer.
- *Mid-stack inlining in the Go compiler* — David Chase (2019).

### Ferramentas

- `benchstat` (`golang.org/x/perf/cmd/benchstat`) — comparação estatística.
- `pprof` (`google/pprof`) — UI web e análise.
- `perf` (Linux) — hardware counters (L1/LLC miss, branch misses).
- `fgprof` (Felix Geisendörfer) — full-goroutine CPU profiling (inclui off-CPU).
- `pprof-merge` — merge de profiles de múltiplas instâncias.

---

## 14. Perguntas para reflexão

1. Um serviço está com 40% de CPU em `runtime.mallocgc`. O CPU profile aponta sua função de serialização como alta no flame graph. Você otimiza as allocações. CPU cai para 30%, mas P99 não muda. **Qual profile você deveria ter olhado primeiro?**
2. Benchmark mostra `BenchmarkFoo: 1.2 ns/op  0 allocs/op`. Intuitivamente correto para a função que você escreveu? **Como você verifica que o compilador não eliminou o corpo?**
3. Em um CAS loop contendo uma struct de 48 bytes, você está perdendo para a versão com mutex. Por quê? (Dica: `atomic.Pointer[T]` + cópia do struct vs mutex + mutação in-place.)
4. PGO com profile de 60s coletado durante uma promoção (dia atípico). O compilador gera código otimizado para essa distribuição. Qual o risco semanas depois?
5. Seu handler faz `json.Unmarshal` em cada requisição. Heap allocs estão dominando. Duas opções: (a) `sync.Pool` de `*bytes.Buffer` para o I/O; (b) `sync.Pool` dos structs decodificados. **Qual renderia mais, por quê?**
6. Você mede `-count=1`: versão A é 5% mais rápida que B. Publicar? `-count=10 + benchstat` diz `p=0.31`. Publicar agora?
7. Interface dispatch custa 3-6 ns. Em um handler de 200 ns, são 1.5-3%. **Ainda assim vale tirar?** (Dica: depende do QPS e do SLO — faça a conta em CPU-anos.)
