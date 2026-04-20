# 08-04 — Connection Pooling: por que reusar conexões é o ganho mais barato em billing

Abrir uma nova conexão TCP+TLS para cada chamada a um downstream é talvez **o mais comum e o mais silencioso desperdício de latência** num serviço de billing moderno. Este experimento mede a diferença entre três clientes HTTP no mesmo processo contra o mesmo servidor local: (1) sem keep-alives, (2) defaults da stdlib, (3) pool ajustado. A diferença numérica é grosseira — cross-AZ em produção ela é devastadora.

O foco pedagógico está no `http.Transport`: entender os três parâmetros que realmente importam (`MaxIdleConns`, `MaxIdleConnsPerHost`, `IdleConnTimeout`), por que o default de `MaxIdleConnsPerHost=2` é o *gotcha* mais caro do Go em microserviços, e como dimensionar o pool em função de rps × latência. Na segunda metade, cobre o pool do `database/sql` com raciocínio análogo.

---

## 1. O custo de abrir uma conexão

### 1.1 TCP — handshake three-way

```
Client              Server
  | ──── SYN ────▶   |
  | ◀── SYN-ACK ──   |
  | ──── ACK ────▶   |
```

Três mensagens, dois RTTs no pior caso (um RTT completo antes do primeiro byte útil). Em rede local: **0.1-0.5 ms**. Cross-AZ (us-east-1a → us-east-1c): **1-2 ms**. Cross-region: **50-100 ms**.

### 1.2 TLS — handshake adicional

TLS 1.2: **2 RTTs adicionais** (ClientHello, ServerHello, key exchange, ChangeCipherSpec). TLS 1.3: **1 RTT** (key share otimizado). TLS 1.3 com **0-RTT resumption**: 0 RTT, mas só para requests idempotentes.

Em RTT cross-AZ de 1 ms:

- TLS 1.2: **~3 ms** adicionais antes do primeiro byte de aplicação.
- TLS 1.3: **~1-2 ms** adicionais.

### 1.3 Conta completa

Um `POST /charge` para um downstream cross-AZ com TLS 1.2:

```
Nova conexão:    ~1-2 ms TCP + ~2-3 ms TLS + ~1 ms request + ~1 ms response = ~5-7 ms
Conexão reusada:  ~1 ms request + ~1 ms response                             = ~2 ms
```

A conexão reusada custa **2-3× menos**. Multiplicado por 1M req/s em billing: economia de **3-5 ms × 1M = 3k-5k core-segundos/s** só em handshake, antes de qualquer lógica.

E isso antes do custo de CPU: ECDHE + AES-GCM são **~100 µs de CPU** por handshake. Não muito — mas *cada* handshake. Em 10k req/s em 1 core: **1 segundo de CPU por segundo**. Saturou o core só em handshakes.

---

## 2. `http.Transport`: os defaults são uma armadilha

```go
// net/http/transport.go
var DefaultTransport RoundTripper = &Transport{
    Proxy: ProxyFromEnvironment,
    DialContext: (&net.Dialer{
        Timeout:   30 * time.Second,
        KeepAlive: 30 * time.Second,
    }).DialContext,
    ForceAttemptHTTP2:     true,
    MaxIdleConns:          100,
    IdleConnTimeout:       90 * time.Second,
    TLSHandshakeTimeout:   10 * time.Second,
    ExpectContinueTimeout: 1 * time.Second,
}
```

### 2.1 `MaxIdleConns = 100`

Limite **global** do pool de conexões idle. Cada entrada é uma conexão em aberto esperando reuso. Dividido entre todos os hosts.

Default razoável para um cliente que fala com 10+ hosts. Baixo para um cliente que fala com 1 host a alto QPS.

### 2.2 `MaxIdleConnsPerHost = 2` — o gotcha

**Este é o campo que derruba aplicações em produção.** Se você chama `https://payments-api.internal/charge` com 100 goroutines concorrentes:

