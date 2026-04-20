# 07-06 — `sync.Pool`: mecânica e uso disciplinado

> `sync.Pool` é uma das primitivas mais mal-entendidas de Go. Quando aplicada corretamente, tira 90% das alocações de parsing/encoding de cima do GC. Quando aplicada mal, retém memória indefinidamente, esconde bugs de estado compartilhado ou simplesmente adiciona overhead sem benefício.

Este sub-experimento dissecca:

1. A implementação interna (per-P local pools, victim cache, interação com GC).
2. Os dois usos canônicos — `*bytes.Buffer` e `[]byte` reusáveis em hot path.
3. Os dois anti-padrões — pooling de slices com tamanho muito variável e pooling de objetos stateful sem `Reset`.
4. Por que medir com `b.RunParallel` é essencial: a vantagem do pool emerge sob concorrência.

---

## 1. Anatomia do `sync.Pool`

Da [`sync/pool.go`](https://github.com/golang/go/blob/master/src/sync/pool.go):

```go
type Pool struct {
    noCopy noCopy

    local     unsafe.Pointer // array [GOMAXPROCS]poolLocal
    localSize uintptr        // tamanho do array

    victim     unsafe.Pointer // local do GC anterior (victim cache)
    victimSize uintptr

    New func() any
}

type poolLocal struct {
    poolLocalInternal
    pad [128 - unsafe.Sizeof(poolLocalInternal{})%128]byte // alinha em cache line
}

type poolLocalInternal struct {
    private any          // usado apenas pelo P-dono (lock-free)
    shared  poolChain    // acessível por outros Ps via steal (com lock)
}
```

### Per-P local

O pool não é uma lista única global — é um **array de pools**, um por P (`GOMAXPROCS`). Cada P acessa seu próprio `poolLocal`:

- `private`: usado **apenas** pelo P dono, sem lock. Primeiro slot consultado em `Get`.
- `shared`: uma lista lock-free (chain de blocos) que outros Ps podem roubar em caso de esvaziamento local.

O padding de 128 bytes evita **false sharing** entre `poolLocal`s de Ps vizinhos — dois cores escrevendo em cache lines adjacentes geram tráfego MESI espúrio.

### Get / Put — fast path

```
Get() → tenta P-local private (sem lock, ~2 ns)
     → se vazio, tenta P-local shared (pop)
     → se vazio, tenta steal do shared de outros Ps
     → se tudo vazio e victim cache vazio, chama New()
     → se vazio e New = nil, retorna nil

Put(x) → tenta P-local private
     → se ocupado, enfileira em shared
```

O custo de `Get`/`Put` no caminho ideal (tudo local) é **~5-15 ns**. Pior caso (steal de outro P): ~30-50 ns. Ainda assim: uma alocação custaria 20-50 ns + pressão no GC, então o pool quase sempre vence.

### Victim cache — interação com GC

Toda vez que o GC roda (comumente a cada 20-100 ms sob carga), o runtime faz:

```
victim = local         // snapshot do estado atual
local  = fresh empty   // começa limpo
```

Objetos no `local` no momento do GC passam para `victim`. No próximo GC, o `victim` é **descartado** — seus objetos morrem se não foram reutilizados.

**Efeito prático:** um objeto não reaproveitado por ~2 GCs (~40-200 ms) é coletado. O pool **não** retém indefinidamente. Isso é a coisa mais importante a entender do pool — explica por que o pool não "vaza" mas também por que em cargas pulsadas ele não é tão quente (entre picos, tudo é evicted).

---

## 2. Usos canônicos

### `*bytes.Buffer` para encoding/serialização

O padrão em hot paths de rede:

```go
var bufPool = sync.Pool{
    New: func() any { return new(bytes.Buffer) },
}

func renderResponse(w io.Writer, data Response) error {
    buf := bufPool.Get().(*bytes.Buffer)
    defer bufPool.Put(buf)
    buf.Reset()  // CRÍTICO: Reset antes de reutilizar

    if err := json.NewEncoder(buf).Encode(data); err != nil {
        return err
    }
    _, err := w.Write(buf.Bytes())
    return err
}
```

**Por que ajuda em produção:** Um encoder JSON típico aloca buffers crescidos geometricamente. Sem pool: cada request gera 3-5 allocs intermediários. Com pool: 0 allocs amortizado após warmup.

### `[]byte` para parsing / scratch

```go
var bytePool = sync.Pool{
    New: func() any {
        b := make([]byte, 0, 4096)
        return &b  // guarda *[]byte, não []byte — senão a fatia é copiada em Get/Put
    },
}

func parseInto(raw []byte) (Result, error) {
    bufPtr := bytePool.Get().(*[]byte)
    defer bytePool.Put(bufPtr)
    *bufPtr = (*bufPtr)[:0]

    // usa *bufPtr como scratch
    ...
}
```

**A sutileza do `*[]byte` vs `[]byte`:** `sync.Pool` guarda `any`. Se você puser `[]byte` diretamente, o escape analyzer "boxifica" a fatia (header header `ptr, len, cap` vai para interface), o que pode causar alloc extra. Guardando `*[]byte`, passa só um ponteiro. Em benchmarks é comum ver 15-30% de diferença.

---

## 3. Anti-padrões

### Anti-padrão 1: pool de slices de tamanho muito variável

```go
// RUIM: pool de []byte mas com tamanhos de 100 B a 10 MB
var bufPool = sync.Pool{ New: func() any { return make([]byte, 0) } }

func processLarge(n int) {
    buf := bufPool.Get().([]byte)[:0]
    buf = append(buf, bytes.Repeat([]byte("x"), n)...)
    bufPool.Put(buf)
}
```

Problema: quem chama `processLarge(10_000_000)` bota um buffer de 10 MB no pool. Próximo `Get` devolve esse mesmo buffer — e o caller com `n=100` fica com 10 MB de memória alocada para escrever 100 bytes.

**Fix:** pool **por tamanho** (buckets) — `bufPool512`, `bufPool4096`, `bufPool64k`. Ou, se o range é muito amplo, **não use pool** e deixe o GC tratar.

### Anti-padrão 2: pool de objetos stateful sem `Reset`

```go
type Parser struct { buf []byte; state int; err error }

var parserPool = sync.Pool{ New: func() any { return new(Parser) } }

func parse(data []byte) {
    p := parserPool.Get().(*Parser)
    defer parserPool.Put(p)
    // ESQUECEU de zerar p.state e p.err — herda do último uso
    p.buf = data
    ...
}
```

Bug clássico: o `Parser` vem do pool com `err` do último request. Você checa `if p.err != nil` e retorna um erro que é de outro request. Vazamento semântico.

**Fix:** método `Reset()` no tipo, chamado imediatamente após o `Get`:

```go
p := parserPool.Get().(*Parser)
p.Reset()
defer func() { parserPool.Put(p) }()
```

### Anti-padrão 3: pool para alocações triviais

Pool de `*int`, `*Point{X, Y}` (16 B) etc. não vale a pena. O custo de `Get`+`Put` (~10 ns) é comparável à alocação em si (~20 ns). Para valores pequenos, **deixe o GC trabalhar**.

### Anti-padrão 4: retenção de `Put` de tipos com ponteiros para memória externa

```go
type Frame struct { Data []byte }  // Data aponta para buffer GRANDE
framePool.Put(frame) // frame.Data ainda aponta para o buffer antigo
                      // GC não libera até o frame ser evicted do pool
```

Antes de `Put`, zere ponteiros que seguram outros objetos:

```go
frame.Data = nil
framePool.Put(frame)
```

---

## 4. Os benchmarks desta pasta

### Por que `b.RunParallel`

`sync.Pool` é **projetado** para concorrência. Rodar single-threaded subestima o ganho porque:

1. O contention em `mallocgc` sem pool só aparece sob carga.
2. A arquitetura per-P do pool se aproveita com múltiplos Ps ativos.
3. O padrão real de uso é em handlers HTTP simultâneos, não loops sequenciais.

```go
func BenchmarkBufferWithPool(b *testing.B) {
    var pool = sync.Pool{ New: func() any { return new(bytes.Buffer) } }
    b.ReportAllocs()
    b.RunParallel(func(pb *testing.PB) {
        for pb.Next() {
            buf := pool.Get().(*bytes.Buffer)
            buf.Reset()
            buf.WriteString("hello")
            for i := 0; i < 20; i++ { buf.WriteString(" world") }
            pool.Put(buf)
        }
    })
}
```

`b.RunParallel` cria `GOMAXPROCS` goroutines; cada uma pega iterações via `pb.Next()` até encher o orçamento do bench. Simula handlers HTTP.

---

## 5. Como rodar

```bash
cd 07-performance-engineering/06-object-pooling-sync-pool

# Todos, parallel, com alloc report
go test -bench=. -benchmem -count=10 -benchtime=3s

# Ver o efeito variando GOMAXPROCS
go test -bench=. -benchmem -cpu=1,2,4,8

# Ver CPU profile — onde o tempo vai?
go test -bench=BenchmarkBufferWithoutPool -cpuprofile=cpu.prof
go tool pprof cpu.prof
(pprof) top
# esperado: runtime.mallocgc alto
```

---

## 6. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads em `b.RunParallel`).

```
BenchmarkBufferWithPool-24          12.2 ns/op       0 B/op    0 allocs/op   ← 6.6× mais rápido
BenchmarkBufferWithoutPool-24       80.7 ns/op     192 B/op    2 allocs/op

BenchmarkByteSliceWithPool-24       82.8 ns/op       0 B/op    0 allocs/op   ← Pool MAIS LENTO! (ver nota)
BenchmarkByteSliceWithoutPool-24    35.3 ns/op       0 B/op    0 allocs/op
```

### Leitura

1. **`bytes.Buffer` com pool = 6.6× mais rápido.** Caso-livro: Buffer "novo" (`new(bytes.Buffer)`) aloca o struct + eventualmente o buffer interno (2 allocs, 192 B). Pool devolve um buffer com capacity pré-crescido, pronto para reuso. Zero allocs no steady state.

2. **`[]byte` com pool = 2.3× MAIS LENTO.** Este é o anti-padrão didático. Por quê?
   - **A versão sem pool já tem 0 allocs** porque o `[]byte` não escapa — o compilador Go promove para stack (ou inline) e nunca toca o heap.
   - **A versão com pool paga o overhead de `Get`/`Put`** (~50 ns) sem ganho de alloc evitada, pois **não havia alloc para evitar**.
   - A lição: `sync.Pool` só compensa quando (a) **realmente aloca no heap** (ver com `-gcflags="-m"`) E (b) o objeto é **caro para criar ou grande**.

3. **Sob `b.RunParallel` (24 threads):** o Pool preserva performance porque tem estrutura per-P. Uma versão ingênua com `sync.Mutex` envolvendo uma slice de Buffers teria contenção catastrófica aqui.

**Moral pragmática:**

- **Antes de adicionar sync.Pool:** rode `go test -bench -benchmem` e verifique que sem pool já há `alloc/op > 0`.
- **Se já é 0 allocs, pool é pessimização.** Stack alloc é mais barato que Get/Put.
- **Pool brilha em:** bytes.Buffer (struct grande), hash.Hash (estado interno), parsers com buffers internos.

### Observação sobre o victim cache

Se você aumentar `-benchtime` para 30s+, pode ver **flutuação** nos números: entre GCs, o pool está quente; imediatamente após GC, a primeira geração de `Get`s cai no `New()` porque o victim foi descartado. Em benches curtos isso não aparece; em produção, benchmarks com carga pulsada revelam o comportamento real.

---

## 7. Perguntas para reflexão

1. Por que `poolLocal` tem padding de 128 bytes? (Dica: MESI + cache line size em x86 é 64; 128 é defensivo para prefetching.)
2. Você tem um pool com `New: func() any { return make([]byte, 0, 4096) }`. Um `Get` depois de 10 segundos sem uso devolve um novo buffer de `4096` ou o último que você devolveu? (Dica: GC e victim cache.)
3. `sync.Pool` não tem `Len()`. Por quê? (Dica: o tamanho depende do P e do GC state; expor daria números úteis apenas para debug.)
4. Um teste de load profile em produção mostra `sync.(*Pool).Get` no topo do CPU profile. O que isso sugere? (Dica: ou o pool é efetivo, ou o `New` está sendo caro.)
5. Você tem um pool de `*strings.Builder`. O pool ajuda? (Dica: `strings.Builder.Reset()` descarta o backing array, diferente de `bytes.Buffer`. O pool segura o `Builder` mas não o buffer interno.)

---

## 8. Referências

- `sync/pool.go` — implementação completa (~450 linhas; leia).
- [go.dev/blog/go15-pool](https://go.dev/blog/go15) — anúncio inicial (histórico).
- Dmitry Vyukov, *sync.Pool design* — rationale da arquitetura per-P.
- CloudFlare blog, *Go's sync.Pool*: case study de uso em proxy HTTP.
- `fasthttp` source — exemplo de pool intensivo em proxy de alta vazão.
