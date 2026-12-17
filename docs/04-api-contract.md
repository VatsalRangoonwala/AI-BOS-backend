# REST API contract

The canonical machine-readable contract will live at `api/openapi.yaml`. This document defines conventions and the initial resource surface; endpoint details must be reconciled with the frontend's existing TypeScript models before implementation.

## Base conventions

- Base URL: `/api/v1`.
- JSON request/response bodies use `camelCase`; database fields remain `snake_case`.
- `Content-Type: application/json`; PDF endpoints use `application/pdf` or a signed R2 URL.
- Every response includes `requestId` either in the body envelope or `X-Request-Id` header.
- List endpoints use cursor pagination: `?limit=25&cursor=...`; default 25, maximum 100.
- Dates are UTC ISO-8601 strings. Money uses `{ amountMinor: 125000, currency: "INR" }`.
- Mutating requests support `Idempotency-Key`; conflicting reuse returns `409`.
- Updates support `If-Match`/resource version where concurrent edits could overwrite data.

## Response and error shapes

```json
{
  "data": { "id": "uuid", "name": "Example" },
  "meta": { "requestId": "req_123" }
}
```

```json
{
  "error": {
    "code": "validation_failed",
    "message": "One or more fields are invalid",
    "fieldErrors": { "email": "must be a valid email" },
    "requestId": "req_123"
  }
}
```

Use `400` malformed input, `401` unauthenticated, `403` unauthorized/plan denied, `404` not found in the active tenant, `409` state/idempotency conflict, `413` payload too large, `422` domain validation, `429` rate limit, `500` unexpected error, and `503` dependency unavailable.

## Operational endpoints

The unversioned operational endpoints are defined in `api/openapi.yaml` and require no authentication:

```text
GET /healthz   # process liveness only
GET /readyz    # PostgreSQL and Redis readiness
GET /metrics   # Prometheus v0.0.4 metrics (optional Bearer METRICS_TOKEN)
```

Both return the effective request ID in `X-Request-Id` and the JSON envelope. `/readyz` returns `503 dependency_unavailable` when either dependency fails its bounded health check. The response identifies dependency status without exposing connection errors, hosts, credentials, or other secrets.

## Initial endpoint inventory

### Identity and business

```text
GET    /auth/csrf
POST   /auth/register
POST   /auth/login
POST   /auth/logout
POST   /auth/refresh
POST   /auth/verify-email
POST   /auth/resend-verification
POST   /auth/forgot-password
POST   /auth/reset-password
POST   /auth/change-password
GET    /me
PATCH  /me
GET    /me/invitations
POST   /me/invitations/{invitationId}/accept
GET    /me/sessions
DELETE /me/sessions/{sessionId}
POST   /me/sessions/revoke-others
GET    /businesses
POST   /businesses
GET    /businesses/{businessId}
PATCH  /businesses/{businessId}
GET    /businesses/{businessId}/members
POST   /businesses/{businessId}/invitations
PATCH  /businesses/{businessId}/members/{memberId}
DELETE /businesses/{businessId}/members/{memberId}
```

### Customers

```text
GET    /businesses/{businessId}/customers?q=&cursor=
POST   /businesses/{businessId}/customers
GET    /businesses/{businessId}/customers/{customerId}
PATCH  /businesses/{businessId}/customers/{customerId}
DELETE /businesses/{businessId}/customers/{customerId}   # archive semantics
GET    /businesses/{businessId}/customers/{customerId}/ledger
```

### Catalog and inventory

```text
GET    /businesses/{businessId}/products
POST   /businesses/{businessId}/products
GET    /businesses/{businessId}/products/{productId}
PATCH  /businesses/{businessId}/products/{productId}
DELETE /businesses/{businessId}/products/{productId}     # archive semantics
GET    /businesses/{businessId}/inventory
POST   /businesses/{businessId}/inventory/adjustments
GET    /businesses/{businessId}/products/{productId}/movements
```

### Sales, invoices, and payments

