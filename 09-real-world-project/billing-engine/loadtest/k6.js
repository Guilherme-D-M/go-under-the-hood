// Run: k6 run loadtest/k6.js
//
// Instalação do k6 (uma vez):
//   - macOS:  brew install k6
//   - Linux:  https://k6.io/docs/get-started/installation/
//   - Docker: docker run --rm -i grafana/k6 run - < loadtest/k6.js
//
// Cenário:
//   - Rampa para 500 VUs em 30s
//   - Mantém 500 VUs por 60s
//   - Rampa de descida em 20s
//   - Hit POST /v1/transactions com merchant/amount/idem_key aleatórios
//   - Asserção: status 200 e body.status === "ok"
//
// Dica: rode com -e BASE_URL=http://localhost:8080 se o serviço estiver em outra porta.

import http from 'k6/http';
import { check, sleep } from 'k6';
import { randomIntBetween, randomString } from 'https://jslib.k6.io/k6-utils/1.2.0/index.js';

export const options = {
  stages: [
    { duration: '30s', target: 500 },
    { duration: '1m',  target: 500 },
    { duration: '20s', target: 0 },
  ],
  thresholds: {
    // SLOs alvo — o teste falha se violar.
    http_req_duration: ['p(99)<50'],          // p99 < 50 ms (inclui sleep 0-20ms simulado)
    http_req_failed:   ['rate<0.02'],         // < 2% de falhas (acomoda 5% fraud sim)
    checks:            ['rate>0.95'],
  },
};

const BASE_URL = __ENV.BASE_URL || 'http://localhost:8080';
const CURRENCIES = ['USD', 'EUR', 'BRL'];
const MERCHANTS = Array.from({ length: 50 }, (_, i) => `merchant-${i}`);

export default function () {
  const merchant = MERCHANTS[randomIntBetween(0, MERCHANTS.length - 1)];
  const currency = CURRENCIES[randomIntBetween(0, CURRENCIES.length - 1)];
  const payload = JSON.stringify({
    merchant_id: merchant,
    currency: currency,
    amount_cents: randomIntBetween(100, 1_000_000),
    idempotency_key: `${merchant}-${__VU}-${__ITER}-${randomString(8)}`,
  });

  const res = http.post(`${BASE_URL}/v1/transactions`, payload, {
    headers: { 'Content-Type': 'application/json' },
  });

  check(res, {
    'status is 200':          (r) => r.status === 200,
    'body has status=ok':     (r) => {
      try {
        const j = r.json();
        return j && j.status === 'ok';
      } catch (_) {
        return false;
      }
    },
  });

  // Sem sleep intencional — queremos saturar. Ajuste para simular think time real se precisar.
}
