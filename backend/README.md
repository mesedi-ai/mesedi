# Mesedi backend

Go HTTP service that ingests AI agent execution telemetry, runs detection engines, and surfaces alerts via webhook + dashboard.

**Status:** v1. The hosted API (api.mesedi.ai, on Fly.io) has been paused since 19 October 2026 while Mesedi Cloud is in private beta. Self-hostable from this directory.

## Quickstart (local development)

Prerequisites: Go 1.21 or later (`brew install go` on macOS). go.mod asks for Go 1.27.5, and Go downloads that version automatically on first run.

```bash
cd backend

# First run only: fetch deps
go mod download

# Run the service with the local dev project switched on
# (creates mesedi-dev.db, runs migrations, creates the dev project and key)
MESEDI_DEV_BOOTSTRAP=1 go run ./cmd/api
```

`MESEDI_DEV_BOOTSTRAP=1` is for local development only. Without it, the dev project is not created, and the dev key below is removed on start if it exists, because its value is public. It is ignored on Fly.

### Verify `/health` (public, no auth)

```bash
curl http://localhost:8080/health
# Expected: {"ok":true,"service":"mesedi-backend","version":"0.0.1","time":"..."}
```

### Verify auth-required endpoints

With `MESEDI_DEV_BOOTSTRAP=1`, the server creates a fixed API key for testing, with a verified local owner email so the requests below are accepted. **This key is non-secret and is hardcoded, never use it for anything other than local development.**

```bash
# The dev API key
DEV_KEY="mesedi_sk_dev_local_only"

# Create an execution (requires Authorization: Bearer ...)
curl -X POST http://localhost:8080/executions \
  -H "Authorization: Bearer $DEV_KEY" \
  -H "Content-Type: application/json" \
  -d '{"execution_id":"exec-001","status":"started","sdk_language":"python"}'

# Send a batch of events
curl -X POST http://localhost:8080/events \
  -H "Authorization: Bearer $DEV_KEY" \
  -H "Content-Type: application/json" \
  -d '[{"event_id":"evt-001","execution_id":"exec-001","event_type":"llm_call","sequence":1,"timestamp":"2026-05-14T14:00:00Z","payload":{"model":"claude-opus-4-6"}}]'

# Mark execution completed
curl -X PATCH http://localhost:8080/executions/exec-001 \
  -H "Authorization: Bearer $DEV_KEY" \
  -H "Content-Type: application/json" \
  -d '{"status":"completed","duration_ms":1234,"total_tokens_in":50,"total_tokens_out":200}'
```

Requests without `Authorization: Bearer` are rejected with 401. Requests with an unrecognized key are rejected with 401. Requests with the wrong project_id in the body (vs the auth-context project_id) are rejected with 403.

### API keys and roles

Each key has a role. **Send only** (`ingest`) can send runs and events (`POST /executions`, `PATCH /executions/{id}`, `POST /events`) and listen for halts (`GET /executions/{id}/halt-stream`), and nothing else: give it to the agent. **Read** can view runs, findings and settings and cannot send or change anything. **Write** can also send and change settings. **Admin** can also manage keys, members and billing. A key made without naming a role (`POST /api-keys`, or a customer key on `POST /admin/api-keys`) is send only. A key made before roles existed, with no role and no member behind it, keeps working as admin; the dev key above is one. A key stored with no role but with a member behind it keeps acting with that member's role.

`POST /signup` returns two keys: `api_key`, a send-only key for the agent (with `key_prefix` and `api_key_role: "ingest"`), and `admin_api_key`, an admin key for the person (with `admin_key_prefix`). Before the send-only key, `api_key` was the only key and could do everything.

