# 08-07 — Backpressure: propagando lentidão em vez de escondê-la

O instinto errado do engenheiro iniciando em sistemas de alta escala é **"adicionar buffer para aguentar o pico"**. Tech debt clássico: o buffer cresce, a memória explode, o processo morre com OOM. A disciplina correta é o oposto — **propagar a lentidão o quanto antes**, fazendo-a visível, com buffers pequenos e políticas explícitas para quando encher.

Este experimento contrasta três políticas (block / reject / drop-oldest) em canais Go bounded e mede o impacto em throughput e latência. Não implementamos estruturas novas — o Go já dá o primitivo certo (`chan T`); o aprendizado é **saber como usar**.

---

## 1. O problema do unbounded

Toda fila/canal/buffer sem limite é um bug esperando acontecer:

```go
ch := make(chan Event, 1<<30)  // "um bilhão, relaxa"
```

A memória cresce **linearmente com a diferença de taxas** produtor − consumidor. Se produtor faz 10k/s, consumidor 9k/s, você acumula 1k/s = 3.6M eventos/hora. Em memória? 1 KB/evento = 3.6 GB/hora. Em 8 horas a aplicação morre.

Pior ainda: durante a acumulação, **nada sinaliza a sobrecarga**. Throughput do consumidor permanece em 9k/s, `/metrics` parece saudável, logs limpos. O que explode sem aviso é o RSS (memória residente).

O **valor** do bounded buffer é **ser visível** quando está cheio. "Meu buffer de 1024 está 95% cheio há 5 min" é um alerta acionável; "meu buffer ilimitado tem 34M elementos" é um incidente.

---

## 2. Canal bounded: três políticas de cheio

```go
ch := make(chan Event, 1024)
```

Quando o produtor tenta `ch <- v` e o buffer está cheio, há três comportamentos possíveis:

### 2.1 Block (puro backpressure)

```go
ch <- v  // bloqueia até haver espaço
```

- Produtor **parka** no canal até o consumidor drenar um slot.
- Ninguém perde dado.
- Latência do produtor cresce sob carga; se for um handler HTTP, isso propaga para o cliente (HTTP 504 eventualmente, ou TCP backpressure se o cliente não timeouta).

**Usar quando:** cada evento importa (pagamentos, transações, auditoria). A lentidão precisa propagar — é isso que eventualmente sinaliza ao LB para tirar a instância de rotação.

### 2.2 Reject (429/503)

```go
select {
case ch <- v:
    // enfileirou
default:
    // buffer cheio — rejeita
    metrics.drops.Add(1)
    return ErrOverload
}
```

- Produtor recebe "cheio" imediatamente, sem esperar.
- Delega ao caller decidir (retry com backoff, fallback, desistir).
- Consumidor drena no seu ritmo.

**Usar quando:** API pública com SLO de disponibilidade. Retornar 429/503 cedo é melhor que bloquear o cliente por segundos. Protege o serviço de si mesmo.

### 2.3 Drop-oldest

```go
select {
case ch <- v:
default:
    <-ch    // descarta o mais antigo
    ch <- v // insere o novo
}
```

- "O dado mais recente vale mais". Sacrifica o histórico.
- **Race condition sutil:** entre `<-ch` e `ch <- v`, outra goroutine pode enfileirar. Sob multiple-producer, a garantia de "sempre cabe o novo" é frágil sem um mutex externo.

**Usar quando:** telemetria (gauge de "última temperatura"), cache de métrica recente, updates de UI ao vivo. **Nunca** para transações ou auditoria.

### 2.4 Tabela

| Política | Ninguém bloqueia | Sem perda | Implementação |
|----------|-----------------|-----------|---------------|
| Block | ❌ | ✅ | `ch <- v` |
| Reject | ✅ | ❌ (rejeições contabilizadas) | `select / default` |
| Drop-oldest | ✅ | ❌ (perda silenciosa) | `select / default / drop + send` |

---

## 3. Backpressure em pipelines multi-estágio

Considere: `fetch → validate → apply → audit`. Ligados por canais bounded pequenos (16-128 cap).

```
fetch ──chan(32)──▶ validate ──chan(32)──▶ apply ──chan(32)──▶ audit
```

Se `apply` é o gargalo:

