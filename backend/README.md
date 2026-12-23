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

A change that weakens monitoring needs a person signed in to the dashboard, even with a write or admin key, because an agent may hold the key: changing retention, deleting a webhook, adding or changing an allowlist entry, adding, changing or deleting a custom pattern, changing a detector setting in the looser direction, lowering a failure-class severity, replacing or deleting a tool pin, switching off or raising the upload size limit, switching on or lowering the size limit for bodies that are not event uploads (`requests.record_body_limit_mb`), lowering the spending cap, loosening the budget ceiling (warning where it halted, a higher ceiling, or its alert sent elsewhere), changing an org-wide default, downgrading the plan, opening the billing portal (where the plan can be cancelled), removing the saved card and closing the account. A signed-in admin can allow API keys to make these changes for one project (`PUT /me/api-key-policy`, `{"may_weaken_monitoring": true}`), and the operator can make that the default for every project that has not decided with `MESEDI_API_KEYS_MAY_WEAKEN=1`. The same rule covers handing out the power to make these changes: making an admin or write key, inviting a member (any role) and changing a member's role need a signed-in person unless API keys are allowed to make them. Removing a member and revoking an invite do not. Locally, set it to let the dev key make them. An admin key revokes any key; a signed-in admin can make revoking a key that can send need a signed-in person for one project (`PUT /me/api-key-policy`, `{"revoking_sending_keys_needs_sign_in": true}`), so an agent holding an admin key cannot revoke its own key.

A tool pin (`PUT /me/tool-pins/{tool_name}/{kind}`) is the approved description or declared schema of a tool: a call that differs from it raises an alert, and while the pin exists the first-seen check and the history checks for that half of the tool's contract are skipped. A first pin can be made with a write or admin key, so by default a key can approve a changed tool this way and no alert is raised. A project can require that a pin made with a key be confirmed by a signed-in person before it silences those checks (`PUT /me/api-key-policy`, `{"key_pins_need_confirmation": true}`), and the operator can require it on every project with `MESEDI_KEY_PINS_NEED_CONFIRMATION=1`, which a project cannot switch off: on such a server a signed-in admin's request to switch the project's own setting off (`PUT /me/api-key-policy`, `{"key_pins_need_confirmation": false}`) is refused with 400 and a message naming `MESEDI_KEY_PINS_NEED_CONFIRMATION`, and nothing in that request is saved. With the requirement on, a pin made with a key is still accepted and its own check still runs, but the first-seen check and the history checks keep running too until a signed-in person confirms the pin (`POST /me/tool-pins/{tool_name}/{kind}/confirm` with `{"pinned_hash": "..."}`, the hash being confirmed, or by sending the same pin again signed in). A pin made by a signed-in person, and a pin equal to the tool's first-seen hash, need no confirmation. A pin made before the server recorded who made it counts as made with a key. One change raises one alert: when a call differs from the pin, the pin's alert is the one raised. An admin key may switch the requirement on; switching it off needs an admin signed in to the dashboard. `GET /me/tool-pins` shows who made each pin (`made_by_kind`: `person` or `api_key`, and `made_by_id`) and who confirmed it and when (`confirmed_by`, `confirmed_at`, empty until confirmed), and `GET /me/api-key-policy` shows the requirement (`key_pins_need_confirmation`, and `key_pins_need_confirmation_server` for the operator's).

### Requests with the session cookie

A browser sends the session cookie with a request from any page on the same site as the API, not only from the dashboard. So a request authenticated by the cookie (no `Authorization: Bearer` header) with a method other than `GET`, `HEAD` or `OPTIONS` is accepted only when it comes from the dashboard's own pages: when the browser marks it as sent by a page of any other origin (`Sec-Fetch-Site: same-site` or `cross-site`, or on a browser that does not send that header an `Origin` that is neither the dashboard's nor the API's own), it is refused with 403 before the session is looked up, and nothing is changed. `POST /auth/logout` is under the same rule: a request to it that the browser marks as sent by a page of another origin is refused with 403, and the person stays signed in. `GET /auth/session-handoff` is outside this rule: it is a `GET`, and it sets the session cookie in the browser of whoever presents a valid sign-in code, whichever page sent that browser there. The check is Go's `net/http.CrossOriginProtection`.

