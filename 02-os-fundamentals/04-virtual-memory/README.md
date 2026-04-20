# 02-04 — Memória Virtual, Page Tables, TLB e `mmap`

> Cada ponteiro que você desreferencia em Go é um **endereço virtual**. Entre ele e o byte físico em DRAM passam-se três níveis de hardware (TLB, page table walker, controller de memória) e um contrato com o kernel. Quando tudo vai bem, o desreferência custa ~4 ns (hit em L1 + TLB hit). Quando vai mal — page fault major com disco —, pode custar **10 ms**. Uma diferença de 6 ordens de grandeza, invisível no código.

Este experimento explora o mecanismo que torna isso possível e mede, empiricamente, o impacto de `mmap` — a syscall com a qual o próprio runtime Go conversa com o kernel para obter heap via `runtime.sysAlloc`.

---

## 1. Address space virtual

### Split user/kernel em x86-64

Cada processo em Linux x86-64 vê **128 TiB** de address space de usuário (bits 0-47), e o kernel ocupa os 128 TiB superiores:

```
0x00000000_00000000  ┌─────────────────────────────┐
                     │  text (código) — read+exec  │
                     │  rodata                     │
                     │  data / bss                 │
                     ├─────────────────────────────┤
                     │  heap Go (mmap anônimo)     │  ← runtime.sysAlloc
                     │  cresce via mmap incremental│
                     ├─────────────────────────────┤
                     │  .so libs (mmap file-backed)│
                     ├─────────────────────────────┤
                     │  mmap arena                 │
                     ├─────────────────────────────┤
                     │  stack (cresce para baixo)  │
0x00007FFF_FFFFFFFF  ├─────────────────────────────┤
                     │   ... buraco não-canônico   │
0xFFFF8000_00000000  ├─────────────────────────────┤
                     │  kernel (1:1 physmap, KASLR)│
0xFFFFFFFF_FFFFFFFF  └─────────────────────────────┘
```

Bits 48-63 devem replicar o bit 47 ("canonical form") — endereços fora desse contrato causam `SIGSEGV` imediato. Isso é o hardware recusando antes mesmo do SO intervir.

> Intel 5-level paging amplia o user space para 128 PiB, mas a maioria dos kernels ainda roda em 4-level por default (compatibilidade + custo extra de walks).

### Per-process, isolado por design

Cada processo tem sua própria `mm_struct` no kernel, apontando para um **PGD** (Page Global Directory) distinto. A troca de contexto entre processos recarrega `CR3` (registrador que aponta para o PGD), invalidando o TLB por padrão — daí parte do custo de context switch (~1-5 µs). Threads do mesmo processo compartilham `mm_struct` e **não** pagam esse custo: apenas salvam/restauram registradores.

---

## 2. Page tables em 4 níveis (x86-64)

Um endereço virtual de 48 bits é dividido em 5 campos de 9+9+9+9+12 bits:

```
 47              39 38              30 29              21 20              12 11             0
 ┌────────────────┬────────────────┬────────────────┬────────────────┬────────────────┐
 │      PGD idx   │      PUD idx   │      PMD idx   │      PTE idx   │  byte offset   │
 └────────────────┴────────────────┴────────────────┴────────────────┴────────────────┘

  PGD (CR3) ──► PUD ──► PMD ──► PTE ──► physical frame (+ offset)
  512 ents    512 ents  512 ents  512 ents   4 KiB page
  (4 KiB)     (4 KiB)   (4 KiB)   (4 KiB)
```

**Cada nível é uma leitura de memória.** Um walk completo custa 4 loads extras, serializados pela dependência. Sem TLB, cada `mov rax, [rbx]` custaria **5 loads** — inviável. Por isso o TLB existe.

### Large pages (2 MiB / 1 GiB)