1. Todas as 100 goroutines precisam de conexão.
2. O pool para aquele host tem capacidade **2**.
3. 98 goroutines abrem **conexão nova** a cada request.
4. Após o response, as 98 conexões são fechadas (pool cheio).
5. Próximo batch: 98 novos handshakes.

**Resultado:** 98/100 requests pagam handshake completo. O pool vira teatro — existe, mas não serve a ninguém.

Como isso passa em produção sem alarmar:

- Métricas de p50 ficam ok (handshake é ~3 ms; request útil é 30 ms → só 10% do tempo).
- Métricas de p99 sobem moderadamente (handshake cauda longa); ninguém investiga.
- CPU e sockets crescem proporcionalmente ao QPS em vez de ficarem planos.

Só vai doer quando você bater no limite de ephemeral ports (~28k no Linux default) — e aí tudo falha de uma vez com `connect: cannot assign requested address`.

### 2.3 `IdleConnTimeout = 90s`

Conexão idle mais de 90 s é fechada. Valor razoável: o balanço é entre "fechar rápido" (libera recursos no server) e "manter muito tempo" (evita handshake no próximo burst).

Complicador: se o server tem `keep_alive_timeout` menor que 90 s, **ele** fecha a conexão primeiro e a próxima tentativa de reuso falha com `connection reset by peer`. Solução: `IdleConnTimeout` do cliente < `keep_alive_timeout` do server.

### 2.4 Dimensionamento correto

Heurística: **`MaxIdleConnsPerHost` = rps × latência_média**.

Exemplos:

| Cenário | rps | p50 | `MaxIdleConnsPerHost` |
|---------|-----|-----|-----------------------|
| Baixo volume | 10 rps | 50 ms | 1-2 |
| Médio | 1k rps | 20 ms | 20 |
| Alto | 10k rps | 10 ms | 100 |
| Hot path billing | 100k rps | 5 ms | 500 |

Intuição: cada conexão atende `1/latência` req/s. Com latência 20 ms, 50 req/s por conexão. 1k req/s → 20 conexões.

**Superdimensionar** é barato (memória, ~4 KB/conexão idle). **Subdimensionar** é caríssimo (handshake em cada request).

### 2.5 Transport correto

```go
var transport = &http.Transport{
    MaxIdleConns:          1000,
    MaxIdleConnsPerHost:   100,
    IdleConnTimeout:       60 * time.Second, // < server keep-alive
    TLSHandshakeTimeout:   5 * time.Second,
    ResponseHeaderTimeout: 10 * time.Second,
    ForceAttemptHTTP2:     true, // multiplexa sobre 1 conexão
}

var client = &http.Client{
    Transport: transport,
    Timeout:   30 * time.Second,
}
```

### 2.6 HTTP/2: multiplexação muda a conta

Com HTTP/2, **uma única conexão** carrega centenas de streams concorrentes. `MaxIdleConnsPerHost` importa menos. A conta vira: `maxConcurrentStreams` (default 250 no Go) × número de conexões.

Armadilha oposta: HTTP/2 com `maxConcurrentStreams=250` e um único pool "travado" em 1 conexão pode serializar picos. Use `MaxConnsPerHost` para forçar múltiplas conexões HTTP/2 sob load alto.

---

## 3. `database/sql`: pool de conexões de banco

`database/sql.DB` não é uma conexão — é um **pool**. Três parâmetros principais:

### 3.1 `SetMaxOpenConns(n)`

Limite duro de conexões abertas (idle + in-use). O default é **ilimitado** — o que em um burst pode derrubar o Postgres (cada conexão consome ~10 MB de RAM no server).

Dimensionamento: começar em `4 × GOMAXPROCS`. Se queries bloqueiam em I/O longo, pode subir. Em billing: **limitar** para proteger o Postgres; preferir retry/queue no app que `connection refused` no DB.

### 3.2 `SetMaxIdleConns(n)`

Limite de conexões idle mantidas. Default: **2** (o mesmo gotcha do `http.Transport`!). Se `SetMaxOpenConns(50)` e `SetMaxIdleConns(2)`, sob QPS alto o pool abre 48 conexões, devolve 48, mantém só 2 idle. Próximo burst: 48 handshakes + queries.

