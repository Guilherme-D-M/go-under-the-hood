# Mini Billing Engine

> Um serviço HTTP de billing didaticamente denso — todo primitivo concorrente do módulo 06 e todo padrão de alta escala do módulo 08 aparecem em código real, comentado, mensurável.

O objetivo **não é** ser o "motor de billing definitivo". É consolidar: você deve conseguir ler cada arquivo, apontar a decisão de design, e defender (ou contestar) no code review. Nada aqui é mágico; tudo é pragmático.

---

## Arquitetura

```
                                      ┌──────────────────────────────────┐
 HTTP POST /v1/transactions           │ PROCESSOR                         │
 ───────────────┐                     │                                   │
                │                     │  ┌──────────┐  ┌──────────┐      │
                ▼                     │  │ validate │─▶│ fee+fraud│      │
        ┌───────────────┐  Submit     │  │ workers  │  │ workers  │      │
        │  api/http.go  │────────────▶│  └──────────┘  └──────────┘      │
        │ (handler fino)│             │        ▲              │          │
        └───────────────┘             │        │              ▼          │
                │                     │  validateCh        persistCh     │
                │                     │  (cap=1024)        (cap=1024)    │
                ▼                     │                      │          │
        ┌───────────────┐             │                      ▼          │
        │  ratelimit    │             │                ┌──────────┐     │
        │  (per merch.) │             │                │ persist  │     │
        └───────────────┘             │                │ workers  │     │
                │                     │                └──────────┘     │
                ▼                     │                      │           │
      ┌──────────────────┐            └──────────────────────┼──────────┘
      │ circuit breaker  │                                   │
      │ (fraud check)    │                                   ▼
      └──────────────────┘                         ┌──────────────────┐
                                                   │ storage (in-mem) │
                                                   │ idem-key dedup   │
                                                   └──────────────────┘

 Cross-cutting: slog JSON, Prometheus metrics em /metrics, graceful shutdown.
```

### Fluxo de uma request

1. **HTTP handler** (`api/http.go`): decodifica JSON (via buffer pooled), verifica rate limit.
2. **Rate limiter**: token bucket lock-free por `merchant_id` (1000 rps default).
3. **Processor.Submit**: envia `*pipelineItem` para `validateCh`. Bloqueia se saturado, até `submit-timeout`.
4. **Estágio 1 — validate**: amount>0, currency ∈ {USD,EUR,BRL}, merchant/idem_key presentes.
5. **Estágio 2 — compute fee + fraud check**: `fee = amount * 250 / 10_000` (2.5%, inteiro). Chamada simulada a fraud service sob circuit breaker.
6. **Estágio 3 — persist**: `store.PutIfAbsent(idempotency_key)` — se já existia, retorna a gravação original (sem cobrar duas vezes).
7. **Finalize**: atualiza `billing_inflight_transactions--`, observa histograma de latência, incrementa counter por status, envia Result no canal `done` (buffer 1).
8. **HTTP handler**: recebe Result, escreve JSON de resposta.

---

## Decisões de design

### Por que **bounded channels** (buffer=1024)?

Sem buffer, cada estágio virava rendezvous síncrono — produtor e consumidor parkam a cada send. Latência domina throughput. Com buffer infinito (ou `1M`), o canal vira uma fila que acumula em bursts, inflando latência e memória.

1024 é um meio-termo empírico: 8 KB por canal (ponteiros de 8 bytes), cabe em L1, absorve ~10 ms de microburst a 100k rps sem bloquear. **Backpressure é proposital** — se bater no teto, o produtor sente, e é isso que queremos: falhar rápido em vez de enterrar o problema em uma fila.

### Por que **integer cents** (não `float64`)?

Float causa erros de arredondamento cumulativos em aritmética de dinheiro. `0.1 + 0.2 != 0.3` em IEEE 754. Um sistema de billing que processe 1B transações/dia e erre 0.0001 centavo por transação acumula **R$ 3.600/dia em discrepância**. Inteiro elimina classe inteira de bug.

- `amount_cents int64` cobre até ~R$ 92 quatrilhões (muito além de qualquer caso real).
- Cálculo de fee: `(amount_cents * 250) / 10_000`. Divisão inteira truncando — comportamento determinístico.
- Formatação para cliente usa string "1234" → "$12.34" na borda do HTTP (não no core).

### Por que **storage in-memory**?

O foco deste capstone é a camada de concorrência do Go. Postgres real esconderia o que estamos medindo:

- A idempotência via map + RWMutex exibe as decisões de primitivo (mutex vs atomic vs sync.Map).
- Sem latência de rede, benchmarks refletem custo do runtime, não do driver PG.
- Em produção, substituir `storage/memory.go` por uma implementação que fala com PG é uma troca pontual — a interface `Store` já está alinhada.

