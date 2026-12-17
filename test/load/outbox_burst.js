import http from 'k6/http';
import { check, sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';

const BASE_URL = (__ENV.BASE_URL || 'http://localhost:8080').replace(/\/+$/, '');
const MAILPIT_URL = (__ENV.MAILPIT_URL || 'http://localhost:8025').replace(/\/+$/, '');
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

function obtainAccessToken(suffix) {
  if (__ENV.AUTH_TOKEN) {
    return __ENV.AUTH_TOKEN;
  }

  let email = __ENV.LOGIN_EMAIL;
  const password = __ENV.LOGIN_PASSWORD || 'BurstTestPassword!123';

  if (!email) {
    email = `k6_burst_${suffix}@example.com`;
    const regRes = http.post(
      `${BASE_URL}/api/v1/auth/register`,
      JSON.stringify({
        email,
        password,
        fullName: 'K6 Burst Owner',
        businessName: `K6 Burst Store ${suffix}`,
      }),
      { headers: { 'Content-Type': 'application/json' } }
    );
    check(regRes, { 'burst setup register 201': (r) => r.status === 201 });

    let verificationToken = null;
    for (let attempt = 0; attempt < 20 && !verificationToken; attempt++) {
      const listRes = http.get(`${MAILPIT_URL}/api/v1/messages?limit=20`);
      if (listRes.status === 200) {
        const messages = listRes.json('messages') || [];
        const matchMsg = messages.find(
          (m) =>
            Array.isArray(m.To) &&
            m.To.some((addr) => addr && String(addr.Address).toLowerCase() === email.toLowerCase())
        );
        if (matchMsg && matchMsg.ID) {
          const detailRes = http.get(`${MAILPIT_URL}/api/v1/message/${matchMsg.ID}`);
          if (detailRes.status === 200) {
            const body = `${detailRes.json('Text') || ''} ${detailRes.json('HTML') || ''}`;
            const tokenMatch = body.match(/verify-email\?token=([A-Za-z0-9._-]+)/);
            if (tokenMatch && tokenMatch[1]) {
              verificationToken = tokenMatch[1];
              break;
            }
          }
        }
      }
      sleep(0.25);
    }
    check(verificationToken, { 'burst mailpit verification token found': (t) => Boolean(t) });
    if (!verificationToken) {
      throw new Error(`Could not find verification token in Mailpit (${MAILPIT_URL}) for ${email}; pass LOGIN_EMAIL/LOGIN_PASSWORD or AUTH_TOKEN.`);
    }

    const verifyRes = http.get(
      `${BASE_URL}/api/v1/auth/verify-email?token=${encodeURIComponent(verificationToken)}`
    );
    check(verifyRes, { 'burst setup verify-email 200': (r) => r.status === 200 });
  }

  const loginRes = http.post(
    `${BASE_URL}/api/v1/auth/login`,
    JSON.stringify({ email, password }),
    { headers: { 'Content-Type': 'application/json' } }
  );
  check(loginRes, { 'burst setup login 200': (r) => r.status === 200 });
  return loginRes.json('data.accessToken');
}

export function setup() {
  const suffix = `${Date.now()}-${Math.floor(Math.random() * 100000)}`;
  const token = obtainAccessToken(suffix);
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
