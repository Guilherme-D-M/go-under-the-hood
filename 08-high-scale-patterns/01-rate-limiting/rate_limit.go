// Package ratelimiting implementa um token bucket simples, do zero, para
// ser o subject do estudo de rate limiting em Go.
//
// A API é intencionalmente próxima à de golang.org/x/time/rate, mas com
// menos features (sem Reserve, sem Wait). O objetivo é entender o núcleo
// do algoritmo — refill lazy + lock + decremento — sem camadas extras.
package ratelimiting

import (
	"sync"
	"time"
)

// TokenBucket implementa o algoritmo de token bucket com refill lazy.
//
// Estado:
//   - tokens: float64 permite refill fracionário (essencial para rate < 1 tps).
//   - lastRefill: time.Time do último cálculo de refill.
//
// Sob cada chamada a Allow ou AllowN, o bucket é "reabastecido" com
// (tempo decorrido) * rate tokens, saturando em burst. Não há goroutine
// em background — isso é o truque que mantém custo O(1) e memória per-
// bucket constante, mesmo para N=1M clientes.
//
// Concorrência: protegido por sync.Mutex. Em contenção extrema, considerar
// sharding (N buckets por cliente, hash(req) → shard) ou uma variante
// atômica com CAS loop sobre um uint64 empacotado.
type TokenBucket struct {
	mu         sync.Mutex
	rate       float64   // tokens por segundo
	burst      float64   // capacidade máxima do bucket
	tokens     float64   // tokens atualmente disponíveis
	lastRefill time.Time // última vez que refill foi calculado
}

// NewTokenBucket cria um bucket com as configurações dadas.
//
//   - rate: taxa de refill em tokens/segundo (ex: 100 = 100 req/s).
//   - burst: capacidade máxima do bucket, isto é, quantas requisições
//     em rajada podem passar com o bucket cheio.
//
// O bucket começa com tokens = burst (cheio), seguindo a convenção da
// maioria das libs — o primeiro cliente não é penalizado por "não ter
// esperado". Alternativa: começar com 0 e deixar o cliente "warmar".
func NewTokenBucket(rate, burst float64) *TokenBucket {
	return &TokenBucket{
		rate:       rate,
		burst:      burst,
		tokens:     burst,
		lastRefill: time.Now(),
	}
}

// Allow retorna true se há ao menos 1 token disponível, consumindo-o.
// Caso contrário retorna false sem modificar o estado (fora a atualização
// do refill).
//
// Custo esperado: ~30-100 ns single-thread, ~150-500 ns sob contenção
// moderada (GOMAXPROCS ≥ 4).
func (b *TokenBucket) Allow() bool {
	return b.AllowN(1)
}

// AllowN é a generalização: tenta consumir n tokens. Útil quando
// requisições têm "peso" heterogêneo (ex: query leve = 1 token; query
// pesada = 10 tokens), mantendo a mesma API.
//
// Semântica: tudo-ou-nada. Se há menos de n tokens, nada é consumido e
// retorna false. Não há espera.
func (b *TokenBucket) AllowN(n float64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Refill lazy: calcula quantos tokens foram gerados desde a última
	// vez que olhamos e adiciona, saturando em burst.
	now := time.Now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	b.tokens += elapsed * b.rate
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	b.lastRefill = now

	if b.tokens < n {
		return false
	}
	b.tokens -= n
	return true
}

// Tokens retorna o número atual de tokens após refill lazy. Útil para
// debugging e para testes; não faz parte do hot path de decisão.
func (b *TokenBucket) Tokens() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()

	now := time.Now()
	elapsed := now.Sub(b.lastRefill).Seconds()
	b.tokens += elapsed * b.rate
	if b.tokens > b.burst {
		b.tokens = b.burst
	}
	b.lastRefill = now
	return b.tokens
}
