# 08-03 — Graceful Shutdown: o drain de 30 segundos

Quando o Kubernetes manda SIGTERM para um pod, você tem por padrão **30 segundos** para encerrar limpo. Se ultrapassar, SIGKILL — e todas as suas conexões TCP são cortadas sem FIN, cada cliente vê `ECONNRESET`, cada transação in-flight pode ter commit parcial. Em billing engine, isso pode virar double-charge, receita perdida ou reconciliação manual amanhã. **Graceful shutdown não é feature: é contrato com o orquestrador.**

Este experimento é um `main.go` runnable — servidor HTTP didático que demonstra o ciclo completo. Sem benchmarks: é código de demonstração cuja execução você observa.

---

## 1. Anatomia canônica do shutdown HTTP em Go

`http.Server.Shutdown(ctx)` (desde Go 1.8) faz, atomicamente:

1. **Fecha o listener** — o `Accept` retorna erro; **nenhuma nova conexão entra**.
2. **Fecha conexões idle** (keep-alive sem request em andamento).
3. **Espera** conexões com request em andamento voltarem a idle, e então fecha.
4. **Retorna `nil`** quando todas fecharam, ou `ctx.Err()` se o context expirar primeiro.

O que `Shutdown` **não** faz:

- **Não cancela** handlers em execução. Se um handler demora 10 min, `Shutdown` espera até 10 min (ou ctx.Done).
- **Não fecha** conexões WebSocket, SSE ou streams longos — do ponto de vista do servidor, o request nunca "volta a idle".

Consequência: sozinho `Shutdown` não resolve streams. Você precisa **propagar um context de shutdown** aos handlers e eles precisam **respeitá-lo** (retornar, fechar WS com `1001 Going Away`, etc).

---

## 2. O fluxo completo em Kubernetes

```
t=0      kubelet envia SIGTERM ao container
         ├── (paralelamente) pod removido do endpoints do Service
         │   ├── kube-proxy reconfigura iptables/IPVS: novas requests
         │   │   param de chegar (mas há cache em proxies ~1-5 s de
         │   │   atraso)
         │   └── Ingress controllers reconciliam (nginx: até 30 s)
         │
t=0..+5  janela de "stale routing" — requests ainda chegam
         Aplicação deve ACEITAR e servir essas (não fechar listener já).
         Opcional: sleep inicial para deixar cache de proxy drenar.
│
t=+5     listener fechado, drain de in-flight começa
         Handlers em execução continuam; novos requests não entram.
│
t=+25    deadline do ctx passado para Shutdown; aborta se ainda há handlers.
│
t=+30    SIGKILL incondicional do kubelet. Processo morre.
         Conexões abertas dropadas sem FIN → clientes veem RST.
```

A margem entre `deadline do Shutdown` (25 s) e `terminationGracePeriodSeconds` (30 s) existe para: flush de logs, métricas finais, close do DB pool, fsync de arquivos pendentes.

---

## 3. Os 3 pecados capitais

### 3.1 Ignorar o sinal

```go
http.ListenAndServe(":8080", mux) // sem signal handler
```

SIGTERM → processo morre imediato → conexões dropadas → clientes com `ECONNRESET`. Anti-padrão absoluto.

### 3.2 Fechar o listener antes do readiness probe cair

Se você fecha o listener imediatamente ao receber SIGTERM, mas o endpoint readiness ainda retorna 200 por alguns ms (cache de probe no kubelet), requests chegando nessa janela batem em porta fechada → erro não-recuperável para o cliente. Solução: marcar `ready=false` **antes** de fechar; o `readinessProbe.failureThreshold` (tipicamente 3) × `periodSeconds` (tipicamente 10) dá ~30 s — cabe dentro do graceful.

### 3.3 Deadline maior que `terminationGracePeriodSeconds`

```go
ctx, _ := context.WithTimeout(context.Background(), 60*time.Second)
srv.Shutdown(ctx)
```

Se o Kubernetes manda SIGKILL aos 30 s, seu `Shutdown(60s)` é inútil pelos últimos 30 s. Pior: você pensa que está shutdownando mas nem chega lá. **Sempre:** deadline < `terminationGracePeriodSeconds` com margem (5 s).

---

## 4. Streams longos: SSE, WebSocket, gRPC

`Shutdown` espera requests retornarem a idle. SSE e WebSocket **não retornam** até o cliente desconectar. Soluções:

### 4.1 Canal de shutdown para handlers

```go
type Server struct {
    http       *http.Server
    shutdown   chan struct{}
}

func (s *Server) sseHandler(w http.ResponseWriter, r *http.Request) {
    ctx := r.Context()
    for {
        select {
        case <-ctx.Done():     // cliente desconectou
            return
        case <-s.shutdown:     // servidor desligando
            fmt.Fprintf(w, "event: shutdown\ndata: {}\n\n")
            return
        case ev := <-events:
            fmt.Fprintf(w, "data: %s\n\n", ev)
            w.(http.Flusher).Flush()
        }
    }
}

// Ao receber SIGTERM:
close(s.shutdown)
// Aguarda handlers SSE retornarem (eles farão via o select acima).
s.http.Shutdown(ctx)
```

### 4.2 `Server.RegisterOnShutdown(func())`

Callback invocado quando `Shutdown` começa. Útil para fechar WebSockets ativos via frame de close.

---

## 5. Drain de dependências

Além do HTTP server, um serviço real tem:

| Recurso | Shutdown ordenado |
|---------|------------------|
| HTTP Server | `srv.Shutdown(ctx)` |
| DB connection pool | `db.Close()` após http shutdown |
| Message consumer (Kafka, SQS) | Parar consumo, drain inflight messages |
| Goroutines de background | Context cancel + WaitGroup |
| Cache remoto | `redis.Close()` |
| Métricas | Flush final para gateway |
| Logs | Flush do writer (se batch/async) |