Regra: **`SetMaxIdleConns` = `SetMaxOpenConns`** (ou próximo). A memória adicional é irrelevante; o ganho em latência é real.

### 3.3 `SetConnMaxLifetime(d)`

Conexão mais velha que `d` é fechada no próximo retorno ao pool. Valor típico: **5-15 minutos**. Razões para ter:

- Load balancer à frente do DB rebalanceia: conexões estáticas ficam em um único backend.
- Certificado TLS do DB vai mudar: conexões não renegociam.
- Fix de vazamento lento: reciclagem previne degradação.

Não setar = conexão pode viver pelo processo inteiro.

### 3.4 `SetConnMaxIdleTime(d)`

Conexão idle mais que `d` é fechada. Permite o pool encolher em vale de tráfego sem perder conexões quentes. Típico: **1-5 minutos**.

### 3.5 Driver-specific: `pgx`

Drivers CGo-based (antigos `libpq`) têm pool da `database/sql`. `pgx` (puro Go) oferece seu próprio pool (`pgxpool.Pool`) que é **superior** em vários aspectos:

- Health check em background antes de servir a conexão.
- Prepared statements cacheados por conexão.
- `Acquire`/`Release` explícitos para controle fino.
- Sem overhead da API `driver.Driver` da stdlib.

Em billing sério: use `pgx` direto, não via `database/sql`. Perde portabilidade a outros DBs (irrelevante quando você já comprometeu Postgres).

---

## 4. Como este experimento mede

`pool_test.go` sobe um `httptest.NewServer` local que responde em ~nanossegundos e mede três clientes sob contenção (`b.RunParallel` com 10 workers):

1. **`BenchmarkClientNoPool`** — `Transport: &http.Transport{DisableKeepAlives: true}`. Toda request fecha a conexão. Mede custo de open+close TCP em loopback (ainda assim ~50-200 µs cada).
2. **`BenchmarkClientDefaultPool`** — `http.DefaultClient`. `MaxIdleConnsPerHost=2`, 10 workers disputam 2 slots → 8 workers abrem/fecham a cada iteração.
3. **`BenchmarkClientTunedPool`** — `MaxIdleConnsPerHost=100`, folga suficiente para todos os 10 workers manterem conexão quente.

O experimento roda em **loopback**, onde o handshake TCP custa ~100 µs (sem RTT de rede). Em produção cross-AZ, multiplique a diferença entre (1) e (3) por 10-50×. Mesmo no loopback, o ganho é visível.

O benchmark reporta `conns/s` (derivado das connections abertas) via `b.ReportMetric` — métrica extra para torcar a comparação em termos mais fáceis que ns/op.

---

## 5. Anti-padrões conhecidos

### 5.1 `http.Client{}` por request

```go
func charge() {
    c := &http.Client{} // ← novo client, novo transport, pool vazio
    c.Post(...)
}
```

Cada chamada cria novo `Transport`, novo pool. Pior que `DisableKeepAlives=true`, porque você paga o overhead e acha que tem pool.

**Regra:** `http.Client` e `http.Transport` são **thread-safe**; crie um por processo como variável package-level.

### 5.2 `defer resp.Body.Close()` mas não `io.Copy(io.Discard, resp.Body)`

Se você não drenar o body completamente antes de fechar, a conexão **não volta para o pool** — é abortada. Isso vale para respostas com erro também:

```go
resp, err := client.Do(req)
if err != nil { return err }
defer resp.Body.Close()
if resp.StatusCode != 200 {
    // ← se só retornar aqui, a body fica pendente, conexão não é reusada
    io.Copy(io.Discard, resp.Body)
    return fmt.Errorf("status %d", resp.StatusCode)
}
```

### 5.3 Timeout em `http.Client` e não em contexto

`Client.Timeout` aplica a **toda** a request (dial + TLS + write + read). Se você quer timeout só do handshake: `Transport.TLSHandshakeTimeout`, `Transport.ResponseHeaderTimeout`. Em geral, prefira `context.WithTimeout` no request — mais flexível, funciona em chains.

