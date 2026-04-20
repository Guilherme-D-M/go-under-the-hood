# 03-04 — Netpoller: o truque que faz código síncrono ter semântica assíncrona

> `conn.Read(buf)` parece bloquear uma thread. Não bloqueia. O Go tem um **netpoller** integrado ao scheduler que transforma I/O em um `gopark`/`goready` — a goroutine dorme, a M fica livre para outro trabalho, e quando o fd está pronto a goroutine volta à runq. Nenhum syscall bloqueante escapa para uma M real.

Este é o mecanismo por trás do "um goroutine por conexão escala para 1 M conexões". Sem o netpoller, cada conexão bloqueada num `read` monopolizaria uma M (kernel thread) e o modelo colapsaria em ~10 k conexões. Este experimento roda um servidor TCP com 100 clientes concorrentes e gera um trace — você visualiza no `go tool trace` os intervalos exatos em que cada goroutine está parkeada no netpoller.

Fontes oficiais:

- [`runtime/netpoll.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll.go) — API independente de SO
- [`runtime/netpoll_epoll.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll_epoll.go) — implementação Linux
- [`runtime/netpoll_kqueue.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll_kqueue.go) — BSD/macOS
- [`runtime/netpoll_windows.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll_windows.go) — IOCP Windows
- [`runtime/proc.go:findRunnable`](https://github.com/golang/go/blob/master/src/runtime/proc.go) — onde o scheduler consulta o netpoller
- [`internal/poll/fd_unix.go`](https://github.com/golang/go/blob/master/src/internal/poll/fd_unix.go) — `FD.Read` / `FD.Write`, a ponte entre `net.Conn` e o runtime

---

## 1. Por que o netpoller existe

### O modelo naïve: thread-per-connection bloqueante

```c
while (1) {
    int cfd = accept(listen_fd, ...);
    pthread_create(&tid, NULL, handle, &cfd);  // nova kernel thread
}

void *handle(void *arg) {
    int fd = *(int *)arg;
    while (1) {
        read(fd, buf, N);   // <--- BLOQUEIA A THREAD
        // ...
    }
}
```

Cada conexão ativa bloqueia uma **kernel thread**. 10 k conexões = 10 k threads = ~80 GB de stacks + context switches do kernel. Inviável em billing a 1 M conexões simultâneas.

### O modelo evento: callbacks/promises

```js
server.on('connection', (conn) => {
    conn.on('data', (buf) => { /* handler */ });
});
```

Uma única thread + `epoll`/`kqueue`. Escala, mas **inverte o controle**: sem stack contínua, código se fragmenta em callbacks, erro de tratamento vira rabbit hole. Node.js, nginx e similares. Difícil de ler, difícil de debugar.

### O modelo Go: síncrono na superfície, assíncrono por baixo

```go
for {
    conn, _ := listener.Accept()
    go func(c net.Conn) {
        defer c.Close()
        buf := make([]byte, 4096)
        for {
            n, err := c.Read(buf)  // PARECE bloquear, não bloqueia a M
            if err != nil { return }
            // ...
        }
    }(conn)
}
```

Cada conexão é uma goroutine. O `c.Read` **bloqueia a goroutine**, mas **não a M**: o runtime transparentemente converte em não-bloqueante + park + wake via netpoller. A stack contínua, o controle sequencial, e o escalonamento M:N te dão o melhor dos dois mundos.

---

## 2. O fluxo completo de `conn.Read`

O caminho a partir do usuário chamando `conn.Read(buf)` num TCP socket em Linux:

```
usuário        net               internal/poll      runtime/netpoll            kernel
──────         ────              ─────────────      ───────────────            ──────

c.Read(buf) ─► (*TCPConn).Read ─► fd.Read(buf)
                                  │
                                  ▼
                              syscall.Read(fd, buf)  ─────────────────────────► read(2)
                                  │                                               │
                                  │                                   ◄─── EAGAIN (non-blocking)
                                  │
                                  ▼
                              runtime_pollWait(pd, 'r')
                                  │
                                  ▼
                                                  ─► netpollblock(pd, 'r', false)
                                                         │
                                                         ▼
                                                     gopark(netpollblockcommit, ...)
                                                         │  (G → _Gwaiting, M solta)
                                                         │
                                                         │ ...tempo passa...
                                                         │
                              outro trabalho roda no M/P
                                                         │
                                                         ▼
                                                     [findRunnable ou sysmon chama netpoll(0)]
                                                         │
                                                         ▼                       ─► epoll_wait(epfd, ev, n, 0)
                                                                                         │
                                                                                 ◄─── ev[i].data = &pd
                                                         │
                                                         ▼
                                                     netpollready(&list, pd, 'r')
                                                         │
                                                         ▼
                                                     ready(gp)  // gp → _Grunnable, vai p/ runq
                                                         │
                              [eventualmente G é escolhida por schedule()]
                                  │
                                  ▼
                              syscall.Read(fd, buf)  ─────────────────────────► read(2)
                                  │                                               │
                                  │                                   ◄─── n bytes lidos
                                  │
                              ◄── n, nil
```

### Observações sutis

**O fd está em modo non-blocking** desde o momento que o Go abriu o socket. A aplicação **nunca** manipula `O_NONBLOCK` — é o runtime que configura. Por isso `syscall.Read` retorna imediatamente com `EAGAIN` quando não há dados.

**`pollDesc`** é a estrutura do runtime que associa um fd à(s) goroutine(s) esperando nele (uma em leitura, uma em escrita). Alocada na primeira chamada de `fd.Init`. Contém os ponteiros `rg`/`wg` para as goroutines parkeadas.

**`gopark` com `netpollblockcommit`** faz o G ir para `_Gwaiting` de forma atômica e verifica, sob lock, se o fd já ficou pronto entre o registro no epoll e o park. Se sim, o G nem chega a dormir — evita corrida clássica.

**O netpoller é poll-driven, não interrupt-driven.** O kernel notifica o runtime via `epoll_wait` — o runtime decide quando chamar. Não há signal handler, nada assíncrono do ponto de vista do código Go.

---

## 3. Onde o scheduler consulta o netpoller

Três pontos críticos no runtime (`proc.go`):

### 3.1 `findRunnable` — passo 5

```go
// Dentro de findRunnable(), após (1) global, (2) runnext, (3) runq local, (4) global com lock:
if list := netpoll(0 /* non-blocking */); !list.empty() {
    gp := list.pop()
    injectglist(&list)    // o resto vai para global runq
    return gp             // rodar a primeira imediatamente
}
```

`netpoll(0)` chama `epoll_wait(..., timeout=0)` — **não bloqueia**. Se há fds prontos, devolve as goroutines imediatamente. Isso é chamado toda vez que um M termina uma goroutine e procura a próxima. O custo de `epoll_wait(timeout=0)` sem eventos é ~100 ns (syscall vazia) — barato o suficiente para fazer em todo ciclo de escalonamento.

### 3.2 `sysmon` — polling de safety net

Quando nenhum M chamou `netpoll` em **10 ms** (porque estão todos ocupados com Gs CPU-bound), o sysmon — a thread sem P que roda em background — chama `netpoll(0)` diretamente e injeta os Gs prontos na global runq. Garantia de que I/O não fica esperando indefinidamente por culpa do scheduler.

### 3.3 `findRunnable` stopping — netpoll bloqueante

Quando um M não achou trabalho em nenhuma das 6 fontes (runnext, runq local, global, netpoll, work stealing), ele vai dormir. Antes de dormir, se o netpoller tem fds registrados mas ninguém está no `epoll_wait` bloqueante, o M chama:

```go
if delta := nanotime() - sched.pollUntil; delta >= 0 {
    list := netpoll(delay /* pode ser até o próximo timer */)
    // ...
}
```

Esse `netpoll(delay)` vira um `epoll_wait` **bloqueante**. A M dorme dentro do kernel até um fd ficar pronto **ou um timer disparar**. Zero CPU queimada em polling busy-wait.

Exatamente **uma M por vez** executa o netpoll bloqueante (o runtime usa `sched.lastpoll` + CAS para garantir). Outras Ms ociosas dormem via `notesleep` (futex) e serão acordadas pela M do netpoll quando ela trouxer Gs.

---

## 4. Diferenças por SO

### Linux: `epoll` edge-triggered

O runtime cria um `epoll_create1(EPOLL_CLOEXEC)` no `poll_runtime_pollServerInit`, e usa **`EPOLLET`** (edge-triggered) combinado com `EPOLLONESHOT` / rearming explícito.

- **Edge-triggered**: `epoll_wait` só retorna para um fd **quando há transição** de "sem dados" para "com dados". Se o handler lê parcialmente e volta a esperar, precisa chamar `read` até `EAGAIN` para garantir que não perdeu bytes.
- `io_uring` **não é usado** em Go 1.24 — há propostas ([#31908](https://github.com/golang/go/issues/31908)) mas a prioridade está em outras áreas. O autor do Go (Ian Lance Taylor) comentou que o netpoller atual já cobre bem a maior parte dos casos; o ganho de io_uring aparece em workloads de storage extremamente high-IOPS (não é a dor primária dos sistemas Go idiomáticos, que são predominantemente rede).

### BSD / macOS: `kqueue`

API semanticamente equivalente, interface diferente. O arquivo `netpoll_kqueue.go` reimplementa `netpollopen`/`netpoll` sobre `kevent`. O runtime usa **oneshot kevents** (similar ao epoll edge) — cada chamada de `netpoll` reenfileira os eventos que ainda precisam ser monitorados.

### Windows: IOCP

Modelo bem diferente — **completion-based**, não readiness-based. O runtime posta operações **antecipadamente** (ReadFile/WSARecv) e recebe notificações quando a operação **termina** com dados já copiados para o buffer. `netpoll_windows.go` implementa a mesma API exportada (`netpoll`, `netpollopen`) sobre `GetQueuedCompletionStatusEx`. O resultado para o código Go é idêntico — `conn.Read` se comporta igual.

### Solaris, AIX: `/dev/poll`, `pollset`

Existem. Raramente relevantes em billing.

---

## 5. O experimento

O programa em [`main.go`](./main.go) faz:

1. **Sobe um echo server TCP** numa porta aleatória local.
2. **Dispara 100 clientes concorrentes**, cada um envia 10 mensagens e lê o eco.
3. **Gera `trace.out`** via `runtime/trace`.
4. Imprime instruções para análise.

Valor didático do `go tool trace`:

```
go tool trace trace.out
```

Abre um servidor web local com múltiplas visualizações. Duas especialmente reveladoras:

- **Network blocking profile** — mostra todas as goroutines por tempo parkeado em netpoller. Em servidor TCP normal, este é o **maior contribuidor** de "tempo parado" das goroutines (muito mais que GC, mutex, syscall).
- **Goroutine analysis** — selecione uma goroutine de cliente: verá faixas coloridas alternando "Executing" (código Go rodando) com "Network wait" (parkeada no netpoller). O tempo de "Network wait" é **exatamente** o intervalo desde `runtime_pollWait` até `netpollready`.

Observe que o **número de threads (Ms) é baixo** — tipicamente `GOMAXPROCS + 1-2 extras`. Com 100 clientes + 1 servidor + 1 goroutine principal = 102+ goroutines, mas apenas ~10 Ms. A diferença é exatamente o que o netpoller permite: Ms não bloqueiam, apenas parkeiam e liberam.

### Pontos específicos a procurar no trace

1. **Toolbar "View trace"** → **seleciona uma proc** → **acha uma goroutine cliente** → veja a linha fina com regiões coloridas. Verde = executing, cinza = runnable esperando, amarelo = network wait.
2. **Menu "Network blocking profile"** → gera um gráfico de chamada (flame graph) onde os nodos são os sites de `net.Conn.Read`/`Write`. O tempo de cada nodo é o **total de tempo de goroutines parkeadas vindas daquele site**.
3. **"Goroutine analysis"** → clique numa goroutine → gráfico de estados ao longo do tempo. Para goroutines de cliente, o "Network wait" domina o tempo total — é *exatamente* como esperamos, já que passam a maior parte da vida esperando I/O.

---

## Como rodar

```bash
cd 03-go-runtime-internals/04-netpoller
go run .

# O programa roda ~1-2 segundos e grava trace.out.
# Depois:
go tool trace trace.out
# (abre um browser local em 127.0.0.1:<porta>)
```

**Não há benchmark neste experimento.** Medir throughput de echo de 100 clientes não adiciona valor didático — o poder pedagógico está na visualização no `go tool trace`. Para benchmarks de rede em Go, os recursos são:

- `net/http/httptest` + `go test -bench`
- Ferramentas externas: `wrk`, `vegeta`, `bombardier`

---

## Perguntas para reflexão

1. Se `conn.Read(buf)` retorna EAGAIN e o G é parkeado, e logo em seguida **outro G no mesmo P** faz também um `conn.Read`, como o runtime evita que as duas goroutines acordem pelo mesmo `epoll_wait`? (dica: pollDesc é por-fd, não por-G)
2. Por que `epoll_wait` com `timeout=0` é preferido em `findRunnable`, mas o M idle usa `epoll_wait` com timeout positivo? (dica: um é non-blocking probe, o outro é blocking sleep com deadline)
3. Em Windows, o IOCP exige pré-postar o buffer. Isso significa que `conn.Read(buf)` em Windows "aloca" um buffer no kernel? O que isso muda do ponto de vista do alocador? (dica: o buffer do usuário é pinned via `syscall.WSARecv`)
4. O sysmon chama `netpoll(0)` se ninguém o chamou em 10 ms. Por que 10 ms, e não 1 ms? (dica: trade-off entre latência de I/O e overhead de syscall)
5. Por que o Go não usa `io_uring` ainda (2026)? Em que workload ele superaria o netpoller atual? (dica: storage de altíssimo IOPS; em cargas de rede puras o ganho é pequeno)
6. Se uma goroutine está parkeada num `conn.Read` e outra goroutine chama `conn.Close()`, o que acontece? (dica: `netpollunblock` é chamado do close, acorda a goroutine com `ErrClosed`)
