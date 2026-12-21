# Mesedi

**Guardians for autonomous AI agents.**

Mesedi observes agent executions in production and detects 20+ named failure classes: loops, runaway costs, prompt-injection attacks, validator failures, drift, silent tool failures, data leakage, context overflow, semantic loops, MCP tool drift, multi-agent cascading failures and coordination deadlocks, HITL timeouts, sandbox escapes, and more. We cluster related failures so the same problem doesn't page you a hundred times, and notify you out-of-band via webhook the first time a new failure class appears. Per-failure-class canonical fix descriptions (Tier 1 Playbooks) ship in the dashboard.

Mesedi observes out-of-band via a one-line SDK wrap. We never reach into your agent's process. The SDK includes an optional hard-halt feature: the customer configures local budgets (input tokens, output tokens, wall-clock time, or step count) and the SDK enforces them at safe boundaries. Operators can also trigger a halt remotely from the dashboard. Mesedi never decides to halt your agent on its own. A Mesedi outage cannot break your production agent.

## Repository layout

This is a monorepo. Each top-level directory is independently buildable; cross-directory changes (e.g. backend wire-format updates that ripple to both SDKs) land as single atomic commits.

```
backend/         Go HTTP service. Ingests telemetry, runs the
                 failure-class detectors, dedupes into failure_groups,
                 serves the dashboard, fires webhooks on first
                 occurrence of a new failure class. SQLite for
                 single-instance self-host; Postgres for production
                 multi-tenant.
sdk-python/      Python SDK shipped to PyPI as `mesedi`. @wrap +
                 @tool decorators, AsyncShipper, provider auto-
                 instrument for Anthropic / OpenAI / Cohere /
                 Gemini (incl. Vertex) / Ollama, hard-halt with
                 budgets + SSE remote channel, LangGraph and
                 OpenAI Agents SDK integrations. Optional
                 `[langchain]` / `[crewai]` extras for framework
                 adapters.
sdk-typescript/  TypeScript / Node SDK shipped to npm as `mesedi`.
                 Feature-parity with Python: wrap()/tool(),
                 AsyncShipper, provider patch for Anthropic /
                 OpenAI / Cohere / Gemini (incl. Vertex) / Ollama,
                 hard-halt + SSE. Framework adapters under
                 `mesedi/integrations/` for LangChain.js,
                 LangGraph, OpenAI Agents SDK, Vercel AI SDK, and
                 Mastra.
branding/        Logo and favicon assets.
```

The customer-facing marketing site, pricing, signup, and live dashboard live in a separate repository: [`mesedi-ai/mesedi-web`](https://github.com/mesedi-ai/mesedi-web). Hosted at https://mesedi.ai.

## Local quickstart

Prerequisites:

- Go 1.21 or later (go.mod asks for 1.27.4, which Go downloads automatically)
- Python 3.9+
- Node 18+
- A local SQLite (bundled, no install)

Start the backend (Terminal 1):

```bash
cd backend
MESEDI_DEV_BOOTSTRAP=1 go run ./cmd/api
```

`MESEDI_DEV_BOOTSTRAP=1` creates the local dev project and its public key, which the sandboxes below use. Use it for local development only; see `backend/README.md`.

Run a sample Python agent (Terminal 2):

```bash
cd sdk-python
python3 -m pip install -e .
python3 sandbox/real_agent.py
```

Or run a sample TypeScript agent (Terminal 2):

```bash
cd sdk-typescript
npm install
npm run build
npm run test:sandbox
```

Open the dashboard:

```
http://localhost:8080/ui/
```

You should see executions, events, failure groups, the playbook surface per failure class, the webhook escalation page, and the API-key management page. Local dev API key, created only with `MESEDI_DEV_BOOTSTRAP=1`: `mesedi_sk_dev_local_only`. It works as an admin key. A change that weakens monitoring, such as deleting a webhook, needs a signed-in person unless API keys are allowed to make it; locally, start the server with `MESEDI_API_KEYS_MAY_WEAKEN=1` to make it with this key (see `backend/README.md`, "API keys and roles").

## Status

All twenty-plus failure-class detectors are live across the Mesedi detector categories (lifecycle, cost, semantic, multi-agent, HITL, security, cross-tenant). Hard-halt with local budgets plus SSE remote channel, dashboard with collapse-by-class view, operator Halt button, webhook escalation on first-occurrence, provider auto-instrumentation across Anthropic / OpenAI / Cohere / Gemini / Ollama, framework adapters for LangChain (Python + JS) / LangGraph / OpenAI Agents / Vercel AI SDK / Mastra / CrewAI, OpenTelemetry parallel emission, and per-failure-class Tier 1 Playbooks.

**Mesedi Cloud, the hosted version, has been paused since 19 October 2026 and is in private beta.** Its API is stopped and it is not taking signups; design partners can write to hello@mesedi.ai. When it runs, the backend is on Fly.io and the dashboard on Cloudflare Workers. Self-hosting works today: instructions are in `backend/README.md`.

## Documentation

Each subdirectory has its own README:

- [`backend/README.md`](backend/README.md): backend runbook, configuration, schema versioning, rate limiting
- [`sdk-python/README.md`](sdk-python/README.md): Python SDK API, framework adapters, hard-halt
- [`sdk-typescript/README.md`](sdk-typescript/README.md): TypeScript SDK API, framework adapters (LangChain.js / LangGraph / OpenAI Agents / Vercel AI SDK / Mastra), hard-halt

## License

Mesedi is licensed as **MIT-core + Enterprise Edition** (the same shape used by
PostHog).

- Everything outside the [`ee/`](ee/) directory is **MIT-licensed**. See
  [`LICENSE`](LICENSE). You can self-host, modify, and use the core of
  Mesedi in production at no cost, with no artificial usage caps.
- The [`ee/`](ee/) directory contains enterprise-only features under a
  separate proprietary license. See [`ee/LICENSE.md`](ee/LICENSE.md) and
  [`ee/README.md`](ee/README.md) for the scope, policy, and what production
  use of EE features requires.

The MIT-licensed core is the full product: every failure-class detector,
the full SDK surface, the full dashboard, no seat caps, no retention caps,
no artificial usage limits. The `ee/` directory is where features aimed at
enterprise procurement (SAML SSO, advanced RBAC, seat management, SLA
reporting, compliance packs) will live as they ship. At the time of the
initial `ee/` scaffold commit this directory is intentionally empty.
