# Módulo 04 — Domínio de Memória

> Em sistemas de billing a bilhões de req/s, o que separa um serviço que sustenta 99.99% de disponibilidade de um que colapsa em P99 é quase sempre **decisões de alocação**. Não é CPU, não é rede — é onde cada objeto vive, quando morre, e quantos bytes de padding ele arrasta consigo.

Este módulo cobre o modelo de memória **no nível do runtime**: stack vs heap, a máquina de estados que o compilador usa para decidir entre os dois (escape analysis), como o alocador interno do Go se organiza em hierarquia de caches, como o layout de structs afeta tanto o custo de alocação quanto o desempenho do cache L1d, e as escape hatches de baixo nível (`unsafe`, `mmap`) que aparecem em bibliotecas de infraestrutura.

O objetivo não é memorizar regras — é **ter o modelo mental** para olhar uma função e prever, antes de compilar, onde cada valor vai parar.

---

## 1. Stack vs Heap — fundamentos

Toda goroutine em Go nasce com uma **stack própria** (inicialmente 2 KiB, crescível). Funções empilham *frames* ao serem chamadas; cada frame contém parâmetros, locais, registradores salvos e o endereço de retorno. Quando a função retorna, o frame é **imediatamente descartado** por simples movimento do stack pointer — custo O(1), zero pressão no GC.

O **heap** é a área compartilhada entre todas as goroutines, gerenciada pelo alocador + GC. Alocar no heap envolve (na fast path) decrementar um ponteiro em um *bump allocator* local por tamanho; no caso geral, percorrer estruturas (mcache → mcentral → mheap), potencialmente com lock. O custo de desalocar é pago **mais tarde**, pelo GC, que precisa rastrear a raiz até esse objeto para confirmar que está morto.

| Aspecto | Stack | Heap |
|---|---|---|
| **Alocação** | bump do SP — 1 instrução | classe de tamanho → mcache → possível lock |
| **Desalocação** | retorno da função — grátis | GC mark-sweep concorrente, paga latência |
| **Escopo** | lifetime ≤ função | arbitrário, até o último ponteiro morrer |
| **Crescimento** | Go cresce a stack (copy+relocate) | heap cresce via `mmap` do SO |
| **Pressão em multi-core** | zero (thread-local) | contenção no alocador central e no GC |

**Regra prática para billing:** uma alocação em heap por requisição, quando você processa 100k req/s, significa 100k objetos/s que o GC precisa varrer. Em hot paths (cobrança, autorização, idempotência), o alvo é **zero alocações por request** — e a única forma de alcançá-lo é prever e controlar o escape.

---

## 2. Como Go decide: Escape Analysis

O escape analysis é uma passagem do compilador que ocorre **em tempo de compilação**, sobre a SSA da função. Para cada valor, o compilador pergunta: *"posso provar que este valor não é alcançável após o retorno da função?"*. Se sim → stack. Se não consigo provar → heap (conservador).

Os padrões que o compilador **considera fuga**:

1. **Retornar ponteiro para local** — o valor precisa sobreviver ao frame.
2. **Armazenar ponteiro em variável global** ou em campo de struct que já está no heap.
3. **Empacotar valor concreto em `interface{}`** — o header de interface guarda um ponteiro para o valor, então o valor precisa virar endereçável e, em geral, ir ao heap.
4. **Passar ponteiro para função opaca** (não inlinável, ou cujo corpo o compilador não consegue analisar).
5. **Capturar variável em closure** que escapa por sua vez.
6. **Crescer slice/map além do tamanho conhecido em tempo de compilação** — `append` com cap desconhecido força backing array no heap.
7. **Stack frame muito grande** — por padrão >64KB em amd64; o compilador promove para heap em vez de estourar a stack.
8. **Enviar por channel** — o receptor pode ser outra goroutine, o dado precisa estar num espaço compartilhado.
9. **Capturar em goroutine** — mesma razão de channel: outra stack pode acessar.

Tudo isso é **observável via `go build -gcflags="-m"`**. O sub-experimento `02-escape-analysis` catalogou 10 casos canônicos com benchmarks que comprovam o custo. O comando `-m -m` (duas vezes) dá explicações mais verbosas do porquê.

