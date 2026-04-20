# 08-05 — Batch Processing: amortizando overhead fixo em N itens

Todo sistema de billing sério produz um fluxo contínuo de eventos pequenos: linhas de log de auditoria, métricas de invoice, writes em tabela de ledger, mensagens em tópico Kafka. O impulso ingênuo é tratar cada evento individualmente — 1 `INSERT`, 1 syscall, 1 publish. Em volume real, isso é insustentável: o custo fixo por-operação domina o custo útil.

Este experimento implementa **micro-batching** genérico em Go: acumular até N itens OU esperar até T ms, o que vier primeiro, e então flushar. É o padrão que sustenta Kafka producers (`linger.ms`), Prometheus remote_write, Datadog agent, CloudWatch PutLogEvents. Em ~80 linhas de stdlib com generics.

O foco pedagógico: **o trade-off latência × throughput não é uma curva suave — tem um ponto de inflexão claro** definido pelo SLO. Calibrar T em função do p99 tolerado é a discussão que você terá em qualquer design review onde esse padrão apareça.

---

## 1. Por que bater — a matemática do overhead fixo

Toda operação I/O tem dois componentes:

```
custo_total = custo_fixo + custo_por_item × N
```

Para N=1, `custo_fixo` domina. Em:

| Operação | Custo fixo | Custo/item | Break-even |
|----------|------------|------------|------------|
| `INSERT` em Postgres local | ~200 µs (parse + plan + fsync cadenciado) | ~5 µs | N ≈ 40 |
| Kafka produce | ~2 ms (ack RTT) | ~20 µs (serialização) | N ≈ 100 |
| AWS CloudWatch PutLogEvents | ~30 ms (HTTPS + auth) | ~1 µs | N ≈ 30k |
| write(2) em SSD | ~5 µs (syscall + page cache) | ~0.1 µs/byte | N ≈ 50 |

Amortizando sobre N itens:

```
custo_por_item_efetivo = custo_fixo/N + custo_por_item
```

Para Kafka com N=100: `2ms/100 + 20µs = 40 µs`. Sem batching: `2ms + 20µs ≈ 2.02 ms`. Ganho: **~50×**. Sem batching, não há Kafka a 100k msg/s — é matemática.

---

## 2. Dois gatilhos, "OR"

Um batcher útil flusha por **qualquer um** dos dois gatilhos:

### 2.1 Size trigger (`flushSize`)

Quando o buffer acumula N itens, flusha imediatamente sem esperar timer. Garante que em tráfego alto a latência não cresce indefinidamente.

### 2.2 Time trigger (`flushInterval`)

Quando `flushInterval` passa desde o último flush, flusha mesmo com buffer parcialmente cheio. Garante que em tráfego baixo, os itens não ficam presos para sempre.

### 2.3 "OR", não "AND"

```
flushar quando (len(buf) >= N) OR (since_last_flush >= T)
```

Implementar como `AND` significaria: em tráfego baixo, o item do cliente fica no buffer até chegar N — potencialmente minutos. Inaceitável.

O mínimo garantido: **latência máxima = T**. Em tráfego alto, T é ignorado (size dispara primeiro). Em tráfego baixo, N é ignorado (time dispara primeiro).

---

## 3. Calibrar N e T: o trade-off em números

Tome um billing API com SLO p99 de 200 ms na resposta ao cliente. A chamada assíncrona para o log de auditoria pode ficar em buffer até X ms sem comprometer SLO (o ack do batch é assíncrono ao cliente). Mas se o audit é síncrono com a resposta, o budget é apertado.

| Cenário | `flushInterval` | `flushSize` | Racional |
|---------|-----------------|-------------|----------|
| Log async (best-effort) | 5 s | 10k | Throughput-first; cliente não espera |
| Metrics export | 10-60 s | 1k | Alinhado a scrape interval |
| DB writes async | 50-100 ms | 100 | Balanceado |
| DB writes sync (raro) | 5 ms | 50 | Latência-first |
| Kafka producer | 5-10 ms (`linger.ms`) | 16 KB (`batch.size`) | Kafka defaults |

**Regra prática em billing:**

