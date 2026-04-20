# 07-02 — Execution Tracer

> O pprof responde "onde a CPU queima?". O tracer responde "o que aconteceu, nesta ordem, em cada P, em cada goroutine, neste segundo?". Perguntas diferentes, ferramentas diferentes. Não se substituem.

O `runtime/trace` captura **cada evento discreto** do scheduler, do GC, do netpoller e das syscalls. Onde o pprof **agrega por sampling** ("funções X, Y e Z apareceram com essa frequência"), o tracer **registra a cronologia** ("a goroutine 42 rodou no P1 de 1.203 ms a 1.207 ms, então fez syscall, voltou em 1.255 ms e foi parkada em `<-ch` até 1.302 ms, quando G17 fez `ch <- v`"). Essa diferença é fundamental quando o problema é **latência de cauda** — caso em que a média da CPU está normal, mas 1 em cada 10.000 requests paga 200 ms de pausa inexplicada.

Este sub-experimento é um **programa runnable, não um benchmark**. A ideia é gerar um `trace.out` realista a partir de uma carga sintética mas variada (HTTP, goroutines, channels, sleeps), e aprender a **ler a UI** do `go tool trace`.

---

## 1. O que o tracer captura

A documentação oficial enumera dezenas de tipos de evento; os que importam em investigação de latência:

| Evento | O que marca | Vale para diagnosticar |
|---|---|---|
| `GoCreate` / `GoStart` / `GoEnd` | Criação e início/fim de execução de G | Over-goroutining, workers ociosos |
| `GoSched` | Yield voluntário (`runtime.Gosched`) | Raro; investigação fina |
| `GoPreempt` | Preempção forçada pelo sigurdsson | G rodando >10 ms foi interrompida |
| `GoSysCall` / `GoSysExit` | Entrada/saída de syscall bloqueante | Thread M parkada → criação de novo M |
| `GoBlockSend` / `GoBlockRecv` / `GoBlockSelect` | G bloqueada em canal/select | Gargalo de comunicação |
| `GoBlockSync` | G bloqueada em `sync.Mutex` | Lock contention |
| `GoBlockNet` | G bloqueada em I/O de rede (netpoller) | Latência externa (DB, RPC) |
| `GCStart` / `GCDone` | Ciclo de GC começa/termina | Pressão do GC, tempo em mark |
| `STWStart` / `STWEnd` | Stop-the-world (início do cycle, sweep termination) | Pausas que afetam P99 |
| `GoUnblock` | G parou de estar bloqueada (por qualquer razão) | Wake-up latency |
| User regions / tasks / logs | Marcações manuais (`trace.WithRegion`) | Contexto de negócio no trace |

Um trace de 2s com 8 cores ocupados gera facilmente **100k–1M eventos**. O binário de `trace.out` fica entre 5 e 50 MiB tipicamente. Este é o motivo pelo qual o tracer **não** se liga continuamente em produção — o custo é em disco e I/O mais que em CPU.

---

## 2. Overhead

A partir de Go 1.21, o runtime foi reescrito para **baixo overhead**:

- Programa CPU-bound: **1–2%** de slowdown.
- Programa com muita sincronização: **3–5%**.
- Programa com milhões de G curtíssimas: até 8–10% (o custo do evento é fixo; muitos eventos → overhead sensível).

Para comparação: Go 1.20 chegava a 20–30% em casos patológicos. Antes de 1.21 era comum a regra "trace só em dev, nunca em prod"; hoje é viável rodar por 5–30 segundos em produção sob demanda — se o blast radius for aceitável.

---

## 3. Flight recorder (Go 1.22+)

O `runtime/trace` ganhou em Go 1.22 o `trace.FlightRecorder`: um buffer circular em memória que retém os **últimos N segundos** de eventos. Você nunca grava em disco até decidir que houve um incidente — aí chama `recorder.WriteTo(w)` e tem o trace dos últimos 10 s antes da anomalia.

```go
recorder := trace.NewFlightRecorder()
recorder.SetPeriod(10 * time.Second) // retém últimos 10s
recorder.Start()

// ... serviço roda normalmente ...

// Em um handler /debug/dumpflight:
func dumpFlight(w http.ResponseWriter, r *http.Request) {
    f, _ := os.Create("/tmp/incident.out")
    recorder.WriteTo(f)
    fmt.Fprintln(w, "flight recorder dumped")
}
```

