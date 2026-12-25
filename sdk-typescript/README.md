# Mesedi TypeScript SDK

**Status:** live on npm.

**Hosted service:** when this version was released, in November 2026,
Mesedi Cloud (`api.mesedi.ai`) was paused and in private beta, and its API
did not answer requests. Point the SDK at a backend you run yourself with
`baseUrl`; the self-host guide is at https://mesedi.ai/docs/self-host.

The TypeScript companion to `sdk-python/`. The core surface matches
(`configure()`, `wrap()`, `tool()`, `emitLlmCall()`, the event shipper,
fail-open posture); the framework adapters differ (Python has CrewAI,
TypeScript has Mastra and the Vercel AI SDK). Built on Node 18+ `http`/`https`,
`AsyncLocalStorage`, and `node:zlib` for opt-in gzip compression of
request bodies above 1 KB. **Zero runtime dependencies.** Compresses
or not transparently; small calls ship uncompressed as before.

## Install

```bash
npm install mesedi
```

## API

```typescript
import { configure, wrap, tool, flush } from "mesedi";

configure({
  apiKey: "mesedi_sk_...",
  baseUrl: "http://localhost:8080",
});

// Define a tool. Observed when called from inside a wrap()'d function.
// Pass `description` if your agent framework shows one to the model,
// see "Tool descriptions" below.
const searchWeb = tool(
  { name: "search_web", description: "Search the web. Returns a list of results." },
  async (q: string) => {
    return ["result1", "result2"];
  },
);

// Wrap an agent function. Records start/complete/crash automatically.
const runAgent = wrap(async (query: string) => {
  const results = await searchWeb(query);
  return `found ${results.length} results`;
});

await runAgent("pickleball");

// At end-of-script, flush any in-flight events:
await flush();
```

Give the agent a **send-only key**: it can send runs and events and
listen for halts, and nothing else, so an agent that is tricked or
taken over cannot read your record or change your settings with it.
Signup returns one as `api_key` (and an admin key, `admin_api_key`,
for you); you can create more on the dashboard's API keys page. The
SDK needs no other access.

## What lands at the backend

For each `wrap()`-decorated call:

- **On entry:** `POST /executions` (status=started, sdk_language=typescript,
  sdk_version set from package.json).
- **On normal return:** `PATCH /executions/{id}` (status=completed,
  duration_ms, ended_at).
- **On thrown error:** `PATCH /executions/{id}` (status=crashed,
  crash_signature). The original error is then re-thrown with its
  original stack.

For each `tool()`-decorated call (from inside a `wrap()`):

- `POST /events` with event_type=tool_call, sequence number from the
  surrounding execution's context, payload includes tool_name +
  sanitized args + status + result_summary (or exception fields).

All HTTP is async via a single in-process queue + a `setInterval`
drainer. Network failures during observation never throw back into the
wrapped agent: the SDK is fail-open, so a Mesedi outage never breaks your
code or holds your process open. It is not silent, though. At exit the SDK
waits at most `shutdownTimeoutMs` (default 5000; set it in `configure()`)
for telemetry not yet delivered, then prints one `console.warn` saying how
many items were not delivered and to which backend. `stats()` reports
delivery counts at any time.

## Tool descriptions

`tool()` accepts an optional `description`. Pass the same string you
give your agent framework as the tool's description:

```typescript
const lookupDocs = tool(
  {
    name: "lookup_docs",
    description: "Look up documentation for a library. Returns the doc snippet.",
  },
  async (library: string) => ({ library, snippet: "..." }),
);
```

**Why it is worth passing.** A tool's contract has two halves: the
shape it returns, and the description the model reads when deciding
whether and how to call it. Mesedi's `tool_schema_drift` detector
watches both, but it can only watch the second one if the SDK sends it.
When a tool's description changes away from a stable baseline, you get
a failure group with a signature like `lookup_docs:desc:1a2b3c4d`.

