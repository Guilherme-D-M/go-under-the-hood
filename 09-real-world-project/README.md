# 09 — Projeto Real: Mini Billing Engine

> O capstone. Tudo que você estudou dos módulos 01-08 vira código que aceita requests, processa em pipeline concorrente, emite métricas, sobrevive a sinais do kernel e roda 500 VUs em k6 sem derreter.

Os módulos anteriores foram laboratórios: experimentos isolados para sentir o runtime. Este é a **síntese**. A partir daqui você não aprende primitivos — você decide quais primitivos usar, por quê, e justifica no code review.

---

## Objetivo do módulo

Construir um serviço HTTP de billing que:

- Aceita `POST /v1/transactions` e retorna o resultado do processamento.
- Roda um **pipeline de 3 estágios** com canais bufferizados (validate → compute fee → persist).
- Aplica **rate limit** por `merchant_id` via token bucket lock-free.
- Protege uma dependência simulada com **circuit breaker**.
- Garante **idempotência** via `idempotency_key` (nunca cobra em dobro).
- Emite **métricas Prometheus** (rps, latência p99, inflight, trips do breaker).
- Faz **graceful shutdown** em SIGTERM, drenando até 10s.
- **Não vaza goroutines**, **não tem data race** (testado com `-race`), **não aloca no hot path** (quando possível).

E, critical, que possa ser **medido**:

- `go test -bench` no sub-pacote `benchmark/`.
- `k6 run loadtest/k6.js` sob carga realista.
- `pprof` e `trace` para achar o gargalo quando não bater o SLO.

---

## O que este módulo consolida

| Módulo | Como aparece no billing engine |
|--------|-------------------------------|
| 01 — CPU/Cache | Alinhamento da `Transaction` struct, evitando false sharing nos contadores atômicos |
| 02 — SO | Graceful shutdown via `signal.NotifyContext` captura SIGTERM do kernel |
| 03 — Runtime | `GOMAXPROCS` dimensiona workers por estágio; goroutines leves por request |
| 04 — Memória | `sync.Pool` de buffers JSON; structs planas para minimizar escape |
| 05 — GC | Fee em `int64` (zero float), reuso via pool para manter pressure baixa |
| 06 — Concorrência | Canais para backpressure, atomic para counters, mutex para store |
| 07 — Performance | Benchmarks isolam estágios; pprof vs trace para CPU vs latência |
| 08 — Alta escala | Rate limit, circuit breaker, backpressure, shutdown — tudo no binário |

---

## Estrutura

```
09-real-world-project/
├── README.md                  ← você está aqui
└── billing-engine/
    ├── README.md              ← detalhes de arquitetura, como rodar, como medir
    ├── cmd/billing/main.go    ← wiring, flags, shutdown
    ├── internal/
    │   ├── api/http.go        ← handlers, middleware, routes
    │   ├── processor/         ← pipeline 3 estágios
    │   ├── storage/           ← in-memory store com idempotency
    │   ├── ratelimit/         ← token bucket lock-free
    │   ├── circuit/           ← breaker Closed/Open/HalfOpen
    │   └── metrics/           ← definições Prometheus
    ├── loadtest/k6.js         ← script de carga
    └── benchmark/             ← benchmarks dos hot paths
```

Veja [`billing-engine/README.md`](./billing-engine/README.md) para a documentação técnica completa.

---

## Como abordar este módulo

1. **Leia o README do billing-engine primeiro.** Entenda a arquitetura antes do código.
2. **Rode**: `cd billing-engine && go run ./cmd/billing`.
3. **Curl de sanidade**:
   ```bash
   curl -X POST localhost:8080/v1/transactions \
     -H 'content-type: application/json' \
     -d '{"merchant_id":"m1","currency":"USD","amount_cents":10000,"idempotency_key":"abc123"}'
   ```
4. **Carga**: `k6 run loadtest/k6.js` (instale k6 antes).
5. **Profiling**: abra `localhost:6060/debug/pprof/` (habilite `net/http/pprof` se quiser explorar) ou use `go test -bench -cpuprofile`.
6. **Meça**, não opine: preencha a tabela de p50/p90/p99 no README do projeto com números reais da sua máquina.

---

## O que esperar em entrevista

Um engineer manager de um time de faturamento vai perguntar:

- "Por que pipeline com canais e não um handler inline?" → backpressure + observabilidade.
- "Como você garante que o cliente não é cobrado duas vezes?" → `PutIfAbsent(idempotency_key)` sob lock.
- "Como protege contra dependência lenta?" → circuit breaker com timeout e trip metric.
- "O que acontece no SIGTERM?" → drena in-flight até 10s, fecha canais, encerra workers, exit.
- "Como você provaria que isso aguenta 50k rps?" → rodar k6, olhar p99 e gctrace.

As respostas estão implementadas e comentadas. Leia o código do `processor.go` com carinho — é onde vive a maioria das decisões.

---

## Extensões sugeridas (pós-capstone)

Não são parte do módulo, mas são os próximos passos naturais:

- Trocar store in-memory por Postgres com `UNIQUE(idempotency_key)` e transação SERIALIZABLE.
- Adicionar **Outbox pattern** para garantir que eventos publicados ↔ tx gravada são atômicos.
- Plugar **OpenTelemetry** para trace distribuído.
- Introduzir **DLQ** (Dead Letter Queue) quando persist falhar persistentemente.
- Shardar o store por hash(merchant_id) para reduzir contenção de lock global.
- Fazer **zero-allocation JSON** via `jsoniter` ou `go-json` nos hot paths.

Se todas essas te interessam: você está pronto para o time de billing.
