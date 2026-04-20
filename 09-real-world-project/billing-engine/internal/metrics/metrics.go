// Package metrics centraliza as métricas Prometheus do billing engine.
//
// Design: contadores/histogramas são declarados no nível de pacote como
// singletons registrados automaticamente em prometheus.DefaultRegisterer.
// Esse padrão é idiomático (ver client_golang/examples) e evita passar um
// *Registry por todas as camadas. O trade-off é que fica global — mas para
// um binário de serviço isso é aceitável e reduz ruído de DI.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// Buckets de latência em segundos, alinhados com SLOs de billing:
// p50 ~ 1ms, p99 ~ 10ms, cauda até 1s. Os buckets abaixo de 1ms existem
// para medir hot paths que devem ficar sub-millisegundo (cache hit, idempotência).
var latencyBuckets = []float64{
	.0005, .001, .0025, .005, .01, .025, .05, .1, .25, .5, 1,
}

var (
	// TransactionsTotal conta toda transação processada, segmentada por status.
	// Labels: status ∈ {"ok","rejected","error"}.
	//   - ok       : validação + persistência completas
	//   - rejected : falha de validação ou rate limit (4xx)
	//   - error    : erro interno / circuit open (5xx)
	TransactionsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "billing_transactions_total",
			Help: "Total de transações processadas por status terminal.",
		},
		[]string{"status"},
	)

	// TransactionDuration mede latência end-to-end do pipeline (não inclui write da response HTTP).
	// Observar via .Observe(time.Since(start).Seconds()).
	TransactionDuration = promauto.NewHistogram(
		prometheus.HistogramOpts{
			Name:    "billing_transaction_duration_seconds",
			Help:    "Latência do pipeline de processamento de transações (segundos).",
			Buckets: latencyBuckets,
		},
	)

	// InflightTransactions conta quantas transações estão em voo (entrou no pipeline, não terminou).
	// Usado para detectar backpressure / deadlock: se cresce monotonicamente sob carga estável, há leak.
	InflightTransactions = promauto.NewGauge(
		prometheus.GaugeOpts{
			Name: "billing_inflight_transactions",
			Help: "Transações atualmente em processamento.",
		},
	)

	// RateLimitedTotal conta requisições descartadas pelo token bucket por merchant.
	// Sem label merchant_id de propósito: cardinalidade alta mata Prometheus.
	// Se precisar granular, use tracing ou logs estruturados.
	RateLimitedTotal = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "billing_rate_limited_total",
			Help: "Transações rejeitadas pelo rate limiter.",
		},
	)

	// CircuitBreakerTrips conta transições Closed→Open do breaker.
	// Alerta útil: taxa > 0 por mais de 30s indica dependência degradada.
	CircuitBreakerTrips = promauto.NewCounter(
		prometheus.CounterOpts{
			Name: "billing_circuit_breaker_trips_total",
			Help: "Número de vezes que o circuit breaker abriu.",
		},
	)
)
