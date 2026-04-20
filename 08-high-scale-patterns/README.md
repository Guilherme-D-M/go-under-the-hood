# 08 — Padrões de Alta Escala

> "In a distributed system, failure is not an exception — it's a steady state." — James Hamilton (AWS)
>
> Todo o sistema de billing que processa bilhões de req/s é, por construção, uma coleção de **padrões de resiliência** empilhados. Rate limiters, circuit breakers, graceful shutdown, backpressure — esses não são "extras" que você bota sobre um serviço pronto; são a espinha que decide se o serviço sobrevive ao primeiro pico real ou entra em _cascading failure_ e derruba o cluster. Este módulo disseca os padrões canônicos, **implementando-os de zero com stdlib** para entender o que está dentro das bibliotecas que você usa.

Os experimentos assumem fluência em goroutines, channels, `sync.Mutex`, `context.Context` e o escalonador GMP (módulo 03). Nada deste módulo é "programação de aplicação" no sentido trivial — é **operação de sistemas** expressa em código Go.

---

## 1. O triângulo da confiabilidade

Toda decisão de engenharia de alta escala trade algum par dentre:

```
               throughput
                   /\
                  /  \
                 /    \
                / ---- \
               /        \
         latency ------- resource cost
```

- **Throughput** — requisições/s que o sistema processa em regime.
- **Latência** — p50, p99, p99.9 ponta a ponta.
- **Custo de recurso** — CPU, RAM, conexões, file descriptors, threads do kernel.

Nenhum padrão deste módulo "melhora tudo". Cada um troca deliberadamente um vértice por outro:

| Padrão             | Melhora                                | Custo                                            |
| ------------------ | -------------------------------------- | ------------------------------------------------ |
| Rate limiting      | Estabilidade sob carga                 | Throughput (rejeita alguns)                      |
| Circuit breaker    | Latência de cauda sob falha downstream | Disponibilidade (fecha o circuito proativamente) |
| Graceful shutdown  | Consistência (não dropa in-flight)     | Tempo até desligar (~30 s)                       |
| Connection pooling | Latência (zero handshake)              | RAM (conexões idle ocupam)                       |
| Batch processing   | Throughput (amortiza overhead)         | Latência (buffer de T ms)                        |
| Backpressure       | Estabilidade (não OOM)                 | Latência (produtor bloqueia)                     |
| Load shedding      | Latência do que sobrevive              | Throughput (rejeita alguma fração)               |

Não existe o "padrão bom". Existe o padrão correto **para aquele SLO, sob aquele pico, com aquele budget**. O engenheiro senior em billing raciocina explicitamente sobre qual vértice está sendo sacrificado.

---

## 2. Rate limiting

Rate limit é "quantas operações/s este caller tem direito". Existem **três algoritmos canônicos** que você precisa saber decor:

### 2.1 Token bucket (o padrão do `x/time/rate`)

Estado: `tokens float64, lastRefill time.Time`.

- A cada requisição, calcula quantos tokens foram gerados desde `lastRefill` (rate × Δt), soma ao bucket (até o máximo `burst`).
- Se `tokens >= 1`, decrementa e permite. Senão, rejeita (ou espera).

**Característica definidora:** amortiza bursts. Se o caller não usou por 5 s, pode gastar 5 × rate de uma vez. Isso é **bom** (tolera tráfego natural em rajadas) e **ruim** (um caller pode explodir downstream num único burst).

Complexidade: O(1) por requisição, O(1) de memória por cliente.

### 2.2 Leaky bucket

Estado: fila (ou contador) de "tamanho atual", dreno fixo `rate`.

- Cada requisição tenta **enfileirar**; se a fila está cheia, rejeita.
- Dreno ocorre a taxa constante, independente da entrada.

**Característica:** suavização estrita. Mesmo que cheguem 1000 req num ms, só `rate × Δt` sai. Bom para proteger downstream que **não tolera picos** (ex: API com concorrência limitada a 10). Ruim para APIs human-facing que esperam bursts.

Implementação compacta: `chan struct{}` com capacidade = `burst`, goroutine drenando a `time.Ticker(1/rate)`.

### 2.3 Sliding window (fixed window counter é primo e pior)

Estado: log/histogram de timestamps dos últimos W segundos.

- Conta quantas requisições no intervalo `[now - W, now]`.
- Permite se `count < limit`.

