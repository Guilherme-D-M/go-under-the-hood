# 03-05 — Runtime Tracing com `runtime/trace`

`pprof` mostra **onde** o programa gasta CPU; o **execution tracer** mostra **o que cada goroutine fez, quando e por quanto tempo**. Num incidente de produção com latência de cauda suspeita, o trace responde perguntas que nenhum outro profiler responde: "por que essa request levou 300 ms se a CPU total foi 2 ms?"

Este módulo é sobre a **ferramenta**, não sobre um fenômeno específico — por isso o `main.go` é deliberadamente curto e o peso está no README.

---

## 1. O que o tracer captura

Fonte: pacote [`runtime/trace`](https://pkg.go.dev/runtime/trace), ativado via `trace.Start(w io.Writer)`.

Eventos registrados (entre outros):

| Evento | Quando dispara |
|---|---|
| `GoCreate` | Criação de goroutine (`go f()`) |
| `GoStart`, `GoEnd` | Início/fim de execução numa P |
| `GoBlock`, `GoUnblock` | Park em channel/mutex/netpoller |
| `GoSysCall`, `GoSysExit` | Entrada/saída de syscall |
| `GoSysBlock` | Syscall que excedeu 10 μs (P foi desacoplada) |
| `ProcStart`, `ProcStop` | P ganha/perde M |
| `GCStart`, `GCMarkAssistStart`, `GCSweepStart` | Ciclo de GC em cada fase |
| `HeapAlloc` | Amostra de heap a cada 64KB alocados |
| `UserRegion`, `UserTask`, `UserLog` | Anotações manuais via `trace.WithRegion` etc. |

O *overhead* do tracer é significativo (~20-50% em cargas intensivas) — por isso **não se deixa ligado em produção**. É uma ferramenta de **investigação dirigida**: ativa por alguns segundos (`net/http/pprof` tem endpoint `/debug/pprof/trace?seconds=5`), coleta, analisa.

---

## 2. As views do `go tool trace`

Após gerar `trace.out`, abre-se com:

```bash
go tool trace trace.out
```

Isso inicia um servidor HTTP local e abre o navegador com um menu de views. As mais importantes:

### "View trace"

Linha do tempo horizontal, com **uma faixa por P** (não por goroutine! um P pode hospedar milhares de Gs em sequência). Cada faixa mostra:

- Blocos coloridos = goroutine rodando, cor por categoria.
- Lacunas = P sem trabalho.
- Barras vermelhas no topo = eventos de GC afetando aquela P.
- Ao clicar num bloco, painel lateral mostra: G id, função, stack de criação, duração, goroutine que a acordou ("unblocker").

**Insight clássico em billing.** Uma request lenta em um servidor HTTP aparece como uma linha fina numa faixa, com **grandes lacunas verticais** (a G estava parkeada). Clicar na transição `GoBlock → GoUnblock` mostra exatamente o que segurou — mutex contendido, `select` esperando, syscall demorada.

### "Goroutine analysis"

Lista goroutines agrupadas por função de criação, com estatísticas agregadas:

- Tempo total.
- Tempo em cada estado: Running, Sync block, Syscall block, Scheduler wait, GC pause.
- Clicando, mostra histograma de latências.

**Uso em produção**: "quais goroutines estão gastando mais tempo bloqueadas em sync?" → candidatos óbvios a análise de mutex contention.

### "Network blocking profile", "Synchronization blocking profile", "Syscall blocking profile", "Scheduler latency profile"

Quatro views pprof-compatíveis. Cada uma responde uma pergunta específica:

- **Network**: quais call stacks mais bloqueiam no netpoller? (geralmente = tempo esperando I/O externa).
- **Synchronization**: mutex/channel blocking. Substituto mais preciso que `block profile` de pprof para este fim.
- **Syscall**: syscalls que causaram P handoff (>10 μs de bloqueio).
- **Scheduler latency**: tempo entre `runnable` e `running` — sintoma de saturação de CPU (Ps ocupados demais).

### "Minimum mutator utilization" (MMU)

Gráfico percentil da fração de CPU usada pela aplicação (não-GC). Se a curva mostra `MMU@10ms = 0%`, há uma janela de 10 ms onde o GC monopoliza tudo — diagnóstico clássico de *GC hammering* por `GOGC` mal configurado.

### Eventos de usuário: `trace.WithRegion`

```go
trace.WithRegion(ctx, "validate-card", func() {
    // ... lógica
})
```

Regiões aparecem no trace como anotações coloridas no timeline + ficam pesquisáveis em "User-defined tasks". Em billing, anotar os grandes estágios (validação, roteamento, commit no DB) permite correlacionar latência da request com tempo gasto em cada fase.

---

## 3. Como rodar este exemplo

```bash
cd 03-go-runtime-internals/05-runtime-tracing
go run .
# Saída: "Trace salvo em trace.out. Abra com: go tool trace trace.out"

go tool trace trace.out
```

O programa gera ~2 segundos de atividade mista:

- Um servidor HTTP local servindo 3 endpoints.
- Um cliente interno que dispara requests.
- Um loop CPU-bound noutra goroutine.
- Channel ping-pong entre duas goroutines.

Com isso, o trace tem goroutines CPU-bound, parkeadas por I/O, e parkeadas por sincronização — cobrindo todas as categorias das views.

---

## 4. Cenários reais em billing-engine

Situações concretas em que a team quer olhar o trace:

1. **"p99 de latência da API subiu de 3 ms para 80 ms após o deploy."** Trace de 10s em prod mostra que 77 ms dos 80 estão em *GoBlock (sync)* — descoberta: novo middleware segurando mutex global.
2. **"O GC está demorando 200 ms de STW em pico."** View trace mostra que o *stop-the-world* real é 2 ms; os outros 198 ms são **esperando todas as Gs atingirem ponto de preempção** — alguma G tem um loop tight sem função. Fix: refatorar ou `GOGC` menor.
3. **"As latências estão boas em p50, ruins em p99."** MMU mostra degradação por fração de tempo — aplicação está competindo com GC em bursts. Candidatos: reduzir alocações, aumentar `GOMEMLIMIT`.
4. **"Estamos perdendo throughput em pico."** Scheduler latency view mostra Gs esperando >5ms para virar running — Ps saturados. Fix: mais réplicas, ou reduzir trabalho por request.

---

## 5. Overhead & custo

- **CPU**: 20-50% em cargas pesadas — não deixar ligado.
- **Disco**: `trace.out` tipicamente 10-100 MB para 5s de trace de serviço HTTP médio.
- **UI**: `go tool trace` carrega tudo em memória para o browser; traces muito grandes (>1 GB) ficam inusáveis — limitar duração.

Em produção, o idioma padrão é:

```go
// main.go
import _ "net/http/pprof"
// serve em :6060
```

E coletar on-demand:

```bash
curl -o trace.out "http://prod-instance:6060/debug/pprof/trace?seconds=5"
```

---

## 6. Recursos

- [`runtime/trace` — godoc](https://pkg.go.dev/runtime/trace)
- [Go execution tracer — Rhys Hiltner](https://github.com/rhysh/go-tracing-toolkit)
- "Execution Tracer Design Doc" — Dmitry Vyukov
- "Go Execution Tracer in 2023" — Felix Geisendörfer, GopherCon 2022
- Post oficial: [Diagnosing Latency in Go](https://go.dev/blog/execution-traces-2024) (Go blog, janeiro 2024)
- [Flight recorder — Go 1.25](https://pkg.go.dev/runtime/trace#FlightRecorder) — capturar só o passado recente, útil para "capture on panic"

---

## Perguntas para reflexão

1. Se o trace reporta `GoBlock (sync)` de 50 ms mas o código não tem `sync.Mutex.Lock()`, onde pode estar? (pista: channel, `sync.WaitGroup.Wait`, `sync.Once.Do` contendido).
2. Por que o overhead do tracer é tão maior que o do CPU profiler (1-3%)?
3. O trace preserva PCs das goroutines — isso significa que stack traces são disponíveis para todos os eventos. Por que então ainda usamos `pprof` para CPU?
4. Num incidente de produção, você só tem 30 segundos para decidir entre "coletar trace" ou "coletar heap profile". Que sintomas te fariam escolher um vs o outro?