### Por que **fee de 2.5%**?

Pragmatismo: é a taxa real de processadores de cartão (Stripe, Adyen, Cielo) em faixa média. O número importa menos que a semântica: "basis points" (bps) = centésimos de porcento. 250 bps = 2.5%. Sistemas reais têm tabelas de fee por merchant/tier/método — aqui um único valor é suficiente para exercitar o fluxo.

### Por que **sync.Pool** para buffer de JSON?

Cada request aloca um `bytes.Buffer` para copiar o body antes de decodificar (precisamos ler 2× em caso de erro+log). A 100k rps com buffer médio de 512 B: ~50 MB/s de alloc só para request parsing. `sync.Pool` reduz a ~zero, diminuindo frequência de GC (módulo 05) e latência de cauda.

### Por que `atomic.Uint64` empacotado no **token bucket**?

Duas variáveis atômicas separadas (`tokens`, `lastRefill`) permitiriam race onde uma thread vê `tokens` novo e `lastRefill` velho, calculando refill duplicado. Empacotar em um único uint64 (20-bit fixed-point para tokens + 32 bits de nanossegundos) garante CAS atômico sobre o par. Custo: aritmética de bits. Benefício: correção sem lock.

### Por que `sync.Map` em **Limiter** (múltiplos buckets) mas `sync.RWMutex+map` em **Store**?

- `sync.Map` brilha em workloads **read-mostly** após warmup — exatamente o caso de buckets (cria um por merchant, depois só `Load`).
- `sync.RWMutex+map` ganha quando writes são regulares — no Store, cada transação bem-sucedida é um write. O benchmark mostra: `RWMutex+map` bate `sync.Map` em workload 50/50 por ~2×.

Ver módulo 06 seção 9 para a lógica completa.

---

## Como rodar

### Dependências
- Go 1.24+
- Primeira vez: `go mod tidy` para resolver `prometheus/client_golang`.

### Servidor
```bash
cd 09-real-world-project/billing-engine
go run ./cmd/billing
```

Flags úteis:
```bash
go run ./cmd/billing \
  -addr :8080 \
  -rate-per-merchant 1000 \
  -submit-timeout 500ms \
  -shutdown-grace 10s
```

Porta **8080** serve tanto a API (`/v1/*`, `/healthz`) quanto `/metrics`. Escolha consciente: em K8s um único `Service` expõe tudo; um segundo `Service` para métricas é complexidade sem ganho em serviços pequenos.

### Sanidade
```bash
# Submeter transação
curl -X POST http://localhost:8080/v1/transactions \
  -H 'content-type: application/json' \
  -d '{
        "merchant_id": "m1",
        "currency": "USD",
        "amount_cents": 10000,
        "idempotency_key": "test-001"
      }'

# Mesma idempotency_key duas vezes → mesma resposta (sem duplicar)
# Retomar por id
curl http://localhost:8080/v1/transactions/<id-retornado>

# Saúde
curl http://localhost:8080/healthz

# Métricas
curl http://localhost:8080/metrics | grep billing_
```

---

## Como carga-testar

### k6 (recomendado para teste de integração HTTP)

Instale o k6:
- **macOS**: `brew install k6`
- **Linux**: `sudo gpg -k && sudo gpg --no-default-keyring --keyring /usr/share/keyrings/k6-archive-keyring.gpg --keyserver hkp://keyserver.ubuntu.com:80 --recv-keys C5AD17C747E3415A3642D57D77C6C491D6AC1D69 && echo "deb [signed-by=/usr/share/keyrings/k6-archive-keyring.gpg] https://dl.k6.io/deb stable main" | sudo tee /etc/apt/sources.list.d/k6.list && sudo apt-get update && sudo apt-get install k6`
- **Docker**: `docker run --rm -i --network=host grafana/k6 run - < loadtest/k6.js`

Rode:
```bash
k6 run loadtest/k6.js
# Ou com URL custom:
k6 run -e BASE_URL=http://localhost:8080 loadtest/k6.js
```

Cenário: 500 VUs em 30s de rampa, sustenta 1 min, ramp down 20s. Asserts: status=200, body.status="ok".

### Benchmarks Go (para isolar o pipeline sem HTTP)

```bash
cd benchmark
go test -bench=. -benchmem -benchtime=5s ./...
```

Compare antes/depois de uma mudança:
```bash
go test -bench=. -count=10 -benchmem > new.txt
benchstat old.txt new.txt
```

---

## Metas de performance e resultados