**Ordem importa:** primeiro o listener HTTP (para parar de receber trabalho), depois os processadores (drain in-flight), por último os recursos externos (DB, cache). Fechar DB antes do HTTP = handlers in-flight falham com "connection closed".

---

## 6. O código deste experimento

`main.go` implementa:

- **Server HTTP** em `:8080` com duas rotas:
  - `GET /` — resposta imediata. Boa para smoke test.
  - `GET /slow` — sleep de 5 s, depois responde. Simula work em progresso.
- **Signal handler** com `signal.Notify(ch, SIGINT, SIGTERM)`.
- **Shutdown sequence:**
  1. Recebe sinal, loga "shutdown initiated".
  2. `srv.Shutdown(ctxWith10s)` — fecha listener, aguarda in-flight.
  3. Se `ctx` expira antes: log "forced", `srv.Close()`.
  4. Caso contrário: log "clean shutdown".

Logs em `stderr` com timestamp para você ver o timing no terminal.

---

## 7. Como demonstrar

### Terminal 1 — servidor

```bash
cd 08-high-scale-patterns/03-graceful-shutdown
go run main.go
```

Sai:

```
[2026-04-20T10:00:00Z] listening on :8080
```

### Terminal 2 — dispara request lenta

```bash
curl -v http://localhost:8080/slow
```

### Terminal 3 — SIGTERM no servidor

Enquanto o `/slow` está no meio (antes de 5 s):

```bash
pkill -TERM -f "main.go"
```

Ou `Ctrl+C` no Terminal 1.

### Esperado no terminal do servidor

```
[T+0.000]  listening on :8080
[T+1.200]  request /slow started (will sleep 5s)
[T+2.000]  signal received: terminated
[T+2.000]  shutdown initiated (deadline 10s)
[T+6.200]  request /slow completed
[T+6.200]  shutdown complete (took 4.2s)
```

### No curl do Terminal 2

```
< HTTP/1.1 200 OK
< Content-Length: 29
<
slept 5 seconds — done
```

A request **completou normalmente**, apesar do SIGTERM no meio. Isso é o que o graceful shutdown garante.

### Contraprova: shutdown forçado

Se você aumentar o sleep no `/slow` para 30 s (maior que `shutdownDeadline` de 10 s), o server for ça via `srv.Close()` e o curl recebe `ECONNRESET`. É útil ver o modo de falha.

---

## 8. Observações de produção

### 8.1 `ReadTimeout` / `WriteTimeout` / `IdleTimeout`

O `http.Server` zero-value **não tem timeouts**. Em produção, sempre:

```go
srv := &http.Server{
    Addr:              ":8080",
    Handler:           mux,
    ReadTimeout:       10 * time.Second,
    ReadHeaderTimeout: 5 * time.Second,
    WriteTimeout:      30 * time.Second,
    IdleTimeout:       120 * time.Second,
}
```

Sem isso, clientes maliciosos podem abrir conexões e nunca enviar nada — slowloris attack clássico. Seus handlers podem rodar eternamente e `Shutdown` nunca termina.

### 8.2 `BaseContext` / `ConnContext`

Permitem instrumentar cada conexão com trace ID, shutdown context, etc:

```go
srv.BaseContext = func(_ net.Listener) context.Context {
    return serverCtx // cancelado no SIGTERM; handlers recebem via r.Context()
}
```

Com isso, `r.Context().Done()` dispara **automaticamente** no shutdown — handlers respeitosos param sozinhos.

### 8.3 Health checks separados

Padrão:

- `/healthz` — liveness. Retorna 200 enquanto o processo respira. Kubernetes reinicia se falha.
- `/readyz` — readiness. Retorna 200 enquanto o processo aceita tráfego. Durante shutdown, alterne para 503 — assim o endpoints drena antes do listener fechar.

---

## 9. Referências

- [Documentação `http.Server.Shutdown`](https://pkg.go.dev/net/http#Server.Shutdown)
- [Kubernetes docs — Termination of Pods](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/#pod-termination)
- [Envoy docs — Hot Restart and draining](https://www.envoyproxy.io/docs/envoy/latest/operations/hot_restarter)
- Google SRE Book — capítulo *Non-Abstract Large System Design*.
- Post de Ardan Labs — [*Graceful Shutdowns in Go*](https://www.ardanlabs.com/blog/2018/11/goroutine-leaks-the-forgotten-sender.html).

---

## 10. Perguntas para reflexão

1. **Por que `Shutdown` não cancela handlers em execução?** (A runtime não sabe o que é seguro cancelar — pode ter DB transaction in-flight; cabe ao handler ouvir `r.Context()`.)
2. **Qual o default de `terminationGracePeriodSeconds`?** (30 s.)
3. **O que acontece se sua aplicação ainda tem goroutine de background viva quando main retorna?** (Processo morre mesmo assim — `main` termina, runtime mata tudo. Por isso o `WaitGroup`/`ctx.Done` nas goroutines de background.)
4. **Em que momento você deve alternar `readyz` para 503?** (Imediato ao receber SIGTERM, ANTES de fechar o listener — dá tempo ao LB de drenar rotas.)
5. **Sua aplicação faz `db.Close()` antes do `srv.Shutdown`. Que problema isso causa?** (Handlers in-flight que ainda tentam usar o pool recebem erro → cliente vê 500 em vez de resposta normal.)
6. **Por que o `ReadHeaderTimeout` é crítico?** (Bloqueia slowloris: cliente que envia 1 byte/min fica na memória indefinidamente sem esse timeout.)