- **4 KiB** (default): 4 níveis de walk.
- **2 MiB** (hugepage PMD): PTE step é omitido (3 níveis), e 1 entrada de TLB cobre 512× mais memória.
- **1 GiB** (hugepage PUD): 2 níveis; 1 entrada de TLB cobre 262 144× mais memória.

Para heaps grandes (bancos in-memory, ML inference, bases de dados), **transparent huge pages** (THP) reduzem TLB miss rate em 5-50×. Go **não** usa huge pages por padrão, mas pode se beneficiar via `madvise(MADV_HUGEPAGE)` em áreas grandes do heap.

---

## 3. TLB (Translation Lookaside Buffer)

O TLB é um **cache de traduções virtual→físico** dentro do MMU, próximo da CPU:

| Nível | Entradas típicas | Latência | Cobertura com 4 KiB | Cobertura com 2 MiB |
|---|---|---|---|---|
| L1 dTLB | 64-128 | 1 ciclo | 256-512 KiB | 128-256 MiB |
| L1 iTLB | 64-128 | 1 ciclo | — | — |
| L2 TLB (unificado) | 1 024-4 096 | ~7 ciclos | 4-16 MiB | 2-8 GiB |
| Walk (miss L2) | — | **15-40 ciclos** | — | — |

### Implicação prática

Um hot path que percorre **mais memória do que o TLB L2 cobre** paga ~20-40 ciclos de walk a cada acesso fora da cobertura. Para heaps Go de 500 MiB com 4 KiB pages:

- TLB L2 de 1 536 entradas × 4 KiB = **6 MiB** de cobertura.
- Restante (494 MiB) paga walk extra.

Com 2 MiB hugepages, as 1 536 entradas cobrem **3 GiB** — heap inteiro cabe. Ganho em workloads de pointer-chasing (GC mark, serialização) pode passar de 20% de throughput.

### Context switch e TLB flush

Antes de **PCID** (Process Context ID, CPUs Westmere+), trocar `CR3` invalidava o TLB inteiro. PCID permite que o TLB guarde traduções de múltiplos contextos simultaneamente, reduzindo o custo de context switch a quase zero em TLB. KPTI (mitigação de Meltdown) complica: cada syscall troca entre dois PCIDs e força flushes parciais.

---

## 4. Page faults: minor vs major

Quando o CPU acessa um endereço virtual cujo PTE não está presente (`P=0`) ou tem flags incompatíveis, hardware dispara `#PF` → handler do kernel decide:

### Minor fault (soft fault)

Memória já está em RAM, mas o PTE do processo não aponta pra ela ainda. Casos comuns:

- **First touch de memória anônima**: `mmap(MAP_ANON)` reserva, mas só aloca páginas físicas quando tocadas ("lazy allocation"). O primeiro `buf[0] = 1` causa minor fault.
- **Copy-on-write pós-fork**: páginas compartilhadas marcadas RO; escrita dispara CoW.
- **Page cache hit file-backed**: arquivo já lido em RAM por outro processo.

Custo: ~1-5 µs (só overhead do handler + update do PTE).

### Major fault (hard fault)

A página não está em RAM — precisa ser lida do storage:

- **mmap de arquivo, página não carregada**: kernel agenda leitura do disco.
- **Página swapped out**: kernel busca no swap.

Custo: **milissegundos** (SSD) a **dezenas de ms** (HDD). 1 major fault = perder ~10 M instruções.

> `perf stat -e minor-faults,major-faults ./meu-binario` mede exatamente isso. Serviços de billing saudáveis têm ~0 major faults pós-warmup; se há, investigar swap e pressão de memória.

---

## 5. `mmap` no ecossistema Go

### Uso pelo runtime

O runtime Go usa `mmap(MAP_ANON|MAP_PRIVATE)` para obter memória do kernel:

