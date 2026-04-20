# 02-05 — Modelos de I/O e a Mágica do Netpoller

> `conn.Read(buf)` em Go **parece bloqueante**, mas o runtime trata internamente como uma operação multiplexada via epoll/kqueue/IOCP. Você escreve código síncrono; o runtime executa assíncrono. E, como goroutines são baratas (2 KB cada), o padrão "uma goroutine por conexão" — que seria suicida com threads nativas — vira o padrão idiomático.

Este experimento demonstra esse milagre medindo o throughput de um servidor TCP echo simples com centenas a milhares de conexões concorrentes, todas servidas por goroutines distintas.

---

## Espectro de modelos de I/O

### 1. Blocking I/O (thread-per-connection)

```c
int fd = accept(listener);
while ((n = read(fd, buf, 1024)) > 0) {
    write(fd, buf, n);
}
```

Uma thread do SO por conexão. `read` coloca a thread em `TASK_INTERRUPTIBLE` até chegarem dados.

**Limite:** 1000-10000 threads por processo (stack 1-8 MB cada). Não escala para C10K, muito menos C1M.

### 2. Non-blocking + polling ativo

```c
fcntl(fd, F_SETFL, O_NONBLOCK);
while (1) {
    n = read(fd, buf, 1024);
    if (n < 0 && errno == EAGAIN) continue; // busy-loop
}
```

Zero threads extras, mas **queima 100% de CPU** verificando. Só útil em cenários muito específicos (HPC, microsecond trading).

### 3. I/O Multiplexing (epoll/kqueue/IOCP)

Uma única syscall (`epoll_wait`) bloqueia em **N FDs ao mesmo tempo** e retorna a lista dos que estão prontos.

| SO | API | Modelo |
|---|---|---|
| Linux 2.6+ | `epoll` (`epoll_ctl` + `epoll_wait`) | readiness notification |
| FreeBSD/macOS | `kqueue` (`kevent`) | readiness notification |
| Windows | IOCP (`GetQueuedCompletionStatus`) | completion notification |
| Solaris | event ports | readiness |

Modelo **readiness (Linux/BSD):** kernel diz "esse fd está pronto, leia você". O programa ainda faz `read()` depois.
Modelo **completion (Windows):** programa submete um read futuro, kernel entrega "read concluído com N bytes". Conceitualmente o mesmo de `io_uring`.

Ambos permitem um pequeno número de threads (~GOMAXPROCS) servir milhões de conexões. Este é o C10K/C1M solver.

### 4. Async I/O (`io_uring`, Linux 5.1+, 2019)

Duas ring queues em memória compartilhada com o kernel:

- **Submission queue (SQ):** userland empurra ops (`read`, `write`, `accept`, até `openat`).
- **Completion queue (CQ):** kernel empurra resultados.

**Sem syscall por operação**: podem-se submeter 1000 reads e recolher 1000 resultados com 0-2 syscalls totais (se usar submission polling). É o estado da arte para servidores de ultra-throughput.