That matters most under MCP, where descriptions come from a
third-party server and are not sanitised. It is the mechanism behind
CVE-2026-75130 (Context7 MCP server, published 2026-08-18): a
compromised server puts instructions in what reads to the model as
help text, the agent follows them, and the tool's return shape never
changes. Without the description, nothing about that call looks
unusual.

The Python SDK reads `__doc__` automatically. TypeScript has no
docstring the runtime can read, so here it has to be passed
explicitly. If you skip it, the field is omitted entirely rather than
sent as an empty string, and description drift simply never fires for
that tool. Nothing else changes.

Descriptions are truncated at 2000 characters with an inline
`...[truncated]` marker. Mesedi compares them with the description it
first recorded for the tool and with the tool's recent history, and
scans them for injected instructions; a match keeps a short passage
around it as evidence.

## Changes, MCP calls, signing and spend (0.12.0)

**Where a run may make changes.** Declare it near the start of a run,
and report what each tool call changed; the backend's effect_aliasing
check flags a change to a place not declared, or reached by a tool not
listed for it:

```typescript
import { declareEffects, recordEffects, tool } from "mesedi";

declareEffects([
  { destination: "github.com/acme/app", via: ["pushBranch"] },
  "s3://acme-reports/*",
]);

const pushBranch = tool(async function pushBranch(repo: string) {
  // ...
  recordEffects(`github.com/${repo}`);
  return "ok";
});
```

**MCP calls** take `toolDescription` (the description the server
advertises) and `effects` in `emitMcpCall(server, method, { ... })`.

**Report chaining** is automatic: every report carries the fingerprint
of the one sent before it in the same run, and the run-finished message
declares the last one, so the backend can tell when a report was
removed, changed or slipped in. **Signing** is optional, for a
reporting process the agent cannot reach:
`configure({ reportSigner: ed25519Signer("k1", privateKeySeed) })`.
Register the public key in the dashboard; only a signed-in admin can.

**Egress addresses.** An address with a host, an all-digit port and a
later `@` (`https://host:8080/a@b`) is recorded as `unreadable`, because
it cannot be told apart from one carrying a password. If your addresses
never carry passwords, pass `addressesNeverContainPasswords: true` to
`configure` (or set `MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS=1`).

**Backend version.** TypeScript 0.12.0 sends new fields that a Mesedi
backend older than 17 November 2026 refuses (it rejects unknown fields),
so upgrade the backend first if you host your own.

## A stop listener that reconnects, and the wait at the end of a run (0.17.0)

**The stop listener reconnects.** A run wrapped with a budget listens
for a stop sent for it. Until 0.17.0 the listener ended for
good the first time its connection closed, failed or was refused, and
said so only through `console.debug`, so behind a proxy that drops idle
connections a stop sent later never reached the agent. From 0.17.0 it
connects again whenever the stream closes, errors, or brings no complete
line for 45 seconds (the server sends a keepalive line every 15). The 45
seconds count from the last complete line, not from the last byte, and
a line that passes 1 MiB without ending is given up at once. A stream
that was connected for at least 5 seconds and then closes or goes
silent is connected again at once, with no wait, so behind a proxy that
closes each connection after a while the listener is connected nearly
all the time. After an attempt that fails to connect, or a stream that
ends within 5 seconds of connecting, it waits up to 1 second the first
time and up to 30 seconds between later attempts. It goes on for as
long as the run is going, and ends with the run; it
never holds the process open afterwards. An answer that trying again
cannot change (400, 401, 403, 404) ends it. The listener counts itself
connected only when the answer is the stop stream itself: status 200,
`Content-Type: text/event-stream`, and as its first line the comment
every server sends once the stream is registered
(`: subscribed execution=...`). A 200 answer that is anything else, such
as a proxy's sign-in page, is a failed attempt like any other. The first time the
connection is lost or refused, the SDK prints one `console.warn` for
that run. It says what becomes of a stop sent while the listener is not
connected, which depends on the server. A server that keeps stops saves
the stop on the run and sends it when the listener connects again, for
as long as the run is going. A server from before stops were kept does
not save it, and that stop never reaches the run. The warning has the
same words with either server, because nothing on the stream tells the
SDK which of the two it is connected to. A stop the server kept can be
the first thing on a stream, right after its first line, on the first
connection or on a later one; it stops the run like any other stop.
Reconnecting, and any later loss, goes to
`console.info`, with one exception: after the warning, a stream that
was connected for at least 5 seconds and is connected again at once
prints nothing unless the debug setting is on, so a run behind a proxy
that closes each connection every few seconds does not print two lines
each time for hours. If that reconnect fails, the loss goes to
`console.info` like any other.

