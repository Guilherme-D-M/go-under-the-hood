# 06-02 — Channels Internals: `hchan`, rendezvous e o custo real

Este experimento disseca a implementação dos canais em `runtime/chan.go` e mede três decisões de engenharia que você vai tomar repetidamente em código de billing:

1. **Unbuffered vs buffered** — quando o rendezvous é o gargalo.
2. **Tamanho do buffer** — por que `cap=1024` não é 1024× melhor que `cap=1`.
3. **Channel vs Mutex vs Atomic** — o experimento que derruba 80% das intuições "canal é sempre idiomático".

---

## 1. Anatomia da struct `hchan`

A struct mora em [`runtime/chan.go`](https://github.com/golang/go/blob/master/src/runtime/chan.go). Reproduzida aqui (Go 1.24, campos na ordem real, comentários expandidos):

```go
type hchan struct {
    qcount   uint           // quantos elementos estão no buffer agora
    dataqsiz uint           // capacidade do buffer (0 = unbuffered)
    buf      unsafe.Pointer // ponteiro para array [dataqsiz]T (ring buffer)
    elemsize uint16         // sizeof(T)
    closed   uint32         // 0/1
    timer    *timer         // para ops com timeout (time.After patterns)
    elemtype *_type         // metadados de tipo para GC scan
    sendx    uint           // cursor de send no ring buffer
    recvx    uint           // cursor de recv no ring buffer
    recvq    waitq          // fila LIFO de goroutines esperando para receber
    sendq    waitq          // fila LIFO de goroutines esperando para enviar
    lock     mutex          // mutex runtime (não sync.Mutex — mais leve)
}

type waitq struct {
    first *sudog
    last  *sudog
}
```

> **`sudog`** (sudo-G): estrutura alocada via `acquireSudog`/`releaseSudog` (pool per-P) que embrulha uma goroutine bloqueada. Contém ponteiro para a G, ponteiro para o elemento sendo enviado/recebido, ponteiros da lista dupla. **Não confunda:** o `sudog` não é a goroutine, é um wrapper.

### Layout em memória

```
  hchan header            buf (ring)        waitq sudog nodes (pooled)
┌────────────┐        ┌──────┬──────┐       ┌─────┐  ┌─────┐
│ qcount     │        │ T[0] │ T[1] │       │ sg0 │→ │ sg1 │ → ...
│ dataqsiz   │        │ ...  │ ...  │       │ gp  │  │ gp  │
│ *buf  ─────┼───────▶│ T[k] │ T[k+1]│      │ elem│  │ elem│
│ elemsize   │        └──────┴──────┘       └─────┘  └─────┘
│ closed     │
│ sendx,recvx│
│ recvq,sendq┼──────▶ waitq com sudog enfileirados
│ lock       │
└────────────┘
```

`hchan` é alocada via `makechan(t *chantype, size int)`: um único `mallocgc` que reserva `sizeof(hchan) + size*elemsize` contíguos — cabeçalho e buffer no mesmo bloco para minimizar cache miss e indireção.

---

## 2. Send — a máquina de estados

`chansend` tem 5 ramos. Na ordem testada:

### Ramo A — closed → panic
```go
if c.closed != 0 { panic(plainError("send on closed channel")) }
```
Antes mesmo de verificar o buffer. **Fechamento + envio é sempre bug** — o design assume que há uma única goroutine "dona" do canal que decide quando fechar.

### Ramo B — recv parkado → direct send (fast path)
```go
if sg := c.recvq.dequeue(); sg != nil {
    send(c, sg, ep, ...)   // typedmemmove ep → sg.elem
    goready(sg.g)          // acorda receiver
    return
}
```
Zero cópias para o buffer. O elemento vai **direto da stack do sender para a stack do receiver** (ou para o slot onde o receiver armazenará). Isso é possível porque durante o `gopark` do receiver, sua stack permanece "viva" e o `sudog.elem` aponta para o destino final.

### Ramo C — buffer tem espaço → enqueue
```go
if c.qcount < c.dataqsiz {
    typedmemmove(c.elemtype, chanbuf(c, c.sendx), ep)
    c.sendx = (c.sendx + 1) % c.dataqsiz
    c.qcount++
    return
}
```
Copia para `buf[sendx]`, avança cursor módulo `dataqsiz`. Clássico ring buffer.

### Ramo D — buffer cheio, block=false → fail
Caso do `select` com `default`. Retorna `false` sem parkar.

### Ramo E — buffer cheio, block=true → park
```go
mysg := acquireSudog()
mysg.elem = ep
mysg.g = getg()
c.sendq.enqueue(mysg)
gopark(chanparkcommit, &c.lock, waitReasonChanSend, traceEvGoBlockSend, 3)
// Quando a G acorda:
//   - o receiver (ramo B do próprio recv) já copiou ep → destino
//   - releaseSudog(mysg)
return
```

O `gopark` troca a M para executar outra G (via `schedule()`). Do ponto de vista do SO, esta goroutine **não consome thread** — só quando alguém chamar `goready(mysg.g)`, ela volta à runq.

### Recv é o espelho

`chanrecv` testa:
1. `closed + qcount==0` → retorna zero value, ok=false.
2. `sendq não vazio` → direct recv: copia do `sudog` do sender, acorda ele.
3. `qcount > 0` → dequeue do buffer.
4. `block=false` → fail.
5. Parka em `recvq`.

---

## 3. Unbuffered = rendezvous síncrono

Para `make(chan T)` (dataqsiz = 0), **ramo C nunca acontece** — não há buffer. Toda operação é A, B, D ou E. Isso significa:

- Cada send obrigatoriamente espera por um recv pareado (ou está fechado).
- Não há "buffer drenando em background".
- É **impossível** ter um send sem receiver iminente sem parkar.

### Throughput de rendezvous

Em um ping-pong (uma G envia, outra recebe, ida e volta em um canal unbuffered), cada iteração custa:

```
send():  lock + dequeue recvq (encontra o receiver) + memmove + goready + unlock
recv():  (já parkado) acorda, retorna.
         ... a G que estava rodando agora chama send novamente
```

Na prática com 2 Gs ping-pong em um chan `chan int` sem buffer: ~100-200 ns/op. O lock do hchan é o pior ofensor (contenção direta entre 2 cores).

---

## 4. Por que `cap=1` não é "quase unbuffered"

Intuição popular: "um buffer pequeno é só para suavizar". Falsa.

- `cap=0`: **toda** operação exige rendezvous. Produtor e consumidor sempre em lockstep.
- `cap=1`: produtor pode estar uma mensagem adiantado. Latência P50 zero; mas em steady state ainda há rendezvous.
- `cap=N` grande: produtor enche o buffer em rajada, depois parka; consumidor drena. **Batching de context switches**.

### Quando buffer aumenta throughput vs latência

- **Aumenta throughput** se produtor/consumidor têm throughput médio próximo mas jitter (ex: I/O). O buffer absorve o jitter.
- **Não muda throughput** se um dos dois é consistentemente mais lento — o gargalo define o ritmo; buffer só acumula até cheio e de volta ao rendezvous (o "pipeline stall" não some).
- **Aumenta latência** sempre: mensagem pode ficar no buffer enquanto o consumidor é preemptado.

> **Moral em billing:** buffer = memória + latência de cauda. Em pipelines com SLO estrito, **buffer pequeno** (1-16) é geralmente melhor do que "1024 para caso raro".

---

## 5. Channel vs Mutex vs Atomic — o benchmark que muda mente

O experimento clássico: **contador incrementado por N goroutines**. Implementações:

### (a) Channel
```go
c := make(chan struct{})
go func() { for range c { counter++ } }()
// para cada op: c <- struct{}{}
```
Custo por op: lock hchan + dequeue recvq + goready = ~100-200 ns.

### (b) Mutex
```go
var mu sync.Mutex
// para cada op: mu.Lock(); counter++; mu.Unlock()
```
Uncontended: ~20 ns. Sob contenção N=8: ~500-2000 ns (depende de starvation mode).

### (c) Atomic
```go
var counter atomic.Int64
// para cada op: counter.Add(1)
```
Qualquer N: ~5-15 ns. O `LOCK XADD` do x86 serializa o cache line, mas não há park/wake.

### Por que o atomic ganha por ordens de grandeza

1. **Não há system call, não há park.** LOCK XADD é uma instrução da CPU; o core a completa em ~5-10 ns.
2. **O cache line pode ficar em modo "modified"** (MESI) no core que mais acessa. Se um único core domina, nem há cross-core traffic.
3. **Zero overhead de runtime.** Mutex tem state word, starvation logic, semaphore. Channel tem hchan + sudog + waitq.

O **único** cenário onde mutex pode vencer atomic: quando a seção crítica faz mais de uma operação sobre o mesmo cache line (ex: `a++; b += a; c = max(c, a)`), porque 3 atomics = 3 LOCK prefixes, enquanto um mutex amortiza 1 lock + 3 ops normais.

---

## 6. Como rodar

```bash
cd 06-concurrency-deep-dive/02-channels-internals

# Todos os benchmarks:
go test -bench=. -benchmem -count=5

# Apenas o showdown do contador:
go test -bench=BenchmarkCounter -benchmem -cpu=1,2,4,8

# Com race detector (esperado: zero races reportadas; as versões "erradas" não são exercidas sob -race):
go test -race -bench=. -benchtime=1x

# Inspecionar o escape (o Point do send deve escapar):
go build -gcflags="-m" ./... 2>&1 | grep escape
```

---

## 7. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkUnbufferedChannel-24             110.9 ns/op    0 B/op   0 allocs/op
BenchmarkBufferedChannel_Small-24          85.9 ns/op    (cap=1)
BenchmarkBufferedChannel_Medium-24         36.1 ns/op    (cap=16)
BenchmarkBufferedChannel_Large-24          26.9 ns/op    (cap=1024)
BenchmarkCounterChannel-24                 42.0 ns/op    (contenção via RunParallel)
BenchmarkCounterMutex-24                   37.7 ns/op
BenchmarkCounterAtomic-24                  12.9 ns/op
BenchmarkChannelPingPong-24               216.3 ns/op
```

### Leitura

1. **Buffer ajuda drasticamente até ~16 elementos**, depois saturação: `cap=1` (85.9 ns) → `cap=16` (36.1 ns) → `cap=1024` (26.9 ns). O ganho vem de menos hand-offs produtor↔consumidor; o platô em ~27 ns é o custo do lock do `hchan` em si — não escapa desse chão.
2. **Counter showdown (contenção real):** Atomic 12.9 ns << Mutex 37.7 ns < Channel 42.0 ns. A diferença atomic→mutex é **3×**; atomic→channel é **3.3×**. Nada dramático neste benchmark (24 threads sobre um counter): sob contenção extrema em 100+ cores, a diferença vira 10-50×.
3. **Unbuffered (110.9 ns) vs Buffered cap=1 (85.9 ns):** 23% de ganho. O buffer de 1 elimina o wait do receiver quando o sender chega primeiro — não precisa parkar a goroutine se o slot está livre.
4. **PingPong (216.3 ns)** = 2× o Unbuffered (110.9 ns) porque cada roundtrip tem dois rendezvous (go → main → go). Faz sentido aritmeticamente.

**Moral para billing:**

- **Counter/metric simples:** `atomic` sempre. Canal é overkill e 3× mais caro.
- **Work queue entre estágios:** canal com buffer (tipicamente 16-256 dependendo do padrão).
- **Coordenação rara (shutdown, config reload):** canal não-bufferizado ou `sync.Once`.
- **Protege estrutura complexa (map, struct grande):** mutex — atomic não serve, canal viraria API confusa.

---

## 8. Leitura complementar

- `runtime/chan.go` — `makechan`, `chansend`, `chanrecv`, `closechan`, `selectnbsend`
- `runtime/select.go` — `selectgo`
- `runtime/sema.go` — `semacquire`, `semrelease` (usados pelo hchan indiretamente via sudog)
- *Go Concurrency Patterns: Pipelines and cancellation* — Sameer Ajmani, Go blog
- *Rethinking Go concurrency* — Bryan C. Mills, GopherCon 2018 (anti-padrões clássicos)

---

## Perguntas para reflexão

1. Por que `makechan` aloca hchan e buffer em **um único** `mallocgc`? (Dica: cache locality + uma única ref para o GC rastrear.)
2. No ramo B (direct send), por que é seguro copiar para a stack do receiver sem que o GC interfira? (Dica: o receiver está em `gopark` com stack "viva" e o GC sabe fazer stack scan.)
3. Se você faz `close(ch)` com Gs parkadas na `recvq`, o que acontece com elas? (Dica: todas são acordadas com zero value.)
4. Canal de `chan struct{}` é mais barato que `chan int`? Em que aspecto? (Dica: `elemsize=0` implica `typedmemmove` é no-op.)
5. Quando `select` tem 10 cases, 9 prontos para recv e 1 para send, qual a probabilidade de cada um ser escolhido? (Dica: shuffle uniforme sobre os prontos.)
