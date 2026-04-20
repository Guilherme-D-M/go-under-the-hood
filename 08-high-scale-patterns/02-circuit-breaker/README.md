# 08-02 — Circuit Breaker: state machine em 200 linhas

O circuit breaker — descrito em Nygard (*Release It!*, 2007) e popularizado pelo [artigo de Martin Fowler](https://martinfowler.com/bliki/CircuitBreaker.html) — é um dos três ou quatro padrões sem os quais **nenhum** serviço de billing sobrevive a falhas de downstream em produção. Este experimento implementa a state machine completa **com ring buffer de outcomes**, métrica de ratio, janela de recuperação e gate de half-open. Tudo stdlib, ~200 linhas.

O objetivo pedagógico: entender por que cada um dos estados existe, o que as transições preservam, e quais compromissos você assume ao escolher threshold absoluto vs ratio.

---

## 1. State machine em detalhe

```
           ┌─────────┐   failures ≥ minRequests
           │ CLOSED  │   AND ratio > threshold       ┌──────┐
           │         │ ─────────────────────────────▶│ OPEN │
           └─────────┘                                └──┬───┘
               ▲                                         │
               │                                         │ after
               │ half-open: N sucessos consecutivos      │ openDuration
               │                                         │
               │                                         ▼
               │                                    ┌───────────┐
               └────────────────────────────────────│ HALF-OPEN │
                                                    └─────┬─────┘
                                                          │
                                                          │ failure
                                                          ▼
                                                        OPEN (reset timer)
```

### 1.1 CLOSED — caminho feliz

- Toda `Execute(fn)` passa adiante para `fn()`.
- Cada outcome (sucesso ou falha) é registrado no **ring buffer** da janela.
- Em cada registro, avalia: se `total ≥ minRequests` e `failures/total > failureRatio`, transiciona para OPEN.

O custo no hot path é:

- 1 load do estado (atomic ou sob lock).
- `fn()` chamada.
- 1 record do outcome (lock + escrita no ring).

Overhead puro (excluindo `fn()`): ~50-200 ns.

### 1.2 OPEN — fail-fast

- Toda `Execute` retorna `ErrCircuitOpen` **sem chamar `fn`**.
- Timer: quando `time.Since(openedAt) > openDuration`, transiciona para HALF-OPEN na **próxima** `Execute` (lazy transition — sem goroutine em background).

O valor do OPEN é **imediata resposta**. Sem breaker, uma chamada para downstream morto esperaria 5-30s pelo timeout. Com breaker, retorna em ns. Isso permite ao caller:

- Aplicar fallback (cache, valor default, degraded response).
- Responder 503 ao seu próprio caller.
- Reduzir fan-out de conexões ociosas travadas.

### 1.3 HALF-OPEN — probing cauteloso

- Permite **no máximo** `halfOpenMaxRequests` chamadas a `fn()`.
- Se `halfOpenMaxRequests` sucessos consecutivos: transiciona para CLOSED (downstream recuperado).
- Se qualquer falha: volta a OPEN, reseta `openedAt`.

**Por que não voltar direto de OPEN → CLOSED após timeout?** Porque significaria despejar o volume inteiro (10k req/s) sobre um downstream que acabou de voltar a "vida" e talvez ainda esteja frágil. Thundering herd → nova sobrecarga imediata → breaker reabre. Loop.

HALF-OPEN é o **damper**: um probe controlado. Se o probe sobrevive, o breaker libera gradualmente.

### 1.4 Observação: concorrência em HALF-OPEN

Se 100 goroutines chamam `Execute` simultaneamente em HALF-OPEN com `halfOpenMaxRequests=3`, apenas 3 podem passar. As outras 97 recebem `ErrCircuitOpen` imediatamente (ou bloqueiam, dependendo da semântica — nossa implementação rejeita para manter fail-fast).

Implementação: contador atômico `halfOpenInFlight`; se `Add(1) > halfOpenMaxRequests`, decrementa e retorna `ErrCircuitOpen`.

---

## 2. Tripping logic

Dois esquemas clássicos:

### 2.1 Consecutive failures

```
if consecutiveFailures >= threshold { open() }
```

Simples, intuitivo. Problema: não pega cenários **intermitentes**. Se o downstream falha 50% do tempo, nunca acumula threshold consecutivo → breaker nunca abre, mas a experiência do usuário é péssima.

### 2.2 Failure ratio em janela (este módulo)

```
if total >= minRequests && failures/total > failureRatio { open() }
```

Amostra mais realista. Parâmetros:

- **`minRequests`** (ex: 20): evita trip com amostra minúscula. Sem isso, 1 falha em 1 chamada = 100% → breaker abre erroneamente em serviços ociosos.
- **`failureRatio`** (ex: 0.5): fração acima da qual consideramos "downstream podre".
- **Janela**: últimas N chamadas (ring buffer). Alternativa: últimos T segundos (sliding window por tempo, mais caro).

Combinado: tanto `consecutiveFailures` (para falha rápida óbvia) quanto `ratio` (para falha intermitente). Breaker de produção (gobreaker, hystrix) expõe ambos.

---

## 3. Ring buffer vs alternativas

A escolha da estrutura que guarda outcomes é um trade-off explícito.

### 3.1 Ring buffer de `bool` (escolhido)

```go
outcomes  []bool      // true = falha, false = sucesso
head      int         // próximo slot a escrever
filled    int         // quantos slots válidos (< len(outcomes) no warmup)
failures  int         // contador redundante para O(1) ratio
```

Características:

- **Memória:** `N bytes + ~32 B de overhead` (para N=100, ~132 B).
- **Custo por record:** 1 branch (remove outcome antigo?), 1 write, 1 counter update. Sob lock.
- **Precisão:** exata. "Failures nas últimas N chamadas" é claro.
- **Cobre N arbitrário** (até limite de slice; praticamente ilimitado).

Implementação do record:

```go
// Se estamos sobrescrevendo um slot já preenchido, descontamos seu valor
// do contador de failures antes de escrever o novo.
if b.filled >= len(b.outcomes) {
    old := b.outcomes[b.head]
    if old { b.failures-- }
} else {
    b.filled++
}
b.outcomes[b.head] = failed
if failed { b.failures++ }
b.head = (b.head + 1) % len(b.outcomes)
```

Simples, O(1), mas sob mutex.

### 3.2 `atomic.Uint64` como bitfield (N ≤ 64)

```go
var outcomes atomic.Uint64  // cada bit: 1=fail, 0=success
```

Record: `outcomes.Store((outcomes.Load() >> 1) | (failedBit << (N-1)))` — mas precisa CAS loop para atomicidade.

Leitura: `bits.OnesCount64(outcomes.Load())` dá a contagem em ~1 ns (instrução `POPCNT` da CPU).

- **Memória:** 8 bytes. Imbatível.
- **Custo por record:** ~20-50 ns (CAS loop), **lock-free**.
- **Limite duro:** N ≤ 64. Para janela maior, precisaria array de uint64.

Ótimo para produção em hot path extremo. Menos pedagógico porque esconde a lógica no bitmask. Este módulo fica com o ring buffer por clareza.

### 3.3 Contadores agregados sem janela

```go
var failures atomic.Int32
var total    atomic.Int32
```

- **Memória:** 8 bytes, lock-free.
- **Problema:** sem janela → contadores só crescem. Uma vez em 1000 failures em 1M chamadas (0.1%), nunca mais volta. Precisaria decay periódico ou reset.

Alguns breakers fazem isso com reset a cada "intervalo" (gobreaker suporta): contadores são zerados a cada T segundos. Simples mas perde detalhe.

### 3.4 Tabela

| Estrutura | Memória | Custo record | Lock-free | N máx | Precisão |
|-----------|---------|--------------|-----------|-------|----------|
| Ring buffer `[]bool` + mutex | ~N bytes | 30-150 ns | Não | ∞ | Exata |
| `atomic.Uint64` bitfield | 8 B | 20-50 ns | Sim | 64 | Exata |
| Contadores agregados | 8 B | ~5 ns | Sim | ∞ | Aprox. (sem decay) |

---

## 4. Parâmetros típicos em produção

Valores de referência (gobreaker, Hystrix defaults):

| Parâmetro | Valor típico | Razão |
|-----------|--------------|-------|
| `minRequests` | 20 | Evita trip em tráfego baixo |
| `failureRatio` | 0.5 (50%) | Metade falhando = downstream podre |
| Janela size | 100 | 100 outcomes ~ últimos 1-10 s dependendo do QPS |
| `openDuration` | 30 s | Dá tempo para downstream se recuperar |
| `halfOpenMaxRequests` | 3-5 | Pequeno o suficiente para não explodir |

---

## 5. Anti-padrões conhecidos

### 5.1 Breaker por-instance em frota de N réplicas

Cada réplica tem seu breaker local. Downstream com 50% de falha: cada réplica abre independentemente. Benefício total: 50% de economia de tentativas. Mas: réplicas divergem — uma abre, outra continua tentando — e métricas ficam confusas.

**Aceitável** quando downstream é pequeno e falha correlaciona globalmente. **Ruim** quando falha é por-shard/tenant (você quer um breaker por tenant).

### 5.2 Sem fallback

Breaker em Open retorna `ErrCircuitOpen`. Se o handler propaga direto para o cliente, o cliente vê "serviço indisponível" — equivalente a downstream morto. Benefício zero no user-facing.

O **valor real** do breaker é em conjunto com fallback:

- Cache retornando valor stale.
- Degraded response (ex: "não consigo calcular desconto agora, mostra preço cheio").
- Retry em peer (outra réplica do downstream).

### 5.3 Timeout maior que openDuration

Se o timeout do `fn` é 60 s e `openDuration` é 30 s, o breaker vai para HALF-OPEN com `fn` ainda executando. Race condition exótica. **Sempre:** `timeout < openDuration`.

### 5.4 Não considerar 4xx como "não-falha"

`fn()` retorna erro porque o caller mandou payload inválido (HTTP 400). Isso **não é falha do downstream**. Se o breaker contabiliza 4xx como failure, um cliente bugado abre o breaker e sacrifica todos os outros.

Solução: classificar erros. Nossa implementação é simples (qualquer erro = failure); implementações de produção têm `IsFailure func(error) bool` customizável.

---

## 6. Implementação deste experimento

`circuit.go` expõe:

```go
type State int
const (
    StateClosed State = iota
    StateOpen
    StateHalfOpen
)

type Config struct {
    Window               int           // tamanho do ring buffer de outcomes
    MinRequests          int           // antes de considerar o ratio
    FailureRatio         float64       // 0..1; > ratio → trip
    OpenDuration         time.Duration // tempo em Open antes de tentar Half-Open
    HalfOpenMaxRequests  int           // probes permitidos em Half-Open
}

type CircuitBreaker struct { ... }

func New(cfg Config) *CircuitBreaker
func (b *CircuitBreaker) Execute(fn func() error) error
func (b *CircuitBreaker) State() State
```

Escolhas:

- **Mutex único** para todo o estado (outcomes + contadores + fsm). Não otimizamos — qualquer tentativa de decompor (ex: outcomes sob RWMutex, contadores atômicos) complica raciocínio e ganha pouco em workloads razoáveis.
- **Ring buffer com contador redundante** de failures: evita O(N) loop em cada `shouldOpen()`.
- **Half-Open concorrente:** campo `halfOpenInFlight` como `int` sob o mesmo mutex; acima de `HalfOpenMaxRequests` rejeita fail-fast.

---

## 7. Testes

### `TestCircuitBreaker_TripsOnFailures`

Envia N chamadas de `fn` que sempre erra. Verifica:

- Depois de `MinRequests` chamadas e com ratio acima do threshold, o breaker está em `StateOpen`.
- A próxima chamada retorna `ErrCircuitOpen` sem invocar `fn` (contador interno).

### `TestCircuitBreaker_RecoversAfterTimeout`

Tripa o breaker, espera `OpenDuration`, verifica que a próxima chamada coloca-o em `StateHalfOpen` e permite probe. Usa `OpenDuration` curto (50-100 ms) para teste ser rápido.

### `TestCircuitBreaker_HalfOpenSuccessCloses`

Em HalfOpen, feed `HalfOpenMaxRequests` sucessos consecutivos. Verifica transição HalfOpen → Closed.

### `TestCircuitBreaker_HalfOpenFailureReopens`

Em HalfOpen, feed 1 falha. Verifica transição HalfOpen → Open com timer resetado.

### `BenchmarkCircuitBreaker_Execute_Closed`

Mede overhead no happy path (closed, `fn` no-op). Expectativa: **~80-200 ns/op** no single-thread. Composto de: lock+unlock, record, branch. Sem alocação.

---

## 8. Como rodar

```bash
cd 08-high-scale-patterns/02-circuit-breaker

go test -v                                  # estados + transições
go test -race -v                            # detecta races (deve passar)
go test -bench=. -benchmem -count=5         # overhead
```

---

## 9. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkCircuitBreaker_Execute_Closed-24    52.0 ns/op    0 B/op    0 allocs/op   (happy path)
BenchmarkCircuitBreaker_Execute_Open-24      41.6 ns/op    0 B/op    0 allocs/op   (short-circuit)
```

### Leitura

1. **Closed (happy path): 52 ns.** Isto é o overhead do breaker envolvendo uma função no-op. Composto de: lock+unlock do state mutex, check de estado, chamada de `fn`, record do outcome, update do ring buffer. Zero allocs — `fn func() error` fica no stack.
2. **Open (short-circuit): 42 ns — mais rápido.** No estado open, o breaker **não chama `fn`**; retorna imediatamente `ErrCircuitOpen`. Um breaker aberto durante falha do backend economiza não só o tempo da chamada falhada (que poderia ser um timeout de 30s!) mas também roda 20% mais barato que o happy path.
3. **A matemática de produção:** se o serviço downstream tem p99 de 100ms e falha com 5% de taxa, sem breaker cada chamada custa em média `0.95×100ms + 0.05×30s = 1.6s` (timeout de 30s domina). Com breaker aberto durante a falha, chamadas custam **42 ns** — **redução de 38 bilhões de vezes**. Não é hipérbole; é o motivo de circuit breakers existirem.

**Nota:** o overhead de 52 ns é pago em toda requisição feliz também. Para um hot path de 1M QPS, isso é 52 ms/s = 5.2% de CPU num core. Aceitável dado o valor em falhas.

---

## 10. Referências

- Martin Fowler — [*Circuit Breaker*](https://martinfowler.com/bliki/CircuitBreaker.html).
- Michael Nygard — *Release It!*, capítulos sobre Circuit Breaker, Timeouts, Bulkheads.
- [`sony/gobreaker`](https://github.com/sony/gobreaker) — ~300 linhas Go, produção-ready.
- Netflix Tech Blog — [*Introducing Hystrix*](https://netflixtechblog.com/introducing-hystrix-for-resilience-engineering-13531c1ab362).
- Google SRE Book — capítulo *Addressing Cascading Failures*.

---

## 11. Perguntas para reflexão

1. **Por que o breaker precisa de `MinRequests`?** (Sem ele, 1 falha em 1 chamada = 100% → trip em tráfego baixo → breaker abre-fecha erraticamente.)
2. **Por que o Half-Open limita probes a 1-5 e não 100?** (Thundering herd — se downstream ainda frágil, 100 probes simultâneos derrubam outra vez.)
3. **Qual a diferença de latência percebida pelo cliente entre breaker Open e downstream com timeout de 30 s?** (Open: ns. Timeout: 30 s. Fator 10^10.)
4. **Se o breaker dispara em tráfego altíssimo (1M req/s) em Open state, qual o overhead real por request?** (1 load do estado + branch. ~5-20 ns. Essencialmente zero.)
5. **Quando você deveria NÃO usar circuit breaker?** (Downstream que é fonte única da operação — sem fallback, breaker só propaga o problema com outra mensagem. Exemplo: DB autoritativo para autorização; lá você quer retry + timeout, não fail-fast sem alternativa.)
6. **Ring buffer vs atomic.Uint64 bitfield: em que ponto a troca compensa?** (Quando o breaker é hot path ≥ 100k req/s e você precisa medir em single-digit ns.)