### Leyenda do output do `-gcflags="-m"`

| Mensagem | Significado |
|---|---|
| `escapes to heap` | o compilador provou que o valor sobrevive ao frame |
| `moved to heap: x` | variável local foi promovida porque seu endereço escapa |
| `does not escape` | ponteiro passado mas confinado ao frame (geralmente ok) |
| `leaking param: x` | parâmetro cujo endereço escapa via algum caminho (retorno, campo) |
| `leaking param: x to result ~r0 level=0` | o parâmetro escapa **como o valor de retorno** |
| `inlining call to ...` | inlining ocorreu; pode mudar decisões de escape |

---

## 3. Alinhamento de memória

CPUs x86-64/ARMv8 preferem (em muitos casos, **exigem**) que tipos primitivos estejam em endereços múltiplos de seu tamanho: `int64` em múltiplo de 8, `int32` em múltiplo de 4, etc. Isso é **alinhamento natural**. Um `int64` desalinhado força a CPU a emitir 2 loads e mesclá-los — ou, em ARM estrito, gera *bus error*.

Para cumprir o alinhamento, o compilador **insere padding** entre campos de struct. O tamanho total é também arredondado para cima para que um array `[N]T` preserve o alinhamento de cada elemento.

### Exemplo canônico

```go
type Bad struct {
    b  bool   // 1 byte, offset 0
    _  [7]byte // padding para alinhar i8 em 8
    i  int64  // 8 bytes, offset 8
    b2 bool   // 1 byte, offset 16
    _  [7]byte // padding trailing para que [N]Bad alinhe corretamente
}
// total: 24 bytes

type Good struct {
    i  int64 // 8 bytes, offset 0
    b  bool  // 1 byte, offset 8
    b2 bool  // 1 byte, offset 9
    _  [6]byte // padding trailing
}
// total: 16 bytes
```

**Mesmos campos, 33% a mais de memória no layout ingênuo.** Em um cache que comporta N structs por linha de 64B, isso é a diferença entre iterar 4 structs/linha e 2-3 structs/linha — impacto direto na performance do percurso (vide [01-cpu-and-hardware/02-cache-lines](../01-cpu-and-hardware/02-cache-lines/)).

**Regra:** declare campos em **ordem decrescente de tamanho** (ponteiros e 8B primeiro, depois 4B, depois 2B, por fim bool/byte). A ferramenta `fieldalignment` (`golang.org/x/tools/go/analysis/passes/fieldalignment`) detecta automaticamente.

O sub-experimento `03-memory-alignment` mede o custo em alocação e em cache para structs idênticos em campos, diferentes em ordem.

---

## 4. Semântica de valor vs referência

Go tem **duas semânticas operacionais** — e entender qual aplica a cada tipo evita bugs sutis.

### Value semantics (cópia bit a bit)

- Structs, arrays, tipos primitivos (`int`, `float64`, `bool`, `complex`, etc.).
- Passar por parâmetro ou atribuir copia **todo o conteúdo**.
- A cópia é allocation-free (stack → stack), mas o **custo em ciclos** cresce com o tamanho.

### Reference semantics (cópia do header, backing compartilhado)

- `[]T` (slice): header = `{ptr, len, cap}`, 24 bytes em 64-bit.
- `map[K]V`: header = ponteiro para hmap no heap.
- `chan T`: ponteiro para hchan no heap.
- `func(...)`: ponteiro para o código + possivelmente closure env.
- `interface{}`: `{typeptr, dataptr}`, 16 bytes.
- `*T`: ponteiro cru, 8 bytes.
- `string`: `{ptr, len}`, 16 bytes — cópia barata, backing imutável.

### Rule of thumb — struct: passar por valor ou ponteiro?

| Tamanho do struct | Recomendação |
|---|---|
| ≤ 1 word (8B) | valor |
| 2-3 words (≤ 24B) | valor — benchmarks no 01 mostram que cópia pequena em registrador é ~0 ciclos |
| 4+ words, read-only | valor ainda costuma vencer (evita dereference + ajuda inline + não fuga) |
| 4+ words, mutável | ponteiro |
| struct com `sync.Mutex`, `sync.WaitGroup`, `atomic.*` | **sempre** ponteiro (go vet flag `copylocks`) |
| struct retornado de função e consumido fora | ponteiro (ou o retorno por valor vai triggar escape de qualquer jeito) |