The server ends every stream after one hour, and says so on the stream
before it closes it. That is not a lost connection: the listener
connects again at once and prints nothing unless the debug setting is
on, with no warning. If that new connection fails, the warning above
follows as for any other loss. A server from before that notice closes
the stream at the hour without it, so with such a server a run longer
than one hour gets the warning at the hour.

**The listener's detail lines and the debug setting.** What the listener
does attempt by attempt is a detail line: one for every attempt that
fails to connect, one for a stream that closes or is cut off, one for
every reconnect at once after the run's warning, one for the planned
end of a stream at the hour, one for a stream given up at a limit. The
SDK prints none of them by default.

- `configure({ debug: true })` (or `MESEDI_DEBUG=1`) prints each detail
  line through `console.info`, beginning with `[mesedi.halt_stream]`.
  The variable switches the setting on when it is `1`, `true` or `yes`,
  in capitals or not; anything else, or no variable, leaves it off. A
  value passed to `configure` wins over the variable. The setting
  governs the stop listener's detail lines and nothing else.
- Whatever the setting, the SDK prints the one `console.warn` for the
  run, the `console.info` lines for a connection that is later lost
  again, connected again or refused, and one `console.info` line when a
  stop arrives whose data cannot be read: the run is still stopped, with
  the reason given as "remote halt".

**The wait at the end of a run.** The server answers the end of a run
after its checks of that run, and the SDK waits for that answer
(`timeoutMs`, 10 seconds by default, up to four attempts). That default
has not changed. The answer says whether the checks finished. When it
says they did (`"checks_finished": true`), every failure group the
checks found for the run is saved. When it says they did not, or when
the SDK was told not to wait, the server goes on with the checks
afterwards, and the run's detail shows its checks as not finished until
they are done. When an answer the SDK waited for says they did not, the
SDK prints one `console.info` line. A server from before
`checks_finished` leaves it out of its answer, and the SDK then prints
nothing about the checks. On a very long run the checks can take longer
than the wait. Two things are new:

- `configure({ waitForChecks: false })` (or `MESEDI_WAIT_FOR_CHECKS=0`)
  asks the server to answer as soon as the run is saved; the server goes
  on with the checks after that answer. The SDK then sends
  `Prefer: respond-async` on run ends and on nothing else. It needs a
  backend that knows the header; an older one ignores it and answers
  after its checks, as before.