Use-case canônico em billing: dashboard detecta P99 estourando o SLO → webhook dispara `/debug/dumpflight` automaticamente → ops recebe o trace dos 10 s que precederam o spike, sem precisar reproduzir nem rodar em "modo debug". Este é o padrão "always-on, just-in-case".

Este experimento **não** usa flight recorder para manter o exemplo simples. Mas é imperativo em produção real.

---

## 4. User regions e tasks

Dois mecanismos manuais para que **seu código de negócio** apareça no trace:

```go
// Region: marcação de um bloco síncrono em uma goroutine
func processCharge(ctx context.Context, id string) error {
    trace.WithRegion(ctx, "processCharge", func() {
        // todo código dentro é delimitado no trace como "processCharge"
        validate(id)
        authorize(id)
    })
    return nil
}

// Task: abrange múltiplas goroutines (ex: um request inteiro)
func handler(w http.ResponseWriter, r *http.Request) {
    ctx, task := trace.NewTask(r.Context(), "POST /charge")
    defer task.End()
    go worker1(ctx, ...)
    go worker2(ctx, ...)
}

// Log: evento pontual com string arbitrária
trace.Log(ctx, "category", "merchantID=M123")
```

Sem esses marcadores, a UI mostra você goroutines numeradas (G42, G108...) — não dá para correlacionar. Com `trace.WithRegion`, a timeline fica legível: "aqui começou o region `parseJSON`, durou 200 μs, foi interrompido por um GC de 3 ms, retomou".

**Regra prática em billing:** ative regions em fronteiras de operação (parse, validate, authorize, persist, respond). Custo: ~50 ns por region. Benefício: traces viram documentação executável do caminho crítico.

---

## 5. Rodando este experimento

```bash
cd 07-performance-engineering/02-execution-tracer

# Executa ~2s de trabalho e grava trace.out
go run main.go

# Abre a UI interativa (abre browser na porta alocada)
go tool trace trace.out
```

A UI abre em `http://127.0.0.1:<porta-aleatória>`. As seções mais úteis:

### 5.1. View trace

O **timeline principal**. Eixo X = tempo (microssegundos). Uma linha por P (até `GOMAXPROCS`). Blocos coloridos = G rodando; gaps = idle. Click em um bloco → detalhe da G (ID, função, duração).

**Atalhos:**
- `w` / `s`: zoom in/out.
- `a` / `d`: scroll horizontal.
- `m`: medir distância entre dois eventos.

### 5.2. Goroutine analysis

Lista de **goroutines por função**, com estatísticas:

- Execution time: quanto tempo a G estava rodando em CPU.
- Sched wait time: quanto esperou na fila de `runqueue` para rodar.
- Sync block time: bloqueio em mutex/WG.
- Block time: canal, select.
- Syscall block time: I/O.
- GC wait time: parada para GC.

Essa view responde "qual goroutine passou mais tempo esperando, e em quê?". **É a mais útil** em investigação de latência.

### 5.3. Network blocking profile

Vista agregada: para cada função que ficou bloqueada em netpoller, quanto tempo total. Em um handler HTTP que chama outro serviço, esta view revela quanto tempo a G passou em `conn.Read`.

### 5.4. Synchronization blocking profile

Equivalente para mutex/channel. Se uma função aparece dominante aqui, há lock contention ou channel backpressure.

### 5.5. Syscall blocking profile

Tempo em syscalls. Leituras de arquivo, escritas de log, `time.Now` em kernels com vDSO mal configurado.

### 5.6. Scheduler latency profile

Latência entre G ficar `runnable` e começar a rodar. Se alta, é sinal de **starvation**: há mais G prontas do que Ps para rodá-las.

### 5.7. User-defined regions

Se você usou `trace.WithRegion`, esta view agrupa durações. Útil para ver "o region `validateCard` demorou 95 μs em média, P99=800 μs".

---

## 6. Quando tracer ganha do pprof

