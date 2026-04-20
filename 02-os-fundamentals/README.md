# Módulo 02 — Fundamentos de Sistema Operacional

> Toda goroutine, toda alocação, todo `net.Listen` eventualmente cruza a fronteira entre **userspace** e **kernel**. Entender essa fronteira — e quanto ela custa — é o que separa um programa de alta escala de um que "parece funcionar".

Este módulo estabelece os conceitos de SO que o runtime do Go gerencia implicitamente: processos, threads, context switching, syscalls, memória virtual e modelos de I/O. Sem entender o que o kernel faz, é impossível entender por que o scheduler do Go e o netpoller foram desenhados do jeito que foram.

---

## 1. Processo vs Thread

Um **processo** é uma unidade de isolamento do SO:

- Espaço de endereçamento virtual próprio (page tables próprias).
- Conjunto de file descriptors próprio.
- Process Control Block (PCB) no kernel: PID, credenciais, estado, limites de recursos.

Uma **thread (kernel)** é uma unidade de **execução** que compartilha o espaço de endereçamento com outras threads do mesmo processo:

- Stack própria (geralmente 1-8 MB, configurável).
- Registradores próprios.
- Agendável independentemente pelo scheduler do kernel (CFS no Linux, CFS/Multilevel no Windows, Mach scheduler no Darwin).

No Linux, processo e thread são ambos implementados por `task_struct` — a diferença é o que foi compartilhado via `clone(2)` (namespaces, file descriptors, memória).

### Threads de kernel vs user threads (green threads)

- **Kernel threads (1:1):** cada thread de aplicação = uma thread do kernel. Agendamento é feito pelo kernel. Usado por C/Java/.NET (majoritariamente).
- **Green threads (M:N):** runtime da linguagem multiplexa **M** threads de aplicação sobre **N** threads do kernel. Usado por **Go (goroutines)**, Erlang, Kotlin coroutines.

**Ganhos do M:N:**
- Criação ~1000× mais barata (goroutine: ~300ns, kernel thread: ~100μs).
- Context switch ~10× mais barato (goroutine: ~200ns, kernel thread: 1-5μs).
- Stack inicial pequena (goroutine: 2KB, kernel thread: 1-8MB).
- Um único processo pode ter **milhões** de goroutines; não consegue ter milhões de threads.

Veja experimentos em [01-processes-vs-threads](./01-processes-vs-threads/).

---

## 2. Context Switching — o que custa?

Quando o SO tira uma thread da CPU e coloca outra:

1. Salva registradores da thread atual no PCB.
2. Se thread diferente do mesmo processo: só troca stack + registradores (~1 μs).
3. Se **processo** diferente: + troca de espaço de endereçamento → **flush parcial do TLB** → **cache pollution** nos ciclos seguintes (~5-10 μs efetivos).
4. Carrega registradores da thread-alvo.

Mecanismos que causam context switch:
- Timer do scheduler (quantum expirou, tipicamente 1-100 ms no Linux).
- Syscall bloqueante (I/O, sleep, futex).
- Preempção forçada (prioridade maior chegou pronta).

**Goroutines contornam isso:** um switch cooperativo dentro do runtime Go troca apenas uns registradores + stack pointer, sem passar pelo kernel. Sub-microssegundo.

Veja o experimento em [02-context-switching](./02-context-switching/).

---

## 3. System Calls — a ponte

Uma **syscall** é o mecanismo para invocar uma função do kernel: `read`, `write`, `openat`, `mmap`, `futex`, etc. Internamente:

1. Argumentos em registradores convencionados (`rdi, rsi, rdx, r10, r8, r9` em Linux x86-64).
2. Número da syscall em `rax`.
3. Instrução `SYSCALL` (x86-64) ou `SVC` (ARM). Transição para **ring 0** (kernel mode).
4. Kernel valida argumentos, executa handler, retorna.
5. Retorno para userspace em `rax`.

**Custo típico de uma syscall no-op** (`getpid`, que só retorna um valor): **50-300 ns** em Linux moderno.

Com mitigações de Spectre/Meltdown (KPTI), pode chegar a **400-1000 ns**.

**Implicação:** código que faz milhões de syscalls por segundo está queimando CPU em transição, não em trabalho. Por isso:
- `io_uring` (Linux 5.1+) — batching de syscalls assíncronas.
- `epoll` — um único syscall observa milhares de FDs.
- `writev` — escrever múltiplos buffers em uma syscall.

### Como o Go faz syscalls

O runtime Go chama syscalls via o pacote `syscall` e `runtime.entersyscall` / `runtime.exitsyscall`. Durante uma syscall bloqueante, o runtime **desanexa a goroutine da thread M** (hand-off) — libera o P para rodar outra goroutine em outra M.

Veja [03-syscalls](./03-syscalls/) para medir o custo real.

---

## 4. Memória Virtual

O CPU não acessa RAM diretamente. Toda instrução usa **endereços virtuais** que passam pela **MMU** (Memory Management Unit), que consulta **page tables** para produzir um endereço físico real.

### Page Tables

Estrutura hierárquica por processo, geralmente 4-5 níveis em x86-64. Cada nível = lookup em RAM. Para evitar custo proibitivo, a CPU tem um cache chamado **TLB** (Translation Lookaside Buffer):

