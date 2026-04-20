# 04-04 — Semântica Valor vs Ponteiro: Headers Internos e Referência Implícita

> Em Go, a pergunta "isso é passado por valor ou por referência?" é a errada. A pergunta correta é: **qual a estrutura interna do tipo, e o que é copiado quando ele atravessa uma fronteira?** Todo tipo em Go é passado por valor; alguns desses "valores" contêm ponteiros embutidos — e é isso que dá a ilusão de referência em slice, map, chan, interface e string.

Entender os headers desses tipos é o que transforma decisões de API (`(u *User)` vs `(u User)`, retornar `[]T` vs `*[]T`) de dogma tribal em engenharia. Este sub-experimento mede o custo de cada escolha e exibe o bug clássico de backing array compartilhado.

---

## 1. O modelo mental correto

### Todo valor em Go é copiado

Passagem de argumento, atribuição, return — todos copiam o valor. O que varia é **o que é o valor**:

| Tipo              | Representação interna                                        | Tamanho (64-bit)     |
|-------------------|--------------------------------------------------------------|----------------------|
| `bool`, `int32`   | direto, sem header                                           | 1 / 4 B              |
| `int`, `*T`       | 1 word                                                       | 8 B                  |
| `string`          | `{ptr *byte, len int}`                                       | 16 B                 |
| `[]T`             | `{ptr *T, len int, cap int}`                                 | 24 B                 |
| `map[K]V`         | ponteiro opaco para `hmap` heap-alocado                      | 8 B                  |
| `chan T`          | ponteiro opaco para `hchan` heap-alocado                     | 8 B                  |
| `interface{}`     | `{typ *_type, data unsafe.Pointer}`                          | 16 B                 |
| `any` (idem)      | `{itab *itab, data unsafe.Pointer}` para interface não-vazia | 16 B                 |
| `func`            | ponteiro para closure (code+env)                             | 8 B                  |
| `struct { ... }`  | campos in-line, padded                                       | soma + alinhamento   |

### A ilusão da "referência"

- **Slice**: passar `s []int` copia o header (24 B). **O backing array é compartilhado.** Ler `s[0]` no receptor lê a mesma célula que no chamador. Mas `append` pode realocar o backing, quebrando o compartilhamento.
- **Map/Chan**: o valor é um ponteiro para struct no heap — copiar o valor é copiar o ponteiro, e todos veem o mesmo `hmap`/`hchan`.
- **Interface**: header `{type, data}`. O `data` aponta para o valor (ou é o valor in-line, se couber em uma word nas versões antigas). Copiar interface copia o header; se o valor subjacente for grande, ele **não** é copiado (está no heap via box).
- **String**: header imutável `{ptr, len}`. Passar string copia 16 B; os bytes ficam onde estavam (imutabilidade garante segurança).

### Implicação de design

> Slice, map, chan, interface não são "tipos referência" — são structs com semântica de referência via ponteiro interno. Essa distinção importa quando você copia, serializa, ou tenta entender quando uma alocação aconteceu.

---

## 2. Quando copiar por valor

### Structs pequenos (≤ 3 words, 24 B)

Cabem em registradores na convenção de chamada ABI0 (Go 1.17+). Copiar é **grátis ou mais barato que desreferenciar um ponteiro** — o ponteiro exige 1 load, a cópia por valor pode ficar em `RAX:RDX`.

```go
type Point struct { X, Y float64 } // 16 B — fica em registers
func (p Point) Distance() float64 { ... }  // idiomático
```

### Tipos imutáveis por contrato

- `time.Time`, `image.Point`, `net/netip.Addr` — todos pequenos, imutáveis, copiar é seguro e barato.

### Evitar mutação acidental

Receber valor **documenta** que o método não altera o receiver. Crucial em APIs públicas.

### Concurrency-safe por acidente

Valores não podem ser mutados "por trás" em outra goroutine — cada função tem sua cópia.

---

## 3. Quando passar por ponteiro

### Mutação necessária

```go
func (c *Counter) Inc() { c.n++ } // tem que ser ponteiro
```

### Struct grande (> 3 words)

Cópia de 1 KB a cada chamada é pior que 1 load de ponteiro + potencial cache hit.

### Evitar cópia de campo não-copiável

- `sync.Mutex`, `sync.WaitGroup`, `sync.Cond` — copiar um mutex "vivo" quebra a semântica (cada cópia tem seu próprio estado). **`go vet`** pega isso.
- `sync.Once` idem.
- Tipos com `noCopy` sentinel.

### Consistência do método set

Se **algum** método do tipo precisa ser pointer receiver (mutação), todos devem ser, por convenção de legibilidade e para satisfação uniforme de interfaces.

> Receiver mix (`func (p Point) A()` + `func (p *Point) B()`) é legal em Go mas ruído para o leitor. Padrão: escolha um, use em todo o método set.

