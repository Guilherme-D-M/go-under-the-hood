# Go Under The Hood

> Laboratório de estudos profundos de Go — do silício ao billing engine.

Este repositório é o monorepo didático que acompanha um plano de estudos focado em **entender Go como runtime, não apenas como linguagem**. O alvo são sistemas de alta escala (billing, pagamentos, bilhões de req/s).

A maioria dos recursos ensina Go como linguagem. Para atuar em times de faturamento onde cada microssegundo e cada byte importam, o diferencial é entender o que acontece entre o seu código e a CPU: escalonador **GMP**, GC **tri-color**, **cache lines**, **escape analysis**, **netpoller**. Este repo é o laboratório para construir esse entendimento com experimentos mensuráveis.

---

## Como usar

Cada módulo combina:

- **`README.md`** — teoria densa em PT-BR, com referências (papers, Go blog, source do runtime).
- **Subpastas numeradas** — código Go executável (`main.go` + `*_test.go` com benchmarks).
- **`NOTES.md`** opcional — anotações pessoais durante o estudo.

### Ambiente recomendado: Devcontainer Linux

O repositório inclui um **Dev Container** pré-configurado com Debian + Go 1.24 + ferramentas de profiling (`perf`, `strace`, `delve`, `benchstat`, `bcc-tools`). **Recomendado** porque vários experimentos (syscalls, scheduler, GC, io_uring) dependem de comportamentos específicos do kernel Linux.

1. Abra a pasta no VS Code/Cursor.
2. `F1` → **Dev Containers: Reopen in Container**.
3. Aguarde a build inicial (~3-6 min).

Detalhes em [.devcontainer/README.md](./.devcontainer/README.md).

### Rodar benchmarks

```bash
make bench MOD=01-cpu-and-hardware/02-cache-lines  # um módulo
make bench-all                                     # todos
make trace MOD=03-go-runtime-internals/02-gmp-scheduler
make pprof MOD=04-memory-mastery/02-escape-analysis
make escape MOD=04-memory-mastery/02-escape-analysis
```

---

## Índice dos Módulos

Todos os 10 módulos estão **100% implementados** com READMEs em PT-BR e benchmarks Linux reais (devcontainer, i7-13700F).

| # | Módulo | Sub-experimentos | Foco |
|---|--------|------|------|
| 00 | [Setup & Tooling](./00-setup/) | — | Ferramentas, pprof, trace, Delve, GODEBUG |
| 01 | [CPU e Hardware](./01-cpu-and-hardware/) | 4/4 ✅ | Pipeline, cache, branch prediction, SIMD |
| 02 | [Fundamentos de SO](./02-os-fundamentals/) | 5/5 ✅ | Processos, context switch, syscalls, mmap, I/O models |
| 03 | [Go Runtime Internals](./03-go-runtime-internals/) | 5/5 ✅ | Goroutines, GMP, stack growth, netpoller, tracing |
| 04 | [Domínio de Memória](./04-memory-mastery/) | 5/5 ✅ | Stack vs heap, escape analysis, alignment, pointer mechanics, unsafe |
| 05 | [Garbage Collector](./05-garbage-collector/) | 5/5 ✅ | Tri-color, GC phases, GOGC tuning, Pacer, GOMEMLIMIT |
| 06 | [Concorrência Deep Dive](./06-concurrency-deep-dive/) | 7/7 ✅ | Conc vs par, channels, select, sync, atomic, memory model, pitfalls |
| 07 | [Performance Engineering](./07-performance-engineering/) | 7/7 ✅ | pprof, tracer, benchmarking, cache-friendly, zero-alloc, sync.Pool, compiler |
| 08 | [Padrões de Alta Escala](./08-high-scale-patterns/) | 7/7 ✅ | Rate limit, circuit breaker, graceful shutdown, pooling, batching, fan-out, backpressure |
| 09 | [Projeto Real: Mini Billing Engine](./09-real-world-project/) | ✅ | HTTP API + pipeline + Prometheus + k6 load test |

**Total:** 45 sub-experimentos com código Go funcional + benchmarks medidos + teoria densa em português.

---

## Ordem de Estudo

| Fase | Módulos | Duração | Pré-requisito |
|------|---------|---------|---------------|
| **Fundação** | 00 + 01 + 02 | 2-3 semanas | — |
| **Runtime** | 03 + 04 | 2-3 semanas | Fase 1 |
| **GC + Concorrência** | 05 + 06 | 3-4 semanas | Fase 2 |
| **Domínio** | 07 + 08 | 3-4 semanas | Fase 3 |
| **Aplicação** | 09 | 2-3 semanas | Fase 4 |

**Total estimado:** 12-17 semanas em ritmo intenso (~10-15h/semana).

---

## Convenções do Repositório

- **Versão Go alvo:** 1.23+
- **Idioma:** READMEs, anotações e comentários explicativos em **PT-BR**; identificadores de código (funções, tipos, pacotes) em **inglês**, seguindo o padrão Go.
- **Benchmarks:** usar `testing.B` + `-benchmem`; comparar com `benchstat`.
- **Traces:** quando relevante, salvar saída de `go tool trace` como imagem no README do módulo.
- **Números reais:** exemplos numéricos no texto devem refletir o que sai do `go test -bench` na máquina do autor (com CPU/OS documentados).

---

## Recursos Essenciais

**Livros**

- *Computer Architecture: A Quantitative Approach* — Hennessy & Patterson
- *The Go Programming Language* — Donovan & Kernighan
- *Concurrency in Go* — Katherine Cox-Buday
- *100 Go Mistakes and How to Avoid Them* — Teiva Harsanyi
- *Systems Performance* — Brendan Gregg
- *Designing Data-Intensive Applications* — Martin Kleppmann
- *What Every Programmer Should Know About Memory* — Ulrich Drepper (paper clássico)

**Talks**

- "Understanding the Go Runtime" — Jesús Espino (GopherCon)
- "Go scheduler" — Dmitry Vyukov
- "Getting to Go: The Journey of Go's Garbage Collector" — Rick Hudson
- "Concurrency is not Parallelism" — Rob Pike
- "The Go Memory Model" — Russ Cox

**Fontes oficiais**

- [go.dev/blog](https://go.dev/blog) — posts sobre GC, scheduler, memory model
- `runtime/` no source do Go — scheduler, GC, allocator
- [Go Memory Model](https://go.dev/ref/mem)

---

## Ferramentas de Referência

```bash
# Profiling
go tool pprof          # CPU, heap, goroutine, block, mutex
go tool trace          # Execution tracer (scheduler, GC, syscalls)
go tool objdump        # Disassembly
go tool compile -S     # Assembly do compilador

# Análise estática
go build -gcflags="-m -l"     # Escape analysis + inlining
go vet ./...
go test -race ./...

# Observabilidade do runtime
GODEBUG=schedtrace=1000,gctrace=1,asyncpreemptoff=0 ./binary

# Benchmarks
go test -bench=. -benchmem -cpuprofile=cpu.prof -memprofile=mem.prof
benchstat old.txt new.txt
```
