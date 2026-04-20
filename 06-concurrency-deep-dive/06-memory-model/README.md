# 06-06 — Go Memory Model: happens-before, visibilidade e o que "data race" realmente significa

O Go Memory Model (revisto em 2022 por Russ Cox, [go.dev/ref/mem](https://go.dev/ref/mem)) é a especificação que define **o que um read pode observar** quando múltiplas goroutines acessam a mesma variável. Este experimento é curto em linhas de código e **denso em consequências**: a maior parte dos bugs de concorrência em produção vêm de mal-entendidos sobre essa página.

---

## 1. A intuição errada — e por que é perigosa

Programador iniciante assume que:

> "Sem sync, o pior que pode acontecer é ler o valor antigo."

Isso **está errado**. Sem sincronização estabelecendo happens-before, a semântica é **undefined behavior**. O compilador e a CPU podem:

- **Reordenar** leituras e escritas (compiler reordering, CPU out-of-order).
- **Cachear** valores em registradores indefinidamente (`for !flag { }` pode nunca terminar — o compilador hoisted `flag` para fora do loop).
- **Fragmentar** um write de 8 bytes em 2 writes de 4 bytes (**word tearing**). Um read concorrente pode ver uma combinação que **nenhuma escrita** produziu.
- **Materializar** reads espúrios (legal sob a spec, raro na prática, mas visto em ARM weakly-ordered).

Spec de Go 1.19+ é **explícita**: "A program that uses memory accesses to synchronize must use the synchronization operations defined by this document. Programs that use other methods (including other forms of atomics) have undefined behavior."

> **Moral em billing:** "data race" não é "bug de consistência eventual". É **undefined behavior** — o programa pode corromper estruturas, entrar em loop infinito, ou produzir valores que violam invariantes do tipo. Sob load de produção, isso se manifesta como crashes intermitentes, saldos incorretos, ou travamentos que desaparecem quando você anexa um debugger.

---

## 2. Happens-before — a relação formal

`A happens-before B` (notação: `A → B`) significa: o resultado de A é garantido **visível** para B. A spec lista as operações que **estabelecem** happens-before:

### Garantias nativas (lista canônica)

1. **Within a goroutine**: ordem textual. Se `a := 1; b := 2` aparece em sequência em uma G, qualquer observador interno dessa G vê `a=1` antes de `b=2`.
2. **Goroutine start**: `go f()` → a escrita que precede o `go` statement happens-before a primeira instrução de `f`.
3. **Goroutine exit**: **não** happens-before nada. Você precisa sincronizar explicitamente (WG, channel, atomic flag).
4. **Channel send/recv**:
   - `ch <- v` happens-before o `<-ch` correspondente.
   - Para canal bufferizado de cap C: o k-ésimo recv happens-before o (k+C)-ésimo send.
   - `close(ch)` happens-before o recv que retorna zero value.
5. **Mutex**: `mu.Unlock()` happens-before o `mu.Lock()` subsequente (ou `RLock` para RWMutex).
6. **Once**: `f` dentro de `Once.Do(f)` happens-before qualquer retorno de `Do` (incluindo os que não executaram `f`).
7. **Atomic**: `atomic.Store(x)` happens-before `atomic.Load()` que retorna x. (Go dá sequential consistency.)
8. **Package init**: `init()` de um package happens-before qualquer uso do package.

### O que **não** é garantido

- Ordem entre escritas de goroutines diferentes **sem** nenhuma das primitivas acima.
- Que um read "eventualmente vê" a última escrita (sem happens-before, read pode ler valor arbitrariamente velho — inclusive de antes do programa começar, na teoria).
- Que a ordem de iterações de `range` sobre map seja determinística (isso não é memory model per se, mas é da mesma família de "não-garantias intencionais").

---

## 3. Word tearing — o "UB genuíno" que prova o ponto

Em **32-bit archs** (ex: 386, ARM32, wasm com ponteiro de 32 bits), um `int64` pode ser escrito em **duas** operações de store (high e low). Se você lê sem atomic:

```
Goroutine A (writer): armazena 0x0000_0000_FFFF_FFFF em x (int64)
  - store high: x.hi = 0x0000_0000
  - store low:  x.lo = 0xFFFF_FFFF   ← preempção aqui!

Goroutine B (reader): lê x
  - load high: 0x0000_0000
  - load low:  0x0000_0000   ← lê valor anterior porque A não terminou
  → observa 0x0000_0000_0000_0000, que nem o valor inicial nem o novo.
```

O valor observado **não corresponde a nenhuma escrita coerente** — é um "torn read". Em x86-64, reads/writes de word-sized (8 bytes) são atômicos por hardware, mas em arquiteturas 32-bit esse cenário é **observável**.

**Em Go 1.24 com tipos `atomic.Int64`/`atomic.Uint64`:** o tipo força alinhamento correto e operações LOCK → impossível ver torn read. Com `int64` puro + leitura sem atomic: UB, mas raramente manifesta em x86-64 moderno — o que é **pior**, porque passa nos testes locais e quebra em edge.

---

## 4. Race detector — ThreadSanitizer sob o hood

`go test -race`, `go build -race`, `go run -race`:

- Instrumenta **cada** read/write a memória compartilhada (heap + globals) com chamadas ao runtime do **ThreadSanitizer (tsan)**.
- Mantém **vector clocks** por goroutine: a cada sincronização (send/recv, Lock/Unlock, atomic op), o clock da G é atualizado e propagado via canais de metadados.
- Para cada acesso a um endereço, compara o clock da G atual com o último clock que acessou o endereço. Se há write/write ou read/write **sem** happens-before conhecido → race detectado.

### Custo

- **CPU:** 5-10× mais lento.
- **Memória:** 5-10× mais footprint.
- **Proibido em produção** — apenas em CI e testes locais.

### Garantias

- **Sem falsos positivos:** se tsan reporta, há happens-before faltando. Na prática, em ocorrências "eu acho que o detector está errado", 100% das vezes é código errado.
- **Com falsos negativos:** tsan só detecta races que **ocorreram** na execução instrumentada. Se o schedule não exercita o conflito, o race passa silencioso. **Por isso CI precisa rodar com -race em múltiplas execuções + stress tests**.

---

## 5. Happens-before via channel (demonstrável em teste)

```go
var data int
done := make(chan struct{})

go func() {
    data = 42             // escrita A
    close(done)           // operação de sincronização S1
}()

<-done                    // operação de sincronização S2
fmt.Println(data)         // leitura B
```

Garantia: **A happens-before B**. A escrita `data = 42` é visível no `Println`. Sem o `close(done)`/`<-done`, seria data race — `Println` poderia imprimir `0` ou qualquer outra coisa.

O mesmo vale para send/recv em canal não-fechado:

```
escrita antes do send → send → recv → leitura após recv
                      (happens-before em cadeia transitiva)
```

## 6. Happens-before via mutex

```go
var data int
var mu sync.Mutex

go func() {
    mu.Lock()
    data = 42
    mu.Unlock()           // S1: Unlock
}()

mu.Lock()                 // S2: Lock (que observa o Unlock acima)
fmt.Println(data)
mu.Unlock()
```

Garantia: `mu.Unlock()` em G1 happens-before o `mu.Lock()` em G2 **que sucede** (ou seja, o Lock que obtém o mutex logo após esse Unlock). Transitivamente, `data = 42` happens-before `Println(data)`.

---

## 7. Como rodar

```bash
cd 06-concurrency-deep-dive/06-memory-model

# Benchmarks e testes de happens-before (canal, mutex):
go test -bench=. -benchmem -count=5

# Versão correta passa em -race:
go test -race -v

# Versão COM race intencional (provar que UB é real):
go test -race -tags=racy -v -run=TestDataRace
#   ^ o detector deve reportar "DATA RACE" — exit code != 0.

# Sem -race, a versão racy "passa" mas o valor final pode ser incorreto:
go test -tags=racy -v -run=TestDataRace
```

---

## 8. Resultados medidos

Ambiente: devcontainer Linux · Go 1.24.5 · i7-13700F (24 threads).

```
BenchmarkUnsyncRead-24       0.30 ns/op    ← INCORRETO (UB sob o memory model)
BenchmarkAtomicRead-24       0.46 ns/op    ← correto e essencialmente grátis
```

### Leitura

1. **Diferença UnsyncRead vs AtomicRead: 0.16 ns (53% relativo, 0.16 ns absoluto).** Em um loop de 1 bilhão de reads isso são 160 ms, totalmente irrelevante em qualquer aplicação real.
2. **Por que a diferença é tão pequena em x86?** A arquitetura x86-64 é **fortemente ordenada** — loads ordinários e atômicos geram a mesma instrução (`MOVQ`). A diferença de 0.16 ns vem do compilador emitir uma chamada de função (via `atomic.Int64.Load`) em vez de inlining direto; em versões futuras do Go com otimização mais agressiva, essa diferença pode desaparecer completamente.
3. **Nem tudo é Load.** Para **stores** atômicos em x86, o compilador emite `LOCK` prefix ou `XCHG`, que custam ~5-20 ns (barrier de memória real). Ainda barato, mas não-negligível.
4. **Em arquiteturas fracamente-ordenadas (ARM, POWER):** a diferença seria maior, porque loads atômicos exigem `DMB` (barrier). Código Go portável nunca deve assumir "grátis em x86" — atomic é correção, não otimização.
5. **Os testes de happens-before** (`TestHappensBefore_Channel`, `TestHappensBefore_Mutex`) passam consistentemente: a leitura **após** receber do canal ou adquirir o mutex sempre vê o valor escrito antes. O teste `racy` (`//go:build racy`) demonstra o UB: sem sync, 4 goroutines incrementando um counter 1000× produzem `counter < 4000` observável.

**Moral:** use `atomic` ou `sync.*` **sempre** — a diferença de performance é inexistente, e o que você ganha é correção sob o memory model (evita UB que pode manifestar de formas bizarras: valores de outras goroutines, reordenações de compilador, word-tearing em 32-bit).

---

## 9. Implicação para billing

- **Nunca pule sync porque "o valor antigo é aceitável".** Sem sync, não é "valor antigo" — é UB. Pode ser corrupção silenciosa de struct sharing (ex: um `*Account` parcialmente atualizado observado em estado inválido).
- **`atomic.Pointer[T]` é o padrão para hot-reload** de structs imutáveis (config, feature flags, rate limits). Reader tem custo quase zero; writer faz um Store atômico. Sem mutex, sem contenção.
- **Use channels para ownership transfer.** Enviar `*Transaction` por canal estabelece happens-before — a G receptora vê todas as escritas feitas pela G emissora antes do send.
- **CI obrigatório com `-race`.** Em qualquer PR que mexe em código concorrente. Detector tem falsos negativos, então adicione stress tests (`-count=100`, workload adversarial).
- **Sob x86-64, UB "geralmente não se manifesta".** Isso é uma **cilada** — o código passa em dev, passa em staging, quebra sob load real com N cores e schedule adversarial. `-race` no CI é o único contrapeso confiável.

---

## 10. Leitura complementar

- [Go Memory Model](https://go.dev/ref/mem) — **leitura obrigatória** (~2 páginas densas)
- *The Go Memory Model (2022 revision)* — [blog post Russ Cox](https://research.swtch.com/gomm)
- *Hardware Memory Models* — Russ Cox, [research.swtch.com/hwmm](https://research.swtch.com/hwmm)
- *Programming Language Memory Models* — Russ Cox, [research.swtch.com/plmm](https://research.swtch.com/plmm)
- [ThreadSanitizer design](https://github.com/google/sanitizers/wiki/ThreadSanitizerAlgorithm) — como o race detector funciona
- *C++ memory model* para comparação — entende por que Go escolheu SC (mais forte, menos expressivo, muito mais simples de ensinar)

---

## Perguntas para reflexão

1. **Por que `for !flag { }` sem atomic pode rodar para sempre mesmo se outra G setou `flag = true`?** (Dica: compiler pode hoisted o load para fora do loop; sem atomic/sync, não há obrigação de re-read.)
2. **Se x86-64 é fortemente ordenado, por que Go ainda emite LOCK para atomic store?** (Dica: Go compila para múltiplas arquiteturas; o memory model Go é SC e não TSO. Em ARM, atomic.Store compila para `STLR` + barrier.)
3. **`sync.Mutex.Lock()` em G2 happens-before `data = 42` em G1 que veio antes do Unlock? Ou só observa?** (Dica: happens-before é uma relação entre **operações**; Lock em G2 observa o efeito, estabelecendo que tudo que aconteceu antes do Unlock em G1 é visível — incluindo data = 42.)
4. **Por que `close(ch)` é preferível a `ch <- struct{}{}` para broadcast de cancelamento?** (Dica: close acorda **todos** os receivers, enquanto send acorda um só — e send em canal sem receiver parka o sender.)
5. **`atomic.Value` e `atomic.Pointer[T]` dão as mesmas garantias de HB?** (Dica: sim — ambos são SC. A diferença é tipo-segurança, não semântica de memória.)
6. **O race detector pode rodar em produção?** (Dica: tecnicamente sim, mas 5-10× CPU/memória inviabiliza. Alternativa: rodar com `-race` em canary de 0.1% do tráfego em ambiente de pré-produção identicamente carregado.)