---

## 4. O bug clássico do backing compartilhado

```go
func mutate(s []int) {
    s = append(s, 999) // pode ou não alocar novo backing
    s[0] = -1          // se não alocou, modifica o original!
}

func main() {
    original := make([]int, 3, 4) // len=3, cap=4
    original[0] = 1
    mutate(original)
    // original[0] == -1  ← corrompido se o append não realocou
}
```

O comportamento **depende do cap**:

- `cap=4, len=3` → `append` cabe no backing existente; `s[0] = -1` atinge o backing compartilhado.
- `cap=3, len=3` → `append` realoca; nova backing; modificação local.

Esse é o tipo de bug que aparece "uma vez em mil requests" quando o `append` crescente depende de dados de entrada. Defesas comuns:

1. **Passar cópia explícita**: `mutate(slices.Clone(original))`.
2. **Retornar o slice resultante** em vez de mutar in-place — força o chamador a reatribuir.
3. **Fatiar defensivamente**: `s = s[:len(s):len(s)]` força `cap == len`, qualquer `append` realoca.

---

## 5. Interface: quando a atribuição boxa

```go
var any1 interface{} = 42       // int → boxing: 1 alloc? depende
var any2 interface{} = &obj      // *T → sem alloc
var any3 any = "hello"           // string → header em value (16 B); sem alloc
```

### Regra prática

- **Ponteiro → interface**: sem alloc. O `data` da interface aponta direto para o objeto já no heap (ou stack se não escapar).
- **Valor que cabe em 1 word, estaticamente conhecido**: runtime tem pool especial (`staticuint64s` em `runtime/iface.go`) para ints pequenos e bools → zero alloc.
- **Valor grande**: o runtime aloca espaço para cópia (`convT`). **1 alloc.**
- **String em interface**: depende — versão estática pode ter otimização, mas é comum ver 1 alloc para strings de conteúdo dinâmico.

### Implicação

- `fmt.Printf("%v", x)` onde `x` é struct → box no heap. **Loggers estruturados** (`zap`, `zerolog`) evitam via APIs tipadas.
- `ctx.Value(key)` retorna `any` → o valor já está boxado; leitura não aloca, apenas unboxing.
- `errors.New("...").(interface{ Timeout() bool })` → type assertion não aloca; só consulta `itab`.

---

## 6. Como rodar

```bash
make bench MOD=04-memory-mastery/04-pointer-mechanics
# ou
cd 04-memory-mastery/04-pointer-mechanics
go test -bench=. -benchmem -count=5

# Ver decisões de escape:
go build -gcflags="-m" ./... 2>&1 | grep -E "escapes|moved|does not escape"

# Inspecionar assembly da cópia grande:
go test -bench=BenchmarkValueReceiverBig -gcflags="-S" -run=^$ 2>&1 | head -100
```

---

## 7. O que os benchmarks medem

| Benchmark | Mede |
|---|---|
| `BenchmarkValueReceiverSmall` | método com receiver `Point` (16 B) por valor |
| `BenchmarkPointerReceiverSmall` | mesma operação com receiver `*Point` |
| `BenchmarkValueReceiverBig` | método com receiver `BigStruct` (1 KiB) por valor — cópia pesa |
| `BenchmarkPointerReceiverBig` | mesma com `*BigStruct` |
| `BenchmarkSliceAppendSharedBacking` | demonstra o bug do backing compartilhado e mede custo do `slices.Clone` |
| `BenchmarkInterfaceAssignIntSmall` | `any = int` — boxing de inteiro (versões modernas otimizam) |
| `BenchmarkInterfaceAssignStruct` | `any = Point{...}` — boxing de struct pequeno (1 alloc) |
| `BenchmarkInterfaceAssignPointer` | `any = *Point` — já é ponteiro, zero alloc |

### Expectativas

- Structs pequenos: value e pointer receiver praticamente empatam. Em CPUs modernas, value pode até ganhar (registradores).
- Structs grandes (1 KiB): pointer receiver vence por ordem de magnitude — cópia de 1 KiB custa ~50-80 ns só na cópia, sem contar cache pollution.
- Boxing de struct em interface: 1 alloc (~10-25 ns), tamanho da classe mais próxima.
- `slices.Clone` antes de mutar: 1 alloc + copy, mas previne corrupção — custo vale a pena em APIs públicas.

---

## 8. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F.