A change that weakens monitoring needs a person signed in to the dashboard, even with a write or admin key, because an agent may hold the key: changing retention, deleting a webhook, adding or changing an allowlist entry, adding, changing or deleting a custom pattern, changing a detector setting in the looser direction, lowering a failure-class severity, replacing or deleting a tool pin, switching off or raising the upload size limit, lowering the spending cap, loosening the budget ceiling (warning where it halted, a higher ceiling, or its alert sent elsewhere), changing an org-wide default, downgrading the plan, opening the billing portal (where the plan can be cancelled), removing the saved card and closing the account. A signed-in admin can allow API keys to make these changes for one project (`PUT /me/api-key-policy`, `{"may_weaken_monitoring": true}`), and the operator can make that the default for every project that has not decided with `MESEDI_API_KEYS_MAY_WEAKEN=1`. The same rule covers handing out the power to make these changes: making an admin or write key, inviting a member (any role) and changing a member's role need a signed-in person unless API keys are allowed to make them. Removing a member and revoking an invite do not. Locally, set it to let the dev key make them. An admin key revokes any key; a signed-in admin can make revoking a key that can send need a signed-in person for one project (`PUT /me/api-key-policy`, `{"revoking_sending_keys_needs_sign_in": true}`), so an agent holding an admin key cannot revoke its own key.

### Wire-format version (`X-Mesedi-Schema-Version`)

The Mesedi SDK SHOULD send `X-Mesedi-Schema-Version: 1` on every request to the protected ingest endpoints. The backend's current policy is "enforced if present":

- Header missing → request accepted (assumed to be the current version; soft-mode for local curl smoke tests and the bring-up flow).
- Header present and equals `1` → request accepted.
- Header present and not `1` → rejected with 400 and a message naming the supported version(s).

Smoke-test the negative path:

```bash
# Should return 400 with an informative error.
curl -X POST http://localhost:8080/executions \
  -H "Authorization: Bearer mesedi_sk_dev_local_only" \
  -H "X-Mesedi-Schema-Version: 99" \
  -H "Content-Type: application/json" \
  -d '{"execution_id":"exec-schema-test","status":"started"}'
```

Once the real SDK ships with the header set by default, the policy tightens to "missing → 400" too, at that point any unversioned caller is a legacy bug worth surfacing loudly.

### Rate limiting (per-project token bucket)

Every authenticated request consumes 1 token from the calling project's bucket. The defaults are:

- **Burst capacity:** 100 tokens (each project starts with a full bucket)
- **Refill rate:** 10 tokens / second

A well-behaved SDK (events buffered client-side, flushed in batches of ~100 every few hundred ms) never sees a 429. An infinite-loop agent without backoff hits 429 within ~10 seconds.

Every response (200 and 429 alike) includes the standard headers:

- `X-RateLimit-Limit`, bucket capacity
- `X-RateLimit-Remaining`, tokens left after this request
- `X-RateLimit-Reset`, Unix timestamp when the bucket would refill to full

On 429, AWS-style `Retry-After: 1` is also set.

Smoke-test the limit:

```bash
# Inspect headers on a single request:
curl -i -X POST http://localhost:8080/executions \
  -H "Authorization: Bearer mesedi_sk_dev_local_only" \
  -H "X-Mesedi-Schema-Version: 1" \
  -H "Content-Type: application/json" \
  -d '{"execution_id":"exec-rl-headers","status":"started"}' \
  2>&1 | grep -i "HTTP\|ratelimit\|retry"

# Burst test: fire 200 requests, count status codes.
# Expect ~100-140 200s and ~60-100 429s (depends on how fast curl runs).
DEV_KEY="mesedi_sk_dev_local_only"
for i in $(seq 1 200); do
  curl -s -o /dev/null -w "%{http_code}\n" \
    -X POST http://localhost:8080/executions \
    -H "Authorization: Bearer $DEV_KEY" \
    -H "X-Mesedi-Schema-Version: 1" \
    -H "Content-Type: application/json" \
    -d "{\"execution_id\":\"exec-rl-$i\",\"status\":\"started\"}"
done | sort | uniq -c
```

Storage is in-memory today (single-instance only). Per-project overrides will eventually come from columns on the `projects` table; multi-instance deployments will swap the in-memory map for a Redis-backed implementation behind the same interface.

### Request size and memory limits

