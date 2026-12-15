# Open product and technical decisions

Resolve these decisions before the affected schema/API is considered stable. Each item includes a safe default so implementation can continue in a branch while awaiting confirmation.

| Decision | Why it matters | Recommended default | Current status |
| --- | --- | --- | --- |
| When is stock deducted? | Changes order/invoice transaction and cancellation behavior | Reserve on order confirmation; deduct on fulfillment; compensate on cancellation | **Implemented** (orders reserve/deduct/release; standalone invoices deduct on issue & restore on void) |
| Are issued invoices editable? | Determines auditability and schema transitions | No; drafts editable, issued invoices void/credit-note only | **Implemented** (only `draft` invoices editable; issued invoices are immutable/voidable) |
| Tax/GST fields and calculations? | Affects totals, PDF, reporting, and future compliance | Store tax metadata and line-level amounts; support one configured tax regime initially | **Implemented** (line-level tax basis points & totals stored in schema; confirm multi-rate GST rules before expansion) |
| Credit notes/returns? | Needed for real-world corrections | Add after core issue/payment flow, but preserve extensible invoice states | **Deferred post-MVP** (invoice states extensible; void workflow implemented MVP) |
| Multiple stores/locations? | Changes every inventory uniqueness/index | Start single location; model nullable `location_id` if expansion is near-term | **Implemented** (`location_id` nullable on `inventory_balances`) |
| Negative stock allowed? | Affects sale validation and alerts | Reject by default, business setting can explicitly enable | **Implemented** (`allow_negative_stock` setting on `businesses`, defaults to `false`) |
| Currency scope? | Affects money and subscription pricing | One business currency, INR MVP; no FX conversion | **Implemented** (`INR` default per business, minor units stored as integers) |
| Payment collection versus manual recording? | Separates customer receivables from SaaS billing | Manual recording MVP; online customer collection later | **Implemented** (manual customer payments + Razorpay SaaS billing) |
| Invoice sharing channels? | Provider templates/consent/onboarding | Email first; WhatsApp only with opt-in and approved templates | **Implemented** (email verification/reset & share + customer WhatsApp opt-in checks) |
| WhatsApp provider/onboarding? | Determines integration contract and support | Meta WhatsApp Business Cloud API with sandbox/staging credentials | **Implemented** (Meta Cloud API adapter ready; requires production Meta app approval/credentials before launch) |
| Plan limits? | Required for entitlement enforcement and pricing | Put limits in database-configured plan rows, not code constants (seeded defaults in `00011_plans_and_subscriptions.sql`: Free ₹0 / 25 invoices / 25 AI / 2 team seats / 5 WhatsApp; Pro ₹499 / unlimited invoices / 200 AI / 5 team / 100 WhatsApp; Premium ₹1499 / unlimited invoices, team, WhatsApp / 1000 AI — confirm pricing/quotas before launch) | **Needs product sign-off** (seeded DB limits & server enforcement implemented; confirm commercial pricing and live Razorpay plan IDs before launch) |
| Free plan behavior after limit? | UX and billing conversion | Read-only/upgrade prompt; never delete or hide data | **Implemented** (`403 plan_limit_exceeded` on quota mutations; read APIs stay accessible) |
| Staff permissions? | Security and workflow | Owner grants named capabilities; conservative defaults | **Implemented** (`owner` / `staff` memberships & business RBAC checks) |
| Admin support access? | Privacy and audit | Time-bound, reason-coded, audited impersonation/support session | **Open (post-MVP admin)** (workspace `support_tickets` & public `contact` implemented; platform-admin impersonation UI/endpoints not yet exposed) |
| Customer deletion/retention? | Ledger and privacy conflict | Archive operational records; define export/delete policy with legal review | **Needs legal sign-off** (soft/archive patterns in place; automated export/anonymization workflow pending legal retention policy) |
| AI model/configuration? | Cost, latency, and regression behavior | Provider/model behind config; pin versions per environment and evaluate changes | **Implemented** (`AI_PROVIDER`, `GEMINI_MODEL`, `OPENAI_MODEL`, quotas & circuit breaker behind config) |
| AI write confirmation UX? | Prevents accidental financial/external actions | Human-readable preview, explicit confirm button, short expiry, version check | **Implemented** (`assistant_confirmations` single-use expiring confirm/cancel tokens) |
| API auth transport? | Frontend implementation and CSRF model | Secure cookie refresh session plus short-lived access token | **Implemented** (HttpOnly refresh cookie + CSRF double-submit token + `15m` Bearer JWT) |
| Availability/DR RPO? | Infrastructure cost and recovery promise | Keep one-hour RTO; choose explicit RPO (recommend 15 minutes with PITR) | **Needs infra sign-off** (`1h` RTO target; enable managed PostgreSQL continuous WAL PITR in production) |

## Decision record format

For each resolved item, record date, decision, alternatives considered, consequences, migration impact, and owner. If a decision changes an API or persisted state, add a versioned migration note and update the OpenAPI/ERD documents in the same change.

