# Imagem oficial da Microsoft para devcontainers de Go.
# bookworm = Debian 12. Tag 1-1.24 = Go 1.24 LTS do devcontainer.
FROM mcr.microsoft.com/devcontainers/go:1-1.24-bookworm

# ---------------------------------------------------------------------------
# Ferramentas de sistema para profiling, tracing e observabilidade do kernel
# ---------------------------------------------------------------------------
#
# - linux-perf: `perf stat`, `perf record`, contadores de hardware (se o kernel
#   suportar — em Docker Desktop sobre WSL2 costuma funcionar com kernel 5.15+).
# - strace/ltrace: rastreio de syscalls e chamadas de biblioteca.
# - time (GNU): medição detalhada de /usr/bin/time -v.
# - graphviz: renderização de SVG/PNG para `go tool pprof -web`.
# - numactl/hwloc: utilidades NUMA e topologia de CPU/cache.
# - procps/psmisc: utilitários /proc (ps, top, killall).
# - htop: monitor de processos interativo.
# - sysstat: `mpstat`, `pidstat`, `iostat` para medições por-core/por-processo.
# - bpfcc-tools: ferramentas BPF (funnelgraph, opensnoop, etc.) — úteis no módulo 07.
# - binutils: `objdump`, `nm`, `readelf` para inspeção de binários Go.
# - curl/wget/jq: clientes HTTP e processamento JSON (úteis em módulo 08/09).
# - iproute2/iputils-ping: configuração e testes de rede.
# - make: já vem, mas reforço.
#
# A imagem base inclui um repositório `yarn` com GPG key expirada; removemos
# antes do `apt-get update` para evitar falha de verificação de assinatura.
RUN rm -f /etc/apt/sources.list.d/yarn.list \
 && apt-get update && apt-get install -y --no-install-recommends \
        linux-perf \
        strace \
        ltrace \
        time \
        graphviz \
        numactl \
        hwloc \
        procps \
        psmisc \
        htop \
        sysstat \
        bpfcc-tools \
        binutils \
        curl \
        wget \
        jq \
        iproute2 \
        iputils-ping \
        make \
    && rm -rf /var/lib/apt/lists/*

# ---------------------------------------------------------------------------
# Ferramentas Go extras (além de pprof/trace/objdump que vêm com o toolchain)
# ---------------------------------------------------------------------------
#
# Instaladas como root em /go/bin (GOPATH padrão da imagem devcontainer);
# ficam no PATH do usuário `vscode` automaticamente.
#
# - delve (dlv): debugger oficial, essencial para inspecionar goroutines.
# - benchstat: comparação estatística de benchmarks (p-value, geomean).
# - staticcheck: linter mais robusto que `go vet`.
# - gopls: já vem pela extensão VS Code; instalamos aqui para CLI também.
# - pprof (standalone): versão CLI do google/pprof (útil fora do go tool).
#
# GOTOOLCHAIN=auto permite que o Go baixe versões mais novas do toolchain
# se alguma dependência exigir (ex.: benchstat@latest requer Go 1.25+).
# A imagem base da MS fixa GOTOOLCHAIN=local; sobrescrevemos aqui.
RUN GOTOOLCHAIN=auto go install github.com/go-delve/delve/cmd/dlv@latest \
 && GOTOOLCHAIN=auto go install golang.org/x/perf/cmd/benchstat@latest \
 && GOTOOLCHAIN=auto go install honnef.co/go/tools/cmd/staticcheck@latest \
 && GOTOOLCHAIN=auto go install github.com/google/pprof@latest \
 && chmod -R a+rx /go/bin \
 && chown -R vscode:vscode /go \
 && chmod -R ug+rwX /go

# ---------------------------------------------------------------------------
# Configurações do shell para o usuário `vscode`
# ---------------------------------------------------------------------------
#
# Aliases e variáveis que ajudam no uso didático do repositório.
USER vscode

RUN echo '' >> ~/.bashrc \
 && echo '# --- go-under-the-hood devcontainer ---' >> ~/.bashrc \
 && echo 'export GOPATH=/go' >> ~/.bashrc \
 && echo 'export PATH=$PATH:/go/bin:/usr/local/go/bin' >> ~/.bashrc \
 && echo 'alias ll="ls -alh --color=auto"' >> ~/.bashrc \
 && echo 'alias gotrace="GODEBUG=schedtrace=1000,scheddetail=1"' >> ~/.bashrc \
 && echo 'alias gogctrace="GODEBUG=gctrace=1"' >> ~/.bashrc \
 && echo 'alias gopacertrace="GODEBUG=gcpacertrace=1"' >> ~/.bashrc \
 && echo '' >> ~/.bashrc \
 && echo 'echo "─── go-under-the-hood devcontainer ───"' >> ~/.bashrc \
 && echo 'echo "Go:        $(go version | cut -d\" \" -f3,4)"' >> ~/.bashrc \
 && echo 'echo "Kernel:    $(uname -r)"' >> ~/.bashrc \
 && echo 'echo "CPUs:      $(nproc) lógicos"' >> ~/.bashrc \
 && echo 'echo "Tools:     dlv $(dlv version | head -1 | cut -d\" \" -f3) | benchstat | staticcheck"' >> ~/.bashrc \
 && echo 'echo "─────────────────────────────────────"' >> ~/.bashrc

# O Dockerfile da MS já configura WORKDIR e user `vscode`; não precisamos mais.