```text
GET    /businesses/{businessId}/orders
POST   /businesses/{businessId}/orders
GET    /businesses/{businessId}/orders/{orderId}
PATCH  /businesses/{businessId}/orders/{orderId}
POST   /businesses/{businessId}/orders/{orderId}/confirm
POST   /businesses/{businessId}/orders/{orderId}/process
POST   /businesses/{businessId}/orders/{orderId}/complete
POST   /businesses/{businessId}/orders/{orderId}/cancel
GET    /businesses/{businessId}/invoices
POST   /businesses/{businessId}/invoices
GET    /businesses/{businessId}/invoices/{invoiceId}
PATCH  /businesses/{businessId}/invoices/{invoiceId}    # drafts only
POST   /businesses/{businessId}/invoices/{invoiceId}/issue
POST   /businesses/{businessId}/invoices/{invoiceId}/void
GET    /businesses/{businessId}/invoices/{invoiceId}/pdf
POST   /businesses/{businessId}/invoices/{invoiceId}/share
GET    /businesses/{businessId}/payments
POST   /businesses/{businessId}/payments
GET    /businesses/{businessId}/payments/{paymentId}
POST   /businesses/{businessId}/payments/{paymentId}/allocations
GET    /businesses/{businessId}/payment-reminders
POST   /businesses/{businessId}/payment-reminders
POST   /businesses/{businessId}/payment-reminders/{reminderId}/cancel
```

### Dashboard and assistant

```text
GET    /businesses/{businessId}/dashboard/summary?from=&to=
GET    /businesses/{businessId}/dashboard/sales?granularity=day|week|month
GET    /businesses/{businessId}/dashboard/inventory
GET    /businesses/{businessId}/dashboard/customers
GET    /businesses/{businessId}/conversations
POST   /businesses/{businessId}/conversations
GET    /businesses/{businessId}/conversations/{conversationId}
DELETE /businesses/{businessId}/conversations/{conversationId}
POST   /businesses/{businessId}/conversations/{conversationId}/messages   # SSE
PATCH  /businesses/{businessId}/conversations/{conversationId}/messages/{messageId}/feedback
GET    /businesses/{businessId}/assistant/usage
POST   /businesses/{businessId}/assistant/actions/{actionId}/confirm
POST   /businesses/{businessId}/assistant/actions/{actionId}/cancel
```

### Plans and integrations

```text
GET    /plans
GET    /businesses/{businessId}/subscription
POST   /businesses/{businessId}/subscription/checkout
POST   /businesses/{businessId}/subscription/cancel
GET    /businesses/{businessId}/notifications
POST   /businesses/{businessId}/notifications/read-all
PATCH  /businesses/{businessId}/notifications/{notificationId}
DELETE /businesses/{businessId}/notifications/{notificationId}
GET    /businesses/{businessId}/notification-preferences
PATCH  /businesses/{businessId}/notification-preferences
GET    /businesses/{businessId}/notification-deliveries
GET    /businesses/{businessId}/outbox-events
POST   /businesses/{businessId}/outbox-events/{eventId}/replay
GET    /businesses/{businessId}/support-tickets
POST   /businesses/{businessId}/support-tickets
POST   /contact
POST   /webhooks/razorpay
```

## Authentication contract

Use secure cookies (`aibos_access_token` `SameSite=Lax`, `aibos_refresh_token` `SameSite=Strict`) for browser sessions, or short-lived Bearer JWTs (`Authorization: Bearer ...`) for API clients. Do not put refresh tokens in localStorage. `POST /auth/register` creates an `unverified` account and dispatches an email verification link without issuing active session tokens; `POST /auth/login` and `/businesses/**` require a verified active account (`403 email_not_verified` until verified). `POST /auth/resend-verification` supports both authenticated callers and unauthenticated `{ "email" }` requests (rate-limited per IP and account with anti-enumeration responses). Cookie-authenticated mutating requests (`POST`, `PUT`, `PATCH`, `DELETE` without an explicit `Authorization: Bearer` header) require double-submit CSRF protection: send `X-CSRF-Token` matching the `aibos_csrf_token` cookie issued on `GET /auth/csrf`, `/auth/login`, or `/auth/refresh`. Include the active business ID in the URL path and authorize it against membership every time.

## SSE assistant contract

`POST /messages` returns an SSE stream with events such as `message.started`, `text.delta`, `tool.preview`, `confirmation.required`, `tool.completed`, `message.completed`, and `error`. Each event has a conversation/message ID and can be replayed or resumed using a request ID. The server closes idle streams and records the final persisted state.

## Contract workflow

1. Extract the frontend mock types and examples.
2. Add schemas and examples to `api/openapi.yaml`.
3. Generate Go server interfaces and TypeScript client types.
4. Run contract tests in CI against handlers and a frontend fixture.
5. Treat breaking changes as a versioned migration, not an incidental handler edit.