**Anti-padrão em billing:** receivers sempre ponteiro "por padrão" em tipos tipo valor (`type Money struct{...}`) — cada chamada vira uma fuga desnecessária e um dereference. Money, Amount, TransactionID, etc. — **valor**.

---

## 5. O alocador do Go

Inspirado em **tcmalloc** (Google, Sanjay Ghemawat). Três níveis hierárquicos, desenhados para que a fast path seja **lock-free per-P**.

```
             ┌────────────────────────────────────────┐
             │               mheap                    │
             │  (global, lock: mheap_.lock)           │
             │  arenas de 64MB obtidas via mmap       │
             └───────────────┬────────────────────────┘
                             │ refill em bulk
                             ▼
             ┌────────────────────────────────────────┐
             │   mcentral[sizeClass]  (um por classe) │
             │   lock: mcentral.lock                  │
             │   lista de mspans parcialmente cheios  │
             └───────────────┬────────────────────────┘
                             │ refill do mcache (~16 spans)
                             ▼
             ┌────────────────────────────────────────┐
             │   mcache[sizeClass]  (um por P)        │
             │   LOCK-FREE — thread-local             │
             │   mspan atual com bitmap de livres     │
             └───────────────┬────────────────────────┘
                             │ alloc
                             ▼
                        user code
```

- **`mcache`**: cada P (processor lógico do scheduler GMP) tem seu próprio mcache. Alocações pequenas (≤ 32KB) vão direto nele, **sem lock**. É por isso que Go consegue ~10 ns/alloc em fast path.
- **`mcentral`**: quando o mcache de uma classe esvazia, ele busca um novo span da mcentral daquela classe — **com lock**, mas o lock é por classe, então a contenção é baixa.
- **`mheap`**: quando a mcentral esvazia, sobe ao mheap global, que pode `mmap` novas arenas do SO.

### Classes de tamanho

O alocador tem **~70 classes pré-definidas** (veja `runtime/sizeclasses.go`). Cada alocação é arredondada para cima para a próxima classe. Amostra:

| Classe | Size | Objetos/span | Waste max |
|---|---|---|---|
| 1 | 8 | 1024 | 87.50% (alloc 1B paga 8B) |
| 2 | 16 | 512 | 43.75% |
| 3 | 24 | 682 | 29.24% |
| 4 | 32 | 256 | 21.88% |
| 5 | 48 | 170 | 31.52% |
| 10 | 96 | 85 | 10.99% |
| 20 | 256 | 32 | 3.91% |
| 30 | 768 | 10 | 6.80% |
| 40 | 2048 | 4 | 3.98% |
| 50 | 6528 | 5 | 0.50% |
| ~70 | 32768 | 1 | 12.50% |

> Objetos > 32 KB são "large objects": alocados diretamente pelo mheap, cada um em seu próprio span.

### Implicação prática

Alocar um struct de **33 bytes** custa **48 bytes** (próxima classe). Um ajuste de layout que reduz o struct de 33 para 32 bytes economiza **33% de memória e latência de alocação** — e provavelmente aumenta densidade de cache. Essa é a razão de `fieldalignment` importar.

---

## 6. `unsafe` — as escape hatches

O pacote `unsafe` é a porta dos fundos do sistema de tipos. Útil em runtime, compilers, zero-copy parsers, FFI — e perigoso em tudo o mais.

### API principal

- `unsafe.Pointer` — "void*" do Go. Pode ser convertido para/de `*T` qualquer e para `uintptr` (mas aritmética em `uintptr` **não é GC-safe**).
- `unsafe.Sizeof(x)` — tamanho em bytes, constante em tempo de compilação.
- `unsafe.Alignof(x)` — alinhamento requerido.
- `unsafe.Offsetof(s.f)` — offset do campo no struct.
- `unsafe.Slice(ptr, n)`, `unsafe.SliceData`, `unsafe.String`, `unsafe.StringData` — construções seguras para interop com C/mmap.

