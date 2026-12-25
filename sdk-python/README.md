# Mesedi Python SDK

**Status:** live on PyPI.

**Hosted service:** when this version was released, in November 2026,
Mesedi Cloud (`api.mesedi.ai`) was paused and in private beta, and its API
did not answer requests. Point the SDK at a backend you run yourself with
`base_url=`; the self-host guide is at https://mesedi.ai/docs/self-host.

The Mesedi SDK observes autonomous AI agent runs and ships them to the Mesedi
backend for failure-class detection and analysis. The v1 surface:

- `mesedi.configure(api_key=...)`: set up the module-level client
- `@mesedi.wrap`: decorate any function as an "agent execution". The SDK
  records start, completion (or crash), wall-clock duration, and a stable
  crash signature suitable for grouping identical exceptions, plus the
  exception's class name for the crash allowlist. From 0.9.0 it also works
  on `async def` functions (earlier versions recorded a 0 ms run), and a
  wrap opened inside another records the outer run as its parent.
- `mesedi.emit_llm_call(...)`: report a model call by hand, for providers
  the built-in patches don't cover. From 0.9.0 it takes `provider=` and
  `error_class=` for failed calls.
- `@mesedi.tool`: decorate any function as an observed tool call. Emits
  `tool_call` events into the surrounding execution context, including
  the function's docstring (see "Tool descriptions" below).
- Framework adapters for LangChain, LangGraph, OpenAI Agents SDK, and CrewAI (see below).

## Install

```bash
pip install mesedi
```

## Quickstart

```python
import mesedi

mesedi.configure(api_key="mesedi_sk_...")

@mesedi.wrap
def run_my_agent(query: str) -> str:
    # ... your agent logic here ...
    return "answer"

run_my_agent("hello")
```

For a self-hosted or local backend, pass `base_url=` (for example
`base_url="http://localhost:8080"`). Without it, the SDK posts to
`https://api.mesedi.ai`, the hosted service (see the note at the top).

Give the agent a **send-only key**: it can send runs and events and
listen for halts, and nothing else, so an agent that is tricked or
taken over cannot read your record or change your settings with it.
Signup returns one as `api_key` (and an admin key, `admin_api_key`,
for you); you can create more on the dashboard's API keys page. The
SDK needs no other access.

## What lands in the backend

For each `@wrap`-decorated call:

- **On entry:** `POST /executions` with `execution_id`, `status="started"`,
  `sdk_language="python"`, `sdk_version` (from `mesedi.__version__`).
- **On normal return:** `PATCH /executions/{id}` with `status="completed"`,
  `ended_at`, `duration_ms`.
- **On exception:** `PATCH /executions/{id}` with `status="crashed"`,
  `crash_signature` (SHA-256-derived stable hash of exception type + top
  of traceback), then the original exception is re-raised.

Network failures during observation never block the wrapped function: the
SDK is fail-open, so a Mesedi outage never breaks your code. It is not
silent, though. At exit the SDK waits at most `shutdown_timeout` seconds
(default 5; set it in `mesedi.configure()`) for telemetry not yet delivered,
then logs one warning saying how many items were not delivered and to which
backend. `mesedi.stats()` reports delivery counts at any time.

## Tool descriptions

`@mesedi.tool` reads the decorated function's docstring and sends it as
`tool_description` on each `tool_call` event. Nothing to configure:

```python
@mesedi.tool
def lookup_docs(library: str) -> dict:
    """Look up documentation for a library. Returns the doc snippet."""
    return {"library": library, "snippet": "..."}
```

**Why this exists.** A tool's contract has two halves: the shape it
returns, and the description the model reads when deciding whether and
how to call it. Mesedi's `tool_schema_drift` detector watches both.
When a description changes away from a stable baseline you get a
failure group with a signature like `lookup_docs:desc:1a2b3c4d`,
distinct from a return-shape change so you can tell which half moved.

That matters most under MCP, where descriptions come from a
third-party server and are not sanitised. It is the mechanism behind
CVE-2026-75130 (Context7 MCP server, published 2026-08-18): a
compromised server puts instructions in what reads to the model as
help text, the agent follows them, and the tool's return shape never
changes. Without the description, nothing about that call looks
unusual.

Two details worth knowing:

- The docstring is read **at call time**, not when the decorator runs.
  A description swapped at runtime, which is exactly what a
  compromised MCP server does, is therefore visible.
- A tool with no docstring omits the field entirely rather than
  sending an empty string, and description drift never fires for it.
  Nothing else changes.

Descriptions are truncated at 2000 characters with an inline
`...[truncated]` marker. Mesedi compares them with the description it
first recorded for the tool and with the tool's recent history, and
scans them for injected instructions; a match keeps a short passage
around it as evidence.

## Changes, MCP calls, signing and spend (0.10.0)