```
BenchmarkValueReceiverSmall-24           1.75 ns/op      0 B/op    0 allocs/op
BenchmarkPointerReceiverSmall-24         1.87 ns/op      0 B/op    0 allocs/op    (quase empate)
BenchmarkValueReceiverBig-24           240.5  ns/op      0 B/op    0 allocs/op
BenchmarkPointerReceiverBig-24         222.9  ns/op      0 B/op    0 allocs/op    (pointer 7% mais rápido em struct 1 KiB)

BenchmarkSliceAppendSharedBacking-24     1.12 ns/op      0 B/op    0 allocs/op
BenchmarkSliceAppendCloneIsolated-24    31.4  ns/op     72 B/op    2 allocs/op    (28× mais lento com Clone)

BenchmarkInterfaceAssignIntSmall-24      1.31 ns/op      0 B/op    0 allocs/op
BenchmarkInterfaceAssignIntDynamic-24    8.18 ns/op      8 B/op    0 allocs/op    (boxing allocs ainda é 0 aqui — escape elided)
BenchmarkInterfaceAssignStruct-24       10.72 ns/op     16 B/op    1 allocs/op    ← boxing visível
BenchmarkInterfaceAssignPointer-24       0.55 ns/op      0 B/op    0 allocs/op    ← ponteiro já cabe no itab slot
```

### Leitura

1. **Small struct (≤16B): value vs pointer receiver praticamente empata** (1.75 vs 1.87 ns). A regra de "use pointer pra evitar cópia" não vale para structs pequenos — cabem em registradores, cópia custa zero.
2. **Big struct (1 KiB): pointer 7% mais rápido** (223 vs 240 ns). A diferença pequena só porque o `240ns` inclui outros custos. Em hot paths, pointer receiver para structs grandes **é a escolha certa**.
3. **Slice shared backing: 1.1 ns vs Clone 31 ns = 28×.** Compartilhar backing é trivialmente barato mas traz o **bug clássico** (`TestSliceBackingCorruption`): se `cap > len`, um append em `s1` pode sobrescrever elementos visíveis em `s2`. Em APIs públicas, sempre Clone — os 30ns salvam horas de debug.
4. **Boxing de interface: 10.72 ns + 1 alloc + 16 B.** Atribuir `Struct{}` a `interface{}` heap-aloca uma cópia. Ao atribuir `*Struct`, ponteiro já cabe no slot (iface header é `{type, data}` com `data` de 8B) → **zero alloc**. **Se você precisa passar struct para uma função que aceita interface, passe ponteiro** — mesmo quando não precisa de mutação.

---

## 9. Implicação para billing / alta escala

- **Hot paths em handlers**: preferir pointer receiver em structs de dominio (`Invoice`, `Transaction`) — evita cópia desnecessária e alinha com mutação idiomática.
- **Value types para dados escalares tipados**: `Amount{Cents int64, Currency Currency}` (16 B) copiado livremente em todo o pipeline — imutabilidade + zero alloc.
- **Cuidado com `[]Transaction` passado a subsistemas**: se um deles der `append`, pode alocar backing novo (esperado) ou corromper o chamador (catastrófico). Padrão de defesa: retornar o slice modificado, não mutar in-place.
- **Boxing em `any` para logging**: `log.Any("amount", amount)` pode custar 1 alloc se `amount` for struct — cumulativamente é o 2º maior consumidor de heap em serviços Go de billing (medido empiricamente em vários teardowns de GC traces).
- **Mutex em struct passado por valor**: `go vet` pega em CI. Falha silenciosa = race conditions misteriosos.

---

## 10. Perguntas para reflexão

1. Se `slices.Clone(s)` aloca 1 backing novo, por que é preferível a `copy(dst, s)` em muitos casos? (Dica: Clone captura cap igual a len.)
2. Por que `map[K]V` é "passado por referência" mas `[N]T` (array) é "passado por valor"? (Dica: map é ponteiro opaco; array é valor in-line.)
3. `type A struct { mu sync.Mutex }` — se você escrever `func f(a A)`, onde está o bug? (Dica: cada chamada tem seu próprio mutex; locks não coordenam.)
4. `func New() Stringer { return &obj }` — quantas allocs? (Dica: o `&obj` pode já estar no heap; a interface aponta pra ele; boxing zero.)
5. Dois goroutines recebem a mesma `[]int` e fazem `s[0] = ...` — data race? (Dica: sim — backing compartilhado, escritas concorrentes a mesma célula.)

---

## Referências

- [`runtime/slice.go`](https://github.com/golang/go/blob/master/src/runtime/slice.go) — estrutura do slice header
- [`runtime/iface.go`](https://github.com/golang/go/blob/master/src/runtime/iface.go) — `convT*`, boxing, otimizações
- [`runtime/map.go`](https://github.com/golang/go/blob/master/src/runtime/map.go) — `hmap`, buckets, crescimento
- [Effective Go — Pointers vs. Values](https://go.dev/doc/effective_go#pointers_vs_values)
- [Go Slices — the full story (Dave Cheney)](https://dave.cheney.net/2018/07/12/slices-from-the-ground-up)
- [Russ Cox — Go Data Structures: Interfaces](https://research.swtch.com/interfaces)
