# 08-01 — Rate Limiting: três algoritmos, três trade-offs

Rate limiting é a primeira linha de defesa de qualquer API em escala. **Este experimento implementa token bucket do zero** com stdlib, e derruba três algoritmos (token bucket, leaky bucket, sliding window) até você poder desenhar os três em um guardanapo e argumentar qual usar para que cenário.

O foco pedagógico está no **token bucket** — é o algoritmo que aparece em `golang.org/x/time/rate`, no AWS API Gateway, no Stripe's rate limiter, e serve como base para 80% dos casos reais. Leaky bucket e sliding window estão aqui em prosa porque você **precisa conhecer** o trade-off, ainda que raramente implemente do zero.

---

## 1. Token bucket — o algoritmo

Duas variáveis de estado:

- **`tokens`** (float64): quantos tokens estão disponíveis agora.
- **`lastRefill`** (time.Time): quando calculamos a última vez.

Duas constantes de configuração:

- **`rate`** (tokens/segundo): taxa de enchimento.
- **`burst`** (float64): capacidade máxima do bucket.

### Lazy refill (o truque que o torna O(1))

Intuição ingênua: uma goroutine que incrementa o bucket a cada `1/rate` segundos. Problema: para 10k clientes × 1k tokens/s, são 10M goroutines acordando por segundo — custo insustentável.

**Truque:** não há goroutine. O refill é **calculado lazy no momento do `Allow()`**:

```
Allow() {
    now = time.Now()
    elapsed = now.Sub(lastRefill)
    tokens = min(burst, tokens + elapsed.Seconds() * rate)
    lastRefill = now

    if tokens >= 1 {
        tokens -= 1
        return true
    }
    return false
}
```

Observações:

- **`min(burst, ...)`** impede o bucket de crescer além de `burst`, mesmo que o cliente não chame por uma hora. O *burst* é literalmente o teto acumulável.
- **Tokens como `float64`** permite refill fracionário. Com rate=10 e elapsed=50ms, adiciona 0.5 tokens. Se o bucket tinha 0.7, passa para 1.2 → a próxima `Allow()` sucede. Com `int` seria impossível representar refill sub-1.
- **Custo por `Allow()`:** 1 `time.Now()` (~20 ns), aritmética (~5 ns), 1 lock (~20-50 ns sob contenção). Total: ~30-100 ns.

### Matemática do efeito

Em regime permanente (após burst consumido):

```
taxa efetiva = rate tokens/s
```

Em burst fresco (bucket cheio):

```
até burst requisições podem passar instantaneamente.
```

No longo prazo, média das aceitas = rate. Curto prazo, desvio até burst.

Escolha de `burst`: tipicamente 2-10× `rate` por segundo. Maior que isso e você perde proteção contra rajadas. Menor e você penaliza bursts naturais.

### Concorrência

Múltiplas goroutines chamando `Allow()` no mesmo bucket:

- Um `sync.Mutex` protege `tokens` e `lastRefill`. Não há versão lock-free trivial porque a atualização envolve duas variáveis.
- Alternativa avançada: `atomic.Int64` guardando `tokens << 32 | lastRefillEpochMs`, com CAS loop. Ganha 2-3× em alta contenção; complica leitura do código. Neste experimento ficamos com o mutex.

---

## 2. Leaky bucket — o primo estrito

Duas variáveis:

- **`queue`** (int ou fila real): quantas requisições estão "no bucket".
- **Timer/dreno** em background a taxa `rate`, decrementando `queue`.

Semântica:

- `Allow()`: se `queue < capacity`, incrementa e aceita (de fato "enfileira"); senão rejeita.
- Background: a cada `1/rate`, decrementa `queue` (`queue = max(0, queue - 1)`).

### Diferença de sabor com token bucket

- Token bucket acumula **capacidade de gastar** (tokens).
- Leaky bucket acumula **trabalho pendente** (queue).
- Token tolera burst: se bucket cheio, 100 req passam instantaneamente.
- Leaky não tolera burst: mesmo com bucket vazio, só `rate` req/s saem.

### Quando usar leaky

- Downstream com **concorrência estrita** (ex: shard de DB com 10 conexões máx). Você quer que saiam no máximo X/s, **independente** do input.
- Implementação de jitter controlado (queue suaviza picos).

### Custo

Dreno em background = 1 goroutine + 1 timer por bucket. Para 10k buckets = 10k goroutines. É viável (goroutines são baratas), mas memória crescente. Alternativa: dreno lazy — como token bucket, calcula `saídas = elapsed × rate` e decrementa no momento da próxima chamada. Isso reconvém ao token bucket com semântica invertida — e é por isso que a maioria das libs reais só implementa token bucket.