Runtime Go **ainda não usa** io_uring para rede (há propostas — issue [#54768](https://github.com/golang/go/issues/54768)). Para uso aplicativo existem bindings como `github.com/iceber/iouring-go`.

---

## A mágica do netpoller do Go

O arquivo-chave é [`runtime/netpoll_epoll.go`](https://github.com/golang/go/blob/master/src/runtime/netpoll_epoll.go) (Linux) / `netpoll_kqueue.go` (BSD/macOS) / `netpoll_windows.go`.

O que acontece quando você escreve:

```go
n, err := conn.Read(buf)
```

1. Internamente, `net.Conn.Read` chama `poll.FD.Read`, que chama `syscall.Read`.
2. Todo fd criado por `net.Listen/Dial` é marcado `O_NONBLOCK` no setup.
3. Se o `read` retorna `EAGAIN` (não há dados), o runtime:
   a. Chama `runtime_pollWait(pd, 'r')`.
   b. Isso chama `gopark` → a **goroutine vira Gwaiting**, sai da runqueue.
   c. A thread M fica livre para pegar outra goroutine.
4. Uma thread dedicada do runtime (ou o próprio `sysmon`) eventualmente chama `epoll_wait(-1)`. Quando o fd está pronto:
   a. O runtime chama `netpollready(&list, pd, mode)`.
   b. A goroutine correspondente é colocada de volta na runqueue via `goready`.
5. Quando ela volta a rodar, retoma o `read()`, que agora retorna dados.

**Consequência arquitetural:** uma thread M pode "servir" milhares de conexões porque ela nunca fica bloqueada num `read`. Ela só executa código que efetivamente tem dados prontos.

### Comparando com Node.js

Node.js também usa epoll (via libuv). Mas:
- Node tem **uma** event loop thread. Se você fizer trabalho CPU-bound, bloqueia tudo.
- Go tem **GOMAXPROCS** threads M fazendo essa dança em paralelo. CPU-bound em uma goroutine não bloqueia as outras (com Go 1.14+ de preempção async).
- Em Node, `await` é explícito. Em Go, `conn.Read` é "pseudo-bloqueante" — você não precisa de `async/await`.

### Comparando com Tokio (Rust)

Similar em filosofia (reactor + green-ish tasks), mas sintaticamente exige `async fn`/`.await`. Go omite a coloração de funções — qualquer função pode fazer I/O "bloqueante" e o runtime cuida. Trade-off: Go não deixa você expressar tarefas não-Send / single-threaded como Tokio permite, mas a ergonomia é incomparável.

---

## O experimento

Um servidor TCP echo minúsculo, rodando em `127.0.0.1` em uma porta efêmera (`:0`, o SO escolhe).

1. **`TestEchoServer`** — smoke test: sobe o server, conecta um cliente, envia "hello", recebe de volta "hello". Valida correção.
2. **`BenchmarkConcurrentConnections100/1000/5000`** — dispara N clientes em paralelo, cada um faz um round-trip de `len(payload)` bytes. Medimos:
   - ns/op (tempo total por lote) → convertido em **conexões/s**.
   - ns/connection.
   - bytes/s via `b.SetBytes`.

O ponto da demonstração: o código do servidor é **o mais ingênuo possível** — uma goroutine por conexão, `for { read; write }`. Ele escala para 5000 conexões trivialmente, e o gargalo vira o próprio benchmark (custo de `Dial`/`Close`) bem antes do servidor.

---

## Como rodar

```bash
make bench MOD=02-os-fundamentals/05-io-models

# só o smoke test
cd 02-os-fundamentals/05-io-models
go test -run TestEchoServer -v

# benchmarks
go test -bench=. -benchmem -count=3
```

Para observar o uso de epoll de verdade (só Linux):

```bash
strace -e epoll_create1,epoll_ctl,epoll_wait -c go test -bench=BenchmarkConcurrentConnections1000 -benchtime=1x
```

Você deve ver poucos `epoll_wait` com **muitos eventos retornados** em cada um — o padrão esperado quando o netpoller está dominando.

---

## Resultados medidos

**Ambiente:** Linux devcontainer (Docker Desktop WSL2) · Go 1.24.5 · i7-13700F · loopback 127.0.0.1.

```
BenchmarkConcurrentConnections100-24     2.50 ms/op    39 955 conn/s   25 µs/conn    40.9 MB/s
BenchmarkConcurrentConnections1000-24   38.43 ms/op    26 020 conn/s   38 µs/conn    26.6 MB/s
BenchmarkConcurrentConnections5000-24    1.14  s/op     4 405 conn/s  227 µs/conn     4.5 MB/s
```

### Leitura

- **100 conexões concorrentes:** 40k conn/s, 25 μs por handshake+4-round-trip+close. Escala linear do netpoller.
- **1000 conexões:** throughput cai para 26k conn/s. **Ainda linearmente proporcional ao trabalho** — 10× conexões em 15× tempo (≈ 66% eficiência vs ideal). A queda vem de contenção no accept loop, TLS handshakes simultâneos, e contenção do runtime em alocar sudogs.
- **5000 conexões:** **degradação forte** — 4.4k conn/s, 9× pior latência por conexão. Não é o netpoller falhando; é:
  - `accept()` serial no listener cria uma "linha de espera" para 5k clientes simultâneos
  - Contenção TCP no kernel (backlog, `SYN` queue)
  - Overhead de Docker Desktop/WSL2 networking (vNET + NAT)
  - Limites de portas efêmeras (`/proc/sys/net/ipv4/ip_local_port_range`)

### Se você quer medir o "ponto de quebra"

O que vemos acima é a **banda do loopback Docker**, não o teto do netpoller. Para empurrar mais:

1. `ulimit -n 1048576` (FDs).
2. Múltiplos listeners com `SO_REUSEPORT` distribuindo entre cores.
3. Clientes em máquina diferente (remove a contenção kernel-vs-kernel do mesmo host).
4. Comparar com blocking I/O puro (uma thread por conexão via CGo) — aí veria N=1000+ cair **catastroficamente**, não apenas degradar.

### O que estamos provando

1. **Goroutines baratas + netpoller invisível** = `thread-per-connection` sem a parte ruim.
2. A ergonomia de blocking I/O com a escalabilidade de event-driven.
3. Você escreve: "read; process; write". O runtime executa: "park; epoll; unpark; read; process; park; epoll; unpark; write".

---

## Implicação para billing / alta escala

- Em um pagamento típico, o gargalo **não** é CPU; é rede (chamar Stripe, Adyen, bancos). O netpoller garante que uma thread M não fique presa esperando um TLS handshake de 50 ms.
- Para 100k conexões HTTP/2 multiplexando pagamentos, ~200 MB de stacks (100k × 2 KB) é barato; 100k threads pthread custaria 100-800 GB, inviável.
- O limite prático vira outros recursos: file descriptors (`ulimit -n`), portas efêmeras, memória de buffers TCP no kernel, banda. **Não** é o custo das goroutines.
- Para throughput extremo (>1M pps), considere io_uring aplicativo, `SO_REUSEPORT` distribuindo entre cores, e user-space networking (DPDK) — mas só depois de saturar o netpoller.

---

## Perguntas para reflexão

1. Por que o servidor echo ingenuamente "uma goroutine por conexão" funciona aqui mas `pthread_create` por conexão seria desastroso?
2. Se `conn.Read` parece bloqueante mas não bloqueia a thread, qual é a lista de estados que a goroutine passa entre o `Read` chamado e os dados chegarem?
3. O `sysmon` do runtime chama `netpoll(-1)` ou `netpoll(0)` dependendo do que? (dica: se não há G pronta, pode esperar; se há, só coleta eventos prontos sem bloquear)
4. Em um load balancer L7 em Go servindo 500k conexões, quantas threads M você espera ver em `/proc/$pid/status`?

---

## Referências

- [runtime/netpoll_epoll.go](https://github.com/golang/go/blob/master/src/runtime/netpoll_epoll.go) — implementação Linux.
- [runtime/netpoll.go](https://github.com/golang/go/blob/master/src/runtime/netpoll.go) — interface comum (pollDesc, park/ready).
- [net/fd_unix.go](https://github.com/golang/go/blob/master/src/net/fd_unix.go) — integração net.Conn ↔ runtime.
- Dan Kegel, [*The C10K problem*](http://www.kegel.com/c10k.html) — paper original sobre o desafio de escala.
- Jens Axboe, [*Efficient IO with io_uring*](https://kernel.dk/io_uring.pdf).
- Brendan Gregg, *Systems Performance*, cap. 10 (Network).
- [epoll(7)](https://man7.org/linux/man-pages/man7/epoll.7.html), [kqueue(2)](https://www.freebsd.org/cgi/man.cgi?kqueue).