---

## 6. Parâmetros de referência (produção em billing)

```go
transport := &http.Transport{
    MaxIdleConns:          1000,
    MaxIdleConnsPerHost:   100,
    MaxConnsPerHost:       200, // hard cap para evitar explosão sob surto
    IdleConnTimeout:       60 * time.Second,
    TLSHandshakeTimeout:   5 * time.Second,
    ResponseHeaderTimeout: 10 * time.Second,
    ExpectContinueTimeout: 1 * time.Second,
    ForceAttemptHTTP2:     true,
}
```

Para DB:

```go
db.SetMaxOpenConns(50)             // proteger o Postgres
db.SetMaxIdleConns(50)             // manter tudo quente
db.SetConnMaxLifetime(10 * time.Minute)
db.SetConnMaxIdleTime(5 * time.Minute)
```

---

## 7. Como rodar

```bash
cd 08-high-scale-patterns/04-connection-pooling

go test -bench=. -benchmem -count=5 -benchtime=5s
go test -bench=BenchmarkClient -cpu=1,2,4,8
```

---

## 8. Resultados esperados

Ambiente: devcontainer Linux · Go 1.24 · loopback (sem RTT de rede).

```
BenchmarkClientNoPool-24         <aguardando>    <allocs>    <conns/s>
BenchmarkClientDefaultPool-24    <aguardando>    <allocs>    <conns/s>
BenchmarkClientTunedPool-24      <aguardando>    <allocs>    <conns/s>
```

### Leitura esperada

1. **NoPool** — `DisableKeepAlives=true` força fechamento após cada response. Custo por iteração domina o dial loopback (~50-200 µs). Muitas alocações por iteração.
2. **DefaultPool** — 10 workers vs 2 slots idle: 80% das iterações abrem conexão nova. Melhor que NoPool, mas longe do ideal. Este é o cenário **mais pernicioso** em produção — parece que funciona.
3. **TunedPool** — Pool suficiente para todos os workers manterem conexão quente. Iteração domina custo do request útil (serialização HTTP + response parsing), handshake amortizado. Esperar **10-50× mais rápido** que NoPool.

A moral prática: configurar `MaxIdleConnsPerHost` é o ajuste de maior retorno por linha de código em um serviço de billing.

---

## 9. Referências

- `net/http/transport.go` na stdlib Go — leitura obrigatória.
- [The complete guide to Go net/http timeouts](https://blog.cloudflare.com/the-complete-guide-to-golang-net-http-timeouts/) — Cloudflare.
- [Use http.Client properly](https://dev.to/anshulxyz/why-to-use-a-single-httpclient-instance-in-your-application-1bof) — pool sharing.
- [pgx vs database/sql](https://github.com/jackc/pgx/wiki/Getting-started-with-pgx-through-database-sql) — justifica pool próprio.
- RFC 6101/8446 — TLS 1.2/1.3 handshakes.

---

## 10. Perguntas para reflexão

1. **Por que `MaxIdleConnsPerHost=2` é o default se é tão ruim?** (Histórico — Go 1.0 era design conservador para não surpreender. Nunca foi corrigido por compatibilidade.)
2. **Qual o efeito de HTTP/2 sobre o dimensionamento do pool?** (Multiplexa 100+ streams por conexão; `MaxIdleConnsPerHost` pode ser bem menor. Mas `maxConcurrentStreams=250` vira o novo gargalo.)
3. **Por que drenar o body é crítico para reuse?** (HTTP keep-alive exige fim da response para reiniciar; body pendente = conexão não idle-able.)
4. **`SetMaxIdleConns(2)` default do Go em `database/sql`: mesma razão do HTTP?** (Sim — histórico, nunca corrigido. Mesma gotcha.)
5. **Em produção cross-AZ com RTT 1 ms, quanto "custa" um miss do pool?** (~3 ms de handshake por request miss, 10× o custo de request útil em alguns serviços.)