### Os 6 padrões válidos (do `unsafe` docs)

1. Conversão de `*T1` para `*T2` (tipos compatíveis em layout).
2. Conversão `*T` ↔ `uintptr` **em expressão única** (sem armazenar).
3. `uintptr` ← `Pointer` para syscalls (o compilador trata especialmente).
4. `reflect.Value.Pointer()` / `UnsafePointer()`.
5. `reflect.SliceHeader`/`StringHeader` (deprecated desde Go 1.20 em favor de `unsafe.Slice`).
6. Aritmética de ponteiro dentro do mesmo objeto.

Qualquer outro uso viola a garantia e é frágil a mudanças de GC/allocator.

### Escape hatches runtime

- **`runtime.KeepAlive(x)`** — garante que `x` permaneça vivo até esse ponto. Usado quando você converte `*T` para `uintptr`, faz syscall, e o GC poderia coletar `*T` no meio.
- **`//go:nosplit`** — pragma que marca função como incapaz de crescer a stack. Usado em runtime internals (signal handlers, GC). Se a stack estourar, o programa crasha.
- **`//go:noinline`**, **`//go:noescape`** — pragmas que forçam comportamento em funções de runtime/assembly.

---

## 7. Memory-mapped files (`mmap`)

Forma de mapear um arquivo em disco diretamente em endereços de memória virtual do processo. O SO carrega páginas sob demanda (page fault → read do disco → page cache). Writes podem ser persistidos via `msync` ou no unmap.

**Onde aparece:**
- **BoltDB / bbolt** — a base do etcd. O arquivo inteiro do banco é mmap'd; leituras são dereference de ponteiro.
- **BadgerDB, LMDB** — mesma estratégia, zero-copy leitura.
- **Índices de busca** (Bleve, alguns índices de Prometheus) — mmap + aritmética de offsets.
- **Binary formats** (arrow, parquet readers) — mmap permite saltos sem carregar o arquivo inteiro.

