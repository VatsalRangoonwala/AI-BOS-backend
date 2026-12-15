import http from 'k6/http';
import { check, sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';

const BASE_URL = (__ENV.BASE_URL || 'http://localhost:8080').replace(/\/+$/, '');
const BURST_VUS = Number(__ENV.BURST_VUS || 50);
const BURST_DURATION = __ENV.BURST_DURATION || '30s';

const burstFailRate = new Rate('aibos_burst_error_rate');
const readDuringBurst = new Trend('aibos_read_during_burst_ms', true);

export const options = {
  scenarios: {
    order_confirm_burst: {
      executor: 'constant-vus',
      vus: BURST_VUS,
      duration: BURST_DURATION,
      exec: 'emitBurst',
    },
    api_read_canary: {
      executor: 'constant-vus',
      vus: 20,
      duration: BURST_DURATION,
      exec: 'canaryRead',
    },
  },
  thresholds: {
    'http_req_duration{kind:canary}': ['p(95)<300', 'p(99)<1000'],
    http_req_failed: ['rate<0.01'],
    aibos_burst_error_rate: ['rate<0.01'],
  },
};

export function setup() {
  const suffix = `${Date.now()}-${Math.floor(Math.random() * 100000)}`;
  const regRes = http.post(
    `${BASE_URL}/api/v1/auth/register`,
    JSON.stringify({
      email: `k6_burst_${suffix}@example.com`,
      password: 'BurstTestPassword!123',
      fullName: 'K6 Burst Owner',
      businessName: `K6 Burst Store ${suffix}`,
    }),
    { headers: { 'Content-Type': 'application/json' } }
  );
  check(regRes, { 'burst setup register 201': (r) => r.status === 201 });
  const token = regRes.json('data.accessToken');
  const authHeaders = { 'Content-Type': 'application/json', Authorization: `Bearer ${token}` };

  const meRes = http.get(`${BASE_URL}/api/v1/me`, { headers: authHeaders });
  const businessId = meRes.json('data.memberships.0.businessId');

  const custRes = http.post(
    `${BASE_URL}/api/v1/businesses/${businessId}/customers`,
    JSON.stringify({ name: 'Burst Customer' }),
    { headers: authHeaders }
  );
  const customerId = custRes.json('data.id');

  const prodRes = http.post(
    `${BASE_URL}/api/v1/businesses/${businessId}/products`,
    JSON.stringify({
      name: 'Burst Item',
      sku: `BRST-${suffix}`,
      salePriceMinor: 25000,
      costPriceMinor: 15000,
      initialStock: 1000000,
    }),
    { headers: authHeaders }
  );
  const productId = prodRes.json('data.id');

  return { token, businessId, customerId, productId };
}

export function emitBurst(data) {
  const headers = {
    'Content-Type': 'application/json',
    Authorization: `Bearer ${data.token}`,
    'Idempotency-Key': `k6-burst-ord-${__VU}-${__ITER}`,
  };
  const createRes = http.post(
    `${BASE_URL}/api/v1/businesses/${data.businessId}/orders`,
    JSON.stringify({
      customerId: data.customerId,
      items: [{ productId: data.productId, quantity: 1 }],
    }),
    { headers, tags: { kind: 'burst_write' } }
  );
  if (!check(createRes, { 'burst order 201': (r) => r.status === 201 })) {
    burstFailRate.add(1);
    return;
  }

  const orderId = createRes.json('data.id');
  const confirmRes = http.post(
    `${BASE_URL}/api/v1/businesses/${data.businessId}/orders/${orderId}/confirm`,
    null,
    {
      headers: {
        Authorization: `Bearer ${data.token}`,
        'If-Match': '"1"',
        'Idempotency-Key': `k6-burst-cnf-${__VU}-${__ITER}`,
      },
      tags: { kind: 'burst_write' },
    }
  );
  const ok = check(confirmRes, { 'burst order confirm 200': (r) => r.status === 200 });
  burstFailRate.add(!ok);
}

export function canaryRead(data) {
  const res = http.get(`${BASE_URL}/api/v1/businesses/${data.businessId}/dashboard/summary`, {
    headers: { Authorization: `Bearer ${data.token}` },
    tags: { kind: 'canary' },
  });
  readDuringBurst.add(res.timings.duration);
  check(res, { 'canary dashboard 200': (r) => r.status === 200 });
  sleep(0.1);
}