**Where a run may make changes.** Declare it near the start of a run,
and report what each tool call changed; the backend's effect_aliasing
check flags a change to a place not declared, or reached by a tool not
listed for it:

```python
mesedi.declare_effects([
    {"destination": "github.com/acme/app", "via": ["push_branch"]},
    "s3://acme-reports/*",
])

@mesedi.tool
def push_branch(repo: str) -> str:
    ...
    mesedi.record_effects(f"github.com/{repo}")
    return "ok"
```

**MCP calls** take `tool_description=` (the description the server
advertises) and `effects=` on `mesedi.emit_mcp_call(...)`.

**Report chaining** is automatic: every report carries the fingerprint
of the one sent before it in the same run, and the run-finished message
declares the last one, so the backend can tell when a report was
removed, changed or slipped in. **Signing** is optional, for a
reporting process the agent cannot reach:
`mesedi.configure(report_signer=mesedi.ed25519_signer("k1", private_key_bytes))`
(`pip install "mesedi[signing]"`). Register the public key in the
dashboard; only a signed-in admin can.

**Egress addresses.** An address with a host, an all-digit port and a
later `@` (`https://host:8080/a@b`) is recorded as `unreadable`, because
it cannot be told apart from one carrying a password. If your addresses
never carry passwords, pass `addresses_never_contain_passwords=True` to
`configure` (or set `MESEDI_ADDRESSES_NEVER_CONTAIN_PASSWORDS=1`).

**Spend outside monitored runs**, a stolen key included, never reaches
Mesedi. `mesedi-spend-check --provider anthropic --days 30` compares
your provider's bill with what Mesedi saw, on your computer; the
provider admin key is read from the environment and sent only to the
provider. It reads Mesedi's figure with a read, write or admin Mesedi
key, not the agent's send-only key.

**Backend version.** Python 0.10.0 sends new fields that a Mesedi
backend older than 17 November 2026 refuses (it rejects unknown fields),
so upgrade the backend first if you host your own.

## A stop listener that reconnects, and the wait at the end of a run (0.15.0)

**The stop listener reconnects.** A run wrapped with a budget listens
for a stop sent for it. Until 0.15.0 the listener ended for
good the first time its connection closed, failed or was refused, and
said so only at debug level, so behind a proxy that drops idle
connections a stop sent later never reached the agent. From 0.15.0 it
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
long as the run is going, and ends with the run. An
answer that trying again cannot change (400, 401, 403, 404) ends it.
The listener counts itself connected only when the answer is the stop
stream itself: status 200, `Content-Type: text/event-stream`, and as its
first line the comment every server sends once the stream is registered
(`: subscribed execution=...`). A 200 answer that is anything else, such
as a proxy's sign-in page, is a failed attempt like any other.
The first time the connection is lost or refused, the SDK logs one
warning for that run on the `mesedi.halt_stream` logger. It says what
becomes of a stop sent while the listener is not connected, which
depends on the server. A server that keeps stops saves the stop on the
run and sends it when the listener connects again, for as long as the
run is going. A server from before stops were kept does not save it,
and that stop never reaches the run. The warning has the same words
with either server, because nothing on the stream tells the SDK which
of the two it is connected to. A stop the server kept can be the first
thing on a stream, right after its first line, on the first connection
or on a later one; it stops the run like any other stop.
Reconnecting, and any later loss, is logged at info level, with one
exception: after the warning, a stream that was connected for at least
5 seconds and is connected again at once is logged at debug level only,
so a run behind a proxy that closes each connection every few seconds
does not log two lines each time for hours. If that reconnect fails,
the loss is logged at info level like any other.

The server ends every stream after one hour, and says so on the stream
before it closes it. That is not a lost connection: the listener
connects again at once and logs it only at debug level, with no warning.
If that new connection fails, the warning above follows as for any other
loss. A server from before that notice closes the stream at the hour
without it, so with such a server a run longer than one hour gets the
warning at the hour.

**The wait at the end of a run.** The server answers the end of a run
after its checks of that run, and the SDK waits for that answer
(`timeout`, 10 seconds by default, up to four attempts). That default
has not changed. The answer says whether the checks finished. When it
says they did (`"checks_finished": true`), every failure group the
checks found for the run is saved. When it says they did not, or when
the SDK was told not to wait, the server goes on with the checks
afterwards, and the run's detail shows its checks as not finished until
they are done. When an answer the SDK waited for says they did not, the
SDK logs one line at info level on the `mesedi.shipper` logger. A server
from before `checks_finished` leaves it out of its answer, and the SDK
then logs nothing about the checks. On a very long run the checks can
take longer than the wait. Two things are new:

