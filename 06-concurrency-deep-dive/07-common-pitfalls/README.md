# 06-07 — Common Pitfalls: os 5 pecados mortais da concorrência em Go

Este experimento cataloga os 5 bugs concorrentes mais frequentes em code review de billing, com reprodução mensurável e padrões de prevenção.

Cada armadilha aparece com: **sintoma em produção → causa raiz → técnica de detecção → padrão de correção**.

---

## Pecado 1 — Goroutine leak

### Sintoma em produção

`runtime.NumGoroutine()` cresce monotonicamente ao longo do dia. A cada ciclo de GC, heap não encolhe. Memória usada por sudog/gobuf cresce. Eventualmente o processo é OOM-killed.

### Causa raiz

Uma goroutine bloqueia para sempre porque:
- **Channel receiver** sem sender (canal nunca fechado, nunca escrito).
- **Channel sender** com buffer cheio e receiver desapareceu.
- `context.Context` que nunca é cancelado.
- Loop retry sem cap.

Exemplo clássico:

```go
func fetch(url string) string {
    ch := make(chan string, 1)
    go func() {
        resp, _ := http.Get(url)   // sem timeout!
        ch <- resp.String()
    }()
    select {
    case v := <-ch: return v
    case <-time.After(1 * time.Second): return ""   // timeout, mas a G do http.Get vive
    }
}
```

A goroutine interna fica esperando `http.Get` (que pode durar horas) mesmo após o timeout. Cada call deixa um leak.

### Detecção

- **`runtime.NumGoroutine()`** em testes de integração, antes/depois de um bloco de código. Diff > 0 = leak.
- **`net/http/pprof`** com `curl /debug/pprof/goroutine?debug=2` — vê stacks de todas as Gs. Padrão com centenas de Gs em `chan recv` em uma linha = leak no mesmo ponto.
- **`go vet -shadow`** e linters (`goleak` da Uber) automatizam em CI.

### Correção

- **Use `context.Context`** com cancel explícito. A goroutine lê `ctx.Done()` em todos os selects.
- **HTTP client com `http.Client{Timeout: ...}`** — corta a conexão se exceder.
- **Padrão producer-consumer com close explícito**: o producer fecha o canal em `defer`; consumer itera com `for v := range ch`.

```go
func fetch(ctx context.Context, url string) (string, error) {
    client := http.Client{Timeout: 1 * time.Second}
    req, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
    resp, err := client.Do(req)
    if err != nil { return "", err }
    defer resp.Body.Close()
    body, _ := io.ReadAll(resp.Body)
    return string(body), nil
}
```

---

## Pecado 2 — Data race

### Sintoma em produção

Valores "impossíveis" em logs: contador que às vezes é zero, struct com campos inconsistentes, map que panica com "concurrent map writes". Bugs intermitentes que "só aparecem em produção" (porque dev box tem menos contenção).

### Causa raiz

Read e write concorrentes ao mesmo endereço sem happens-before. A spec do Go **explicitamente não define** o que acontece — não é "lê valor velho", é **undefined behavior**:

- Compilador pode reordenar leituras/escritas.
- Compilador pode dividir uma escrita em duas (especialmente em 32-bit para int64).
- Cache line pode mostrar estado intermediário entre cores.

```go
var flag bool
var data int

go func() {
    data = 42     // (1)
    flag = true   // (2)
}()

for !flag { }    // (3) — pode ficar loop eterno (compilador cacheia em registrador)
use(data)        // (4) — pode ver data=0 mesmo com flag=true (reorder de (1) e (2))
```

### Detecção

- **`go test -race`** — obrigatório em CI. Instrumenta cada read/write com chamada ao ThreadSanitizer. Overhead ~5-10×, mas pega 99% dos races.
- **Stress test**: rodar o teste com `-count=100 -race` para flush races raros.
- **`sync/atomic.Int64.Load()`** em vez de leitura direta — força sync + documenta intent.

### Correção

- `sync/atomic` para contadores/flags/ponteiros individuais.
- `sync.Mutex` para grupos de campos relacionados.
- Channel para handoff de ownership entre Gs (a G que recebe vira "dona" do valor).

---

## Pecado 3 — Deadlock

### Sintoma em produção

Requests param de responder. `runtime.NumGoroutine()` estável (não cresce, não diminui). CPU zero. `/debug/pprof/goroutine` mostra todas as Gs em `semacquire` ou `chan send/recv`.

Runtime detecta **deadlock global** ("all goroutines are asleep - deadlock!") e derruba o processo. Mas **não detecta deadlocks parciais** (3 Gs em ciclo enquanto outras 100 Gs rodam normalmente).

### Causa raiz — ciclo de espera

```go
var muA, muB sync.Mutex

// G1:
muA.Lock()
muB.Lock()   // espera G2 liberar muB
// ...

// G2:
muB.Lock()
muA.Lock()   // espera G1 liberar muA — DEADLOCK
```

### Detecção

- **Ordem canônica**: sempre adquirir locks na mesma ordem em todo o código. Ex: "sempre muA antes de muB".
- **`lockosthread` + tracing** em runtime: se uma G fica em `semacquire` por > 5s, log warning.
- **Linters**: `go-critic`, `deadcode` têm checks parciais.

### Correção

- **Hierarquia de locks**: documente e mantenha ordem global (muA < muB < muC).
- **Evite locks aninhados**: prefira snapshot-and-release (`lock → copy → unlock → work`).
- **`TryLock`** (Go 1.18+) para break em ciclos detectados — só em padrões como "speculative execution".

---

## Pecado 4 — Close de canal compartilhado

### Sintoma em produção