**Target (single node, 4 vCPU, 8 GB RAM):**
- Throughput: **> 50k tx/s** sustentado
- Latência: **p99 < 10 ms** sob carga
- GC pauses: **< 1 ms** com `GOMEMLIMIT` adequado
- Goroutine count: estável (~200-400)
- Inflight: bounded pelo buffer dos canais (< 3072 = 3 × 1024)

### Benchmarks de pipeline (sem HTTP — mede a engine pura)

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkValidate-24                        30.3 ns/op     0 B/op    0 allocs/op
BenchmarkComputeFee-24                       0.80 ns/op    0 B/op    0 allocs/op    ← essencialmente grátis
BenchmarkPersist-24                        911.5 ns/op   417 B/op    5 allocs/op
BenchmarkProcessTransaction-24             1.09 ms/op    770 B/op   10 allocs/op    ← sequencial (ver nota)
BenchmarkProcessTransactionParallel-24    46.19 µs/op    824 B/op   11 allocs/op    ← sob carga real
```

### Leitura

1. **Stages individuais rápidos.** Validate 30 ns, ComputeFee 0.8 ns, Persist 911 ns (dominado por JSON encoding + map insert com lock). Soma ≈ 942 ns/tx.
2. **ProcessTransaction sequencial (1.09 ms)** é **1000× mais lento** que a soma dos stages. Por quê? **Custo de channel hop entre estágios do pipeline**. Cada estágio aguarda o próximo receber via canal unbuffered, e com apenas 1 transação em voo (benchmark sequencial) a latência é dominada por schedule/context switch, não trabalho útil.
3. **ProcessTransactionParallel (46 μs) revela o throughput real.** Sob `b.RunParallel` (muitas tx simultâneas), o pipeline enche, os stages processam em paralelo, e o custo amortizado por tx cai **24× vs sequencial** (1090μs → 46μs). Isto é **~21.000 tx/seg por core** — em 8 cores reais, **~170k tx/s**, acima do target de 50k.
4. **Pipeline é overhead em transações isoladas, throughput em carga real.** Este é o comportamento esperado: pipelines existem para paralelismo, não para requests únicos.

### Load test (preencher após rodar `k6 run loadtest/k6.js`)

| RPS  | p50   | p90   | p99   | p99.9 | GC pause p99 | Notas |
|------|-------|-------|-------|-------|--------------|-------|
| 1k   | —     | —     | —     | —     | —            | warmup |
| 10k  | —     | —     | —     | —     | —            |       |
| 25k  | —     | —     | —     | —     | —            |       |
| 50k  | —     | —     | —     | —     | —            | target |
| 100k | —     | —     | —     | —     | —            | stretch |

> Dica: `k6 run --summary-export=summary.json loadtest/k6.js` salva o JSON completo para comparar runs com `diff`.

---

## O que medir (em ordem)

1. **Latência fim-a-fim (k6)**: p50/p90/p99/p99.9. Se p99 dispara, investigue fraud check + GC.
2. **GC pauses**: rode com `GODEBUG=gctrace=1 go run ./cmd/billing 2> gctrace.log`. Espere pauses < 1 ms em workload normal. Se > 10 ms, ajuste `GOMEMLIMIT`.
3. **Alocações** (`pprof -alloc_space`): rode um benchmark com `-memprofile=mem.out` e veja quem aloca. Targets comuns: decoders JSON, buffers de resposta.
4. **Goroutines**: `curl localhost:8080/debug/pprof/goroutine?debug=1` se habilitar `net/http/pprof`. Estável sob carga = healthy. Crescente = leak.
5. **Mutex contention**: `pprof -mutex` (requer `runtime.SetMutexProfileFraction(1)` ativado). Hot spots comuns: store.mu em writes concorrentes.
6. **Scheduler trace**: `GODEBUG=schedtrace=1000`. Runqueues consistentemente > 50 indicam subdimensionamento de workers.
7. **Circuit breaker trips**: `billing_circuit_breaker_trips_total`. Se > 0 quando fraud simulado está a 5% de erro e 20 req/s mínimo, tune `FailureRatio`.

---

## Métricas expostas

| Nome | Tipo | Labels | Uso |
|------|------|--------|-----|
| `billing_transactions_total` | Counter | `status` | rps por status; derive taxa de erro |
| `billing_transaction_duration_seconds` | Histogram | — | p50/p90/p99 via `histogram_quantile` |
| `billing_inflight_transactions` | Gauge | — | alarme se crescente sob carga estável |
| `billing_rate_limited_total` | Counter | — | detectar thundering herd por merchant |
| `billing_circuit_breaker_trips_total` | Counter | — | alarme se > 0 em 30s |

Exemplos PromQL:
```promql
# Taxa de transações por status
sum by (status) (rate(billing_transactions_total[1m]))