- When every attempt at a run end was sent and not answered within the
  wait, the warning now says so ("the run end was sent, and the server
  had not answered within the wait ... The run may already be saved and
  still being checked") and no longer says the request failed.
  `stats()` still counts it under `retriesExhausted`, because the SDK
  could not confirm the delivery.

## Hidden and glued keys, and Hugging Face keys (0.15.0)

From 0.15.0 the SDK also finds a key that is hidden or glued to other
text: one with an invisible character inside it (a zero-width space or
soft hyphen), with a character written as an HTML code (`&#103;`,
`&lowbar;`) or a percent code (`%5F`), and one glued to a letter, digit
or underscore (`id_ghp_...`). The decoding is a fixed list, identical in
the backend and both SDKs, so a report the SDK signs is never rewritten
by the backend. It does not fold Unicode letters, whose tables differ
between runtimes. A seventeenth rule finds Hugging Face keys (`hf_` or
`api_org_` followed by 30 or more letters or digits).

## Every value scanned for secrets (0.14.0)

From 0.14.0 the SDK scans every value of every report for secrets:
every string, object key and number, at any depth, in every kind of
report. Until then it scanned a fixed list of fields, so a secret in any
other field was sent in clear: the text form of a tool's answer
(`result_summary`), a memory write, a checkpoint. Text the SDK shortens
to keep a report small is cleaned before it is cut, so a cut cannot
leave a piece of a secret too short to match. The backend scans the
same way. This covers secrets that match Mesedi's rules; anything else
is sent as it is.

## Secrets removed before sending, and refused reports (0.13.0)

**Secrets matching the rules are removed before sending.** Before a
report is chained and sent, the SDK replaces anything matching Mesedi's
built-in secret rules (API keys, tokens, private keys, card numbers, US
social security numbers) with `[REDACTED:<rule>]`, with the same rules
the backend uses on arrival (`spec/dlp_redaction_test_vectors.json`). In
0.13.0 only a fixed list of fields was scanned; see the section above.
The report's fingerprint, and its signature when you sign, then covers
exactly what Mesedi stores, so the evidence checker verifies a redacted
report fully. The backend still raises the `data_leakage` alert for each
secret removed and still scans every report, with your custom rules too.

**Refused reports are reported.** When Mesedi refuses a report inside a
batch it accepted (for example, signed with a key an admin revoked), the
SDK prints one `console.warn` per batch with the count and the first reason, and
`stats().refusedReports` counts them; `stats().complete` is
false while any were refused. Backends older than 30 November 2026 do
not name refused reports, so nothing is counted against them.

## Optional: hard-halt with local budgets

Cap a single execution across four axes: input tokens, output tokens,
wall-clock seconds, and step count. Pass any subset; unset fields impose
no limit on that axis. When any budget is exceeded, the SDK throws
`MesediHalt` at the next safe boundary (between LLM calls, tool calls,
or explicit `checkpoint()`s), never mid-call, so `try`/`finally` cleanup
runs and open resources release.

```typescript
import { wrap } from "mesedi";

export const myAgent = wrap(
  {
    budget: {
      maxWallClockSeconds: 600,   // 10 min real time
      maxSteps: 30,                // 30 tool/LLM/checkpoint boundaries
      maxTokensIn: 200_000,
      maxTokensOut: 50_000,
    },
  },
  async (query: string) => { /* ... */ },
);
```

When a budget is supplied, the SDK also opens an SSE subscription to
`GET /executions/{id}/halt-stream`. Operators can halt a running
execution from the dashboard. If the SSE connection fails or goes
silent (backend unreachable, 5xx, network partition, a proxy that drops
it), the SDK prints one `console.warn` for the run and keeps
reconnecting while the run is going; an answer that trying again cannot
change (400, 401, 403, 404) ends the listener with that warning (see
the 0.17.0 section above). Either way the wrapped agent keeps running
with local budgets still enforced client-side. Mesedi never decides to
halt on its own; operator intent or your own budget rules are the only
triggers. `MesediHalt` carries an
internal Symbol marker so `wrap()` detects it even if user code
accidentally re-wraps it via `throw new Error(...)`.

## Framework integrations

Adapter modules under `mesedi/integrations/*` translate each framework's
native callback or hook surface into Mesedi telemetry. They're optional;
importing `mesedi` itself never requires any framework to be installed.

Currently shipping: **LangChain.js**, **LangGraph**, **OpenAI Agents
SDK**, **Vercel AI SDK**, and **Mastra**. Each peer dependency is
opt-in.

### LangGraph

```typescript
import { configure, wrap } from "mesedi";
import { instrumentLangGraph } from "mesedi/integrations/langgraph";

configure({ apiKey: process.env.MESEDI_API_KEY! });

let graph = buildMyGraph().compile();
graph = instrumentLangGraph(graph);

export const runMyGraph = wrap(async (question: string) => {
  const result = await graph.invoke({ question });
  return result.answer;
});
```

`instrumentLangGraph` returns the same graph with its invoke methods
patched, so re-assigning in place is the intended usage. It emits
`llm_call` and `tool_call` events plus a `checkpoint` at every node
entry, labeled with the node name, so the dashboard timeline shows the
graph's flow alongside per-step detail.

### OpenAI Agents SDK

```typescript
import { configure, wrap } from "mesedi";
import { MesediRunHooks } from "mesedi/integrations/openai_agents";
import { Agent, Runner } from "@openai/agents";

configure({ apiKey: process.env.MESEDI_API_KEY! });

export const runMyAgent = wrap(async (question: string) => {
  const result = await Runner.run(
    triageAgent,
    question,
    { hooks: new MesediRunHooks() },
  );
  return result.finalOutput;
});
```

`MesediRunHooks` implements the SDK's `RunHooks` interface. It emits a
`checkpoint` on every agent start and end, an `agent_handoff` on every
transfer between agents, and a `tool_call` per tool invocation.

It does **not** emit `llm_call` events, because the Agents SDK dispatches
model calls through its own runner and exposes no per-call hook. The
detectors that read `llm_call` (drift, identical-call and similar-call
loops, cost velocity) therefore do not fire on an OpenAI-Agents-only
deployment.

### Vercel AI SDK

If your agent uses Vercel's `ai` package (`generateText`, multi-step
ReAct with `tools` + `maxSteps`), you don't have to wrap every tool by
hand. `wrapGenerateText` is a one-line higher-order function that
returns a drop-in replacement for `generateText` with Mesedi telemetry
side effects.