- Se o operador humano espera, **T < 100 ms**.
- Se é background (export, analytics), **T ≥ 1 s**; ganho de throughput é 10-100×.

---

## 4. Padrões de implementação em Go

### 4.1 `sync.Mutex` + slice (simples)

```go
type Batcher struct {
    mu  sync.Mutex
    buf []Item
}
func (b *Batcher) Add(v Item) {
    b.mu.Lock(); defer b.mu.Unlock()
    b.buf = append(b.buf, v)
    if len(b.buf) >= N { go b.flushLocked() }
}
```

- **Prós:** trivial. Não requer goroutine extra.
- **Contras:** todo `Add` pega lock; sob alta contenção, é gargalo. Time trigger exige goroutine separada com `time.Ticker`. Flush pode correr concorrentemente com `Add` se não for cuidadoso.

### 4.2 `chan T` + goroutine consumidora (este experimento)

```go
type Batcher[T any] struct {
    in    chan T
    flush func([]T)
    ...
}
func (b *Batcher[T]) Add(v T) { b.in <- v }
func (b *Batcher[T]) loop() {
    buf := make([]T, 0, N)
    ticker := time.NewTicker(T)
    for {
        select {
        case v := <-b.in:
            buf = append(buf, v)
            if len(buf) >= N { b.flush(buf); buf = buf[:0] }
        case <-ticker.C:
            if len(buf) > 0 { b.flush(buf); buf = buf[:0] }
        case <-b.done:
            if len(buf) > 0 { b.flush(buf) }
            return
        }
    }
}
```

- **Prós:** idiomático Go. Acumulador (`buf`) é **thread-local** — sem lock. `Add` apenas envia em canal. Ticker e flush isolados numa goroutine dedicada.
- **Contras:** custo por `Add` é o send do canal (~50-200 ns com buffer; ~200-500 ns sem). Canal pode encher se flush for muito lento (discutido em §5).

Este é o padrão escolhido — replica o design interno do Kafka producer Java, do slog handler padrão da stdlib, do `otelsdk` batcher, do Prometheus pushgateway.

### 4.3 Double buffering (avançado)

Dois slices, `active` e `flushing`. `Add` escreve em `active`. No flush, swap atômico: `flushing := active; active := new slice`. Flush no `flushing` sem lock. Goroutine de `Add` continua escrevendo em `active` zero-contention.

Reserva para quando o padrão 4.2 é medido como gargalo — raro em billing.

---

## 5. O problema do canal cheio — e como tratá-lo

`chan T` tem buffer finito. Se o consumidor (goroutine de flush) está mais lento que o produtor (chamadas a `Add`), o canal enche. Então:

```go
func (b *Batcher[T]) Add(v T) {
    b.in <- v  // ← BLOQUEIA se canal cheio
}
```

Bloqueio propaga contrapressão pro caller. Em HTTP handler, isso significa que o handler **espera** até conseguir inserir no batcher — aumenta latência percebida. Em cenário de pico súbito, pode cascatear falhas.

### 5.1 Três estratégias

#### 5.1.a `Add` bloqueante (este experimento)

```go
func (b *Batcher[T]) Add(v T) { b.in <- v }
```

- **Semântica:** natural backpressure. Se flush está lento, o produtor ouve.
- **Risco:** em handler HTTP, usuário espera.
- **Mitigação:** dimensionar `flush` para nunca ficar atrás (bench do throughput).

#### 5.1.b `Add` com select + default (drop-on-full)

```go
func (b *Batcher[T]) Add(v T) bool {
    select {
    case b.in <- v: return true
    default:         return false  // buffer cheio, descarta
    }
}
```

- **Semântica:** nunca bloqueia. `Add` pode falhar.
- **Uso:** logs/metrics onde perder 1% do tráfego é aceitável para proteger p99.
- **Caller:** obrigatório tratar `false` — incrementar contador de `dropped`.

#### 5.1.c `Add` com timeout (compromisso)

```go
func (b *Batcher[T]) AddWithTimeout(ctx context.Context, v T) error {
    select {
    case b.in <- v: return nil
    case <-ctx.Done(): return ctx.Err()
    }
}
```

