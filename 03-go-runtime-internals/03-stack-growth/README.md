# 03-03 — Stack Growth: `morestack`, `copystack`, `shrinkstack` e o limite de 1 GB

> A stack da goroutine é um dos dois pilares do "goroutines são baratas" (o outro é o scheduler M:N). Sem ela, cada goroutine custaria megabytes — e o modelo inteiro ruiria. Este experimento mede o mecanismo: a stack nasce com 2 KiB, dobra sob demanda via `morestack`/`copystack`, encolhe no GC se usada abaixo de 25% da capacidade, e aborta o processo ao cruzar 1 GiB.

A gold standard para este fluxo são três arquivos do runtime:

- [`runtime/stack.go`](https://github.com/golang/go/blob/master/src/runtime/stack.go) — `newstack`, `copystack`, `shrinkstack`
- [`runtime/asm_amd64.s`](https://github.com/golang/go/blob/master/src/runtime/asm_amd64.s) — entrada assembly de `morestack`/`morestack_noctxt`
- [`cmd/compile/internal/ssagen/ssa.go`](https://github.com/golang/go/blob/master/src/cmd/compile/internal/ssagen/ssa.go) — emissão do prólogo com check de `stackguard0`

O sub-experimento 01 já tocou o tema por cima (recursão de até 100k frames). Aqui a intenção é **isolar** o mecanismo: cada benchmark é feito para responder a uma pergunta específica sobre o crescimento, o encolhimento e o limite duro.

---

## 1. Por que a stack não pode ser fixa como em C/Java

Uma kernel thread Linux/Windows nasce com stack **contígua e de tamanho fixo** — por padrão 8 MiB em glibc/Linux (`ulimit -s`), 1 MiB em Windows. O kernel reserva o espaço virtual, mapeia lazy via page faults, e coloca uma **guard page** no topo para detectar overflow. Crescer seria inviável do ponto de vista do SO por três motivos:

1. **Endereço contíguo imutável.** Se o processo precisasse de mais stack, teria que copiar os frames para um novo endereço — mas o kernel **não sabe onde estão ponteiros internos** nos frames (o layout é privado do compilador). Atualizar ponteiros exigiria metadados que o kernel não tem.
2. **Uma thread por conexão não escala.** 1 M conexões × 8 MiB = 8 TiB de endereço virtual só em stacks. Endereço virtual é barato, mas o *working set* das guard pages ainda consome TLB.
3. **Context switches via kernel.** Cada troca de thread atravessa a barreira user/kernel (~1-5 μs) e polui TLB + cache L1. Milhões de trocas por segundo é inviável.

Go resolve os três pontos transferindo responsabilidade ao runtime: stack **pequena e crescível**, context switch **cooperativo em userspace** (`gopark`/`goready`), e multiplexação M:N sobre um pool de threads reais. Para conseguir crescer a stack, o compilador mantém **stack maps** por PC — um bitmap por frame indicando quais slots são ponteiros. O runtime usa esses mapas em `copystack` para relocar ponteiros que apontam de um frame para outro frame na stack antiga.

---

## 2. O mecanismo em detalhe

### 2.1 Prólogo da função

Em toda função **não-folha** (e não marcada `//go:nosplit`), o compilador emite um cabeçalho que verifica o *stack guard*. Em amd64, pseudo-assembly:

```asm
TEXT ·f(SB), ABIInternal, $framesize-0
    CMPQ  SP, 16(R14)       // R14 = g atual; offset 16 = g.stackguard0
    JLS   runtime·morestack_noctxt(SB)
    // ... corpo da função ...
    RET
```

`g.stackguard0` é normalmente `stack.lo + _StackGuard` (cerca de 928 bytes acima do bottom da stack). Se o SP cair abaixo dessa linha, entra em `morestack_noctxt`. **A mesma verificação também detecta preempção**: o sysmon seta `g.stackguard0 = stackPreempt` (`0xfffffffffffffade`), uma sentinela maior que qualquer SP possível, forçando a queda em `morestack` mesmo sem overflow real.

Para funções pequenas (`framesize < _StackSmall = 128`) o check é simplificado (`SP > g.stackguard0` basta). Para frames grandes (`> _StackBig = 4096`) o check é ajustado para detectar que `SP - framesize < stackguard`. Detalhes em `cmd/internal/obj/x86/obj6.go:stacksplit`.

### 2.2 `newstack` — o coração do crescimento

`morestack` (assembly) salva o contexto e chama `runtime.newstack`. Versão abreviada:

```go
func newstack() {
    gp := getg().m.curg

    // Preempção detectada (stackguard0 == stackPreempt)?
    if gp.preempt {
        gopreempt_m(gp)  // yield — não cresce a stack
        return
    }

    // Calcula novo tamanho: dobra o atual.
    oldsize := gp.stack.hi - gp.stack.lo
    newsize := oldsize * 2

    if newsize > maxstacksize {  // 1 GB default
        print("runtime: goroutine stack exceeds ", maxstacksize, "-byte limit\n")
        throw("stack overflow")
    }

    // Aloca a nova stack e copia.
    casgstatus(gp, _Grunning, _Gcopystack)
    copystack(gp, newsize)
    casgstatus(gp, _Gcopystack, _Grunning)

    // Retoma a goroutine no mesmo PC.
    gogo(&gp.sched)
}
```

### 2.3 `copystack` — a relocação

O passo crítico. Aloca a nova stack (via `stackalloc`, que usa caches por classe de tamanho para stacks ≤ 32 KiB), copia bytes e **ajusta todos os ponteiros que apontavam para a stack antiga**:

```go
func copystack(gp *g, newsize uintptr) {
    old := gp.stack
    newStack := stackalloc(uint32(newsize))

    // Offset entre as duas stacks — para corrigir ponteiros absolutos.
    adjinfo := adjustinfo{
        old:   old,
        delta: newStack.hi - old.hi,
    }

    // 1) Ajusta ponteiros em frames usando stack maps do compilador.
    gentraceback(gp.sched.pc, gp.sched.sp, 0, gp, 0, nil, 0x7fffffff,
                 adjustframe, &adjinfo, 0)

    // 2) Ajusta ponteiros em registradores salvos em gp.sched.
    adjustctxt(gp, &adjinfo)

    // 3) Ajusta defers, panics, sudogs que apontem para a stack antiga.
    adjustdefers(gp, &adjinfo)
    adjustpanics(gp, &adjinfo)
    adjustsudogs(gp, &adjinfo)

    // 4) Copia os bytes.
    memmove(unsafe.Pointer(newStack.hi-used), unsafe.Pointer(old.hi-used), used)

    // 5) Troca os pointers na struct g e libera a antiga.
    gp.stack = newStack
    gp.stackguard0 = newStack.lo + _StackGuard
    stackfree(old)
}
```

A função `adjustframe` recebe o PC de cada frame e consulta o **stack map** daquela PC — gerado pelo compilador, armazenado em `_func.funcdata[_FUNCDATA_LocalsPointerMaps]` — para saber quais slots do frame são ponteiros. Apenas esses slots são ajustados por `adjinfo.delta`. Valores que **parecem** ponteiros mas são `uintptr` (ex.: bits de flags, handles) **não** são ajustados — por isso `uintptr` não é GC-safe e não sobrevive a `copystack`.

### 2.4 Amortização: por que dobrar

Suponha uma goroutine que atinge stack de 1 MiB (2²⁰). A sequência de crescimentos:

```
2 KB → 4 KB → 8 KB → 16 KB → 32 KB → 64 KB → 128 KB → 256 KB → 512 KB → 1 MB
```

Apenas **9 chamadas de `copystack`** no total. O custo acumulado de cópia é `2 + 4 + 8 + ... + 1024 KB ≈ 2 × 1024 KB = 2 MB copiados` (soma de progressão geométrica de razão 2). Dividindo pelo número de frames que levaram a essa stack (milhares), o custo **por chamada de função** fica em nanossegundos — dominado pelo check de prólogo, não pela cópia.

Se em vez de dobrar o runtime aumentasse em 2 KiB de cada vez, teriam sido **512 chamadas de `copystack`** e **~262 MB copiados no total** — dois ordens de magnitude piores. Mesma lógica por trás de `slice growth` (Go 1.17+: 2× para slices pequenos, 1.25× após 256 B).

### 2.5 `shrinkstack` — o encolhimento

Ao final de cada ciclo de GC (mark termination), o runtime varre as stacks de goroutines em `_Gwaiting` e verifica:

```go
if gp.stack.hi - gp.stack.lo > _FixedStack &&   // > 2 KB
   used < (gp.stack.hi - gp.stack.lo) / 4 {     // usando menos de 25%
    shrinkstack(gp)  // copia para stack metade do tamanho
}
```

Motivação: uma goroutine que recursou fundo e voltou continuaria mantendo MB de stack ociosa indefinidamente. O encolhimento devolve essa memória ao pool de stacks.

**Observações importantes:**

- **Não há encolhimento fora do GC.** Uma goroutine em loop tight que não chega nunca num safe point do GC mantém a stack grande.
- **Encolher também usa `copystack`** — mesmo custo por byte copiado, mesma atualização de ponteiros.
- **Só goroutines parkeadas** encolhem (não as em `_Grunning`/`_Gsyscall`) — a cópia exige a goroutine parada em ponto seguro.

### 2.6 O limite duro: 1 GB

`maxstacksize` default: **1 GiB**. Pode ser ajustado com `debug.SetMaxStack(bytes)` em runtime, antes de recursar. O sintoma ao cruzar:

```
runtime: goroutine stack exceeds 1000000000-byte limit
runtime: sp=0xc0408006d8 stack=[0xc040000000, 0xc080000000]
fatal error: stack overflow

goroutine 1 [running]:
runtime.throw(...)
        /usr/local/go/src/runtime/panic.go:...
runtime.newstack()
        /usr/local/go/src/runtime/stack.go:1085 +0x5dc
```

Recursão infinita é o caso típico. Em billing, onde esperaríamos ver isso em produção? Exemplos reais:

- Parsing de JSON/XML profundamente aninhado vindo de cliente hostil (DoS via entrada aninhada).
- Evaluators de expressões recursivos (fórmulas de preço, templates) sem limite de profundidade.
- Cadeias de callback em código mal estruturado (handler que re-dispara handler).

Mitigação: limitar a profundidade no nível do parser/evaluator, ou usar `debug.SetMaxStack(64 << 20)` num `init()` para transformar o crash em um limite menor e mais previsível que detona antes.

---

## 3. O experimento

### `BenchmarkShallowCall` — baseline

Recursão de profundidade **10**. Nenhum crescimento — a stack inicial (2 KiB) comporta. Serve como referência de "custo puro de prólogo de função sem `morestack` envolvido".

### `BenchmarkDeepCall1K/10K/100K/1M` — observando o crescimento

Cada benchmark roda uma recursão de profundidade `N` dentro de uma **goroutine dedicada** (crítico — a goroutine principal do teste já pode ter stack grande por benchmarks anteriores). A goroutine nasce com 2 KiB, dispara `morestack` múltiplas vezes até atingir a stack necessária.

Com `N = 1M` e assumindo ~48 B/frame (conservador em amd64 com `//go:noinline`), a stack cresce até aproximadamente **48 MiB**. Número de `copystack`s: `log₂(48M/2K) ≈ 15`. Custo acumulado de cópia: `~96 MiB`. Dividido por 1 M frames = **~96 B/frame de overhead de growth** — o que devemos ver no resultado como uma modesta degradação linear, não amortização perfeita.

**O teste confirma amortização** comparando `ns/op / depth` entre as faixas:

| Depth | Crescimentos | ns/op esperado | ns/frame |
|---|---|---|---|
| 1 k | 4-5 | — | ~30 |
| 10 k | 7-8 | — | ~30 |
| 100 k | 11 | — | ~40 |
| 1 M | 15 | — | ~50-80 |

Se a curva fosse linear em `copystack` (O(N)), `ns/frame` explodiria com a profundidade. Observando que permanece na mesma ordem, comprovamos empiricamente a amortização O(1).

### `TestMaxStack` — o crash deliberado (opcional, destrutivo)

Recursa até o runtime abortar com `goroutine stack exceeds 1000000000-byte limit`. **O processo morre** — é um `throw`, não um panic recuperável. O teste usa `t.Skip` por padrão para não quebrar CI. Para rodar manualmente:

```bash
go test -run=TestMaxStack -count=1 -timeout=60s -v
# Saída esperada: o binário de teste crasha com mensagem explícita.
# O "FAIL" reportado é exatamente isso — o teste "teve sucesso" em crashar.
```

**Trade-off deste teste.** Alternativas consideradas:

1. **Incluí-lo com `t.Skip` por padrão** (escolha atual). Didático — mostra como chamar, a mensagem esperada fica visível no comentário. Não polui CI automatizado.
2. **Omitir e documentar como experimento manual** — mais seguro, mas menos tangível.
3. **Usar `debug.SetMaxStack(1 << 20)` para transformar em limite menor (1 MB)** — crasharia mais rápido e seria seguro. Descartado porque o valor educativo é ver **o limite real de 1 GB** na mensagem de erro, não uma redução artificial.

A escolha 1 vence porque preserva o objetivo didático sem custo em CI. Basta ler o comentário e executar com `-run=TestMaxStack -count=1` explicitamente.

---

## Como rodar

```bash
make bench MOD=03-go-runtime-internals/03-stack-growth

# Ou:
cd 03-go-runtime-internals/03-stack-growth
go test -bench=. -benchmem -count=5

# Para ver o prólogo gerado:
go test -gcflags="-S" -run=NONE ./... 2>&1 | grep -A5 "recur STEXT"

# Para o experimento destrutivo:
go test -run=TestMaxStack -count=1 -timeout=60s -v
# (espera crash do processo com mensagem "stack exceeds 1GB")
```

---

## Resultados medidos

Ambiente: devcontainer Linux (WSL2 kernel 6.6) · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkShallowCall-24           286.7 ns/op                    (baseline c/ spawn de goroutine)
BenchmarkDeepCall/1000-24          34.9 µs/op       34.9 ns/frame
BenchmarkDeepCall/10000-24        241.8 µs/op       24.2 ns/frame
BenchmarkDeepCall/100000-24       4.29 ms/op        42.9 ns/frame
BenchmarkDeepCall/1000000-24     39.49 ms/op        39.5 ns/frame
```

### Leitura

1. **Amortização confirmada empiricamente.** 24-43 ns/frame através de 3 ordens de magnitude (1K → 1M frames). Se `copystack` fosse O(N) não-amortizado por chamada, 1M frames rodaria em ~1s, não 40 ms — **25× mais rápido que pior caso** porque o número de crescimentos é O(log₂ N), não O(N).
2. **Shallow call = 287 ns/op** inclui o spawn de goroutine (medido isoladamente no módulo `01-goroutines-internals` em 292 ns). O custo da chamada pura é **menos de 1 ns/frame**. Em C com `pthread_mutex_lock` sem contenção, cada lock custa ~20-25 ns — uma chamada Go é **20× mais barata**.
3. **Spawn per-op** (ver código): cada iteração spawna uma goroutine nova para **garantir stack inicial de 2 KiB**. Sem isso, a segunda iteração herdaria uma stack grande já crescida pela primeira, e o benchmark mediria só o custo de recursão pura — perderia o efeito de `morestack`.
4. **Por que 1K é mais lento (34.9 ns/frame) que 10K (24.2 ns/frame)?** Porque a goroutine spawnada uma vez por iteração tem custo fixo ~5-10 μs amortizado pelo número de frames — com mais frames, o custo dilui. Em 10K o ratio já é bom; 100K sobe um pouco (42.9 ns/frame) porque mais `morestack` acontecem no intervalo 16 KiB → 1 MiB.

### Leitura

1. **`BenchmarkShallowCall`** isola o custo puro de prólogo + retorno (sem `morestack`). Valor esperado: alguns ns por chamada — o que vence `pthread_mutex_lock` sem contenção.
2. **Amortização observada:** comparar `ns/op / depth` entre as faixas. Se permanece em faixa similar ~30-80 ns/frame, a amortização O(1) está confirmada empiricamente. Se explode (ex.: 1M vira 1000 ns/frame), algo errado no benchmark — suspeitar de inlining ou de GC interferindo.
3. **Spawn per-op** (ver código): cada iteração do benchmark **spawna uma goroutine nova** para garantir stack inicial de 2 KiB. Sem isso, a segunda iteração já herdaria uma stack grande crescida pela primeira, e o benchmark mediria só o custo de recursão pura — perderia o efeito de `morestack`.

---

## Perguntas para reflexão

1. Se executarmos `BenchmarkDeepCall/1M` repetidamente, o custo da primeira iteração vs o custo médio das seguintes devem diferir. Por quê? (dica: pool de stacks em `stackalloc`)
2. Uma função marcada `//go:nosplit` nunca chama `morestack`. O que acontece se ela usar mais que o espaço disponível? (dica: overflow da stack sem proteção — crash não-determinístico)
3. Por que o prólogo compara `SP` com `stackguard0` e não com `stack.lo` diretamente? (dica: margem de segurança para a própria chamada de `morestack`)
4. `shrinkstack` nunca roda fora do GC. Em que cenário de billing isso é um problema observável? (dica: goroutine que cresceu a stack durante um pico, idle o dia inteiro — memória retida)
5. Se `debug.SetMaxStack(1 << 30)` (padrão) for trocado por `1 << 20` (1 MiB), que tipo de bug se manifesta antes? Que tipo se manifesta igual? (dica: stack overflow vs leaks de goroutine)
