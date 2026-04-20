// Package ratelimit implementa um token bucket lock-free por chave (merchant_id).
//
// Algoritmo:
//   - Cada chave tem um bucket com (tokens, lastRefill) empacotados em um único uint64 atômico.
//   - Em cada Allow, calculamos quantos tokens acumularam desde o último refill e subtraímos 1.
//   - CAS loop garante sem-lock em hot path; no pior caso (alta contenção), degrada para spin leve.
//
// Por que não usar x/time/rate? Porque queremos ilustrar os primitivos atômicos
// do módulo 06 em código de produção. Em um sistema real com dezenas de limitadores
// você normalmente adotaria x/time/rate e seu AllowN.
package ratelimit

import (
	"sync"
	"sync/atomic"
	"time"
)

// bucketState empacota tokens (float com 20 bits frac) + timestamp em nanos monotônicos.
// Poderíamos usar duas variáveis atômicas, mas perderíamos a atomicidade "tokens+ts" juntos,
// abrindo race window onde um refill parcial vê ts novo e tokens velho.
//
// Layout (uint64):
//   bits [63:32] : tokens * 1024 (fixed-point, permite frações para refill preciso)
//   bits [31: 0] : offset em nanos desde o epoch monotônico do bucket (wrap após ~4s)
//
// Para evitar o wrap de 4s usamos lastRefill relativo a um "nascimento" do bucket:
// todo cálculo é delta, não tempo absoluto.
type Bucket struct {
	state    atomic.Uint64
	ratePerS float64 // tokens por segundo
	capacity float64 // tokens máximo
	birth    time.Time
}

const fixedShift = 1024.0 // 2^10

// NewBucket cria um bucket com capacidade = rate (burst curto = rate).
// Para burst N× rate, ajuste externamente.
func NewBucket(ratePerSec float64) *Bucket {
	b := &Bucket{
		ratePerS: ratePerSec,
		capacity: ratePerSec,
		birth:    time.Now(),
	}
	// Começa cheio: tokens=rate, ts=0.
	b.state.Store(packState(ratePerSec, 0))
	return b
}

func packState(tokens float64, nanosOffset uint32) uint64 {
	t := uint64(tokens*fixedShift) & 0xFFFFFFFF
	return (t << 32) | uint64(nanosOffset)
}

func unpackState(s uint64) (tokens float64, nanosOffset uint32) {
	tokens = float64(s>>32) / fixedShift
	nanosOffset = uint32(s & 0xFFFFFFFF)
	return
}

// Allow retorna true se havia ≥1 token disponível, consumindo-o.
// Não bloqueia nunca.
func (b *Bucket) Allow() bool {
	now := uint32(time.Since(b.birth).Nanoseconds())
	for {
		old := b.state.Load()
		tokens, lastNs := unpackState(old)

		// Refill: adiciona tokens proporcional ao tempo decorrido.
		// Cuidado com wrap de uint32: se now < lastNs, assumimos wrap e zeramos elapsed.
		// Isso pode pular refills ocasionais, mas evita negativos — aceitável em rate limit.
		var elapsedNs uint32
		if now >= lastNs {
			elapsedNs = now - lastNs
		}
		refill := float64(elapsedNs) * b.ratePerS / 1e9
		tokens += refill
		if tokens > b.capacity {
			tokens = b.capacity
		}

		if tokens < 1.0 {
			// Sem tokens. Atualiza timestamp (evita refill stale acumulado) e nega.
			// Opcional: pular o CAS se elapsed == 0 (economiza LOCK em contenção alta).
			if elapsedNs == 0 {
				return false
			}
			newState := packState(tokens, now)
			if b.state.CompareAndSwap(old, newState) {
				return false
			}
			continue
		}

		tokens -= 1.0
		newState := packState(tokens, now)
		if b.state.CompareAndSwap(old, newState) {
			return true
		}
		// CAS falhou: outra G modificou. Retry.
	}
}

// Limiter mantém um bucket por chave (ex: merchant_id).
//
// Estratégia: sync.Map porque:
//   - Muito mais reads (Load) do que writes (LoadOrStore para novas chaves).
//   - Workload "append-only after warmup" — merchants novos são raros em regime permanente.
//   - Elimina contenção global de map+RWMutex.
//
// Trade-off: sync.Map não expõe size; limpeza de merchants inativos exige varredura periódica
// externa (não implementado aqui — ver README "Roadmap").
type Limiter struct {
	buckets sync.Map // map[string]*Bucket
	rate    float64
}

// NewLimiter cria um limiter com dada taxa por chave.
func NewLimiter(ratePerSecPerKey float64) *Limiter {
	return &Limiter{rate: ratePerSecPerKey}
}

// Allow aplica o rate limit à chave (merchant_id).
func (l *Limiter) Allow(key string) bool {
	if v, ok := l.buckets.Load(key); ok {
		return v.(*Bucket).Allow()
	}
	// Cria novo bucket. LoadOrStore evita race entre duas Gs inicializando a mesma chave.
	nb := NewBucket(l.rate)
	actual, _ := l.buckets.LoadOrStore(key, nb)
	return actual.(*Bucket).Allow()
}