- L1 dTLB: ~64-100 entradas, ~0.5ns lookup.
- L2 TLB: ~1500-3000 entradas.
- TLB miss: 10-50 ciclos (walk das page tables).

**Página** é a granularidade do mapeamento. No x86-64 padrão:

- 4 KB — padrão.
- 2 MB — **huge pages**.
- 1 GB — **gigantic pages** (via `hugetlbfs`).

Usar huge pages reduz pressão no TLB — relevante em servidores com heap grande (databases, JVMs, programas Go com GOMEMLIMIT alto). Linux suporta THP (Transparent Huge Pages) automaticamente.

### Page Faults

Primeira vez que uma página é tocada → kernel aloca frame físico, atualiza page table. Custo: ~1-10 μs por page fault. Relevante em alocação massiva inicial.

### `mmap`

Syscall que mapeia um arquivo ou região anônima no espaço de endereçamento virtual:

- **Anonymous mmap** — como um `malloc` gigante. O alocador Go usa para pedir memória ao kernel (`mheap`).
- **File-backed mmap** — evita `read`/`write` para arquivos grandes; kernel paginciza sob demanda. Útil para índices, arquivos de log, databases embutidos (SQLite, BoltDB).

Veja [04-virtual-memory](./04-virtual-memory/) e `syscall.Mmap` em Go.

---

## 5. Modelos de I/O

Como um programa espera que dados cheguem de disco/rede?

### Blocking I/O

```go
n, err := conn.Read(buf)  // thread dorme até chegarem dados
```

Simples. Uma thread por conexão → não escala para 100K+ conexões (limite de threads + RAM para stacks).

### Non-blocking + Polling

```go
// set O_NONBLOCK no fd
n, err := conn.Read(buf)  // retorna EAGAIN se não tem dado
```

Sem sleep, mas o programa queima CPU verificando.

### I/O Multiplexing — `select`, `poll`, `epoll`, `kqueue`

Uma syscall que bloqueia **em múltiplos FDs** ao mesmo tempo e retorna quando **qualquer um** estiver pronto:

- `select(2)` — limite 1024 FDs, O(n) na verificação. Legado.
- `poll(2)` — sem limite, O(n).
- **`epoll` (Linux 2.6+)** — registro persistente de FDs, O(1) no retorno. **Base do runtime Go no Linux.**
- **`kqueue` (BSD/macOS)** — equivalente ao epoll. **Base do runtime Go em macOS/BSD.**
- **IOCP** (Windows) — completion ports, modelo async completo. Base do runtime Go no Windows.

### Async I/O — `io_uring`

Linux 5.1+ (2019). Duas ring queues em memória compartilhada:
- **Submission queue:** programa submete operações.
- **Completion queue:** kernel entrega resultados.

Batching, sem syscalls por operação, suporta operações não disponíveis em epoll (ex.: `read` de disco assíncrono).

Performance top para servidores de altíssima escala, mas o runtime Go **ainda não usa** io_uring (há propostas). Existe `github.com/Iceber/iouring-go` e outras para uso aplicativo.

### O netpoller do Go

A mágica: `conn.Read(buf)` em Go **parece** blocking. O runtime:

1. Marca o fd como non-blocking.
2. Tenta ler; se EAGAIN, registra o fd em epoll/kqueue/IOCP.
3. **Parkea** a goroutine (não a M! a thread fica livre).
4. Quando o netpoller vê o fd pronto (via syscall `epoll_wait` do sysmon), desperta a goroutine.

Resultado: código síncrono legível, concorrência do modelo assíncrono. Isto está no módulo 03.

---

## Experimentos Práticos

| # | Diretório | O que demonstra |
|---|-----------|-----------------|
| 01 | [01-processes-vs-threads](./01-processes-vs-threads/) | Criação de goroutines vs OS threads via CGo |
| 02 | [02-context-switching](./02-context-switching/) | Custo de switch: goroutine vs thread |
| 03 | [03-syscalls](./03-syscalls/) | Custo de syscall no-op com `syscall.Getpid` |
| 04 | [04-virtual-memory](./04-virtual-memory/) | `mmap` anonymous e file-backed em Go |
| 05 | [05-io-models](./05-io-models/) | Servidor TCP com blocking vs netpoller |

---

## Recursos

- *The Linux Programming Interface* — Michael Kerrisk (referência absoluta para syscalls Linux)
- *Operating Systems: Three Easy Pieces* — Remzi Arpaci-Dusseau ([livro grátis](https://pages.cs.wisc.edu/~remzi/OSTEP/))
- *Systems Performance* — Brendan Gregg, 2ª ed.
- [`man 2 syscalls`](https://man7.org/linux/man-pages/man2/syscalls.2.html) — lista de todas as syscalls Linux
- [Go runtime: netpoll_epoll.go](https://github.com/golang/go/blob/master/src/runtime/netpoll_epoll.go)
- [io_uring.pdf — Efficient IO with io_uring](https://kernel.dk/io_uring.pdf) (Jens Axboe)

---

## Próximo Módulo

→ [03-go-runtime-internals](../03-go-runtime-internals/) — como o runtime Go transforma o que aprendemos aqui em goroutines, scheduler GMP e netpoller.
