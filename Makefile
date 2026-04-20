# Makefile — utilidades para rodar exemplos do repositório
#
# Uso:
#   make bench MOD=01-cpu-and-hardware/02-cache-lines
#   make bench-all
#   make trace MOD=03-go-runtime-internals/02-gmp-scheduler
#   make pprof MOD=04-memory-mastery/02-escape-analysis
#   make escape MOD=04-memory-mastery/02-escape-analysis
#   make race MOD=06-concurrency-deep-dive/07-common-pitfalls
#   make sched MOD=03-go-runtime-internals/02-gmp-scheduler
#   make gctrace MOD=05-garbage-collector/03-gc-tuning-gogc
#   make asm MOD=07-performance-engineering/06-object-pooling-sync-pool PKG=./... FUNC=Foo

MOD ?= .
PKG ?= ./$(MOD)/...

.PHONY: bench bench-all trace pprof escape race sched gctrace asm tidy test help

help:
	@echo "Targets disponíveis:"
	@echo "  bench MOD=<path>        - go test -bench no módulo"
	@echo "  bench-all               - benchmarks de todos os módulos"
	@echo "  trace MOD=<path>        - gera trace.out e abre no go tool trace"
	@echo "  pprof MOD=<path>        - CPU + mem profile, abre em pprof"
	@echo "  escape MOD=<path>       - mostra decisões de escape analysis"
	@echo "  race MOD=<path>         - go test -race"
	@echo "  sched MOD=<path>        - roda com GODEBUG=schedtrace=1000"
	@echo "  gctrace MOD=<path>      - roda com GODEBUG=gctrace=1"
	@echo "  asm MOD=<path> FUNC=X   - disassembly de função"
	@echo "  tidy                    - go mod tidy"
	@echo "  test                    - go test ./..."

bench:
	go test -bench=. -benchmem -run=^$$ ./$(MOD)/...

bench-all:
	go test -bench=. -benchmem -run=^$$ ./...

trace:
	cd $(MOD) && go test -bench=. -benchmem -run=^$$ -trace=trace.out . && go tool trace trace.out

pprof:
	cd $(MOD) && go test -bench=. -benchmem -run=^$$ -cpuprofile=cpu.prof -memprofile=mem.prof . && go tool pprof -http=:0 cpu.prof

escape:
	go build -gcflags="-m -m -l" ./$(MOD)/... 2>&1 | less

race:
	go test -race -count=1 ./$(MOD)/...

sched:
	GODEBUG=schedtrace=1000,scheddetail=1 go run ./$(MOD)

gctrace:
	GODEBUG=gctrace=1 go run ./$(MOD)

asm:
	go tool compile -S $(PKG) 2>&1 | grep -A 100 "$(FUNC)"

tidy:
	go mod tidy

test:
	go test ./...