`panic: close of closed channel`. Geralmente em shutdown, quando múltiplos goroutines tentam "limpar" um canal comum.

### Causa raiz

Go **não permite** fechar um canal duas vezes. Se há N producers e cada um tenta fechar "quando terminar", o segundo (em ordem de chegada) panica.

```go
// ANTI-PADRÃO
for i := 0; i < N; i++ {
    go func() {
        // ... produz em ch
        close(ch)   // BUG: múltiplas Gs chamam close
    }()
}
```

### Detecção

- Leitura atenta: todo `close(ch)` deve estar em **um único** dono do canal.
- `go vet` parcialmente detecta padrões óbvios.
- Stress test com `-race` **não** pega este bug (não é race, é panic determinístico).

### Correção

#### Padrão 1: Fan-in com coordenador

O coordenador (main) lança N workers, espera WaitGroup, **então** fecha.

```go
var wg sync.WaitGroup
for i := 0; i < N; i++ {
    wg.Add(1)
    go func() { defer wg.Done(); produceInto(ch) }()
}
go func() { wg.Wait(); close(ch) }()   // único close, depois de todos
```

#### Padrão 2: `sync.Once`

```go
var closeOnce sync.Once
closeCh := func() { closeOnce.Do(func() { close(ch) }) }
// Qualquer G pode chamar closeCh() com segurança.
```

#### Padrão 3: Done-channel

Em vez de fechar o canal de dados, use um canal `done` separado que só o supervisor fecha. Workers olham `<-done` em selects.

---

## Pecado 5 — Iteração sobre map concorrente

### Sintoma em produção

`fatal error: concurrent map read and map write` (fatal, não recuperável por `recover`!). Ou comportamento indefinido silencioso: valores duplicados na iteração, keys que aparecem e somem.

### Causa raiz

`map` Go **não é thread-safe**. O runtime faz check parcial em hot paths (em modo -race ou com "hashWriting" flag) e decide que é preferível crashar do que continuar com estado possivelmente corrompido.

```go
m := make(map[int]string)
go func() { for i := 0; i < 1e6; i++ { m[i] = "x" } }()
go func() { for k, v := range m { _ = v; _ = k } }()
// fatal error: concurrent map read and map write
```

### Detecção

- **`go test -race`** — reporta como data race antes do fatal.
- **Sem -race**: em produção, só o crash + stack trace. Impossível de reproduzir localmente sem contenção real.

### Correção

#### Opção 1: `sync.RWMutex + map`
Padrão clássico. Reads com RLock, writes com Lock.

```go
type SafeMap struct {
    mu sync.RWMutex
    m  map[string]int
}

func (s *SafeMap) Get(k string) (int, bool) {
    s.mu.RLock(); defer s.mu.RUnlock()
    v, ok := s.m[k]; return v, ok
}
```

#### Opção 2: `sync.Map`
Otimizado para **append-only** ou **cache com keys estáveis**. Usa duas estruturas internas (`read` atômica + `dirty` com lock). Ganha quando > 90% dos acessos são reads em keys já escritas.

#### Opção 3: Snapshot-and-iterate
Para iteração, copia o map sob lock, libera, itera na cópia. Evita bloqueio longo do lock durante iteração.

```go
func (s *SafeMap) Snapshot() map[string]int {
    s.mu.RLock(); defer s.mu.RUnlock()
    cp := make(map[string]int, len(s.m))
    for k, v := range s.m { cp[k] = v }
    return cp
}
```

---

## Como rodar

```bash
cd 06-concurrency-deep-dive/07-common-pitfalls

# Teste que detecta o leak via NumGoroutine delta:
go test -v -run=TestGoroutineLeak_Detected

# Rodar TUDO com race detector (espera-se zero races nos testes "bons"):
go test -race -v

# O teste TestDataRace_Proof está guardado pela tag 'racy' — só roda com:
go test -race -tags=racy -v -run=TestDataRace
# Com -race: reporta DATA RACE no stderr.
# Sem -race: passa mas imprime valor corrompido.
```

---

## Por que usar build tags para testes de race

O teste `TestDataRace_Proof` **intencionalmente contém um data race**. Se ele rodasse no CI normal:

- Com `-race`: falharia (race detector reporta, teste fica vermelho).
- Sem `-race`: passaria "silenciosamente" com resultado errado, dando falsa segurança.

Solução: guardamos com **build tag `racy`**. Só roda quando explicitamente invocado. Padrão também usado em `golang.org/x/sync` e outros projetos oficiais.

---

## Leitura complementar

- *The Go Memory Model* — spec oficial
- *Go Concurrency Patterns: Context* — Sameer Ajmani
- *Rethinking Classical Concurrency Patterns* — Bryan C. Mills, GopherCon 2018
- *goleak* (Uber) — detecção automática de goroutine leaks em testes
- *errcheck*, *staticcheck* — linters com checks de concorrência

---

## Perguntas para reflexão

1. Por que Go escolheu crashar em "concurrent map writes" em vez de fazer `map` thread-safe por default? (Dica: custo — cada map write pagaria lock + atomic, mesmo em código single-threaded.)
2. Se você tem um canal com 1 producer e N consumers, quem deve fechar? (Dica: o producer — consumers só leem via `for v := range ch` que termina quando fechado.)
3. Por que `recover()` **não** captura "fatal error: concurrent map writes"? (Dica: é `throw`, não panic — bypass do recover por design.)
4. Como detectar leak de goroutines em produção **sem** pprof? (Dica: expose `runtime.NumGoroutine()` em métrica Prometheus; alert quando cresce > threshold.)
5. O race detector tem falso-positivos? (Dica: não — se reporta, há happens-before quebrado mesmo que nunca "dê problema na prática".)
