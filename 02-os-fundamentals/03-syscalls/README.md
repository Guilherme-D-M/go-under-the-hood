# 02-03 — O Custo Real de uma Syscall

> Uma **syscall no-op** em Linux moderno custa 50-300 ns. Com mitigações Spectre/Meltdown, 400-1000 ns. Um programa que faz 10 milhões de syscalls/s está gastando 1-10% do tempo apenas **atravessando a fronteira** userspace↔kernel — antes de fazer qualquer trabalho útil.

Este experimento mede, na sua máquina, o custo de uma syscall que praticamente não faz nada: `getpid()`. Comparamos com uma chamada de função Go pura para isolar o overhead da transição de modo.

---

## Anatomia de uma syscall

Quando seu programa chama `syscall.Getpid()`:

```
Userspace                          Kernel
---------                          ------
MOV rax, SYS_getpid  (39)
SYSCALL              ────────────► Entra em ring 0
                                   Salva estado userspace (registradores)
                                   Valida número da syscall (rax)
                                   Chama handler: sys_getpid()
                                   Lê current->tgid da task_struct
                                   Restaura estado userspace
                     ◄────────────  Retorno para ring 3
MOV rbx, rax                       Programa continua
```

### O que custa

1. **Transição de privilege** (ring 3 → ring 0 → ring 3) — microcódigo, ~30 ciclos.
2. **Flush parcial de pipeline** — a CPU não pode especular através do SYSCALL.
3. **KPTI** (Kernel Page Table Isolation, mitigação de Meltdown): troca de page tables na entrada e saída → **TLB flushes parciais**. Custa +100-300 ns.
4. **IBRS/IBPB/STIBP** (mitigações Spectre): ainda mais overhead em CPUs vulneráveis.
5. Quando o handler é trivial como `getpid`, **tudo é overhead**.

---

## O experimento

```go
// Chamada Go pura (baseline)
func noopGoFunc() int { return 42 }

// Syscall no-op
func syscallGetpid() int { return syscall.Getpid() }
```

Esperamos:

- **noopGoFunc** — poucos ns (quase 0 com inlining — usamos `//go:noinline` para justiça).
- **syscallGetpid** — 50-500 ns dependendo do SO/CPU.

Diferença = custo **puro** da syscall.

---

## Como rodar

```bash
make bench MOD=02-os-fundamentals/03-syscalls
```

## Resultados medidos (i7-13700F, dois SOs)

```
                          Linux (devcontainer)    Windows nativo
BenchmarkNoopGoFunc         0.43 ns/op             0.40 ns/op
BenchmarkGetpid            67.09 ns/op            46.80 ns/op
BenchmarkWriteDevNull     136.40 ns/op           204.80 ns/op
BenchmarkTimeNow           30.05 ns/op             3.67 ns/op
```

A comparação é didaticamente rica:

### Getpid: 67ns (Linux) vs 47ns (Windows)

Nos dois SOs o número é "pequeno demais" para ser uma transição kernel pura:

- **Windows:** `syscall.Getpid` acaba em `GetCurrentProcessId()`, que **lê o PID do PEB** (Process Environment Block — estrutura do processo mapeada em userspace). **Não há transição para kernel mode** — daí os 47ns.
- **Linux (WSL2):** `syscall.Getpid` em Go faz `RawSyscall(SYS_GETPID, ...)`, que é syscall real. Os 67ns refletem que mesmo uma syscall "vazia" hoje é otimizadíssima (microcódigo de SYSCALL ~30 ciclos + retorno imediato, sem KPTI em WSL2). Em Linux bare-metal com KPTI ativo você veria 150-300ns.

Para observar o custo "completo" (syscall + trabalho real), use `BenchmarkWriteDevNull`: 136ns Linux vs 205ns Windows — Linux **ganha**, mesmo fazendo mais trabalho real (o NUL driver do Windows NT tem um pipeline mais longo).

### TimeNow: 30ns (Linux) vs 3.7ns (Windows)

`time.Now()` em Go lê o relógio sem syscall em todos os SOs modernos, mas o mecanismo difere:

- **Windows:** lê direto de `KUSER_SHARED_DATA` (uma página compartilhada atualizada pelo kernel). É um **load de memória** — ~3-4ns, pode ser amortizado em cache.
- **Linux:** chama `__vdso_clock_gettime` (código do kernel mapeado em userspace). É uma **chamada de função + lógica** (verificação de clock source, conversão de unidades, anti-drift). ~30ns.
- **macOS:** `commpage`, similar ao Windows.

Se `time.Now()` custasse 200ns cada, a maioria dos hot paths de logging/metrics em Go seria inviável. O VDSO/KUSER_SHARED_DATA é o que torna isso possível.

### Moral didática

- O Windows otimiza agressivamente caminhos comuns via userspace (PEB, KUSER_SHARED_DATA). Isso deixa medições "pequenas demais" e confunde quem está aprendendo o custo real de syscalls.
- O devcontainer Linux (`.devcontainer/`) é o ambiente recomendado para este e para os próximos módulos (GC, scheduler, io_uring) porque expõe o kernel de forma mais transparente.

---

## Implicação para billing / alta escala

- **Hot paths com muitas syscalls** (ex.: logging síncrono escrevendo em arquivo, crypto usando `getrandom` por chamada) são candidatos naturais a **batching** ou **cache em userspace**.
- **Loggers de alta performance em Go** (`zap`, `zerolog`) minimizam syscalls bufferando e usando `writev`.
- **`io_uring`** pode amortizar syscalls em cargas de I/O intenso — a próxima fronteira em servidores ultra-throughput.
- **VDSO** (Virtual Dynamic Shared Object) — certas "syscalls" no Linux (`clock_gettime`, `gettimeofday`, `getcpu`) são implementadas em userspace sem transição de modo real. Go usa isso para `time.Now()` → caso contrário cada timestamp seria caríssimo.

## Referências

- [`man 2 vdso`](https://man7.org/linux/man-pages/man7/vdso.7.html) — syscalls sem transição
- [Brendan Gregg — System Call Analysis](https://www.brendangregg.com/blog/2014-05-11/strace-wow-much-syscall.html)
- [Linux Syscall Table](https://chromium.googlesource.com/chromiumos/docs/+/master/constants/syscalls.md)
- [KPTI overhead](https://www.phoronix.com/review/linux-kpti-early) — benchmarks de Phoronix pós-Meltdown