- [`runtime/mem_linux.go`](https://github.com/golang/go/blob/master/src/runtime/mem_linux.go): funções `sysAlloc`, `sysReserve`, `sysMap`, `sysUnused` — toda a conversa com o kernel sobre heap passa por aí.
- `sysReserve`: `mmap(PROT_NONE)` — reserva address space sem gastar RAM (page tables vazias).
- `sysMap`: muda para `PROT_READ|PROT_WRITE` — libera uso efetivo.
- `sysUnused`: `madvise(MADV_DONTNEED)` em Linux — kernel pode recuperar páginas físicas mantendo a reserva virtual. É assim que `SetMemoryLimit` e retornar memória ao SO funcionam.

### Casos de uso em aplicação

1. **Buffers gigantes sem zerá-los explicitamente** — `mmap(MAP_ANON)` dá páginas zeradas "de graça" (kernel usa zero page compartilhada CoW).
2. **Databases embedded** — Bolt/BBolt, Badger em certos modos, LMDB todos fazem mmap do arquivo do DB. Leitura vira acesso à memória; kernel gerencia cache via page cache.
3. **Zero-copy reads** — servir arquivos estáticos via `mmap + write` evita a cópia userspace↔kernel de `read`.
4. **IPC shmem** — `mmap(MAP_SHARED)` entre processos.
5. **JIT / code generation** — `mmap(PROT_EXEC)` para código gerado em runtime.

### Trade-offs de mmap vs read

| Dimensão | `mmap` | `io.ReadAll` / `read` |
|---|---|---|
| Custo inicial | 1 syscall + page faults lazy | N syscalls (buffers) |
| Random access | Barato (page fault só na primeira vez) | Caro (seek + read) |
| Sequential scan | **Perde** — readahead do kernel é menos agressivo sem hints | **Vence** — readahead explícito, prefetch |
| Memória | Compartilhada com page cache, zero cópia | Copia para buffer userspace |
| Custo de TLB | Paga por página tocada | Não paga (buffer fica cacheado) |
| Error handling | `SIGBUS` em IO error (difícil tratar) | `error` retornado direto |
| Portabilidade | Syscall com API diferente por SO | stdlib uniforme |

**Regra empírica:** `mmap` vence em **random access a arquivos grandes** (DBs, índices). `read` vence em **stream sequencial** (logs, JSON, protobuf). Este experimento mede os dois cenários.

---

## 6. Huge pages em serviços Go

### Por que (geralmente) não ativar

Go aloca heap em incrementos de 8 KiB-MiB. Ativar `madvise(MADV_HUGEPAGE)` em todo o heap força o kernel a tentar promover páginas a 2 MiB — o que pode causar **estalos de latência** quando o kernel compacta memória para criar hugepages contíguas. Em Go 1.21+, o runtime desativa THP explicitamente em áreas onde o custo supera o benefício.

### Quando ativar manualmente

- **Serviço com heap > 4 GiB e pointer-chasing intenso** (cache engine, GC-friendly data structures): THP pode dar 10-30% throughput.
- **Ambiente onde você controla o kernel**: `/sys/kernel/mm/transparent_hugepage/enabled=madvise` e usar `madvise(MADV_HUGEPAGE)` explicitamente em buffers grandes.
- **NÃO** ativar THP com `=always` em servidores latência-crítica; prefiram `=madvise`.

---

## 7. Como rodar

```bash
make bench MOD=02-os-fundamentals/04-virtual-memory
# ou
cd 02-os-fundamentals/04-virtual-memory
go test -bench=. -benchmem -count=5

# Observar page faults ao rodar (Linux):
perf stat -e minor-faults,major-faults go test -bench=BenchmarkMmapRead -run=^$ -count=1

# Ver o address space vivo do processo:
cat /proc/<pid>/maps | head
```

### Portabilidade

Os testes usam `syscall.Mmap` e `syscall.Munmap` — disponíveis em Linux, Darwin e BSDs. **Windows** tem `CreateFileMapping`/`MapViewOfFile` semanticamente equivalentes mas a API é outra; os benchmarks marcam skip em `GOOS=windows`. O devcontainer Linux é recomendado para reprodução fiel.

---

## 8. Resultados medidos

Ambiente: devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · i7-13700F · arquivo 50 MB.

```
BenchmarkMmapRead_Sequential-24    3.06 ms/op       168 B/op        3 allocs/op
BenchmarkIoRead_Sequential-24     13.86 ms/op    52.3 MB/op         43 allocs/op   ← 4.5× mais lento + 52 MB alloc

BenchmarkMmapRead_Random-24      122.2 µs/op         0 B/op         0 allocs/op
BenchmarkIoRead_Random-24         3.63 ms/op         0 B/op         0 allocs/op    ← 30× mais lento
```

### Leitura

1. **Sequencial: mmap 4.5× mais rápido** (!) — inversão da regra de ouro. Motivo no nosso cenário: `io.ReadAll` **aloca um buffer de 52 MB no heap** para conter todo o arquivo (1 alloc + cópias internas do ReadAll em chunks). Mmap não aloca — o slice retornado aponta direto para o mapeamento do kernel. A alocação de 52 MB domina o tempo.
2. **Random: mmap 30× mais rápido.** Cada `ReadAt` é uma syscall `pread(2)` completa (~1 μs overhead fixo × N acessos). Mmap paga um page fault por página tocada (~0.5-2 μs) apenas **na primeira vez**, depois virou cache TLB-hit de memória normal.
3. **Moral:** mmap vence em random access e em leitura de arquivos grandes onde o buffer userspace seria caro. Para sequencial de arquivo pequeno com processing streaming, `bufio.NewReader(file)` ainda é mais idiomático — mmap brilha em dataset fixo, read-many-times (índices, catalogs de preço, arquivos WAL).

---

## 9. Implicação para billing / alta escala

- **Hot-reload de tabelas de preços de centenas de MiB**: mmap do arquivo → acesso imediato, kernel gerencia paginação. Evita reload explícito em cada deploy.
- **Caches de sessão grandes**: usar `mmap(MAP_ANON|MAP_SHARED)` + `fork` permite compartilhar entre workers sem cópia.
- **Journaling de transações**: mmap do WAL permite write-through implícito via `msync(MS_SYNC)` granular.
- **Observabilidade**: `rss` vs `virtual size` em `/proc/self/status` — reserva virtual enorme é normal (Go pré-aloca arenas), mas RSS crescente indica leak real.

---

## 10. Perguntas para reflexão

1. Por que `runtime.sysReserve` (com `PROT_NONE`) não gasta RAM mesmo reservando GBs? (Dica: PTE não é populado até primeiro acesso.)
2. Se você faz `mmap` de um arquivo de 1 TB em um host com 16 GiB RAM, o processo "cabe"? Quando ele quebra? (Dica: virtual vs físico, e LRU do page cache.)
3. Por que context switch entre threads do mesmo processo é muito mais barato que entre processos? (Dica: CR3 reload + TLB.)
4. `MAP_PRIVATE` vs `MAP_SHARED` — qual o impacto em CoW, em fsync, em IPC?
5. Por que Go desabilita THP em certas áreas do heap? (Dica: compaction stalls.)

---

## Referências

- [`runtime/mem_linux.go`](https://github.com/golang/go/blob/master/src/runtime/mem_linux.go) — mapeamento do heap Go
- [`man 2 mmap`](https://man7.org/linux/man-pages/man2/mmap.2.html)
- [`man 7 vdso`](https://man7.org/linux/man-pages/man7/vdso.7.html)
- [Intel SDM Vol 3A, cap. 4 — Paging](https://www.intel.com/content/www/us/en/developer/articles/technical/intel-sdm.html)
- Ulrich Drepper — *What Every Programmer Should Know About Memory* (LWN, 2007) — ainda a referência canônica de TLB e caches.
- [Linux hugepages docs](https://www.kernel.org/doc/html/latest/admin-guide/mm/transhuge.html)
