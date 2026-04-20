# 01-03 — Branch Prediction (e quando o compilador Go te "salva")

> O experimento canônico: processar um array **ordenado** vs **aleatório** sobre a mesma condição `if v >= 128`. Em CPUs modernas, a diferença pode ser **6×**. Em Go, a diferença pode sumir completamente — porque o compilador emite **CMOV** em vez de branch.

Esta subpasta traz três variantes do mesmo loop para isolar o efeito:

1. **SumIfSimple** — corpo trivial. Compilador emite `CMOVQGE` → imune à ordem.
2. **SumIfBranch** — corpo com chamada de função (`noinline`). Compilador é **obrigado** a emitir branch real → sensível à ordem.
3. **SumBranchless** — aritmética de máscara, sem `if`. Imune por construção.

---

## Como funciona o preditor de branches

Toda vez que a CPU encontra um `if`, ela não espera descobrir se é verdadeiro — ela **adivinha** e continua executando especulativamente pelo caminho previsto. Os estágios do pipeline (14-20+) são preenchidos com instruções do caminho "chutado".

- **Acerto**: zero overhead, pipeline fica cheio.
- **Erro (misprediction)**: **flush** do pipeline e recomeço. Penalidade típica: **15-20 ciclos**.

Preditores modernos (TAGE-SC-L, neural) acertam 95-99% em código real. Em dados aleatórios com padrão 50/50, a penalidade domina.

---

## O que o compilador Go faz por você: CMOV

Para padrões simples `if cond { acc += x }`, o compilador Go emite:

```asm
CMPL    SI, $128
CMOVQGE DI, DX      ; se SI >= 128, copia DI para DX; senão, não faz nada
```

Não há **salto condicional**. Não há preditor envolvido. A CPU executa **ambos os caminhos** e usa a comparação para escolher o resultado. Isso é **branchless** em hardware, emitido automaticamente.

**Quando o compilador NÃO pode emitir CMOV:**

- Corpo tem chamada de função não-inlinada
- Corpo tem efeitos colaterais (escrita em memória, panic, etc.)
- Corpo tem múltiplas instruções complexas

A versão `SumIfBranch` deste módulo usa `expensiveTransform()` com `//go:noinline` justamente para **forçar** um branch real e expor o preditor.

---

## Resultados medidos

**Ambiente:** devcontainer Linux · Go 1.24.5 · Intel Core i7-13700F (24 threads).

```
BenchmarkSimpleUnsorted-24        1.40 ms/op    9.3 GB/s    ← CMOV
BenchmarkSimpleSorted-24          1.39 ms/op    9.4 GB/s    ← CMOV (idêntico!)

BenchmarkBranchUnsorted-24       10.35 ms/op    1.3 GB/s    ← branch real, dados caóticos
BenchmarkBranchSorted-24          1.63 ms/op    8.1 GB/s    ← branch real, dados previsíveis

BenchmarkBranchlessUnsorted-24    1.30 ms/op   10.1 GB/s    ← máscara
BenchmarkBranchlessSorted-24      1.28 ms/op   10.3 GB/s    ← máscara
```

### Leitura

- **Simple** não muda com a ordem (1.40 vs 1.39 ms). A diferença é ruído. Motivo: CMOV.
- **Branch** muda **6.3× com a ordem** (10.35 vs 1.63 ms). Este é o efeito clássico do preditor. Quando `expensiveTransform` está no corpo, o compilador emite `JGE` + `CALL`, e o preditor domina o tempo.
- **Branchless** é a referência: 1.28 ms independente da ordem. Aproximadamente igual ao Simple, confirmando que CMOV ≈ código branchless manual.

> **Nota:** a emissão de `CMOVQGE` pelo compilador Go é idêntica em Linux e Windows (verificado). O efeito didático é **do compilador + CPU**, não do SO.

---

## Vendo o CMOV com seus olhos

```bash
cd 01-cpu-and-hardware/03-branch-prediction
go test -gcflags="-S" -run=^$ -bench=^$ . 2>&1 | grep -A 20 "SumIfSimple STEXT"
```

Procure pela instrução `CMOVQGE` no meio do loop. Ela é a prova.

---

## Implicação para billing / alta escala

1. **Escreva código natural.** O compilador é bom em identificar padrões simples e emitir CMOV. Não complique prematuramente.
2. **Hot paths com branches não-triviais** (com chamadas de função, validações compostas, lookup em mapas) **são** sensíveis ao preditor. Medir.
3. **Ordenar entrada antes de processar** pode ajudar — não pelo acesso à memória, mas pela **consistência do fluxo de controle**. Branches com padrão previsível (monotônico, ou clusterizado) são acertados ~100% pelo preditor.
4. **Inline matters.** Uma função marcada `//go:noinline` em um hot path com branch faz exatamente o inverso do que você quer. Use com cuidado.

---

## Como rodar

```bash
make bench MOD=01-cpu-and-hardware/03-branch-prediction

# Ver o assembly (comprovar CMOV):
make asm MOD=01-cpu-and-hardware/03-branch-prediction FUNC=SumIfSimple
```

---

## Referências

- StackOverflow clássico: [Why is processing a sorted array faster than processing an unsorted array?](https://stackoverflow.com/questions/11227809) (Mysticial, 2012)
- [Go: inspect the generated assembly](https://go.dev/src/cmd/compile/internal/ssa/_gen/AMD64.rules) — regras SSA que transformam padrões em CMOV
- *Dynamic Branch Prediction with Perceptrons* — Jiménez & Lin, HPCA 2001
- [TAGE-SC-L](https://www.irisa.fr/caps/people/seznec/JILP-COTTAGE.pdf) — preditor estado-da-arte em Intel Skylake+
