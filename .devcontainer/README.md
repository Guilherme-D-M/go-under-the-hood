# Devcontainer — ambiente Linux para os experimentos

Este diretório configura um ambiente **Linux (Debian 12 + Go 1.24)** isolado em Docker, pensado para tornar os experimentos do repositório **reproduzíveis e didáticos**.

## Por que rodar em Linux

Vários experimentos do repositório medem comportamentos que dependem fortemente do kernel:

| Experimento | Em Windows | Em Linux |
|-------------|-----------|----------|
| `syscall.Getpid` | ~47 ns (lê do PEB, não é syscall real) | ~200-500 ns (syscall de verdade) |
| `perf stat` | indisponível | full support |
| `strace` | indisponível | mostra cada syscall |
| `io_uring` (módulo 08) | não existe | disponível em kernel 5.1+ |
| Contadores de cache/branch via `perf` | indisponível | disponíveis |
| GOMAXPROCS vs cgroups | não aplicável | observa-se quotas de container |

Rodar em Linux nativo é obrigatório para os módulos 02, 03, 05, 07, 08. A alternativa Windows nativo serve para os módulos 01, 04, 06 (CPU/memória pura), mas mesmo nesses casos há distorções ocasionais.

## Pré-requisitos

- **Docker Desktop** com backend WSL2 habilitado (já instalado: Docker 29.3.1).
- **VS Code** ou **Cursor** com a extensão **Dev Containers** (`ms-vscode-remote.remote-containers` ou `anysphere.remote-containers`) — ambas já estão instaladas.

## Como abrir

1. Abra a pasta do projeto no VS Code/Cursor.
2. Pressione **F1** (ou **Ctrl+Shift+P**) → digite **"Dev Containers: Reopen in Container"**.
3. A primeira construção leva **3-6 minutos** (download da imagem + instalação de ferramentas).
4. Ao final, um terminal bash abre dentro do container em `/workspaces/go-under-the-hood`, já com `go`, `dlv`, `benchstat`, `perf`, `strace` no PATH.

## Ferramentas incluídas

### Toolchain Go
- `go 1.24` + módulos (`go mod`, `go work`).
- `go tool pprof` — profiler.
- `go tool trace` — execution tracer.
- `go tool objdump` / `go tool compile -S` — inspeção de assembly.

### Utilitários Go extras
- `dlv` — [Delve](https://github.com/go-delve/delve) debugger.
- `benchstat` — comparação estatística de benchmarks.
- `staticcheck` — linter avançado.
- `pprof` (standalone) — versão do Google.

### Profiling e tracing do sistema
- `perf` — contadores de hardware (ciclos, cache-misses, branch-misses, TLB-misses).
- `strace` — rastreia syscalls de um processo.
- `ltrace` — rastreia chamadas a libraries dinâmicas.
- `bpftrace` / `bcc-tools` — tracing dinâmico via eBPF (útil no módulo 07).

### Análise de sistema
- `numactl`, `hwloc` — topologia NUMA/cache.
- `mpstat`, `pidstat`, `iostat` (do `sysstat`) — estatísticas por-core e por-processo.
- `htop`, `top`, `ps` — monitores de processo.

## Capabilities concedidas

```jsonc
"runArgs": [
  "--cap-add=SYS_PTRACE",            // Delve precisa para attach
  "--cap-add=SYS_ADMIN",             // perf_event_open em alguns casos
  "--security-opt", "seccomp=unconfined"  // strace, perf, /proc/self/...
]
```

Estes privilégios são amplos, adequados para um **ambiente didático local**. Para rodar o repo em CI ou cloud, remova `SYS_ADMIN` e mantenha o perfil seccomp default — a maior parte dos experimentos continua funcionando.

## Aliases úteis

O shell do container define:

```bash
gotrace <cmd>      # GODEBUG=schedtrace=1000,scheddetail=1
gogctrace <cmd>    # GODEBUG=gctrace=1
gopacertrace <cmd> # GODEBUG=gcpacertrace=1
```

Use direto:

```bash
gogctrace go run ./05-garbage-collector/01-tricolor-algorithm
gotrace go run ./03-go-runtime-internals/02-gmp-scheduler
```

## Verificar que funcionou

Depois de abrir o container, rode:

```bash
go version
dlv version
benchstat -h 2>&1 | head
perf --version
strace -V
uname -a   # deve mostrar Linux
```

Todos devem responder. Em seguida:

```bash
make bench MOD=01-cpu-and-hardware/02-cache-lines
```

Os números de cache/RAM/false-sharing devem bater com ordens de grandeza similares às medidas em Windows — mas com `syscall.Getpid` já respondendo em 200-500 ns, como esperado em Linux.

## Solucionando problemas comuns

### `perf: command not found` ou "permission denied"

O pacote `linux-perf` no Debian instala um wrapper que precisa do binário `perf_X.Y` correto para o kernel. Em Docker Desktop sobre WSL2 o kernel é o WSL2 (frequentemente 5.15+), e pode faltar o binário específico. Alternativa:

```bash
# Instalar perf do repositório WSL:
sudo apt-get install -y linux-tools-generic
```

Se mesmo assim não funcionar, o experimento `perf stat` do módulo 07 não roda; tudo o mais continua.

### `go test -race` muito lento

Normal — race detector instrumenta acessos à memória. Use-o no desenvolvimento/CI, não em benchmarks.

### Arquivos "touched" mas sem mudanças visíveis

Bind mount do Windows para WSL2/container pode ter latência. Espere 1-2s após salvar antes de rodar o benchmark, ou mova o projeto para dentro do WSL2 (`~/projects/...` no WSL) para bind mount nativo e ~10× mais rápido.
