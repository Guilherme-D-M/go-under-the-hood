// Package storage oferece persistência em memória para transações.
//
// NOTA: isto é explicitamente um substituto de banco. O foco do projeto é
// a camada de concorrência do Go — em produção, troque por Postgres/Spanner
// com SERIALIZABLE isolation e constraint UNIQUE(idempotency_key).
package storage

import (
	"sync"
	"time"
)

// Transaction é o registro canônico armazenado.
//
// Layout: campos agrupados por alinhamento para compactar a struct (ver módulo 04).
// - int64 primeiro (8 bytes align)
// - depois strings (ponteiro + len, 16 bytes cada em 64-bit)
// - enum pequeno no final
type Transaction struct {
	CreatedAt      time.Time
	ID             string
	IdempotencyKey string
	MerchantID     string
	Currency       string
	AmountCents    int64
	FeeCents       int64
	Status         string // "ok" | "rejected" | "error"
}

// Store é um key-value concorrente simples.
//
// Dupla indexação:
//   - byID: lookup O(1) por ID (GET /v1/transactions/{id}).
//   - byIdemKey: verificação de idempotência no pipeline.
//
// Escolha de primitivo: sync.RWMutex + map.
//   - sync.Map foi avaliada mas perde para RWMutex quando há writes regulares
//     (client_golang usa RWMutex pelo mesmo motivo em seu registry).
//   - Dois maps compartilham o mesmo RWMutex — atomicidade "insert+index" em um único Lock.
type Store struct {
	mu         sync.RWMutex
	byID       map[string]*Transaction
	byIdemKey  map[string]*Transaction
}

// New retorna um store vazio.
func New() *Store {
	return &Store{
		byID:      make(map[string]*Transaction, 1024),
		byIdemKey: make(map[string]*Transaction, 1024),
	}
}

// GetByID retorna a transação ou nil se inexistente.
func (s *Store) GetByID(id string) *Transaction {
	s.mu.RLock()
	tx := s.byID[id]
	s.mu.RUnlock()
	return tx
}

// GetByIdempotencyKey retorna a transação associada à chave ou nil.
// Usado pela etapa de persistência para garantir at-most-once.
func (s *Store) GetByIdempotencyKey(key string) *Transaction {
	s.mu.RLock()
	tx := s.byIdemKey[key]
	s.mu.RUnlock()
	return tx
}

// PutIfAbsent grava tx se idempotency_key ainda não existir; senão retorna o existente.
// A semântica é atômica: garantia de at-most-once mesmo sob concorrência.
// Retorna (stored, existed):
//   - existed = true: já havia registro; stored é o original (não o novo).
//   - existed = false: tx recém-inserida; stored == tx.
func (s *Store) PutIfAbsent(tx *Transaction) (stored *Transaction, existed bool) {
	// Fast path: check otimista sob RLock.
	s.mu.RLock()
	if existing, ok := s.byIdemKey[tx.IdempotencyKey]; ok {
		s.mu.RUnlock()
		return existing, true
	}
	s.mu.RUnlock()

	// Slow path: re-check sob Lock (double-check locking).
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing, ok := s.byIdemKey[tx.IdempotencyKey]; ok {
		return existing, true
	}
	s.byIdemKey[tx.IdempotencyKey] = tx
	s.byID[tx.ID] = tx
	return tx, false
}

// Len retorna a quantidade de transações armazenadas.
// Útil para tests e debug; O(1) porque map tem size interno.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byID)
}