**Característica:** é o mais "preciso" — nada de bursts surpresa como token bucket, nada de fila como leaky. O custo é memória: para 10k clientes × 10k req/window, são 100 M timestamps. Costuma-se aproximar com **sliding window log** truncado ou **sliding window counter** (duas janelas fixas com ponderação).

Complexidade: O(W × req/s) de memória por cliente no pior caso; O(log N) para o accounting.

### 2.4 Client-side vs server-side

- **Client-side:** cliente respeita rate; o servidor confia. Útil para SDKs que protegem o downstream de si mesmos. Falha quando o cliente é malicioso ou bugado.
- **Server-side:** servidor mede e rejeita (HTTP 429 + `Retry-After`). Fonte de verdade, mas custo no hot path.

Sistemas maduros têm **ambos**: cliente faz best-effort local (evita round-trip se já estourou), servidor aplica a autoridade.

### 2.5 Rate limiting distribuído

Quando rate é global por customer e você tem N réplicas, cada réplica ver "sua fatia" não funciona: um customer pode mandar 100% das requisições para uma réplica e escapar. Soluções:

- **Redis central** com `INCR + EXPIRE` (ou `CL.THROTTLE` do Redis-Cell). Latência extra ~0.5-2 ms por decisão; uso de memória trivial.
- **Gossip** (sidecars trocam contadores a cada ~100 ms). Eventualmente consistente, pode "vazar" alguns %.
- **Sticky routing** (roteia customer → sempre mesma réplica). Sem round-trip, mas desequilibra carga.

### Referência stdlib