**Trade-offs:**
- **Pró:** zero-copy para leitura, o kernel compartilha páginas entre processos, caching gerenciado pelo kernel.
- **Contra:** page faults no primeiro acesso (latência imprevisível — ruim em hot paths de billing), sem controle fino sobre write-back, segfaults se você derreferencia ponteiro para região não mapeada, complicação de GC (regiões mmap'd não são gerenciadas pelo GC do Go).

Em Go, acessa-se via `syscall.Mmap` (unix) / `windows.MapViewOfFile` (win). Tipicamente faz-se `unsafe.Slice` do ponteiro retornado para obter `[]byte` seguro do ponto de vista de bounds.

---

## 8. Diagrama — o pipeline de uma alocação

```
    código Go                   compilador                 runtime
    ─────────                   ──────────                 ───────

    x := &T{}                   escape analysis?
                                       │
                    ┌──────────────────┴──────────────────┐
                    ▼                                     ▼
               não escapa                            escapa / muito grande
                    │                                     │
                    ▼                                     ▼
              SP -= sizeof(T)                       runtime.mallocgc(size, type, needzero)
              zero memory                                 │
              return &localFrame                          ▼
                                                  sizeClass = class(size)
                                                          │
                                                          ▼
                                               mcache.alloc[class].next free?
                                                    │         │
                                                   sim       não
                                                    │         │
                                                    │         ▼
                                                    │    refill from mcentral
                                                    │         │   (mcentral.lock)
                                                    │         ▼
                                                    │    mcentral has span?
                                                    │         │      │
                                                    │        sim    não
                                                    │         │      │
                                                    │         │      ▼
                                                    │         │   mheap.alloc
                                                    │         │   (mheap.lock)
                                                    ▼         ▼      ▼
                                                 bump pointer in span → ptr
```

---

## Sub-experimentos

| # | Diretório | Demonstra | Status |
|---|-----------|-----------|--------|
| 01 | `01-stack-vs-heap/` | Custo de alocação stack (bump) vs heap (mallocgc); stack growth | planejado |
| 02 | [`02-escape-analysis/`](./02-escape-analysis/) | 10 padrões canônicos + leitura do `-gcflags="-m"` | **implementado** |
| 03 | [`03-memory-alignment/`](./03-memory-alignment/) | `BadLayout` vs `GoodLayout`, custo em bytes e cache | **implementado** |
| 04 | `04-pointer-mechanics/` | Value vs pointer receiver, custo da cópia, `copylocks` | planejado |
| 05 | `05-unsafe-package/` | `unsafe.Pointer`, string↔[]byte zero-copy, mmap reader | planejado |

---

## Como rodar

```bash
# Escape analysis (principal)
cd 04-memory-mastery/02-escape-analysis
go build -gcflags="-m -m" ./...        # ver decisões do compilador
go test -bench=. -benchmem -count=5    # medir custos

# Alignment
cd 04-memory-mastery/03-memory-alignment
go test -bench=. -benchmem -count=5

# Atalhos do Makefile (raiz do repo)
make bench MOD=04-memory-mastery/02-escape-analysis
make escape MOD=04-memory-mastery/02-escape-analysis
make pprof MOD=04-memory-mastery/02-escape-analysis
```

### Lendo profiles de alocação

```bash
go test -bench=BenchmarkCaseReturnPointer -memprofile=mem.prof
go tool pprof -alloc_objects mem.prof
# (pprof) top
# (pprof) list caseReturnPointer
```

Com `-alloc_objects` você vê contagem de alocações; com `-alloc_space`, bytes totais. `inuse_*` mostra o que ainda está vivo.

---

## Recursos

### Blog posts e artigos

- [Allocation efficiency in high-performance Go services](https://segment.com/blog/allocation-efficiency-in-high-performance-go-services/) — Segment
- [Go: Introduction to the Escape Analysis](https://medium.com/a-journey-with-go/go-introduction-to-the-escape-analysis-f7610174e890) — Vincent Blanchon
- [Go Scheduler, Memory Allocator, and Garbage Collector](https://blog.learngoprogramming.com/) — Inanc Gumus (série)
- [A Visual Guide to Go Memory Allocator from scratch](https://medium.com/@ankur_anand/a-visual-guide-to-golang-memory-allocator-from-ground-up-e132258453ed) — Ankur Anand
- [TCMalloc design doc](https://google.github.io/tcmalloc/design.html)

### Fontes oficiais (source do Go)

- `src/runtime/malloc.go` — `mallocgc`, fast path e slow path
- `src/runtime/mcache.go`, `src/runtime/mcentral.go`, `src/runtime/mheap.go`
- `src/runtime/sizeclasses.go` — tabela completa das classes
- `src/cmd/compile/internal/escape/` — pass de escape analysis
- `src/unsafe/unsafe.go` — os 6 padrões válidos documentados

### Papers

- *TCMalloc: Thread-Caching Malloc* — Ghemawat & Menage (Google, 2005)
- *The Slab Allocator* — Jeff Bonwick (Solaris, 1994) — antepassado conceitual

### Talks

- "Understanding Allocations: the Stack and the Heap" — Jacob Walker (GopherCon 2018)
- "High Performance Go Workshop" — Dave Cheney

---

## Perguntas para reflexão

1. Por que retornar `*T` de uma função construtora é quase sempre ok, mesmo forçando heap? (dica: benefícios de ABI vs custo de alocação para struct grande)
2. Numa API pública, quando faz mais sentido `func New() T` vs `func New() *T`? O que o escape analysis faz em cada caso ao chamar `x := New()`?
3. Se um struct tem 40 bytes e uma cache line tem 64 bytes, quantos caber em uma linha? E se for 33 bytes (classe de tamanho 48)?
4. Por que `interface{}` com valor concreto sempre aloca, mas `interface{}` com `*T` não necessariamente?
5. Qual o custo de um `sync.Pool` para objetos de 256B em fast path (hit) vs slow path (miss + alloc)?

---

## Próximo Módulo

→ [05-garbage-collector](../05-garbage-collector/) — a contraparte: quem paga a conta das alocações que fogem ao heap.
