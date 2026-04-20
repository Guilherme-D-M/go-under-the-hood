# Módulo 00 — Setup & Tooling

> Antes de dissecar o runtime, é preciso ter o bisturi afiado.

Este módulo prepara o ambiente para os experimentos dos próximos módulos. Não há benchmarks aqui — apenas instalação, configuração e familiarização com as ferramentas de observabilidade do Go.

---

## 1. Instalação do Go

**Versão alvo: Go 1.23+**

```bash
# Linux / WSL
wget https://go.dev/dl/go1.23.0.linux-amd64.tar.gz
sudo tar -C /usr/local -xzf go1.23.0.linux-amd64.tar.gz
echo 'export PATH=$PATH:/usr/local/go/bin' >> ~/.bashrc

# macOS (via brew)
brew install go

# Windows (via winget)
winget install GoLang.Go
```

Verificar:

```bash
go version   # go version go1.23.x
go env GOROOT GOPATH GOMODCACHE
```

**Por que 1.23+?** Inclui:

- Scheduler com melhorias de latência acumuladas desde 1.21
- **PGO** (Profile-Guided Optimization) maduro
- Loop variable capture corrigido (`for i := range` não mais compartilha variável)
- `range-over-func` (iteradores customizados)
- Melhorias no GC Pacer

---

## 2. IDE e Debugger

### VS Code

Extensão oficial: `golang.go`. Ao abrir um arquivo `.go` a primeira vez, aceite instalar as ferramentas (`gopls`, `dlv`, `staticcheck`, etc.).

### Delve (debugger)

```bash
go install github.com/go-delve/delve/cmd/dlv@latest
dlv version
```

Uso básico:

```bash
dlv debug ./01-cpu-and-hardware/02-cache-lines
(dlv) break main.main
(dlv) continue
(dlv) print x
(dlv) goroutines   # lista todas as goroutines!
(dlv) goroutine 5 bt
```

---

## 3. Ferramentas de Profiling

### `go tool pprof`

Profiler de amostragem embutido no Go. Coleta CPU, heap, goroutine, block, mutex.

```bash
# Gerar profile de um benchmark
go test -bench=. -cpuprofile=cpu.prof -memprofile=mem.prof ./01-cpu-and-hardware/02-cache-lines

# Analisar interativamente
go tool pprof cpu.prof
(pprof) top10
(pprof) list NomeDaFuncao
(pprof) web              # abre gráfico SVG

# Ou abrir UI web moderna
go tool pprof -http=:8080 cpu.prof
```

### `go tool trace`

Tracer de execução do runtime — mostra **cada goroutine**, syscalls, GC, preempções, ao nível de microssegundos.

```bash
go test -bench=. -trace=trace.out ./03-go-runtime-internals/02-gmp-scheduler
go tool trace trace.out
# Abre navegador com views: Goroutine analysis, Scheduler latency, GC, Syscalls...
```

Este é o ferramental mais importante para entender o scheduler na prática.

### `go tool objdump` e `go tool compile -S`

Para ver o assembly gerado:

```bash
# Assembly de um pacote (antes do linker)
go tool compile -S ./04-memory-mastery/02-escape-analysis/main.go | less

# Disassembly de um binário compilado
go build -o bin ./04-memory-mastery/02-escape-analysis
go tool objdump -s "main\.main" bin
```

---

## 4. Variáveis de Ambiente Essenciais

### `GODEBUG` — o canivete suíço

Flags que ativam tracing do runtime sem recompilar.

| Flag | Efeito |
|------|--------|
| `schedtrace=1000` | A cada 1000ms, imprime estado do scheduler (Ps, Gs, queues) |
| `scheddetail=1` | Combina com schedtrace para detalhe por P/M/G |
| `gctrace=1` | Imprime log de cada ciclo de GC |
| `gcpacertrace=1` | Log detalhado do GC Pacer |
| `asyncpreemptoff=1` | Desliga async preemption (Go 1.14+) — útil para demonstrações |
| `allocfreetrace=1` | Trace de cada alocação/desalocação (MUITO verboso) |
| `inittrace=1` | Tempo gasto em funções `init()` |
| `netdns=go` ou `cgo` | Força resolver DNS em Go ou via cgo |

Exemplo combinado:

```bash
GODEBUG=schedtrace=1000,scheddetail=1,gctrace=1 go run ./03-go-runtime-internals/02-gmp-scheduler
```

### `GOGC` — target de crescimento do heap

- `GOGC=100` (default) → GC dispara quando heap vivo cresce 100% desde o último GC
- `GOGC=50` → GC mais frequente, menor heap, mais CPU
- `GOGC=200` → GC menos frequente, maior heap, menos CPU
- `GOGC=off` → desliga GC (só para experimentos!)

### `GOMEMLIMIT` — soft limit (Go 1.19+)

Define limite de memória alvo. O runtime ajusta o GC para respeitar o limite.

```bash
GOMEMLIMIT=4GiB ./meu-binario
```

Substitui o hack antigo de "memory ballast" (alocar slice gigante no início para influenciar o GC Pacer).

### `GOMAXPROCS`

Número de **P's** (contextos lógicos de execução). Default: `runtime.NumCPU()`. Controla o paralelismo real.

```bash
GOMAXPROCS=4 go run ./...
```

---

## 5. Benchmarking Rigoroso

### `testing.B`

Template básico:

```go
func BenchmarkFoo(b *testing.B) {
    b.ReportAllocs()       // reporta alocações
    b.ResetTimer()         // zera contador depois do setup

    for b.Loop() {         // Go 1.24+ — substitui `for i := 0; i < b.N; i++`
        Foo()
    }
}
```

Rodar:

```bash
go test -bench=. -benchmem -count=10 -benchtime=1s ./...
```

Flags importantes:

- `-count=N` — roda o benchmark N vezes (essencial para `benchstat`)
- `-benchtime=5s` ou `-benchtime=1000000x` — tempo ou iterações fixas
- `-cpu=1,2,4,8` — roda com diferentes `GOMAXPROCS`
- `-benchmem` — reporta allocs/op e bytes/op

### `benchstat` — comparação estatística

Nunca confie em "mudou de 100ns para 90ns". Use `benchstat` para saber se é significativo.

```bash
go install golang.org/x/perf/cmd/benchstat@latest

# Capturar baseline
go test -bench=. -count=10 ./... > old.txt

# Fazer mudança, rodar de novo
go test -bench=. -count=10 ./... > new.txt

# Comparar
benchstat old.txt new.txt
```

Saída típica:

```
name       old time/op  new time/op  delta
Foo-8      100ns ± 2%    85ns ± 3%   -15.00% (p=0.000 n=10+10)
```

O `p=0.000` é o p-value — mudanças com `p > 0.05` não são estatisticamente significativas.

---

## 6. Checklist de Verificação

Ao final deste módulo, você deve conseguir:

- [ ] `go version` retorna 1.23+
- [ ] `dlv debug` abre um programa e consegue inspecionar goroutines
- [ ] `go tool pprof -http=:0 cpu.prof` abre a UI web
- [ ] `go tool trace trace.out` abre a view do tracer
- [ ] `GODEBUG=schedtrace=1000 go run ./...` imprime linhas de scheduler
- [ ] `benchstat` está instalado e compara dois arquivos de benchmark

---

## Próximo Módulo

→ [01-cpu-and-hardware](../01-cpu-and-hardware/) — entender o hardware que está abaixo de toda linha de Go que você escreve.