- **Request body:** each project's keys may send a body of at most `requests.body_limit_mb` megabytes, measured after decompression, 8 until the project changes it, and at most the operator's ceiling, `MESEDI_MAX_BODY_MB` (8 unless set; `0` means no ceiling). Requests made before there is a key are limited to 1 MB. A larger body is refused with 413 and a message naming the limit.
- **Waiting uploads:** `MESEDI_UPLOAD_QUEUE` requests of a project may wait beyond its scan lanes (default 4; `off` for no cap); one more waits up to 5 seconds and is then answered 429 with `Retry-After`.
- **Memory budget:** what requests hold in memory, across all projects, is limited to `MESEDI_UPLOAD_MEMORY_MB` (default 256; `0` for no budget): request bodies, the checking of each at its measured cost, and every read of a whole run or of a list (of runs, keys, webhooks, invites and the like). While another project asks, one project may hold at most `MESEDI_UPLOAD_MEMORY_SHARE` percent of it (default 50); requests made before there is a key hold at most an eighth of it together. A request that needs more than the whole budget, or more than its project's share while another asks, is checked alone: new requests wait up to 5 seconds while work under way finishes; 5 seconds in, any request still holding memory is stopped and answered 429 with Retry-After, with nothing of it saved, and an export still being sent is ended, unless `MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL=1`. After each request checked alone the next waits at least 2 seconds, or as long as that one took, and a project does not get two in a row while another asks.
- **Run size:** `MESEDI_MAX_RUN_MB` limits the total size of a run's saved event payloads, each event counting 1 KB more for its record (default 0, no limit); a project may set a lower limit of its own with `requests.run_size_limit_mb`. An event that would take its run past the limit is refused, with the reason, and the rest of the upload is saved. Uploads to the same run take turns, so together they cannot pass it.

## Building without internet access

The SQLite driver (`modernc.org/sqlite` and its libraries) is served from
gitlab.com, and every module normally comes through proxy.golang.org. On a
machine that can reach neither, pack the modules on a connected machine
from a clean checkout:

```bash
python3 tools/backend_module_bundle.py
```

It writes `mesedi-backend-modules-<commit>.tar.gz` and prints its SHA-256.
On the other machine, from a checkout of the same commit:

```bash
mkdir -p /tmp/mesedi-modules
tar -xzf mesedi-backend-modules-<commit>.tar.gz -C /tmp/mesedi-modules
cd backend
GOPROXY=file:///tmp/mesedi-modules/download GOSUMDB=off go build ./...
```

Go checks every module it reads from the file against `backend/go.sum`
from the checkout, so a file with an altered module is refused with
"checksum mismatch". The file holds modules only: the machine needs the
Go version in `go.mod`, or newer, already installed. CI builds the
backend this way on every push.

## Configuration

12-factor environment variables. Copy `.env.example` to `.env` and fill in values when needed. Flags override env vars.