---

## 3. Sliding window — o mais preciso

Duas variantes canônicas:

### 3.1 Sliding window log

Guarda timestamp de cada requisição numa fila ordenada. Em cada `Allow()`:

1. Remove timestamps mais antigos que `now - W`.
2. Se `len(log) < limit`, aceita e adiciona; senão rejeita.

Memória: **1 timestamp por requisição dentro da janela**. Para 10k req/s e W=60s, são 600k timestamps = ~4.8 MB por cliente. Impraticável em escala.

### 3.2 Sliding window counter (aproximado)

Duas janelas fixas adjacentes (a "atual" e a "anterior"), cada uma com contador. A aproximação ponderada:

```
count_estimated = count_current + count_previous × (1 - offset/W)
```

onde `offset` é quanto da window atual já passou.

Memória: 2 contadores por cliente (~16 bytes). Erro de ~0.3% em média, ~6% no pior caso — aceitável na maioria dos cenários.

### Quando usar

- **Sliding window counter** é o default do `nginx limit_req` moderno e de rate limiters sérios em escala (Stripe, Cloudflare). É uma boa escolha default.
- **Sliding window log** para auditoria (onde você precisa saber exatamente quais requests passaram), não para rate limit hot path.

---

## 4. Comparação memória × precisão × custo

| Algoritmo | Mem/cliente | Custo `Allow()` | Tolera burst? | Preciso? |
|-----------|-------------|-----------------|---------------|----------|
| Token bucket | ~32 B | ~30-100 ns | Sim (até burst) | Aproximado |
| Leaky bucket (lazy) | ~24 B | ~30-100 ns | Não | Aproximado |
| Sliding window log | ~16 B × QPS × W | ~O(log N) | N/A | Exato |
| Sliding window counter | ~24 B | ~40 ns | Parcialmente | Aprox. 5% erro |
| Fixed window counter (ingênuo) | ~16 B | ~20 ns | **2× burst nos limites** | Ruim |

**Moral em billing:** token bucket é o default. Sliding window counter se você precisa de exatidão global (ex: cap SLA por customer). Fixed window counter é uma pegadinha de code review — no boundary entre duas janelas, um cliente pode enviar 2× o limite ("last second of minute A + first second of minute B").

---

## 5. Rate limit distribuído — o que muda

Se você tem N réplicas atrás de um LB que faz round-robin, rate per-customer por réplica multiplica por N — o customer acaba fazendo `N × limite`. Soluções:

### 5.1 Redis + Lua atômico

```lua
-- INCR com fallback para expiração
local current = redis.call("INCR", KEYS[1])
if current == 1 then redis.call("EXPIRE", KEYS[1], ARGV[1]) end
return current
```

Round-trip: ~0.5-2 ms/decisão. Para hot path com p99 < 10 ms, adicionar 1 ms é aceitável. Para p99 < 1 ms, não.

### 5.2 Redis-Cell (módulo)

`CL.THROTTLE` faz token bucket atômico em Redis. Uma chamada, uma resposta. Mais rápido que Lua, mas módulo custom.

### 5.3 Local + sincronização periódica

Cada réplica mantém contador local. A cada N ms, agrega via gossip/Kafka/Redis. Eventualmente consistente: pode vazar (N_réplicas - 1) × (intervalo / 1s) × rate no pior caso.

### 5.4 Consistent hashing do customer

Customer → sempre mesma réplica via hash(customerID). Decisão local, sem round-trip. Problema: hotspot (customer grande esgota 1 réplica); migração de réplicas (rebalancing).

**Em billing real:** tipicamente Redis central para tier premium (cota exata), local com slack para tier free (aceita pequenas violações em troca de latência).

---

## 6. Implementação deste experimento

`rate_limit.go` tem `TokenBucket`:

```go
type TokenBucket struct {
    mu         sync.Mutex
    rate       float64     // tokens/segundo
    burst      float64     // capacidade
    tokens     float64     // tokens atuais
    lastRefill time.Time
}

func NewTokenBucket(rate, burst float64) *TokenBucket
func (b *TokenBucket) Allow() bool
func (b *TokenBucket) AllowN(n float64) bool
```

Notar:

- **`AllowN`** generaliza: `Allow() == AllowN(1)`. Útil quando requisições têm "peso" diferente (ex: query leve = 1 token; query pesada = 10 tokens).
- **`sync.Mutex`** escolhido por simplicidade. Em contenção extrema, considerar sharding (N buckets por cliente, hash→shard) ou CAS atômico.
- **`time.Now()` **só ocorre sob lock**. Poderia ser antes, mas então `elapsed` poderia ser negativo em outra goroutine se houver reordering. Ficar simples.