[`golang.org/x/time/rate`](https://pkg.go.dev/golang.org/x/time/rate) implementa **token bucket** com suporte a `Wait`, `Reserve`, e `Allow`. Vale ler a fonte — são ~300 linhas didáticas. Neste módulo **reimplementamos** em `01-rate-limiting/rate_limit.go` para entender o lock + timestamp dance.

---

## 3. Circuit breaker

Padrão publicado por Michael Nygard em _Release It!_ (2007) e popularizado por Martin Fowler em [2014](https://martinfowler.com/bliki/CircuitBreaker.html). A intuição é análoga à de um disjuntor elétrico: quando detecta sobrecorrente (falhas), **abre** o circuito — para de enviar requisições para o serviço falhando — para evitar que o caller fique bloqueado esperando timeout.

### 3.1 Três estados

```
           ┌─────────┐   failure rate > threshold    ┌──────┐
           │ CLOSED  │ ─────────────────────────────▶│ OPEN │
           │ (normal)│                                │(fail │
           └─────────┘                                │ fast)│
               ▲                                     └──┬───┘
               │                                        │
               │ half-open success                      │ openDuration
               │ count ≥ minProbes                      │ elapsed
               │                                        │
               │                                        ▼
               │                                    ┌───────────┐
               └────────────────────────────────────│ HALF-OPEN │
                                                    │ (probing) │
                     half-open failure              └───────────┘
                     ────────────────────▶ OPEN (back to fail-fast)
```

- **Closed** — estado normal. Contabiliza sucessos e falhas numa **janela** (sliding ou últimas N). Se fração de falhas > threshold (ex: 50%) e amostras ≥ `minRequests` (ex: 20), transiciona para **Open**.
- **Open** — rejeita imediatamente todo `Execute` com `ErrCircuitOpen`. **Fail fast** — o caller recebe erro em ~ns, não em segundos (que seria o timeout da chamada real). Após `openDuration` (ex: 30 s), transiciona para **Half-Open**.
- **Half-Open** — permite **no máximo** `halfOpenMaxRequests` (tipicamente 1-5) requisições como probe. Se todas sucedem → volta a **Closed**. Se qualquer falha → volta a **Open** (com timer resetado).

### 3.2 Por que o Half-Open é crítico

Imagine que o breaker esteja em Open e o downstream acabou de se recuperar. Sem Half-Open, só há duas opções ruins:

1. **Voltar direto para Closed após timeout:** se você tinha 10k req/s, acabou de mandar 10k req simultâneas para um downstream que talvez ainda esteja frágil — _thundering herd_ imediato.
2. **Ficar em Open indefinidamente:** nunca se recupera.

Half-Open resolve: envia **exatamente um punhado** de probes. Sucesso → libera. Falha → espera mais. É o equivalente ao `probe` de Kubernetes liveness, mas intra-processo.

### 3.3 Quando disparar (tripping)

Dois mecanismos comuns, frequentemente combinados:

- **Consecutive failures:** N falhas seguidas → Open. Simples, mas não reflete realidade (um ciclo 1 sucesso / 9 falhas não tripa).
- **Failure ratio in window:** últimas N amostras, se `falhas/total > ratio`, → Open. Exige `minRequests` para evitar trip com amostra minúscula.

Este módulo implementa o segundo com um **ring buffer de bool** (ou um `atomic.Uint64` como bitfield, ver seção 3.5).

### 3.4 Fail-fast é o ponto todo

Um caller sem breaker esperando um downstream morto:

- Request chega à sua Goroutine.
- Downstream não responde; TCP connect timeout (default 0 = infinito; com timeout explícito, ~5-30 s).
- Goroutine + thread + connection + RAM + downstream resources do proxy intermediário **ocupados** por todo esse tempo.
- Se chegam 10k req/s e cada espera 5 s, acumulam 50k goroutines / 50k conexões pendentes.
- OOM + OS fd exhaustion.

Com breaker em Open: cada request **retorna em microssegundos** com `ErrCircuitOpen`. O caller aplica fallback (cache, degraded response, HTTP 503 com Retry-After) sem custo.

**Essa é a razão de existir do padrão.** Não é sobre "notificar falha" — é sobre **não gastar recursos esperando falha já sabida**.

### 3.5 Ring buffer vs contador atômico

Este módulo oferece `CircuitBreaker` com ring buffer de outcomes. Duas escolhas de implementação:

| Abordagem                                             | Memória              | Custo por op                | Precisão                                |
| ----------------------------------------------------- | -------------------- | --------------------------- | --------------------------------------- |
| `[]bool` circular + mutex                             | `N × 1 byte + mutex` | 1 lock + 1 write + contagem | Exata                                   |
| `atomic.Uint64` bitfield                              | 8 bytes (N ≤ 64)     | 1 CAS                       | Exata até N=64                          |
| Contadores agregados (`atomic.Int32` sucessos/falhas) | 8 bytes              | 2 atomic adds               | Aproximada (sem "esquecimento" natural) |

Escolhemos o ring buffer com mutex porque **é pedagogicamente claro** e cobre N arbitrário. Em hot path extremo (>100k op/s no breaker), o bitfield `uint64` é 2-3× mais rápido — troca precisão da janela por custo de lock.

### 3.6 Referências

- [Martin Fowler — Circuit Breaker](https://martinfowler.com/bliki/CircuitBreaker.html) — texto canônico.
- [`sony/gobreaker`](https://github.com/sony/gobreaker) — 300 linhas Go, vale leitura.
- [`afex/hystrix-go`](https://github.com/afex/hystrix-go) — porta do Hystrix da Netflix, bem mais complexo (timeout, concurrency limit, fallback). Bom estudo de caso de sobre-engenharia.

---

## 4. Graceful shutdown

Anti-padrão: `os.Exit(0)` ou resposta ao SIGTERM ignorada. Resultado: conexões TCP **cortadas mid-flight**, clientes recebem `ECONNRESET`, transações parciais, locks órfãos no DB. Em billing, **perda de receita** ou **double-charge** se idempotência não estiver perfeita.

### 4.1 Os sinais

- **SIGINT** (2) — `Ctrl+C` local. Kubernetes não usa.
- **SIGTERM** (15) — o sinal do orquestrador (Kubernetes, systemd, Docker stop). Default em todo lugar sério.
- **SIGKILL** (9) — não interceptável. Enviado se você não desliga a tempo.
- **SIGHUP** (1) — reload de config (daemons tradicionais). Moderno: configmaps watchers.

Em Go, `signal.Notify(ch, syscall.SIGTERM, syscall.SIGINT)` e aguardar no canal é a API.

### 4.2 Anatomia do shutdown HTTP

`http.Server.Shutdown(ctx)` (adicionado em Go 1.8):

1. Fecha o listener → **novas conexões são rejeitadas** (`accept` retorna erro).
2. Fecha conexões idle (keep-alive sem request em andamento).
3. **Aguarda** todas as conexões com request em andamento retornarem ao estado idle, então fecha.
4. Retorna `nil` quando todas fecharam, ou `ctx.Err()` se o context expirar antes.

**Importante:** `Shutdown` não cancela handlers já executando. Se um handler leva 30 s, `Shutdown` espera. Por isso o ctx precisa ter deadline — `10 s`, `30 s`, alinhado com `terminationGracePeriodSeconds` do pod.

### 4.3 Kubernetes-aware

```yaml
spec:
  terminationGracePeriodSeconds: 30 # default
```

Fluxo:

1. kubelet envia **SIGTERM** ao container.
2. Ao mesmo tempo, o pod é removido do **endpoints** do Service → novos requests não chegam (mas requests in-flight no Service podem ainda chegar por alguns ms).
3. Timer de 30 s começa.
4. Se o processo não saiu em 30 s → **SIGKILL**. Conexões abertas são dropadas sem FIN — clientes veem `ECONNRESET`.

**Regra sagrada:** seu `Shutdown` context deve ter deadline < `terminationGracePeriodSeconds`. Típico: 25 s para um `terminationGracePeriodSeconds=30` — deixa 5 s de folga para logs, flush de métricas, close de DB pool.

### 4.4 O "grace period" adicional

Há um padrão (Kubernetes recomenda, Envoy aplica) de **dormir alguns segundos antes de fechar o listener**. Motivo: quando o pod sai do Endpoints, outros proxies podem ter cache stale por ~1-5 s. Se você fecha o listener imediato, esses requests batem em porta fechada.

```go
// Padrão: ao receber SIGTERM,
//   1) marca readiness probe como failing (desremove do Service)
//   2) sleep(5 * time.Second)  ← drena caches de proxy upstream
//   3) srv.Shutdown(ctx com 25s)
```

### 4.5 Streams longos (SSE, WebSocket, gRPC streaming)

`Shutdown` não fecha conexões com request **em andamento**. Um WebSocket ativo nunca "retorna ao estado idle" — `Shutdown` esperará indefinidamente.

Soluções:

- Expor um `context.Context` do servidor para handlers longos; cancelar ao receber SIGTERM; handlers devem respeitar e retornar com mensagem "server shutting down" apropriada ao protocolo.
- Para WebSocket: enviar frame de close com `1001 Going Away`.
- Usar `Server.RegisterOnShutdown(func())` para callbacks customizados.

---

## 5. Connection pooling

Cada handshake TCP custa 1 RTT (SYN, SYN-ACK, ACK). Handshake TLS custa 1-2 RTTs adicionais. Em um par de hosts num mesmo datacenter (RTT ~0.1-0.5 ms) e TLS 1.3, custo total de conexão fresca: ~0.5-2 ms. Em uma chamada cross-region (RTT 50-200 ms), custo: 150-600 ms. Cada chamada HTTP sem pool paga esse custo — **cada vez**.

Pool resolve: mantém conexões abertas. Próxima request reutiliza.

### 5.1 Defaults do `http.Transport` que mordem

```go
http.DefaultTransport = &http.Transport{
    MaxIdleConns:          100,              // total idle entre todos os hosts
    MaxIdleConnsPerHost:   2,                // POR host: 2. Sério.
    MaxConnsPerHost:       0,                // 0 = unlimited. Pior se downstream morrer
    IdleConnTimeout:       90 * time.Second, // idle derrubado após 90s
    TLSHandshakeTimeout:   10 * time.Second,
    ExpectContinueTimeout: 1 * time.Second,
}
```

Defaults problemáticos em alta escala:

- `MaxIdleConnsPerHost=2` é **absurdamente baixo** para serviço que faz 10k req/s para um único host. Vai abrir e fechar conexões constantemente. **Suba para 100-1000.**
- `MaxConnsPerHost=0` significa ilimitado — se o downstream fica lento, você pode abrir 50k conexões e OOMar. **Ponha um teto.**
- `IdleConnTimeout=90s` é razoável, mas **precisa ser menor que o idle timeout do load balancer** upstream, senão o LB fecha e seu pool não sabe — próxima request pega conexão morta → erro "connection reset".

### 5.2 Defaults do `database/sql` também mordem

```go
db.SetMaxOpenConns(0)        // 0 = unlimited
db.SetMaxIdleConns(2)        // default histórico, muito baixo
db.SetConnMaxLifetime(0)     // 0 = nunca expira
db.SetConnMaxIdleTime(0)     // 0 = nunca expira idle
```

Em Postgres com `max_connections=100` no servidor, com 10 réplicas do seu serviço sem `MaxOpenConns` setado, **você pode bater o limite** e serviços vizinhos recebem erro de "too many connections". Setar `MaxOpenConns` baixo (25-50 por réplica) e usar **pooler externo** (pgbouncer) é o padrão em escala.

### 5.3 Tabela de defaults que merecem auditoria

| Setting                              | Default         | Recomendação em billing high-scale              |
| ------------------------------------ | --------------- | ----------------------------------------------- |
| `http.Transport.MaxIdleConnsPerHost` | 2               | 100-1000 (casar com pico de concorrência)       |
| `http.Transport.MaxConnsPerHost`     | 0 (unlimited)   | 200-2000 (limitar OOM)                          |
| `http.Transport.IdleConnTimeout`     | 90 s            | 60-90 s (< LB timeout)                          |
| `http.Client.Timeout`                | 0 (sem timeout) | **sempre setar**; 1-30 s dependendo do endpoint |
| `net.Dialer.Timeout`                 | 0 (ilimitado)   | 1-5 s                                           |
| `net.Dialer.KeepAlive`               | 15 s            | 15-30 s                                         |
| `database/sql.MaxOpenConns`          | 0 (unlimited)   | 25-100                                          |
| `database/sql.MaxIdleConns`          | 2               | = MaxOpenConns                                  |
| `database/sql.ConnMaxLifetime`       | 0               | 30-60 min (rotacionar contra DNS stale)         |
| `database/sql.ConnMaxIdleTime`       | 0               | 5-15 min                                        |

Este módulo **não implementa** um pool do zero — `http.Transport` e `database/sql` já fazem o trabalho e reimplementar seria desonesto. Os testes do `01-rate-limiting` e `02-circuit-breaker` **presumem** uso correto.

---

## 6. Batch processing / micro-batching

Ideia: em vez de processar cada evento individualmente, acumular N eventos ou esperar T ms, e então processar o lote.

**Onde vale:**

- Escritas em DB (`INSERT ... VALUES (...), (...), (...)` amortiza round-trip e parsing).
- Emissão de métricas (batch para statsd/Prometheus push gateway).
- Publish em Kafka (batch size + linger.ms).
- Logging estruturado com agregação (flush a cada 1 s ou 1000 linhas).

**Onde não vale:**

- Hot path de request crítico (acrescenta latência T ms fixos).
- Eventos com ordem crítica onde o lote pode reordenar.

### 6.1 Duas políticas

**Time-based:** flush a cada T ms (`time.Ticker`). Previsível; pode flush com 1 elemento.

**Size-based:** flush quando buffer tem N elementos. Eficiente em carga alta; trava em carga baixa (batch nunca enche).

**Combinado (padrão real):** `select` entre ticker e buffer cheio. Implementação clássica:

```go
for {
    select {
    case item := <-in:
        batch = append(batch, item)
        if len(batch) >= N { flush(batch); batch = batch[:0] }
    case <-ticker.C:
        if len(batch) > 0 { flush(batch); batch = batch[:0] }
    case <-ctx.Done():
        if len(batch) > 0 { flush(batch) }
        return
    }
}
```

Este módulo **não materializa** uma pasta para batch — o padrão é direto o suficiente do loop acima e está coberto aqui. Reimplementar duplicaria conteúdo.

---

## 7. Backpressure

**O problema do unbounded:** quando o produtor é mais rápido que o consumidor e você usa uma estrutura ilimitada (slice que cresce, `chan T` com buffer imenso, fila externa sem limite), a memória cresce linearmente com a diferença de taxas. Em minutos, OOM. O programa morre sem ter sinalizado que estava em sobrecarga.

**Backpressure é o contrário de "hide the slowness":** torna a lentidão **visível** para o produtor, forçando-o a parar ou desacelerar.

### 7.1 Três políticas de canal cheio

```go
ch := make(chan Event, 1024)
```

| Política                      | Código                                                 | Efeito                                                                                                                                          |
| ----------------------------- | ------------------------------------------------------ | ----------------------------------------------------------------------------------------------------------------------------------------------- |
| **Block (puro backpressure)** | `ch <- v`                                              | Produtor bloqueia até slot abrir. Latência cresce sob carga; throughput do consumidor define o teto.                                            |
| **Reject**                    | `select { case ch <- v: default: return ErrOverload }` | Produtor recebe "cheio"; pode incrementar contador de drops, retornar 429 ao caller, logar.                                                     |
| **Drop-oldest**               | `select { case ch <- v: default: <-ch; ch <- v }`      | Descarta o mais antigo para dar espaço ao novo. Útil quando "dados recentes valem mais" (ex: telemetria). **Perigoso** para transações (perda). |

### 7.2 Como escolher

- **Processamento de pagamentos / eventos críticos:** **Block**. Nunca perca dado. Se chegar ao ponto de produtor não conseguir enfileirar, a pressão propaga até o edge (load balancer) que começa a retornar 503.
- **API pública com SLO de disponibilidade:** **Reject com 429**. Protege o serviço, comunica ao cliente.
- **Telemetria/logs não críticos:** **Drop-oldest** ou **Reject**. Melhor um log perdido do que OOM da aplicação.

### 7.3 Backpressure em pipelines multi-estágio

Pipeline: `fetch → validate → apply → audit`. Se `apply` é o gargalo:

```
fetch ──chan──▶ validate ──chan──▶ apply ──chan──▶ audit
                                     ↑ gargalo
```

Com canais **bounded pequenos** (16-128):

1. `apply` satura seu consumer → canal antes de `apply` enche.
2. `validate` bloqueia em send → para de drenar seu canal de entrada.
3. Canal antes de `validate` enche.
4. `fetch` bloqueia em send → para de consumir do cliente.
5. Cliente (HTTP server) acumula requests → readiness probe eventualmente falha → LB tira de rotação.

**A lentidão do `apply` propagou até o LB.** Isso é saúde. Com canal unbounded, `fetch` continua aceitando e o buffer cresce para GB.

**Regra:** _"Bound everything. Every channel. Every queue. Every slice that grows with input."_

---

## 8. Load shedding

Rate limiting rejeita com base em **quem** está chamando (per-client). Load shedding rejeita com base em **o estado do servidor** (self-health). São complementares.

### 8.1 Static load shedding

`if currentInFlight > maxInFlight { return 503 }`. Simples, determinístico. Problema: `maxInFlight` é estimativa — em hardware ou load diferente, fica errado.

### 8.2 Adaptive load shedding (CPU-based, queue-based)

- **CPU-based:** se `CPU > 85%`, começar a rejeitar requisições (probabilidade crescente com utilização). Disponível via `runtime/metrics` + leitura periódica.
- **Queue-based:** mede latência de fila interna (tempo entre chegada do request e primeiro byte do handler). Se latência de fila > threshold → shed. É o que o Netflix chama de _Concurrency Limits_.
- **SEDA-style:** monitora P99 do estágio e ajusta admissão dinamicamente.

### 8.3 Priority-based shedding

Em billing, nem todas as operações têm o mesmo valor:

- **P0 (nunca shed):** autorização (se falhar, transação não acontece — perda de receita imediata).
- **P1 (shed quando > 70% carga):** queries de balance.
- **P2 (shed quando > 50%):** refunds (não time-sensitive, podem esperar).
- **P3 (shed primeiro):** analytics, dashboards.

Header `x-priority` ou shape via endpoint. Load shedder lê a prioridade e rejeita progressivamente.

---

## 9. Context propagation

`context.Context` é o **tronco da árvore de cancelamento** em Go. Três capacidades:

1. **Cancelamento**: propaga um sinal "abandone este trabalho" descendo a pilha de chamadas.
2. **Deadlines**: variante de cancelamento com relógio — automaticamente cancela em `time.Now() + d`.
3. **Valores**: carrega metadados (request ID, tenant ID, span de trace) descendo.

### 9.1 A regra sagrada

**Toda função que faz I/O, bloqueia ou demora, recebe `ctx` como primeiro argumento.** Handlers HTTP recebem `r.Context()`, do qual derivam sub-contexts com `context.WithTimeout(ctx, 2*time.Second)`.

Isso faz com que, quando o cliente desistir (fecha a conexão HTTP), **todos os downstreams descendentes** sejam cancelados automaticamente. DB queries abortam, HTTP calls abortam, goroutines em `<-ctx.Done()` liberam.

Sem isso, um timeout de cliente de 2 s se transforma em 30 s de trabalho desperdiçado no seu serviço — cada um desses 30 s ainda bloqueia recursos.

### 9.2 Valores — o anti-padrão

```go
ctx = context.WithValue(ctx, "db", dbHandle)  // NÃO
```

- **Sem type safety** (key é `interface{}`).
- **Invisível no API** (função que usa `ctx.Value("db")` parece "magicamente" ter um db).
- **Testes difíceis** (tem que popular ctx).

Uso legítimo: metadados cross-cutting que **todo middleware** pode querer — request ID, trace span, auth principal. Nunca dependências (passe por parâmetro) nem config (passe por closure).

### 9.3 Cancelamento que não escuta

Código clássico ruim:

```go
func process(ctx context.Context) error {
    for _, item := range items {
        doWork(item)  // cada um leva 1 s; não olha ctx
    }
}
```

Se `ctx` cancelar no item 1 de 100, o processamento continua até item 100. Correção:

```go
for _, item := range items {
    if err := ctx.Err(); err != nil { return err }
    doWork(ctx, item)
}
```

Ou, para chamadas bloqueantes longas, passar o `ctx` para quem sabe escutar (`http.NewRequestWithContext`, `db.QueryContext`, `select { case <-ch: case <-ctx.Done(): }`).

---

## 10. Observabilidade (breve)

Módulo 09 (capstone) tem o tratamento completo. Aqui, o mínimo acionável:

- **Métricas:** Prometheus via [`prometheus/client_golang`](https://github.com/prometheus/client_golang). Três tipos principais:
  - _Counter_ (monotonic): req total, erros total.
  - _Gauge_ (oscila): goroutines, conexões abertas, fila size.
  - _Histogram_: latências (com **buckets bons** — não default). Para p99, buckets densos perto do SLO: `[.001, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5]` em segundos.
- **Logs estruturados:** `log/slog` (stdlib, Go 1.21+). Sem mais `fmt.Printf` — campos nomeados, JSON para produção, text handler para dev.
- **Traces:** OpenTelemetry (spans + contexto). `otelhttp` instrumenta automaticamente handlers; propagação de trace vai via `traceparent` header.

Princípio: **RED/USE**:

- **RED (requests):** Rate, Errors, Duration — o tripé para serviços HTTP.
- **USE (resources):** Utilization, Saturation, Errors — o tripé para recursos (CPU, disk, connection pool).

---

## 11. Árvore de decisão — qual padrão aplicar

```
Request chegou ao serviço.
│
├─ Caller está dentro da cota?
│   └─ NÃO → rate limit (token bucket / 429)
│
├─ Serviço está saudável (CPU, fila)?
│   └─ NÃO → load shedding (503 com Retry-After)
│
├─ Downstream do qual dependemos está vivo?
│   ├─ NÃO (breaker Open) → fail fast (fallback ou 503)
│   └─ TALVEZ (breaker Half-Open) → probe limitado
│
├─ Executa handler.
│   ├─ Chama downstream com timeout no ctx
│   ├─ Conexão do pool (MaxConns respeitado)
│   └─ Erro → registra no breaker; retorna
│
└─ Shutdown ordenado no SIGTERM?
    └─ SIM → srv.Shutdown(ctx 25s) antes do SIGKILL
```

---

## 12. Tabela de sub-experimentos

| #   | Pasta                                              | Foco                                                                           | Status                                           |
| --- | -------------------------------------------------- | ------------------------------------------------------------------------------ | ------------------------------------------------ |
| 01  | [`01-rate-limiting/`](./01-rate-limiting/)         | Token bucket, leaky bucket, sliding window; benchmark de `Allow()` e contenção | ✅                                               |
| 02  | [`02-circuit-breaker/`](./02-circuit-breaker/)     | State machine, ring buffer de outcomes, half-open probing                      | ✅                                               |
| 03  | [`03-graceful-shutdown/`](./03-graceful-shutdown/) | Servidor HTTP com SIGTERM + `Shutdown(ctx)`, drain de in-flight                | ✅                                               |
| 04  | `04-connection-pooling/`                           | Defaults do `http.Transport` e `database/sql`; auditoria                       | Coberto neste README (seção 5)                   |
| 05  | `05-batch-processing/`                             | Micro-batch `size OR time` com `select`                                        | Coberto neste README (seção 6)                   |
| 06  | `06-fan-out-fan-in/`                               | Pipeline com N workers e agregação                                             | Coberto neste README (implícito em backpressure) |
| 07  | [`07-backpressure/`](./07-backpressure/)           | Bounded channel policies: block vs reject vs drop-oldest                       | ✅                                               |

---

## 13. Leitura complementar

### Papers e livros

- **Google SRE Book** — [capítulo _Handling Overload_](https://sre.google/sre-book/handling-overload/) e [capítulo _Addressing Cascading Failures_](https://sre.google/sre-book/addressing-cascading-failures/). Material canônico sobre load shedding e failure propagation.
- _Release It!_ — Michael Nygard. A origem do padrão circuit breaker, timeout, bulkhead.
- _Designing Data-Intensive Applications_ — Martin Kleppmann, cap. 8 (_Distributed System Troubles_).
- Martin Fowler — [Circuit Breaker](https://martinfowler.com/bliki/CircuitBreaker.html).

### Fontes específicas de Go

- [`golang.org/x/time/rate`](https://pkg.go.dev/golang.org/x/time/rate) — token bucket oficial.
- [`sony/gobreaker`](https://github.com/sony/gobreaker) — breaker de produção, ~300 linhas, ótima leitura.
- [`net/http.Server.Shutdown` source](https://github.com/golang/go/blob/master/src/net/http/server.go) — busque por `Shutdown`.
- Doc oficial: [_When to use context.Value_](https://go.dev/blog/context) — Sameer Ajmani.

### Talks

- _Overload in Distributed Systems_ — Jaana Dogan.
- _Stability Patterns_ — Michael Nygard (variações em diversas confs).
- _Practical Load Shedding_ — Alex Kleissner (Cockroach Labs).

---

## 14. Perguntas para reflexão

1. **Por que token bucket tolera bursts e leaky bucket não?** (Dica: token acumula, leaky drena a taxa fixa mesmo com fila cheia.)
2. **Em que cenário um circuit breaker pode _causar_ o problema que deveria prevenir?** (Dica: flapping em Half-Open com downstream frágil → tempestade síncrona a cada openDuration.)
3. **Por que `Server.Shutdown(ctx)` não cancela handlers em execução?** (Dica: a API não pode saber o que é seguro cancelar; cabe ao handler respeitar `r.Context()`.)
4. **Qual o risco de `MaxConnsPerHost=0` no `http.Transport`?** (Dica: sob downstream lento, fan-out ilimitado de conexões → OOM + FD exhaustion.)
5. **Em um pipeline de 3 estágios com canais bounded, qual é o comportamento se o último estágio morre?** (Dica: backpressure propaga até o producer; se o producer é um handler HTTP, handlers acumulam e readiness eventualmente falha.)
6. **Por que load shedding CPU-based costuma ser preferido a static?** (Dica: a mesma VM em hora de pico tem CPU 95%; em madrugada, 20% — static não se adapta, CPU-based sim.)
7. **Você tem um breaker em Open e o downstream voltou. Quantos probes lançar em Half-Open? 1 ou N?** (Dica: 1 minimiza thundering herd; N acelera recuperação mas sob downstream frágil reabre a falha. Depende do trade-off.)
8. **Por que é um anti-padrão usar `context.Value` para passar o `*sql.DB`?** (Dica: inverte a semântica — ctx é cancelamento, não injeção de dependências.)

---

## 15. Como rodar os experimentos

```bash
# Cada sub-pasta é independente:
cd 08-high-scale-patterns/01-rate-limiting
go test -v                                    # correção
go test -bench=. -benchmem -count=5           # performance

cd ../02-circuit-breaker
go test -v
go test -bench=. -benchmem -count=5

cd ../03-graceful-shutdown
go run main.go &                              # sobe servidor
curl -v http://localhost:8080/slow &          # request lento
kill -TERM %1                                 # SIGTERM; observa drain

cd ../07-backpressure
go test -v
go test -bench=. -benchmem
```

Todos os experimentos são **stdlib-only**. Zero dependências de terceiros. O objetivo é entender o núcleo; o ecossistema (`gobreaker`, `hystrix-go`, `rate`) é encore após entender.
