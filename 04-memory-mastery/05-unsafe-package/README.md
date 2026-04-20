# 04-05 — O Pacote `unsafe`: as 6 conversões legais, zero-copy, e quando NÃO usar

> `unsafe` é a porta dos fundos do sistema de tipos. Usado certo, elimina alocações em serializadores, parsers e caminhos de crypto — multiplicando throughput por 3-10×. Usado errado, produz bugs silenciosos que só aparecem quando o GC reorganiza spans ou o compilador muda heurísticas. Este experimento cataloga os padrões **documentados como seguros** no pacote `unsafe` (stdlib), mede o ganho do zero-copy `string ↔ []byte`, e enumera critérios honestos para decidir quando vale a pena.

O arquivo [`unsafe.go` do runtime](https://github.com/golang/go/blob/master/src/unsafe/unsafe.go) é uma das fontes mais importantes deste experimento — leia-o. Todos os padrões discutidos abaixo são citações ou elaborações do que está documentado lá.

---

## 1. A API do pacote `unsafe`

### `unsafe.Pointer`

É o "void*" do Go. Quatro conversões especiais são permitidas pelo compilador:

1. `*T → unsafe.Pointer`
2. `unsafe.Pointer → *T`
3. `unsafe.Pointer → uintptr` (perde rastreamento pelo GC)
4. `uintptr → unsafe.Pointer` (só válida em certos contextos — ver "Os 6 padrões")

`unsafe.Pointer` **é rastreado pelo GC** (como se fosse um ponteiro para algo), então manter um `unsafe.Pointer` vivo mantém o objeto apontado vivo também. `uintptr`, por contraste, **é um inteiro** — o GC o ignora. Esta é a origem de toda a complexidade da documentação: guardar um endereço como `uintptr` **não preserva o objeto**; se o GC coletar, o "ponteiro" vira lixo.

### Introspecção de layout (compile-time)

- `unsafe.Sizeof(x)` — tamanho do tipo de `x`, em bytes. **Constante em tempo de compilação.**
- `unsafe.Alignof(x)` — alinhamento do tipo. Também constante.
- `unsafe.Offsetof(s.f)` — offset do campo `f` no struct `s`. Constante.

Use para verificar fixed-layout structs (ex.: serialização binária, protocolos de rede).

```go
type Header struct {
    Magic   uint32  // offset 0, align 4
    Version uint16  // offset 4, align 2
    _       uint16  // padding explícito
    Length  uint64  // offset 8, align 8
}
// assertions em tempo de compilação:
var _ = [1]struct{}{}[unsafe.Sizeof(Header{})-16]      // erro de compilação se != 16
var _ = [1]struct{}{}[unsafe.Offsetof(Header{}.Length)-8]
```

### Construção de slices e strings (Go 1.17+)

- `unsafe.Slice(ptr *T, len int) []T` — constrói um slice a partir de um ponteiro e length.
- `unsafe.SliceData(s []T) *T` — extrai o ponteiro do backing array.
- `unsafe.String(ptr *byte, len int) string` — constrói uma string.
- `unsafe.StringData(s string) *byte` — extrai o ponteiro dos bytes.

Esses **substituem `reflect.SliceHeader`/`StringHeader`** (depreciados em Go 1.20). A diferença: os novos são **tipados, seguros contra race com o compilador, e gc-aware**. Os antigos (`reflect.*Header`) usavam `uintptr` para o Data, o que é uma ratoeira: se você construir um slice manualmente via `reflect.SliceHeader{Data: uintptr(ptr), ...}`, o GC pode coletar o `ptr` enquanto você usa o slice. Com `unsafe.Slice(ptr, n)`, o `ptr` é `unsafe.Pointer` (rastreado) e a relação é preservada.

---

## 2. Os 6 padrões seguros (extraídos de `unsafe/unsafe.go`)

Cada padrão vem **textualmente** do doc comment oficial. Qualquer outro uso **pode quebrar em versões futuras**.

### Padrão 1: Conversão de `*T1` para `*T2` via `unsafe.Pointer`

```go
func bytesAsFloat64(b [8]byte) float64 {
    return *(*float64)(unsafe.Pointer(&b))
}
```

**Regra:** os dois tipos precisam ter o mesmo layout de memória (mesmo tamanho, mesmo alinhamento). Caso típico: converter `[]byte` lido de rede para um struct fixed-layout; converter `float64 ↔ uint64` para inspeção de bits.

**Caveat:** o alinhamento importa. `*(*uint32)(unsafe.Pointer(&byteSlice[1]))` pode funcionar em amd64 mas crashar em ARMv7.

### Padrão 2: Conversão de `unsafe.Pointer` para `uintptr` (sem retorno)

```go
ptr := unsafe.Pointer(&someStruct)
addr := uintptr(ptr)  // OK: só para impressão, comparação, etc.
fmt.Printf("0x%x\n", addr)
```

**Regra:** `uintptr` pode ser guardado, comparado, impresso. Mas **nunca convertido de volta** para `unsafe.Pointer` esperando que aponte para o mesmo objeto — o GC pode ter movido/coletado entre os dois pontos.

### Padrão 3: Conversão `Pointer ↔ uintptr ↔ Pointer` dentro de uma expressão única

```go
// VÁLIDO: aritmética de ponteiro dentro do MESMO objeto.
p := unsafe.Pointer(uintptr(unsafe.Pointer(&arr[0])) + 16)
```

**Regra:** a conversão de volta **precisa acontecer na mesma expressão**. O compilador trata isso especialmente: ele "sabe" que o `uintptr` é temporário e mantém o objeto vivo durante a expressão. Armazenar o `uintptr` em variável local e usar depois **quebra** esse contrato.

```go
// INVÁLIDO (o GC pode coletar &arr entre as linhas):
u := uintptr(unsafe.Pointer(&arr[0]))
// ... potencial ponto de GC ...
p := unsafe.Pointer(u + 16) // UB
```

### Padrão 4: Conversão `Pointer ← uintptr` ao chamar `syscall.Syscall`

```go
r, _, _ := syscall.Syscall(SYS_WRITE,
    uintptr(fd),
    uintptr(unsafe.Pointer(&buf[0])),
    uintptr(len(buf)))
```

**Regra:** o compilador **reconhece a signature de `syscall.Syscall` e variações** — vê que argumentos do tipo `uintptr` **originados de uma conversão direta de unsafe.Pointer** são "pinnados" durante a syscall. Se você fizer `x := uintptr(...)` antes e passar `x`, essa garantia **não existe** e você precisa de `runtime.KeepAlive`.

### Padrão 5: Conversão de `reflect.Value.Pointer()` ou `reflect.Value.UnsafePointer()`

```go
v := reflect.ValueOf(&someStruct)
p := unsafe.Pointer(v.Pointer())  // ok — o compilador trata especialmente
```

**Regra:** `reflect.Value.Pointer()` retorna `uintptr`, mas o compilador tem conhecimento de que a conversão imediata para `unsafe.Pointer` é válida. `UnsafePointer()` (Go 1.18+) é preferido — retorna diretamente `unsafe.Pointer` e elimina a ambiguidade.

### Padrão 6: Conversão do campo `Data` de `reflect.SliceHeader`/`StringHeader` ↔ `Pointer`

**⚠️ DEPRECATED desde Go 1.20.** Era o padrão canônico para hack de zero-copy `string ↔ []byte`:

```go
// FORMA ANTIGA — NÃO USE MAIS
sh := (*reflect.StringHeader)(unsafe.Pointer(&s))
b := *(*[]byte)(unsafe.Pointer(&reflect.SliceHeader{
    Data: sh.Data,  // uintptr — FRÁGIL
    Len:  sh.Len,
    Cap:  sh.Len,
}))
```

O problema: o campo `Data` é `uintptr`, não `unsafe.Pointer`. Durante os microssegundos entre construir o SliceHeader e o runtime "ver" o novo slice, o GC poderia ter coletado a string original. Raro, mas acontece em testes com `GOGC=1`.

**Substituto moderno (Go 1.20+):**

```go
// FORMA ATUAL — USE ESTA
b := unsafe.Slice(unsafe.StringData(s), len(s))   // string → []byte (READ-ONLY)
s := unsafe.String(unsafe.SliceData(b), len(b))   // []byte → string
```

---

## 3. O zero-copy `string ↔ []byte`: o padrão-estrela do `unsafe`

### Por que `string(b)` aloca

Strings em Go são **imutáveis**: `{data *byte, len int}` com a garantia de que os bytes não mudam. `[]byte` é mutável. Converter `[]byte → string` com `s := string(b)` **sempre copia** o backing — se não copiasse, mutar `b` depois violaria a imutabilidade de `s`.

Para um `[]byte` de 1 KB, o custo é `~100 ns` (alocação + memcpy). Para 1 MB, ~100 μs. Multiplique por 100 k req/s em billing = **CPU queimada em converter sem necessidade**.

### O hack zero-copy

```go
func bytesToStringUnsafe(b []byte) string {
    return unsafe.String(unsafe.SliceData(b), len(b))
}

func stringToBytesUnsafe(s string) []byte {
    return unsafe.Slice(unsafe.StringData(s), len(s))
}
```

Ambos são **zero ns, zero alocação, zero GC work**. Compartilham o backing.

### Os perigos obrigatórios

**Regra 1.** O resultado **nunca pode ser mutado** se o input original ainda será usado. Se eu faço `s := bytesToStringUnsafe(b)`, e depois escrevo em `b[0]`, o `s` **muda também** — violando a imutabilidade que todo código Go assume.

**Regra 2.** Ao contrário (`stringToBytesUnsafe`), **o resultado nunca pode ser escrito**. String literal pode estar no segmento `.rodata` (read-only); escrever causa SIGSEGV. Mesmo strings allocadas no heap são assumidas imutáveis por todo o runtime, incluindo compile-time constant folding.

**Regra 3.** Não passar o resultado para código que não conhecemos (bibliotecas terceiras, handlers de rede). Você não controla o que a outra função faz.

### Onde é justificado

1. **Serialização/deserialização de hot path** — exemplo canônico: parse de payloads JSON onde o parser precisa comparar bytes com chaves conhecidas. Em vez de `string(k) == "amount"`, usar a string view direta.
2. **Crypto/hash** — `sha256.Sum(bytesToStringUnsafe(s))` (na prática, o pacote aceita `[]byte`, então o ganho aparece quando você recebeu uma string de um campo JSON).
3. **Write-only output** — montar uma string via `[]byte` (porque `append` é mutável), e retornar a string final via `unsafe.String` sem cópia. Exatamente o que `strings.Builder.String()` faz internamente desde Go 1.10.
4. **Network protocol parsers** — parsers de protocolos binários (HTTP/2, gRPC, Protocol Buffers) usam extensivamente para evitar cópia dos buffers de rede.

### Onde NÃO é justificado

- **Fora de hot paths.** Se você aloca 1 vez por request em caminho quente, pode valer. Se aloca 1 vez por startup, **não toque**.
- **Para "código parecer mais limpo"** — o custo em dívida técnica é enorme. Todo leitor do código precisa parar e pensar.
- **Sem medição.** Regra de ouro: `pprof` mostrou a conversão no top 10? Então considere. Caso contrário, não.

---

## 4. `runtime.KeepAlive` — o seguro do ponteiro opaco

Cenário: você converte `*T` para `uintptr` (ex.: para passar a um sistema externo via FFI) e o GC coleta `*T` antes de você terminar de usar.

```go
// PROBLEMA:
p := &myStruct{}
addr := uintptr(unsafe.Pointer(p))
// (o compilador pode decidir que `p` está morto aqui)
callCCodeWithAddress(addr)  // mas C ainda vai ler *p!
// ... se o GC rodou, myStruct foi coletado ...

// SOLUÇÃO:
p := &myStruct{}
addr := uintptr(unsafe.Pointer(p))
callCCodeWithAddress(addr)
runtime.KeepAlive(p)  // garante que p está vivo até este ponto
```

`runtime.KeepAlive(x)` não gera código, **exceto uma diretiva ao compilador** de que `x` deve ser considerado usado até esta linha. A anti-otimização mais precisa que Go oferece.

---

## 5. Pragmas relacionadas

- **`//go:nosplit`** — função não pode crescer a stack. Usado em runtime internals (signal handlers, GC, scheduler core). Não use em código de aplicação — se você achar que precisa, provavelmente está errado.
- **`//go:noescape`** — informa ao escape analysis que nenhum dos parâmetros escapa. Usado em assembly/cgo stubs. Perigoso: se mentir, você obtém UB silencioso.
- **`//go:linkname`** — aponta o nome local para um símbolo externo (bypass do export). Proibido em código novo sem uma boa razão; o Go 1.23 restringiu significativamente.
- **`//go:uintptrescapes`** — marca uintptr parâmetros como "escapam como ponteiros". Usado por `syscall.Syscall` internamente.

---

## 6. O experimento

O benchmark [`unsafe_test.go`](./unsafe_test.go) tem quatro pares stack-vs-unsafe e duas asserções de layout.

### Conversões `[]byte ↔ string`

Tanto a versão safe (`string(b)`, `[]byte(s)`) quanto a unsafe (`unsafe.String`, `unsafe.Slice`) rodam sobre o mesmo dado (4 KB para dar volume ao memcpy). O delta esperado:

- **Safe**: tempo proporcional ao tamanho (memcpy) + alloc + GC future work.
- **Unsafe**: **zero ns, zero alloc** — é uma construção de header em 2 instruções.

Expectativa em 4 KB:
- `BenchmarkBytesToStringSafe`:   ~50-150 ns/op, 4 K B/op, 1 allocs/op
- `BenchmarkBytesToStringUnsafe`: ~0-2 ns/op, 0 B/op, 0 allocs/op

### `TestSizeofAlignof`

Assertions clássicas do layout:

```go
unsafe.Sizeof(int(0))      == 8 on amd64
unsafe.Sizeof("")          == 16  // {ptr, len}
unsafe.Sizeof([]byte(nil)) == 24  // {ptr, len, cap}
unsafe.Sizeof(any(nil))    == 16  // {typeptr, dataptr}
```

Valioso para ter um número na cabeça quando raciocinar sobre cópia de structs.

---

## Como rodar

```bash
make bench MOD=04-memory-mastery/05-unsafe-package

# Ou manualmente:
cd 04-memory-mastery/05-unsafe-package
go test -bench=. -benchmem -count=5
go test -run=TestSizeofAlignof -v

# `unsafe` passa pelo vet normalmente, mas há checks adicionais:
go vet -unsafeptr ./...  # verifica conversões uintptr ↔ Pointer suspeitas
```

---

## Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkBytesToStringSafe-24       507.8 ns/op    4096 B/op    1 allocs/op
BenchmarkBytesToStringUnsafe-24       0.77 ns/op      0 B/op    0 allocs/op    ← 660× mais rápido
BenchmarkStringToBytesSafe-24       511.4 ns/op    4096 B/op    1 allocs/op
BenchmarkStringToBytesUnsafe-24       0.80 ns/op      0 B/op    0 allocs/op    ← 640× mais rápido
```

### Leitura

1. **Conversão safe = ~510 ns, unsafe = ~0.8 ns. Relação: ~640×.** O custo da versão safe é dominado por `mallocgc` (alocar 4 KiB no heap) + `memmove` (copiar 4 KiB). A unsafe é uma reinterpretação do pointer existente — zero memória nova, zero cópia, zero trabalho futuro de GC.
2. **O ganho absoluto escala com o tamanho do dado.** 4 KB → ~500 ns salvos; 1 MB → ~100 μs salvos; 4 bytes → ~20 ns salvos (dominado pelo fast path do alocador, não pelo memcpy).
3. **Mas o ganho real é o que `ReportAllocs` revela: 1 alloc vs 0.** Cada alocação vira futuro trabalho de GC. Um parser de JSON/protobuf processando 100 k req/s com string↔bytes em hot path = 100 k allocs/s de buffers. Após 1s, o heap cresce 100k × tamanho médio — e o GC tem 100 k objetos novos para escanear.
4. **Por isso o ecossistema Go usa unsafe em parsers de produção:** `simdjson-go`, `fastjson`, `protobuf` gerado, `fasthttp`. Não é por "ser cool"; é porque **zero-copy não-safe é o que torna 2-4 GB/s de throughput de parsing possível** em uma linguagem garbage-collected.

### Aviso final

O ganho é real e impressionante, mas o risco também é. A regra absoluta: **só use unsafe quando (a) você mediu com pprof e o custo safe é material, (b) você garante por construção que a mutabilidade não vaza**. Se alguma de (a)/(b) falha, o ganho vira bug memorável.

---

## Perguntas para reflexão

1. Por que o compilador aceita `uintptr(unsafe.Pointer(&x))` na lista de argumentos de `syscall.Syscall` mas não numa variável intermediária? (dica: `//go:uintptrescapes`)
2. Um programa que faz `s := unsafe.String(unsafe.SliceData(b), len(b))` e depois faz `b[0] = 'x'` — qual é o efeito observável? É UB, bug silencioso, ou crash? (dica: corrompe s, não crasha)
3. Se `b` vem de `bytes.Buffer.Bytes()`, `unsafe.String(unsafe.SliceData(b), len(b))` é seguro? E se `b` vem de `bufio.Reader.Peek(n)`? (dica: o dono do buffer pode mutá-lo depois)
4. Por que `reflect.SliceHeader` foi depreciado em favor de `unsafe.Slice`? Quais eram os bugs concretos? (dica: `Data uintptr` não preserva objeto)
5. Qual o risco de usar `unsafe.Pointer` para acessar campos privados de um tipo de outro pacote? Como o Go desencoraja isso? (dica: offsets podem mudar entre versões sem aviso)
6. Em billing com cripto intensa (HMAC, AES), quando o ganho de `unsafe.String`/`unsafe.Slice` vira custo de auditoria maior que o benefício de perf? (dica: código de crypto é audit-heavy; o risco ali é muito maior)