The dashboard is the origin in `MESEDI_DASHBOARD_URL`, and no other. With that unset it is `https://app.mesedi.ai`; a request that reached the API on this machine's own address (`localhost`, a loopback address) is also accepted from `http://localhost:3000`, `http://localhost:3001` and `http://127.0.0.1:3000`, so local development works with nothing set. The list is narrower than the CORS list on purpose: the marketing site and preview deployments may call the API from a browser but may not act with a person's session.

Not affected: a request with an API key, whatever page sends it; a program that is not a browser, which sends neither header; a page on the API's own address; and reads.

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

### Ending a run (`PATCH /executions/{id}`)

A `PATCH /executions/{id}` with a final status (`completed`, `crashed`, `halted`, `timeout` or `validation_failed`) saves the status and then runs the end-of-run checks: the detectors that read the whole run, the grouping of what they find, the report chain's verdict and the webhooks these raise.

- **The checks do not stop with their caller.** Once the status is saved the checks run on the server, not on the request. A caller that hangs up or stops waiting does not stop them. One set of checks has 5 minutes. If the checks meet a database error, pass their time limit, or the server stops while they run, the run stays marked as not checked and the background pass below runs them again. The pass does not try for ever: after 5 attempts it leaves the run not checked, and the run shows as `stopped` until its run end is sent again. Sending the webhooks is not covered by any of this. A finding that raises a webhook hands it to a step of its own, which runs apart from the checks, and neither the mark that a run is checked nor `checks_finished` waits for it. If that step meets a database error while it reads the project's webhooks, it logs an error (`webhook dispatch: failed to list webhooks`), the run is still marked as checked, and that notice is not sent, then or later.
- **The answer.** `{"ok": true, "execution_id": "...", "status": "...", "checks_finished": true}`. `"checks_finished": true` means the checks of the content this caller sent ran to the end, so a program that ends a run, is answered `true`, and then reads the run's failure groups finds them. `checks_finished` is `false` when the checks did not run to the end (the server will run them again), when the caller asked not to wait, and when a later run end was saved in this one's place before its checks had finished (that one's checks decide, and its own caller is told how they ended). A caller that waits is answered when its checks end. One whose run end was replaced while it still waited for the checks before it is answered `false`: the content it sent is not checked. It is answered at once when the run end that replaced it came to the same server process. When that run end was saved by another process, it is answered when its own process stops waiting for the run's lease: when it takes the lease, when another process has checked the run, or when the 5 minutes its own checks had are over.
- **Not waiting.** Send `Prefer: respond-async` and the answer comes as soon as the status is saved: 200, `"checks_finished": false`, and the response header `Preference-Applied: respond-async`. The checks run on.
- **Sent again.** The same run end sent again while its checks run joins them: it is answered when they end, nothing is saved a second time, and the checks run once. A run end with other content is saved and its checks run after the ones under way, never beside them.
- **More than one server process.** The same holds between the processes of one server. The process running a run's checks holds the run's lease: its name is saved with the run, in the same write that saved the run end or claimed the run, and it gives the lease up when its checks end. A process sent the same run end meanwhile saves nothing and starts nothing. Its caller is answered from the run's saved state, read twice a second: `"checks_finished": true` when the checks of the save it joined are marked finished, `false` when they ended without that, when a later run end was saved in that one's place, and after 5 minutes. A process sent a run end with other content saves it, and that run end's checks start in that process once the first process has given the lease up. The first set cannot mark the run as checked: the mark applies only to the very save its checks ran for. If the waiting process stops first, or 5 minutes pass, the background pass runs them. A process that stopped while it held a lease is passed over 6 minutes after its checks were last started.
- **Where it shows.** `GET /executions/{id}` on an ended run has `"checks": {"finished": true, "finished_at": "...", "waiting": false, "stopped": false}`: `waiting` means the checks are still to finish and will be run, `stopped` that they were started 5 times by a claim and the background pass gave up. `GET /v1/detector-status` has `"run_checks": {"waiting": 0, "stopped": 0}`, the project's ended runs in each state. The run's file from `GET /executions/{id}/export` carries, as its last member, `"checks": {"finished": false, "waiting": true, "stopped": false}` while the checks are not finished, with the values the detail gives. A file with no such member means the checks finished, or the run has none on record: it is still open, was created already ended, or ended before the server recorded this.
- **The background pass.** Once a minute each server process looks for ended runs whose checks did not finish and were last started more than 6 minutes ago, and runs their checks one run at a time, each with the memory a run end is charged. A run is claimed in the database with one write that only one process can win. The claim is a lease with a time limit, not a lock. Every lease is stamped and judged by one clock, never by the clocks of the server processes: the database's own on Postgres, and on SQLite, where every process runs on the machine that holds the file, that machine's. So a process whose clock is wrong takes no lease that is still in use. What a lease cannot rule out: a process that is frozen, not stopped, for more than 6 minutes can still be running a run's checks when another process takes the run over. After 5 attempts a run is left as it is, an error is logged (`giving up on a run's checks`), and the run shows as `stopped`. An attempt is a start of the checks by a claim: the pass's, or that of a run end that waited for another process's lease. The start a saved run end makes itself is not counted. Sending the run end again starts over.
- **Whose turn it is in the pass.** The pass serves projects in turn, so one project's runs do not stand in front of another's. The projects that have runs to check are taken in the order of their ids, one run each, the project's longest waiting run, and then the same again from the first. A pass gives at most 20 turns and looks at no more than 800 projects; the next pass, a minute later, goes on where it stopped. A project whose run's checks fail, at once or by using their whole 5 minutes, has had its turn like any other, and the pass goes on to the next project. The failing project is then left alone for 2 minutes, then 4, then 8, then 15 each time, until one of its runs is checked to the end; its other runs wait with it. Each server process keeps these waits for itself, in memory. The bound: behind other projects' runs, a run waits for at most one turn of each other project that has runs to check, however many runs those projects have and whether their checks finish or fail, and one minute more for every pass that ends before the run is reached. One turn is at most the wait for memory (1 minute) and one set of checks (5 minutes), with the pass's few database calls around them and, on a server that sends runs to an OpenTelemetry collector, up to 30 seconds for that. So the wait does not grow with the number of runs a project has. It does grow with the number of projects that have runs to check, because a process checks one run at a time. When the database fails the pass's own calls (the list of waiting runs, a run's size, a claim), the pass stops, and the wait before the next pass doubles, up to 15 minutes, until a pass goes through. Checks that fail never cause that.
- **Checks run a second time.** A finding links a run to its failure group once, however often it is found, and a finding about secrets in the run end's own text is saved once. A second run of the checks can still: reopen a failure group that was resolved in between and move its last-seen time; send a webhook again for a project that asked for one on every occurrence, and miss the first-occurrence webhook when the first set stopped between grouping and sending; count an allowlist or custom pattern match again; record a second "setting could not be read" system event; and judge the checks that look at a window of time or at the project's most recent data (model drift, cost velocity, provider incident, approval timeouts and rejections, covert coordination, tool drift, first-seen tools) against a later moment than the run's end.
- **Runs ended earlier.** A run that ended before the server recorded this (before migration 075) is marked as checked at its end time. A run created already ended, with `POST /executions`, has no end-of-run checks and shows `"finished": false` with neither `waiting` nor `stopped`.

### The stop stream (`GET /executions/{id}/halt-stream`)

A server-sent-events stream. The SDK of a run wrapped with a budget opens one to hear a stop: one given with `POST /executions/{id}/halt`, or by a budget ceiling set to halt.

- **What it sends.** Its headers and a first comment line (`: subscribed execution=...`) at once, then a comment line (`: keepalive`) every 15 seconds while nothing happens.
- **A stop.** `event: halt` with `data: {"reason": "..."}`, and the stream ends. A stop goes to the streams of that run, in that run's project, that are open on the same server process at that moment. It is not kept for a stream that connects later, and `POST /executions/{id}/halt` answers 404 when no stream is open.
- **The lifetime cap.** A stream is ended one hour after it opened. It says so first, with `event: stream-end` and `data: {"reason":"max_lifetime"}`, and then ends. Nothing was lost: the client connects again. A stop given in the same moment is sent as the stop, not as this event. A client that knows only `halt` passes over the event like any other it does not know; the Python SDK 0.14.2 and the TypeScript SDK 0.16.2 do, and stop listening when the stream ends, as they always did.
- **A client that leaves** is sent nothing more.

### Request size and memory limits

- **Request body:** each project's keys may send a body of at most `requests.body_limit_mb` megabytes, measured after decompression, 8 until the project changes it, and at most the operator's ceiling, `MESEDI_MAX_BODY_MB` (8 unless set; `0` means no ceiling). Requests made before there is a key (sign-up, sign-in and its second step, a magic link, an email check, an invite's acceptance, Stripe's notices) are limited to 1 MB. On a server whose memory budget is under 192 MB the limit for them is lower, the budget divided by 192 (349525 bytes at 64 MB), because that is the largest such body the server can check within the memory these requests may hold; a sign-up is checked up to a little less, because its project name is counted apart (see the memory budget below). A larger body is refused with 413 and a message naming the limit.
- **Bodies that are not event uploads:** off unless set. `MESEDI_MAX_RECORD_BODY_MB` sets a smaller limit, in MB after decompression, for every body sent with a key or a session that is not an event upload (`POST /events`): a run's start, its end, a settings change. A project may set a lower one of its own with `requests.record_body_limit_mb`, and cannot set one above the operator's. A larger body is refused whole with 413 naming the limit and both settings, before anything of it is saved. With neither set the general limit above applies to these bodies exactly as before. Such a body holds 97 times its size from the memory budget while it is checked (itself, and 96 times more), so at the default budget one above about 1.3 MB is more than its project's half and is checked alone while another project asks (see the memory budget below); a limit of 1 MB keeps every one of them under that half.
- **Waiting uploads:** `MESEDI_UPLOAD_QUEUE` requests of a project may wait beyond its scan lanes (default 4; `off` for no cap); one more waits up to 5 seconds and is then answered 429 with `Retry-After`.
- **Memory budget:** what requests hold in memory, across all projects, is limited to `MESEDI_UPLOAD_MEMORY_MB` (default 256; `0` for no budget): request bodies, the checking of each at its measured cost, and every read of a whole run or of a list (of runs, keys, webhooks, invites and the like). While another project asks, one project may hold at most `MESEDI_UPLOAD_MEMORY_SHARE` percent of it (default 50); requests made before there is a key hold at most an eighth of it together, 32 MB at the default. Such a request holds 24 times its body's size while it is handled (the body, and 23 times more), so one of 1 MB holds 24 MB and two of that size are handled one after the other. Two texts in these requests are checked for secrets whole and hold 73 times their own size more while that is done: the project name of a sign-up, which is cleaned of secrets first and then, if it is still longer than 80 bytes, refused with 400 (`project name must be 80 characters or fewer`; a long name is never cut down), and the message that names a field an invite's acceptance does not have. Together that is never more than 97 times the body. One of these requests that could never fit in the eighth is refused with 413 and a message that says why, and is not answered 429: a body over the limit above, and a sign-up or an acceptance whose text is too large to check beside its body, with the text's size and the largest the server can check in a request of that size (at the default budget a project name over 114912 bytes in a sign-up of 1 MB, and a sign-up that is nearly all project name over about 338 KB). When that text is 1024 bytes or less, the request and not the text is what is too large, and the 413 says that instead: it gives the request's size, the text's size and the largest request the server can check with a text of that size. This happens only at a budget of 192 MB or less, where the eighth is what limits these bodies: at 64 MB the other requests made before there is a key are checked up to 349525 bytes, a sign-up with a project name of 6 bytes up to 349507 bytes, and one with a name of 80 bytes up to 349282 bytes. At the default budget these bodies are limited to 1 MB, which leaves 8 MB of the eighth for the text, so a sign-up with a short name is checked up to that limit. Nothing of a request refused this way is saved. One that fits, but not while others hold the eighth, waits up to 5 seconds and is then answered 429 with `Retry-After`. A request that needs more than the whole budget, or more than its project's share while another asks, is checked alone: new requests wait up to 5 seconds while work under way finishes; 5 seconds in, any request still holding memory is stopped and answered 429 with Retry-After, with nothing of it saved, and an export still being sent is ended, unless `MESEDI_UPLOAD_MEMORY_WAIT_FOR_ALL=1`. A request is stopped this way only before it saves anything, and one that was stopped saves nothing afterwards. Once a request has begun to save it is not stopped: it runs to its end and gets its own answer. So an event upload (`POST /events`) is stopped only before the first of its saves, never between them, and a run end (`PATCH /executions/{id}` with a final status) only before its status is saved. Once a run end's status is saved, its checks run on the server with memory of their own. The request checked alone waits for the work it cannot stop to end, and is itself answered 429 with Retry-After when that work outlasts its wait. After each request checked alone the next waits at least 2 seconds, or as long as that one took, and a project does not get two in a row while another asks.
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
| `MESEDI_DASHBOARD_URL` | `--dashboard-url` | _(empty)_ | Public origin of the dashboard (`http://localhost:3000` in local development). Set it on every server. Links in emails (confirm, sign-in, team invites) point at it, the session hand-off (`GET /auth/session-handoff`) redirects back to it, webhook deep-links use it, browsers on its origin may call the API, in addition to the fixed origins in `internal/api/cors.go`, and only its pages may change anything with the session cookie (see "Requests with the session cookie"). Empty: email links and the hand-off use `https://app.mesedi.ai`, webhook links use the request's own host, invite links have no origin, no further origin is allowed, and the pages that may act with the session cookie are those of `https://app.mesedi.ai` (and, on a request that reached the API on this machine's own address, `http://localhost:3000`, `http://localhost:3001` and `http://127.0.0.1:3000`) |
| `RESEND_API_KEY`, `MESEDI_MAIL_FROM` | | _(empty: no email)_ | Send email (confirm links, sign-in links, invites and notices) through Resend, from this sender. Without `RESEND_API_KEY` the server sends nothing and writes each email it would have sent, its link included, to its own log at info level, in a record whose message starts `mail not sent`. Anyone who can read that log can use the link: a sign-in link signs them in as that person, a confirm link confirms the address, an invite link joins the team. See `MESEDI_LOG_UNSENT_MAIL` |
| `MESEDI_LOG_UNSENT_MAIL` | | _(empty: on)_ | Only matters without `RESEND_API_KEY`. It decides one thing: what the log record of an unsent email holds (the record whose message starts `mail not sent`). On (unset, `1` or `true`): that record holds the email whole, link included, so a server with no mail service can confirm an address, sign in by email and join a team by invite from its first start, and anyone who can read the log can use those links. `0` or `false`: that record says only that an email of a given kind was not sent, with no link, no code and no address; set it when the log is shipped elsewhere or read by people who must not be able to sign in as others. Confirming an address, signing in by email and joining a team by invite then need a mail service: an invite's link is then in no log, and the answer to the person who sent the invite does not carry it either. Any other value (`off` or `no`, for example) stops the server at start, with a mail service or without one: it writes one error that names the setting, the value and the accepted values, and exits with code 1 before it opens its database. The setting changes no other log record. Whatever its value, these info records still carry an email address: `signup ok`, `signin ok`, `magic-link: sent`, `magic-link: no account for email (silent 202)`, `email-verify resend ok` and `session handoff redeemed` carry the person's address, and `invite created` carries the invited address |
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
| `MESEDI_MAX_RECORD_BODY_MB` | | `0` (none) | The most a body that is not an event upload may be (a run's start, its end, a settings change), in MB after decompression, when that is less than the general limit; a project may set a lower one with `requests.record_body_limit_mb`. `0` or unset: the general limit applies. A value that is not a whole number from 0 to 1048576 (`1MB` or `1.5`, for example) stops the server at start: it writes one error that names the setting, the value and the accepted values, and exits with code 1 before it opens its database |
| `MESEDI_API_KEYS_MAY_WEAKEN` | | _(empty: off)_ | `1` lets API keys make changes that weaken monitoring on every project that has not set its own choice; otherwise they need a signed-in person (see "API keys and roles") |
| `MESEDI_KEY_PINS_NEED_CONFIRMATION` | | _(empty: off)_ | `1` makes a tool pin made with an API key, on every project, silence the first-seen check and the history checks only after a signed-in person confirms it; off, each project decides (`api_keys.key_pins_need_confirmation`), and by default a pin silences them at once (see "API keys and roles"). `1` or `true` is on, `0`, `false` or unset is off; any other value (`yes` or `on`, for example) stops the server at start: it writes one error that names the setting, the value and the accepted values, and exits with code 1 before it opens its database |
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