| Variable | Flag | Default | Purpose |
|---|---|---|---|
| `MESEDI_PORT` | `--port` | `8080` | TCP port the HTTP server binds to |
| `MESEDI_LOG_LEVEL` | `--log-level` | `info` | `debug` / `info` / `warn` / `error` |
| `MESEDI_DB_URL` | `--db-url` | `file:./mesedi-dev.db` (with WAL and foreign keys on) | SQLite connection string, used when `MESEDI_DB_URL_POSTGRES` is empty |
| `MESEDI_DB_URL_POSTGRES` | `--db-url-postgres` | _(empty)_ | Postgres connection string; when set, the backend uses Postgres |
| `MESEDI_DASHBOARD_URL` | `--dashboard-url` | _(empty)_ | Public origin of the dashboard (`http://localhost:3000` in local development). Set it on every server. Links in emails (confirm, sign-in, team invites) point at it, the session hand-off (`GET /auth/session-handoff`) redirects back to it, webhook deep-links use it, and browsers on its origin may call the API, in addition to the fixed origins in `internal/api/cors.go`. Empty: email links and the hand-off use `https://app.mesedi.ai`, webhook links use the request's own host, invite links have no origin, and no further origin is allowed |
| `RESEND_API_KEY`, `MESEDI_MAIL_FROM` | | _(empty: no email)_ | Send email (confirm links, sign-in links, invites and notices) through Resend, from this sender. Without `RESEND_API_KEY` the server sends nothing and writes each email it would have sent, its link included, to its own log at info level, in a record whose message starts `mail not sent` |
| `MESEDI_SIGNIN_SECRET` | | _(empty: off)_ | Shared with the dashboard's server, which presents it to `POST /signin`, `GET /magic-link/verify` and `POST /auth/2fa-verify` to open a session for a person who signed in. A long random secret: whoever holds it can sign in as anyone |
| `MESEDI_ANCHOR_SIGNING_KEY` | | _(empty: chain off)_ | ECDSA P-256 private key (PEM) that signs each hourly checkpoint published on Sigstore's public log. A secret; publish only its public key |
| `MESEDI_REKOR_URL` | | `https://rekor.sigstore.dev` | The Rekor log to anchor on |
| `MESEDI_OTS_CALENDARS` | | public calendars | OpenTimestamps calendars for the Bitcoin anchor, comma separated; `off` turns it off |
| `MESEDI_REFUSE_UNCOMPARED_RESENT_ENDS` | | _(empty: off)_ | `1` refuses with 409 a run start sent again for a run saved before 18 December 2026 whose start fields match but whose end differs from the run as it is now; off, it is answered with the saved status and a warning is logged, since such runs kept nothing of what was first sent |
| `MESEDI_MAX_BODY_MB` | | `8` | The most any project may allow for one request body sent with a key, in MB, after decompression; `0` means no ceiling |
| `MESEDI_UPLOAD_QUEUE` | | `4` | Requests of a project that may wait beyond its scan lanes; `off` for no cap |
| `MESEDI_UPLOAD_MEMORY_MB` | | `256` | Memory all requests may hold together, in MB; `0` for no budget |
| `MESEDI_UPLOAD_MEMORY_SHARE` | | `50` | Percent of that budget one project may hold while another asks, 1 to 100 |
| `MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL` | | _(empty: off)_ | `1` makes a request checked alone wait for every other request to finish, instead of stopping, 5 seconds in, every request that still holds memory |
| `MESEDI_MAX_RUN_MB` | | `0` (none) | The most a run's saved event payloads may total, in MB, each event counting 1 KB more |
| `MESEDI_API_KEYS_MAY_WEAKEN` | | _(empty: off)_ | `1` lets API keys make changes that weaken monitoring on every project that has not set its own choice; otherwise they need a signed-in person (see "API keys and roles") |
| `MESEDI_STRIPE_SECRET_KEY`, `MESEDI_STRIPE_WEBHOOK_SECRET`, `MESEDI_STRIPE_TEAM_PRICE_ID` | | _(empty: no payments)_ | With all three set the server takes payments and applies Mesedi Cloud's plan limits: the run quota and billing cap, the retention cap and the 7-day window a new project starts with, the gate and monthly count on AI explanations, team invites, the audit log and the request record on Team and above only, and the per-plan caps on detector settings. With any of them unset it applies none of these: retention is whatever each project sets, up to 3650 days or indefinite, and detector settings get the highest caps. Request size limits, the upload memory budget, rate limits and key roles apply either way |

## Directory layout

```
backend/
├── cmd/
│   └── api/
│       └── main.go              # binary entry point
├── internal/
│   ├── api/                     # HTTP handlers, middleware, routing
│   ├── config/                  # 12-factor config loader
│   ├── events/                  # event type definitions (LLMCall, ToolCall, etc.)
│   └── store/
│       └── migrations/          # Postgres schema migrations (SQL files)
├── go.mod
├── .env.example
├── .gitignore
└── README.md
```

## Status

All failure-class detectors are live: 20+ named classes (24 detector signatures, counting the loop sub-variants: identical-call, similar-call, step-count, time-budget). See `internal/severity/severity.go` for the canonical list. Failure-group deduplication, webhook escalation on first occurrence, hard-halt with local budgets + SSE remote channel, multi-agent topology tracking, human-in-the-loop lifecycle, and OpenTelemetry parallel emission are all shipped.

Postgres is the primary storage backend in production. SQLite is supported for single-node self-hosting via the `MESEDI_DB_URL` `file:` scheme. The store interface abstracts both behind the same call shape.

Framework adapters ship across both SDKs: LangChain, LangGraph, OpenAI Agents SDK, and CrewAI in Python; LangGraph, OpenAI Agents SDK, and the Vercel AI SDK in TypeScript.
