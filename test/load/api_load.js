import http from 'k6/http';
import { check, sleep } from 'k6';
import { Rate, Trend } from 'k6/metrics';

const BASE_URL = (__ENV.BASE_URL || 'http://localhost:8080').replace(/\/+$/, '');
const MAILPIT_URL = (__ENV.MAILPIT_URL || 'http://localhost:8025').replace(/\/+$/, '');
const MAX_VUS = Number(__ENV.MAX_VUS || 1000);
const RAMP_UP = __ENV.RAMP_UP || '30s';
const HOLD_DURATION = __ENV.HOLD_DURATION || '1m';
const RAMP_DOWN = __ENV.RAMP_DOWN || '15s';
const CREATE_INVOICES = (__ENV.CREATE_INVOICES || 'false').toLowerCase() === 'true';

const apiErrorRate = new Rate('aibos_api_error_rate');
const normalReadLatency = new Trend('aibos_normal_read_ms', true);
const invoiceWriteLatency = new Trend('aibos_invoice_write_ms', true);

export const options = {
  stages: [
    { duration: RAMP_UP, target: MAX_VUS },
    { duration: HOLD_DURATION, target: MAX_VUS },
    { duration: RAMP_DOWN, target: 0 },
  ],
  thresholds: {
    'http_req_duration{kind:normal}': ['p(95)<300', 'p(99)<1000'],
    http_req_failed: ['rate<0.01'],
    aibos_api_error_rate: ['rate<0.01'],
  },
};