---

## 7. Testes e benchmarks

### `TestTokenBucket_Allow`

Verifica três comportamentos críticos:

1. **Burst inicial passa:** com `burst=5`, as primeiras 5 chamadas consecutivas retornam `true`.
2. **Após burst, rejeita:** sexta chamada retorna `false`.
3. **Refill após tempo:** espera `1/rate`, próxima chamada sucede.

### `BenchmarkTokenBucket_Allow`

Single-thread, mede overhead puro de `Allow()`. Esperado: **20-50 ns/op** em CPU moderna. Composto de: `time.Now()` (~15-25 ns), aritmética (~5 ns), `sync.Mutex.Lock/Unlock` uncontended (~10-20 ns).

### `BenchmarkTokenBucket_Parallel`

Usa `b.RunParallel` para criar contenção. Esperado: sob `GOMAXPROCS` goroutines, latência sobe para **100-500 ns/op** dependendo da escalabilidade do mutex. O gargalo é a cache line do mutex oscilando entre os cores (MESI traffic), não o cálculo.

Alternativa para esse bench (não implementada): sharding em N buckets, hash(goroutine) → bucket. Remove contenção ao custo de precisão (cada shard tem rate/N → efeito colateral).

---

## 8. Como rodar

```bash
cd 08-high-scale-patterns/01-rate-limiting

go test -v                                    # correção
go test -bench=. -benchmem -count=5           # performance
go test -bench=. -benchtime=5s                # tempo maior para estabilidade
go test -bench=BenchmarkTokenBucket_Parallel -cpu=1,2,4,8   # escalabilidade
```

---

## 9. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkTokenBucket_Allow-24         52.4 ns/op    0 B/op    0 allocs/op
BenchmarkTokenBucket_Parallel-24     115.4 ns/op    0 B/op    0 allocs/op   (b.RunParallel, 24 threads)
```

### Leitura

1. **Single-thread Allow: 52 ns.** Componentes: `time.Now()` (~15-25 ns via vDSO), aritmética de tokens (~5 ns), `sync.Mutex.Lock/Unlock` uncontended (~15-20 ns). ~19 milhões de decisões de rate-limit por segundo por core.
2. **Parallel Allow: 115 ns.** Apenas **2.2× mais lento** sob 24 threads concorrentes. O mutex do TokenBucket sofre com MESI traffic na cache line, mas como cada call é curta, a contenção fica gerenciável. Alternativa para alta contenção real: CAS atômico sobre `(tokens, lastRefillNanos)` empacotados em `uint64` — evita lock totalmente.
3. **Capacidade:** ~8-10M rate-limit decisions/s por core mesmo sob contenção. Num billing com 1M tx/s distribuído em 8 cores, o rate limit é **3 ordens de magnitude mais rápido** que a carga — nunca será gargalo.

**Nota:** o benchmark testa um único bucket global. Em produção, **um bucket por merchant_id** (via `sync.Map` ou sharding) reduz contenção — cada merchant tem sua própria cache line.

---

## 10. Referências

- [`golang.org/x/time/rate`](https://pkg.go.dev/golang.org/x/time/rate) — token bucket de referência em Go.
- Cloudflare blog: *How Cloudflare Throttles Rate Limits*.
- Stripe engineering blog: *Scaling Your API with Rate Limiters*.
- Google SRE book, cap. *Handling Overload*.
- `nginx` source: `ngx_http_limit_req_module.c` (leaky bucket clássico).

---

## 11. Perguntas para reflexão

1. **Por que `tokens` é `float64` e não `int`?** (Refill fracionário; sem isso, rate < 1/s falha.)
2. **Qual o problema se `lastRefill` for global em vez de per-bucket?** (Buckets "roubam" tokens uns dos outros; impossível contabilizar per-cliente.)
3. **Em `BenchmarkTokenBucket_Parallel`, por que a latência cresce com `GOMAXPROCS`?** (Cache line do mutex bouncing entre cores; MESI invalida cada vez que outro core escreve.)
4. **Se `burst=10000` e `rate=100`, quanto tempo o cliente pode enviar 10k req/s?** (100 segundos — bucket cheio drena em `burst/rate`.)
5. **Token bucket em Redis via Lua — por que Lua e não pipelined `GET+SET`?** (Atomicidade: entre GET e SET, outra instância pode modificar. Lua executa dentro do Redis single-threaded.)