1. O canal `validate → apply` enche em segundos.
2. `validate` bloqueia em `ch <- v` (backpressure) — sua goroutine parka.
3. O canal `fetch → validate` enche.
4. `fetch` bloqueia.
5. Se `fetch` é chamado por um handler HTTP, o handler bloqueia. Nova request chega, não processa.
6. Requests acumulam no accept queue do kernel.
7. Eventualmente, `readinessProbe` falha (ou o LB detecta latência alta).
8. LB tira a instância de rotação. Traffic vai para outros pods.

**A lentidão do `apply` se propagou até o LB em segundos**, sem OOM, sem métricas falsas de saúde. Isso é saúde. Compare com a alternativa unbounded: `fetch` continuaria aceitando, buffer crescendo, até OOM.

### 3.1 Escolher o tamanho do canal

Regra prática: **pequeno o suficiente para propagar rápido, grande o suficiente para absorver jitter**.

- Canal entre produtor e consumidor steady-state → cap = 1-4 tipicamente. Absorve jitter de scheduler (context switch de ~μs).
- Canal entre produtor rápido e consumidor com I/O → cap = 16-256. Absorve I/O burst.
- Canal como "inbox" de worker pool → cap = N_workers × 2-4.

Em dúvida, **comece em 0 (unbuffered)** e meça. Unbuffered força rendezvous imediato; se mostra ser gargalo, aumenta. O caminho oposto (começar em 1024 e reduzir) raramente acontece.

---

## 4. Load shedding no edge × backpressure interno

Duas camadas complementares:

- **Edge (LB / reverse proxy):** SLA global. Rejeita com 429/503 cedo, antes do backend. Nginx `limit_req`, Envoy rate limit filter.
- **Interno (canal + reject):** defesa em profundidade. Se um consumer foi mal dimensionado, não leva o processo junto.

Pipeline típico de billing:

```
Client
  │
  ▼
LB (rate limit global) ── 429 ──▶ Client
  │
  ▼
App handler
  │  (aquisição de slot em semáforo/channel bounded)
  ▼  se bounded cheio: 503
Processor
  │  (pipeline com backpressure interno)
  ▼
DB pool (MaxOpenConns)
```

Cada camada pode rejeitar. O caller sempre sabe imediatamente (ns/ms), nunca fica pendurado em espera infinita.

---

## 5. Erros comuns

### 5.1 "Dimensionei o buffer para não encher nunca"

`cap=1<<16`, "com certeza nunca enche em pico normal". Mantra falso. O pico que derruba você é o **inesperado** — retry storm de cliente bugado, Black Friday, DDoS leve. Quando encher, você tem 600 MB presos até consumidor drenar. Se OOM, perdeu todos eles de qualquer jeito.

### 5.2 "Vou retentar até conseguir enviar"

```go
for {
    select {
    case ch <- v:
        return
    default:
        time.Sleep(10 * time.Millisecond)
    }
}
```

Anti-padrão. Se `ch` está cheio há 5 min, esse loop CPU-spins por 5 min. Use `ch <- v` (block) ou converta para reject. Busy-wait é o pior dos dois mundos.

### 5.3 Single slot canal como "mutex ersatz"

```go
ch := make(chan struct{}, 1)
ch <- struct{}{}  // "lock"
defer func() { <-ch }()  // "unlock"
```

Funciona, mas é 3-5× mais lento que `sync.Mutex` e mais difícil de ler. Use canal para **passar dados**, mutex para **proteger dados**.

---

## 6. Testes e benchmarks deste experimento

Os benchmarks comparam explicitamente as duas políticas principais.

### `BenchmarkBoundedChannelFull_Blocking`

Produtor e consumidor em goroutines separadas. O consumidor é **intencionalmente** ~10× mais lento que o produtor — canal enche quase imediatamente. Medimos o throughput do produtor (que passa a maior parte do tempo blocked).

Resultado esperado: o produtor sincroniza com o consumidor; throughput = min(taxa_produtor, taxa_consumidor). A latência por `ch <- v` reflete o tempo de drain.

### `BenchmarkBoundedChannelFull_Rejecting`

Mesmo setup, mas produtor usa `select / default` → incrementa contador de drops quando cheio. Throughput do produtor é máximo (não bloqueia), mas uma fração alta é descartada.