- `mesedi.configure(wait_for_checks=False)` (or
  `MESEDI_WAIT_FOR_CHECKS=0`) asks the server to answer as soon as the
  run is saved; the server goes on with the checks after that answer.
  The SDK then sends `Prefer: respond-async` on run ends and on nothing
  else. It needs a backend that knows the header; an older one ignores
  it and answers after its checks, as before.
- When every attempt at a run end was sent and not answered within the
  wait, the warning now says so ("the run end was sent, and the server
  had not answered within the wait ... The run may already be saved and
  still being checked") and no longer says the request failed.
  `mesedi.stats()` still counts it under `retries_exhausted`, because
  the SDK could not confirm the delivery.

## Hidden and glued keys, and Hugging Face keys (0.13.0)

From 0.13.0 the SDK also finds a key that is hidden or glued to other
text: one with an invisible character inside it (a zero-width space or
soft hyphen), with a character written as an HTML code (`&#103;`,
`&lowbar;`) or a percent code (`%5F`), and one glued to a letter, digit
or underscore (`id_ghp_...`). The decoding is a fixed list, identical in
the backend and both SDKs, so a report the SDK signs is never rewritten
by the backend. It does not fold Unicode letters, whose tables differ
between runtimes. A seventeenth rule finds Hugging Face keys (`hf_` or
`api_org_` followed by 30 or more letters or digits).

## Every value scanned for secrets (0.12.0)

From 0.12.0 the SDK scans every value of every report for secrets:
every string, object key and number, at any depth, in every kind of
report. Until then it scanned a fixed list of fields, so a secret in any
other field was sent in clear: the text form of a tool's answer
(`result_summary`), a memory write, a checkpoint. Text the SDK shortens
to keep a report small is cleaned before it is cut, so a cut cannot
leave a piece of a secret too short to match. The backend scans the
same way. This covers secrets that match Mesedi's rules; anything else
is sent as it is.

## Secrets removed before sending, and refused reports (0.11.0)

**Secrets matching the rules are removed before sending.** Before a
report is chained and sent, the SDK replaces anything matching Mesedi's
built-in secret rules (API keys, tokens, private keys, card numbers, US
social security numbers) with `[REDACTED:<rule>]`, with the same rules
the backend uses on arrival (`spec/dlp_redaction_test_vectors.json`). In
0.11.0 only a fixed list of fields was scanned; see the section above.
The report's fingerprint, and its signature when you sign, then covers
exactly what Mesedi stores, so the evidence checker verifies a redacted
report fully. The backend still raises the `data_leakage` alert for each
secret removed and still scans every report, with your custom rules too.

**Refused reports are reported.** When Mesedi refuses a report inside a
batch it accepted (for example, signed with a key an admin revoked), the
SDK logs one warning per batch with the count and the first reason, and
`mesedi.stats().refused_reports` counts them; `stats().complete` is
false while any were refused. Backends older than 30 November 2026 do
not name refused reports, so nothing is counted against them.

## Optional: hard-halt with local budgets

Cap a single execution across four axes: input tokens, output tokens,
wall-clock seconds, and step count. Pass any subset; unset fields impose
no limit on that axis. When any budget is exceeded, the SDK raises
`MesediHalt` at the next safe boundary (between LLM calls, tool calls,
or explicit `checkpoint()`s), never mid-call, so `try`/`finally` cleanup
runs and open resources release.

```python
from mesedi import wrap, Budget

@wrap(budget=Budget(
    max_wall_clock_seconds=600,   # 10 min real time
    max_steps=30,                  # 30 tool/LLM/checkpoint boundaries
    max_tokens_in=200_000,
    max_tokens_out=50_000,
))
def my_agent(query: str):
    ...
```

When a budget is supplied, the SDK also opens an SSE subscription to
`GET /executions/{id}/halt-stream`. Operators can halt a running
execution from the dashboard. If the SSE connection fails or goes
silent (backend unreachable, 5xx, network partition, a proxy that drops
it), the SDK logs one warning for the run and keeps reconnecting while
the run is going; an answer that trying again cannot change (400, 401,
403, 404) ends the listener with that warning (see the 0.15.0 section
above). Either way the wrapped agent keeps running with local budgets
still enforced client-side. Mesedi never decides to halt on its own;
operator intent or your own budget rules are the only triggers.
`MesediHalt` inherits from `BaseException` (not `Exception`), so broad
`except Exception` handlers do not swallow it.

## Framework integrations

If your agent is built on LangChain, LangGraph, the OpenAI Agents SDK, or
CrewAI, you don't have to wrap every function with `@mesedi.tool` by hand.
Adapter modules under `mesedi.integrations.*` translate each framework's
native callback or hook surface into Mesedi telemetry. They're **optional**:
importing `mesedi` itself never requires any framework to be installed.

The pattern is the same across frameworks: your function gets `@mesedi.wrap`
for the execution boundary, and a one-line adapter does the in-execution
event emission.

### LangChain

```bash
pip install mesedi[langchain]
```

```python
import mesedi
from mesedi.integrations.langchain import MesediCallbackHandler

@mesedi.wrap
def run_agent(question: str) -> str:
    chain = build_chain()
    result = chain.invoke(
        {"input": question},
        config={"callbacks": [MesediCallbackHandler()]},
    )
    return result["output"]
```

The callback handler subscribes to LangChain's standard `on_llm_start` /
`on_llm_end` / `on_tool_start` / `on_tool_end` (etc.) hooks and emits
`llm_call` and `tool_call` events with the same wire format as a
hand-written `mesedi.emit_llm_call()` + `@mesedi.tool` pair. Detectors
(drift, identical/similar-call loops, tool-failures, cost-velocity,
prompt-injection) see no difference.

### LangGraph

LangGraph builds on `langchain-core`, so the LangGraph handler subclasses
the LangChain one. Install the `langchain` extra alongside LangGraph
itself; there is no separate `mesedi[langgraph]` extra.

```bash
pip install mesedi[langchain] langgraph
```

```python
import mesedi
from mesedi.integrations.langgraph import instrument_langgraph

graph = build_my_graph()              # a CompiledStateGraph
graph = instrument_langgraph(graph)   # patched in place

@mesedi.wrap
def run_my_graph(question: str) -> str:
    result = graph.invoke({"question": question})
    return result["answer"]
```

`instrument_langgraph` patches `invoke`, `ainvoke`, `stream` and
`astream` to inject the handler into the callback config, without
discarding callbacks you already pass. It returns the same graph object,
so re-assigning in place is the intended usage. Alongside `llm_call` and
`tool_call` it emits a `checkpoint` at every node entry, carrying the
node name and a hash of the canonical state so `semantic_loop` can catch
a graph revisiting the same logical state, plus an `agent_handoff` when
the graph invokes a compiled sub-graph.

Not covered yet: async streaming hooks (`astream_events`), LangGraph's
`Checkpointer` persistence layer (Mesedi emits parallel to it rather than
reading it), and `interrupt()`, where you bridge to
`mesedi.pause_for_human` yourself.

### OpenAI Agents SDK

The adapter implements the SDK's `RunHooks` interface. There is no Mesedi
extra for this one; install the OpenAI Agents SDK itself.

```bash
pip install mesedi openai-agents
```

```python
import mesedi
from agents import Runner
from mesedi.integrations.openai_agents import MesediRunHooks

@mesedi.wrap
async def run_my_agent(question: str) -> str:
    result = await Runner.run(
        triage_agent,
        question,
        hooks=MesediRunHooks(),
    )
    return result.final_output
```

`MesediRunHooks` emits a `checkpoint` on every agent start and end, an
`agent_handoff` on every transfer between agents, and a `tool_call` per
tool invocation.

It does **not** emit `llm_call` events: the Agents SDK dispatches model
calls through its own runner and exposes no per-call hook. So `drift`,
identical-call and similar-call loops, and `cost_velocity`, which all
read `llm_call`, do not fire on an OpenAI-Agents-only deployment. For
Anthropic-backed runs, adding `mesedi.instrument_anthropic()` restores
that surface.

### CrewAI

```bash
pip install mesedi[crewai]
```

```python
import mesedi
from mesedi.integrations.crewai import instrument_crew

@mesedi.wrap
def run_my_crew(question: str) -> str:
    crew = build_crew()
    instrument_crew(crew)
    return str(crew.kickoff(inputs={"question": question}))
```

`instrument_crew` is one line that does three things, all idempotent:

1. Attaches a Mesedi `MesediCallbackHandler` to each agent's LLM. Same
   LLM/tool telemetry as the LangChain integration above, because CrewAI
   uses LangChain under the hood.
2. Sets `crew.step_callback` to emit `crewai.agent_action` /
   `crewai.agent_finish` checkpoint events per agent step.
3. Sets `crew.task_callback` to emit `crewai.task_completed` checkpoint
   events per finished task.

Result: the dashboard timeline shows LLM/tool detail interleaved with
CrewAI's higher-level reasoning rhythm.

## Releases

This SDK is published to PyPI via OIDC Trusted Publishing from the
`release-sdk-python.yml` GitHub Actions workflow, with no long-lived
PYPI_TOKEN secret. Every release carries the PyPI "verified" provenance
badge linking it to a specific commit in `mesedi-ai/mesedi`.

To cut a new release, bump `version` in `pyproject.toml`, commit, then:

```bash
git tag -a sdk-python-v0.X.Y -m "Release sdk-python v0.X.Y"
git push origin sdk-python-v0.X.Y
```

The workflow type-checks, builds, validates with `twine`, and publishes.