| Sintoma | pprof diz | Tracer diz |
|---|---|---|
| P99 de 50 ms, P50 de 2 ms | Funções consumindo CPU (agregado) | **Em qual requisição específica houve uma pausa de 48 ms, e o que era?** |
| CPU ociosa mas throughput baixo | "Não estou vendo CPU queimando" | **Quantos Ps estão idle; goroutines estão parkadas esperando o quê** |
| GC aparece em 12% da CPU | "Muita alocação" | **Quantas STW pausas, duração média, P99 de cada** |
| Latência de cauda erráctica | Sampling não pega (raro) | **Cada pausa, nominal, atribuída à G e ao P** |
| Mais Ps não ajudaram | Sem resposta | **Lock contention em mutex X, todas as G empilhadas esperando** |

**Regra prática em billing:** pprof 24/7; tracer sob demanda durante investigação. Em 2024, o par `flight recorder + alerta automático de P99` colapsa esse workflow.

---

## 7. Leitura de padrões típicos no timeline

### 7.1. STW longa do GC

```
P0 ▓▓▓▓▓▓▓░░░░░░░░▓▓▓▓▓▓▓▓▓
P1 ▓▓▓▓▓▓▓░░░░░░░░▓▓▓▓▓▓▓▓▓
P2 ▓▓▓▓▓▓▓░░░░░░░░▓▓▓▓▓▓▓▓▓
P3 ▓▓▓▓▓▓▓░░░░░░░░▓▓▓▓▓▓▓▓▓
               ↑
         STW (GC sweep termination)
```

Gap **simultâneo** em todos os Ps = stop-the-world. Se a barra tem mais de 1 ms, o GC está caro. Em Go 1.24 modernos, STW típica é < 200 μs; > 1 ms é investigação obrigatória.

### 7.2. Starvation por falta de P

```
P0 ▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓
P1 ▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓▓
G42 runnable — 3 ms wait — running — ...
```

G42 ficou `runnable` por 3 ms antes de pegar um P. Sintoma: `GOMAXPROCS` baixo ou workers demais. Aumente ou reduza concorrência.

### 7.3. Syscall bloqueante isolando o M

```
P0 ▓▓▓▓▓▓     <idle>     ▓▓▓▓
G17: running → syscall (block 50ms, thread M detached)
     → thread M volta, G17 migra para outro P
```

Syscalls longas **destacam** o M do P (handoff). Outros Gs rodam no P livre. Quando a syscall retorna, a G vai para a runqueue e pega qualquer P. Se você vê muitos syscall blocks de >10 ms, o I/O está em kernel-path lento (disk, net sem epoll).

---

## 8. Perguntas para reflexão

1. Um serviço exibe P99 de 120 ms em 10% dos dias, P99 de 20 ms nos outros 90%. CPU profile é idêntico nos dois casos. **Qual view do tracer você olha primeiro?**
2. Um colega sugere ligar o tracer continuamente em produção "porque overhead é só 2%". O que argumentar? (Dica: overhead em CPU, mas tamanho do dump e I/O.)
3. Você marca um `trace.WithRegion("processCharge", ...)` em um handler chamado 1M vezes em 30s. Olhando na UI, o region não aparece como evento distinto — por quê? (Dica: aggregation threshold da UI.)
4. Flight recorder está ligado retendo 10s. Um incidente acontece e você chama `WriteTo` 30s depois. O que tem no arquivo? (Dica: apenas os últimos 10s, não o momento do incidente.)
5. Você comparou o mesmo handler em duas builds: uma com `-gcflags=-B` (bounds check desligado, cuidado) é 5% mais rápida no bench, mas o tracer mostra **menos** preempção. O que o compilador fez? (Dica: preempção em loop é inserida em safe-points; bounds check é um deles.)

---

## 9. Referências

- `runtime/trace/trace.go` — API pública (`Start`, `Stop`, `WithRegion`, `NewTask`, `Log`).
- `runtime/trace.go` (note: no pacote runtime, não o runtime/trace) — implementação do event stream.
- `cmd/trace/` — o binário por trás de `go tool trace`; HTML gerado dinamicamente.
- Dominik Honnef, *Go execution tracer in depth*.
- Rhys Hiltner, *An Introduction to `go tool trace`* — GopherCon 2017 (clássico; UI pouco mudou).
- `go.dev/blog/execution-traces-2024` — anúncio do tracer de baixo overhead.
- Michael Knyszek, *Flight recording* — proposta inicial e design doc.