### `TestBackpressure_Demo`

Teste que demonstra: com produtor em 100k/s e consumidor em 10k/s, canal cap=10 satura em <100μs e o produtor fica "throttled" pela latência do consumidor. Imprime contadores esperados.

---

## 7. Como rodar

```bash
cd 08-high-scale-patterns/07-backpressure

go test -v                                  # demo
go test -bench=. -benchmem -count=5         # blocking vs rejecting
```

---

## 8. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkBoundedChannelFull_Blocking-24              89.4 ns/op    0 drops         (producer espera)
BenchmarkBoundedChannelFull_Rejecting-24              2.7 ns/op    99.77% dropped  (select default)
BenchmarkBoundedChannelFull_Rejecting_Parallel-24    12.8 ns/op    ~100% dropped   (24 threads)
```

### Leitura

1. **Blocking: 89 ns/op.** Producer dorme no canal cheio até consumer drenar um slot. O custo por op inclui o handoff completo (park → wake → send). Throughput fica **limitado pelo consumer** — é literalmente backpressure propagando.
2. **Rejecting: 2.7 ns/op, 99.77% dropped.** Quando o consumer é muito mais lento que o producer, `select { case ch <- v: default: drop++ }` descarta imediatamente. O producer roda à **velocidade total da CPU** (400M ops/s!). **99.77% dos dados são perdidos** — aceitável APENAS se for logs/metrics onde lossiness é tolerada.
3. **Rejecting paralelo: 12.8 ns/op.** Sob 24 threads produtoras, a contenção no select sobe para ~13 ns mas ainda processa ~80M decisões/s no total.

### Quando escolher cada estratégia

- **Blocking** (padrão seguro): pipelines de pagamento/billing onde perder uma tx = perder dinheiro. O producer naturalmente desacelera junto com o consumer → eventualmente o HTTP server devolve 503/429 ao cliente. Protege o sistema de OOM sem perder dados.
- **Rejecting** (`select default`): logs, metrics, tracing amostrado. Perder um log não é crítico; perder o serviço inteiro por OOM é.
- **Drop-oldest**: streams de dados onde só o mais recente importa (ex.: price ticker, telemetry). Requer ring buffer custom, não é idiomático com channels stdlib.

**Moral:** *backpressure é o oposto de "otimização"* — é propositalmente desacelerar. Em billing, essa desaceleração é o que impede transações aceitas virarem perdidas por OOM.

---

## 9. Referências

- Rob Pike — [*Concurrency Patterns*](https://go.dev/blog/pipelines) (explicação canônica de pipelines com cancellation).
- [*Concurrency in Go*](https://www.oreilly.com/library/view/concurrency-in-go/9781491941294/) — Katherine Cox-Buday, capítulo sobre backpressure.
- Netflix — [Netflix Concurrency Limits library](https://github.com/Netflix/concurrency-limits) (implementa adaptação automática).
- Google SRE Book — *Handling Overload*.
- Brendan Gregg — *Systems Performance*, seção sobre filas (queueing theory aplicada).

---

## 10. Perguntas para reflexão

1. **Se seu produtor é um handler HTTP, o que acontece com o cliente quando o canal interno bloqueia?** (A request handler fica pendurado → cliente vê timeout; eventualmente o Go server retorna se o ctx do request expirar.)
2. **Por que `drop-oldest` tem race condition entre producers múltiplos?** (Entre `<-ch` e `ch <- v`, outra goroutine pode enfileirar e o `ch <- v` bloqueia; a semântica "sempre cabe" quebra.)
3. **Em um pipeline de 5 estágios com canais unbounded, qual estágio é responsável por propagar backpressure?** (Nenhum — backpressure não acontece sem um canal bounded. Você tem que escolher deliberadamente.)
4. **`chan struct{}` como semáforo de N slots: comparar com `sync.Semaphore` (golang.org/x/sync/semaphore).** (`chan` é mais barato em ops uncontended, semaphore suporta `Acquire(n)` multi-unit.)
5. **Quando escolher `sync.Cond` em vez de canal bounded?** (Quase nunca. Cond é primitivo de baixo nível com API frágil — prefira canais ou `sync.RWMutex + broadcast`.)