function obtainAccessToken(suffix) {
  if (__ENV.AUTH_TOKEN) {
    return __ENV.AUTH_TOKEN;
  }

  let email = __ENV.LOGIN_EMAIL;
  const password = __ENV.LOGIN_PASSWORD || 'LoadTestPassword!123';

  if (!email) {
    email = `k6_load_${suffix}@example.com`;
    const regRes = http.post(
      `${BASE_URL}/api/v1/auth/register`,
      JSON.stringify({
        email,
        password,
        fullName: 'K6 Load Owner',
        businessName: `K6 Load Store ${suffix}`,
      }),
      { headers: { 'Content-Type': 'application/json' }, tags: { kind: 'setup' } }
    );
    check(regRes, { 'setup register 201': (r) => r.status === 201 });

    let verificationToken = null;
    for (let attempt = 0; attempt < 20 && !verificationToken; attempt++) {
      const listRes = http.get(`${MAILPIT_URL}/api/v1/messages?limit=20`, { tags: { kind: 'setup' } });
      if (listRes.status === 200) {
        const messages = listRes.json('messages') || [];
        const matchMsg = messages.find(
          (m) =>
            Array.isArray(m.To) &&
            m.To.some((addr) => addr && String(addr.Address).toLowerCase() === email.toLowerCase())
        );
        if (matchMsg && matchMsg.ID) {
          const detailRes = http.get(`${MAILPIT_URL}/api/v1/message/${matchMsg.ID}`, { tags: { kind: 'setup' } });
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
    check(verificationToken, { 'setup mailpit verification token found': (t) => Boolean(t) });
    if (!verificationToken) {
      throw new Error(`Could not find verification token in Mailpit (${MAILPIT_URL}) for ${email}; pass LOGIN_EMAIL/LOGIN_PASSWORD or AUTH_TOKEN.`);
    }

    const verifyRes = http.get(
      `${BASE_URL}/api/v1/auth/verify-email?token=${encodeURIComponent(verificationToken)}`,
      { tags: { kind: 'setup' } }
    );
    check(verifyRes, { 'setup verify-email 200': (r) => r.status === 200 });
  }

  const loginRes = http.post(
    `${BASE_URL}/api/v1/auth/login`,
    JSON.stringify({ email, password }),
    { headers: { 'Content-Type': 'application/json' }, tags: { kind: 'setup' } }
  );
  check(loginRes, { 'setup login 200': (r) => r.status === 200 });
  return loginRes.json('data.accessToken');
}

export function setup() {
  if (__ENV.AUTH_TOKEN && __ENV.BUSINESS_ID && __ENV.CUSTOMER_ID && __ENV.PRODUCT_ID) {
    return {
      token: __ENV.AUTH_TOKEN,
      businessId: __ENV.BUSINESS_ID,
      customerId: __ENV.CUSTOMER_ID,
      productId: __ENV.PRODUCT_ID,
    };
  }

  const suffix = `${Date.now()}-${Math.floor(Math.random() * 100000)}`;
  const token = obtainAccessToken(suffix);

  const authHeaders = {
    'Content-Type': 'application/json',
    Authorization: `Bearer ${token}`,
  };

  const meRes = http.get(`${BASE_URL}/api/v1/me`, { headers: authHeaders, tags: { kind: 'setup' } });
  check(meRes, { 'setup me 200': (r) => r.status === 200 });
  const businessId = meRes.json('data.memberships.0.businessId');

  const custRes = http.post(
    `${BASE_URL}/api/v1/businesses/${businessId}/customers`,
    JSON.stringify({ name: 'K6 Wholesale Buyer', phone: '+919876543210' }),
    { headers: authHeaders, tags: { kind: 'setup' } }
  );
  check(custRes, { 'setup customer 201': (r) => r.status === 201 });
  const customerId = custRes.json('data.id');

  const prodRes = http.post(
    `${BASE_URL}/api/v1/businesses/${businessId}/products`,
    JSON.stringify({
      name: 'K6 Benchmark SKU',
      sku: `K6-${suffix}`,
      salePriceMinor: 50000,
      costPriceMinor: 30000,
      initialStock: 1000000,
    }),
    { headers: authHeaders, tags: { kind: 'setup' } }
  );
  check(prodRes, { 'setup product 201': (r) => r.status === 201 });
  const productId = prodRes.json('data.id');

  return { token, businessId, customerId, productId };
}

export default function (data) {
  const headers = {
    'Content-Type': 'application/json',
    Authorization: `Bearer ${data.token}`,
  };

  // Weighted realistic workload: reads (me, customers, products, dashboard/summary) + bounded writes
  const roll = __ITER % 10;

  if (roll === 0) {
    const res = http.get(`${BASE_URL}/api/v1/me`, { headers, tags: { kind: 'normal', endpoint: 'me' } });
    normalReadLatency.add(res.timings.duration);
    const ok = check(res, { 'me 200': (r) => r.status === 200 });
    apiErrorRate.add(!ok);
  } else if (roll >= 1 && roll <= 3) {
    const res = http.get(
      `${BASE_URL}/api/v1/businesses/${data.businessId}/customers?limit=25`,
      { headers, tags: { kind: 'normal', endpoint: 'customers_list' } }
    );
    normalReadLatency.add(res.timings.duration);
    const ok = check(res, { 'customers 200': (r) => r.status === 200 });
    apiErrorRate.add(!ok);
  } else if (roll >= 4 && roll <= 6) {
    const res = http.get(
      `${BASE_URL}/api/v1/businesses/${data.businessId}/products?limit=25`,
      { headers, tags: { kind: 'normal', endpoint: 'products_list' } }
    );
    normalReadLatency.add(res.timings.duration);
    const ok = check(res, { 'products 200': (r) => r.status === 200 });
    apiErrorRate.add(!ok);
  } else if (roll >= 7 && roll <= 8) {
    const res = http.get(
      `${BASE_URL}/api/v1/businesses/${data.businessId}/dashboard/summary`,
      { headers, tags: { kind: 'normal', endpoint: 'dashboard_summary' } }
    );
    normalReadLatency.add(res.timings.duration);
    const ok = check(res, { 'dashboard 200': (r) => r.status === 200 });
    apiErrorRate.add(!ok);
  } else if (CREATE_INVOICES) {
    const res = http.post(
      `${BASE_URL}/api/v1/businesses/${data.businessId}/invoices`,
      JSON.stringify({
        customerId: data.customerId,
        items: [{ productId: data.productId, quantity: 1 }],
      }),
      {
        headers: Object.assign({}, headers, { 'Idempotency-Key': `k6-inv-${__VU}-${__ITER}` }),
        tags: { kind: 'normal', endpoint: 'invoice_create' },
      }
    );
    invoiceWriteLatency.add(res.timings.duration);
    const ok = check(res, { 'invoice created 201': (r) => r.status === 201 });
    apiErrorRate.add(!ok);
  } else {
    const res = http.post(
      `${BASE_URL}/api/v1/businesses/${data.businessId}/orders`,
      JSON.stringify({
        customerId: data.customerId,
        items: [{ productId: data.productId, quantity: 1 }],
      }),
      {
        headers: Object.assign({}, headers, { 'Idempotency-Key': `k6-ord-${__VU}-${__ITER}` }),
        tags: { kind: 'normal', endpoint: 'order_create' },
      }
    );
    invoiceWriteLatency.add(res.timings.duration);
    const ok = check(res, { 'order created 201': (r) => r.status === 201 });
    apiErrorRate.add(!ok);
  }

  sleep(0.2);
}