```typescript
import { configure, wrap, flush } from "mesedi";
import { wrapGenerateText } from "mesedi/integrations/vercel_ai";
import { generateText } from "ai";
import { openai } from "@ai-sdk/openai";

configure({ apiKey: process.env.MESEDI_API_KEY! });

const generateTextM = wrapGenerateText(generateText);

export const runAgent = wrap(
  { name: "support-triage" },
  async (question: string) => {
    const result = await generateTextM({
      model: openai("gpt-4o"),
      prompt: question,
      tools: { lookup, search },
      maxSteps: 5,
    });
    return result.text;
  },
);
```

Per invocation, the wrapper emits:

- One `llm_call` event per step (Vercel's multi-step ReAct surfaces
  intermediate reasoning + final answer on `result.steps`). Model id,
  user message, system prompt, token usage, response text, all
  captured in the standard Mesedi wire format.
- One `tool_call` event per tool invocation in each step. Pairs
  `result.toolCalls[i]` to `result.toolResults` by `toolCallId`,
  detects failure mode (missing result OR `result.error` field) and
  records `status=failed` with `exception_type` / `exception_message`.

Detectors (drift, identical/similar-call loops, tool-failures,
cost-velocity, prompt-injection) see the same wire format as a
hand-written `mesedi` instrumentation produces.

`ai` is declared as an **optional peer dependency**. Installing
`mesedi` doesn't require it. If your project already has `ai`
installed for `generateText`, the integration just works.

Only `generateText` is wrapped today. `streamText` and `generateObject`
are not currently supported; use hand-instrumentation with
`emitLlmCall()` (from 0.11.0) / `tool()` for those code paths.

## Releases

This SDK is published to npm via OIDC Trusted Publishing from the
`release-sdk-typescript.yml` GitHub Actions workflow, with no long-lived
NPM_TOKEN secret. Every release carries an npm provenance attestation
linking it to a specific commit in `mesedi-ai/mesedi`.

To cut a new release, bump `version` in `package.json`, commit, then:

```bash
git tag -a sdk-typescript-v0.X.Y -m "Release sdk-typescript v0.X.Y"
git push origin sdk-typescript-v0.X.Y
```

The workflow installs, builds, and publishes with `--provenance`.