# p99 de latência
histogram_quantile(0.99,
  sum by (le) (rate(billing_transaction_duration_seconds_bucket[5m])))

# Taxa de erro
sum(rate(billing_transactions_total{status="error"}[5m]))
  /
sum(rate(billing_transactions_total[5m]))
```

---

## Roadmap — o que um sistema real teria (e aqui não tem)

**Durabilidade**
- [ ] Postgres com `UNIQUE(idempotency_key)` + `SERIALIZABLE` isolation.
- [ ] Outbox pattern para eventos atomicamente consistentes com a transação.
- [ ] WAL / journaling para recuperação crash.
- [ ] Dead letter queue (DLQ) para transações que falham persistentemente.

**Observabilidade**
- [ ] OpenTelemetry (trace distribuído) ligando API → processor → DB.
- [ ] Sampling: 100% em erro, 1% em ok.
- [ ] Structured logs com request_id propagado via context.

**Segurança**
- [ ] Autenticação (mTLS ou OAuth2 client-credentials).
- [ ] Request signing (HMAC do body + timestamp).
- [ ] Rate limit por IP além do merchant (defesa contra credential stuffing).
- [ ] PCI DSS considerações se armazenar PAN — spoiler: não armazene, tokenize.

**Escala horizontal**
- [ ] Sharding do store por hash(merchant_id).
- [ ] State externalizada (Redis/DynamoDB) para múltiplas réplicas.
- [ ] Kafka como ingress para absorver picos acima do que pod único aguenta.
- [ ] Partitioning por merchant para afinidade de cache.

**Operação**
- [ ] Readiness probe separada de liveness (readiness falha durante shutdown; liveness só falha em deadlock).
- [ ] Feature flags para toggles runtime (rollout gradual de taxas, de regras).
- [ ] Chaos testing (`toxiproxy`) para validar circuit breaker em falhas reais.
- [ ] Idempotency key TTL — limpeza periódica do mapa para não vazar memória.

**Limitação conhecida deste demo**
- `Store.byIdemKey` **cresce monotonicamente**. Em produção, entradas com > 24h seriam TTL-expiradas para manter memória bounded. Não implementamos — seria um `time.AfterFunc` + `delete` sob Lock, ou um janitor goroutine. **Documentado para que você saiba que foi decisão consciente, não esquecimento.**

---

## Checklist de code review

Use isto em PRs reais no time de billing:

- [ ] Todo path leva `ctx context.Context` como primeiro parâmetro?
- [ ] Erros são envelopados com `%w`? Erros do user não vazam detalhe interno?
- [ ] Há goroutine iniciada sem `wg.Add` ou sem canal de done? (Possível leak.)
- [ ] Todo `close(ch)` tem exatamente um dono?
- [ ] Strings concatenadas em hot path? (Use `strings.Builder` com `Grow`.)
- [ ] JSON encode/decode fora de `sync.Pool`? (Custa alocações.)
- [ ] Lock segurado durante I/O? (Bug clássico; separe em duas seções.)
- [ ] Métrica Prometheus com label de alta cardinalidade? (Mata Prometheus.)
- [ ] `time.Now()` chamado mais de uma vez por request? (Cache em variável local.)
- [ ] `defer` em loop apertado? (Acumula até a função retornar — mova para sub-função.)

---

## Referências

- Stripe Engineering Blog — posts sobre idempotency keys
- Uber — "Uber’s Billing Platform" (system design talk)
- Martin Kleppmann — *Designing Data-Intensive Applications*, cap. 5-7
- Michael Nygard — *Release It!*, cap. sobre Circuit Breaker
- Go blog — "HTTP Tracing in Go", "Introducing slog"
- Prometheus docs — "Histograms and summaries"

---

## Apêndice: comando rápido de referência

```bash
# run
go run ./cmd/billing

# benchmarks
go test -bench=. -benchmem -benchtime=5s ./benchmark/...

# race
go run -race ./cmd/billing

# profile CPU
go test -bench=BenchmarkProcessTransactionParallel -cpuprofile=cpu.out ./benchmark/
go tool pprof -http=:8081 cpu.out

# profile heap
go test -bench=BenchmarkProcessTransaction -memprofile=mem.out ./benchmark/
go tool pprof -http=:8081 mem.out

# gc trace
GODEBUG=gctrace=1 go run ./cmd/billing

# scheduler trace
GODEBUG=schedtrace=1000 go run ./cmd/billing
```