- **Semântica:** espera até timeout, então falha. Melhor de dois mundos se o caller tem um budget explícito.

### 5.2 Escolha deste experimento

`Add` bloqueante (5.1.a) — simples, natural backpressure, o caller pode trocar por não-bloqueante em wrapper. Variantes (5.1.b/c) deixadas como exercício. O buffer do canal é dimensionado em `flushSize × 2` para ter folga de ~1 flush de atraso antes de bloquear.

---

## 6. Integração com o ecossistema: exemplos reais

### 6.1 Kafka producer

```
producer.batchSize  = 16384      // bytes; equivalente a nosso flushSize
producer.lingerMs   = 5          // ms; equivalente a nosso flushInterval
producer.bufferMemory = 32MB     // hard cap; análogo ao buffer do canal
```

Quando o producer atinge `batchSize` OU `lingerMs`, envia o batch ao broker.

### 6.2 Prometheus scrape

O Prometheus server faz "batching por pull": a cada `scrape_interval` (default 15 s), coleta **todas** as métricas do target em uma única request. É um batcher invertido — em vez de o producer flushar, o consumer puxa com cadência fixa. Equivalente a T=15s e N=∞.

### 6.3 OpenTelemetry SDK

`BatchSpanProcessor` tem parâmetros idênticos: `maxExportBatchSize` (size), `scheduledDelayMillis` (time). Ao receber span, `Add` é não-bloqueante (drop-on-full, incrementa `otel_span_dropped` metric) — escolha típica para telemetria.

### 6.4 `slog` na stdlib Go (1.21+)

O `slog.Handler` padrão escreve cada record diretamente — **não** batch. Para batching, você escreve um handler customizado ou usa `lumberjack`+buffer. Ponto: stdlib prefere correção sobre throughput; batching é opt-in.

---

## 7. Implementação deste experimento

`batcher.go` expõe:

```go
type Batcher[T any] struct {
    in      chan T
    done    chan struct{}
    flushFn func([]T)
    size    int
    interval time.Duration
    wg      sync.WaitGroup
}

func NewBatcher[T any](flushSize int, flushInterval time.Duration, flushFn func([]T)) *Batcher[T]
func (b *Batcher[T]) Add(v T)
func (b *Batcher[T]) Close()
```

Escolhas:

- **Generic `T`** — zero-cost abstraction em Go 1.18+. Sem `interface{}`, sem type assertion, sem boxing.
- **Canal bufferizado em `2 × flushSize`** — folga de ~1 flush antes de `Add` bloquear.
- **`Close` flusha pending** — garantia de no-data-loss em shutdown normal. Em crash, os itens no canal se perdem (trade-off de durability aceitável para batching de telemetria; não-aceitável para pagamentos).
- **`flushFn` é chamada em goroutine dedicada** — não bloqueia o loop de consumer. Nova goroutine por flush? Aqui, síncrona no loop por simplicidade; se `flushFn` é lenta, o canal enche e `Add` bloqueia (contrapressão).

---

## 8. Testes e benchmarks

### `TestBatcher_SizeTrigger`

Adiciona exatamente `flushSize` items; verifica que 1 chamada a `flushFn` aconteceu com `flushSize` items. Sem esperar timer. Garante que size trigger funciona.

### `TestBatcher_TimeTrigger`

Adiciona 1 item, espera `> flushInterval`, verifica que `flushFn` foi chamada com 1 item. Garante que time trigger funciona mesmo sem atingir size.

### `TestBatcher_CloseFlushesPending`

Adiciona k items < flushSize. Chama `Close()`. Verifica que `flushFn` recebeu os k. Garante no-data-loss em shutdown normal.

### `BenchmarkBatcherAdd`

Mede custo por `Add` com `flushFn` no-op. Esperado: **~50-200 ns** (canal bufferizado send). Essencial: isso precisa ser bem **menor** que o custo fixo por-item que você estava tentando amortizar, caso contrário o batcher é um overhead líquido.

### `BenchmarkBatcherThroughput`

Simula `flushFn` caro (sleep 100 µs, aproximando syscall ou roundtrip). Compara:

- **Sem batching:** cada `Add` dispara flush. 10 µs de batching + 100 µs de syscall = ~110 µs/item.
- **Com batching** (size=100): ~1 µs/item (100 µs syscall amortizado sobre 100 items).

Fator esperado: **~50-100× throughput**. É o número que justifica toda a complexidade do padrão.

---

## 9. Como rodar

```bash
cd 08-high-scale-patterns/05-batch-processing

go test -v
go test -race -v
go test -bench=. -benchmem -count=5
```

---

## 10. Resultados esperados

Ambiente: devcontainer Linux · Go 1.24 · i7-13700F.

```
BenchmarkBatcherAdd-24              <aguardando>   <allocs>
BenchmarkBatcherThroughput-24       <aguardando>   <allocs>
BenchmarkBatcherThroughput_NoBatch  <aguardando>   <allocs>
```

### Leitura esperada

1. **`BenchmarkBatcherAdd` ~50-200 ns/op.** Essencial estar abaixo de 1 µs; caso contrário o batcher é mais caro que a operação que deveria estar amortizando.
2. **`BenchmarkBatcherThroughput` com size=100** deve ser **~50× mais rápido** que o baseline sem batch. Quanto maior o custo fixo, maior o ganho.

---

## 11. Anti-padrões conhecidos

### 11.1 Flush síncrono no `Add`

```go
func (b *Batcher[T]) Add(v T) {
    b.buf = append(b.buf, v)
    if len(b.buf) >= N {
        b.flushFn(b.buf) // ← no caller thread
        b.buf = b.buf[:0]
    }
}
```

Para o caller, 1 em cada N `Add`s custa caro (o flush todo). p99 do `Add` fica péssimo. Em HTTP handler, **aleatoriamente** a request 100 demora 200 ms enquanto as outras 99 demoram 100 µs.

Solução: flush na goroutine do loop (padrão 4.2), não no `Add`. Caller vê latência estável.

### 11.2 Não propagar `Close` em shutdown

Se o processo morre sem `Close()`, os itens no buffer e no canal são perdidos. Em billing, perder um audit log pode ser regulatório.

Solução: integrar com [03-graceful-shutdown](../03-graceful-shutdown/) — `Close()` no caminho de shutdown, antes de fechar listeners.

### 11.3 Buffer do canal muito grande

```go
batcher := NewBatcher[Event](100, time.Second, flush)
// buffer interno = 200
```

Se o consumer morrer e ninguém rodar `Close`, os 200 items ficam na memória. Se T é gigante, o GC pode não liberar por minutos. **Dimensionar** o canal em `2 × flushSize`, não mais.

### 11.4 Uso como fila durável

Um batcher **em memória** não substitui uma fila durável (Kafka, SQS). Se o processo crasha, os itens em buffer somem. Use batcher para **otimizar escrita em** fila durável, não como substituto dela.

---

## 12. Referências

- Apache Kafka producer: `linger.ms` e `batch.size` — a referência canônica.
- OpenTelemetry SDK: `BatchSpanProcessor` em Go.
- `otel/sdk/trace/batch_span_processor.go` — implementação de referência, ~250 linhas, mesmo padrão.
- Google SRE Book, cap. *Real-world examples of batch processing*.

---

## 13. Perguntas para reflexão

1. **Por que o gatilho é OR e não AND?** (AND prenderia itens no buffer em tráfego baixo; inaceitável para SLO.)
2. **Se `flushFn` bloqueia por 10 s, qual o impacto em `Add`?** (Canal enche em `2×flushSize` items; depois `Add` bloqueia até canal drenar. Contrapressão natural.)
3. **Qual a diferença semântica entre `Add` bloqueante e drop-on-full?** (Bloqueante preserva dados ao custo de latência; drop preserva latência ao custo de dados. Escolha pelo SLO.)
4. **Por que generics `[T]` e não `interface{}`?** (Zero-cost: sem boxing, sem type assertion. `interface{}` forçaria alocação por item.)
5. **Em billing de pagamentos reais, você bateria writes no ledger?** (Não — cada pagamento é single-record transacional; batching comprometeria durability. Batch só é ok para telemetria/audit assíncrono.)
