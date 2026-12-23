/**
 * wrap(), Mesedi's primary observation primitive for TypeScript.
 *
 * TypeScript doesn't have stable decorators in regular JS, so wrap()
 * is a HIGHER-ORDER FUNCTION rather than a decorator. The shape:
 *
 *     const myAgent = wrap(
 *       { name: "ticket_handler" },     // optional config
 *       async (ticket: Ticket) => {     // the actual agent function
 *         // ... agent logic ...
 *         return result;
 *       },
 *     );
 *
 *     await myAgent(someTicket);
 *
 * Behavior matches the Python `@mesedi.wrap` decorator exactly:
 *   - On entry: enqueue POST /executions (status=started). Returns
 *     immediately; HTTP happens in the background shipper.
 *   - On normal return: enqueue PATCH /executions/{id}
 *     (status=completed, duration_ms, ended_at).
 *   - On rejection: enqueue PATCH /executions/{id}
 *     (status=crashed, crash_signature), then re-throw the original
 *     error with its original stack trace.
 *
 * **Async-by-default**: Submission to the shipper is fire-and-forget;
 * actual HTTP happens in the background. Latency added to the
 * wrapped call is the time to construct an Execution + push a single
 * item onto an in-memory queue. Sub-millisecond.
 *
 * **Fail-open**: Mesedi outages NEVER block the wrapped agent.
 * Observation failures are logged via console.warn but the wrapped
 * function's behavior is preserved unchanged.
 *
 * **Nested wraps**: A wrap()'d function calling another wrap()'d
 * function produces two distinct executions. The inner one becomes
 * "current" while it runs; when it returns, the outer execution's
 * context is automatically restored via AsyncLocalStorage.
 */

import { createHash } from "node:crypto";
import { getClient } from "./client.js";
import { emitEnvironmentDeclaration } from "./egress.js";
import {
  currentExecutionContext,
  newExecutionId,
  runInExecutionContext,
} from "./context.js";
import {
  Execution,
  Status,
  utcNowRfc3339,
} from "./events.js";
import { Budget, BudgetTracker, isMesediHalt } from "./halt.js";
import { HaltStreamReader } from "./halt_stream.js";

/** Options accepted by `wrap()`. All optional. */
export interface WrapOptions {
  /**
   * Optional human-readable name. Not yet rendered on the dashboard
   * but reserved for the future replay-UI; helps users distinguish
   * "this execution was the ticket handler" from "this execution
   * was the summarizer."
   */
  name?: string;
  /**
   * Optional per-execution budget. When set, the wrapped function
   * runs with halt-safe boundary checks at every `tool()` /
   * `checkpoint()` / Anthropic LLM-call entry point. If any limit is
   * exceeded between calls, a MesediHalt is thrown internally ,
   * wrap() catches it, marks the execution status=halted (with
   * crash_signature=`halt:<trigger>`), and returns undefined.
   *
   * The wrapped function's normal try/finally cleanup runs as
   * expected, halt is raised AT a safe boundary, never mid-tool /
   * mid-LLM-call, so user resources release cleanly.
   */
  budget?: Budget;
  /**
   *  optional per-execution tenant identifier from the
   * host SaaS application (an end-user ID, customer ID, etc.). When
   * set, every execution this wrap produces is attributed to that
   * tenant and surfaces in `GET /reports/cost-by-tenant`. Omit on
   * single-tenant projects.
   *
   * Typically captured from the request context at the call site:
   *
   *     export const handler = wrap(
   *       { tenant_id: req.session.customerId },
   *       async (input) => { ... },
   *     );
   */
  tenant_id?: string;
  /**
   * (): optional human-readable agent name. When
   * set, `emitAgentHandoff` will use it as a fallback when the caller
   * does not pass `fromAgent`, letting multi-agent code avoid
   * repeating the same string at every handoff site:
   *
   *     export const planner = wrap(
   *       { agentName: "planner" },
   *       async (query: string) => {
   *         emitAgentHandoff({ toAgent: "reviewer", ... });
   *         // ^ from_agent="planner" inferred from context
   *       },
   *     );
   *
   * Explicit `fromAgent` always wins. If neither is supplied while
   * inside `wrap()`, `emitAgentHandoff` throws an Error rather than
   * silently emitting an `unknown` source agent: the topology graph
   * powers cascading_failure / coordination_deadlock clustering and
   * must not be polluted.
   */
  agentName?: string;
  /**
   * Optional declared execution mode, the sugar for
   * `emitEnvironmentDeclaration`: `wrap({ executionMode:
   * "simulation" }, fn)` states the run's intended environment as
   * its first event, so the backend's environment_misapprehension
   * detector has a boundary to check egress against. Well-known
   * values are "live", "simulation" and "staging". Omitted (the
   * default) declares nothing: no boundary, no possible firing.
   */
  executionMode?: string;
}

/**
 * Wrap an async function so each call is recorded as an agent
 * execution by Mesedi.
 */
export function wrap<TArgs extends unknown[], TResult>(
  fnOrOpts: WrapOptions | ((...args: TArgs) => Promise<TResult>),
  maybeFn?: (...args: TArgs) => Promise<TResult>,
): (...args: TArgs) => Promise<TResult | undefined> {
  // Support both call shapes:
  //   wrap(fn), no options
  //   wrap({...opts}, fn), with options
  let opts: WrapOptions;
  let fn: (...args: TArgs) => Promise<TResult>;
  if (typeof fnOrOpts === "function") {
    opts = {};
    // Cast: `typeof === "function"` narrows to the broad built-in
    // `Function` type rather than to our specific signature, but at
    // runtime it IS our signature, the call site guarantees that
    // shape since the function position is statically typed.
    fn = fnOrOpts as (...args: TArgs) => Promise<TResult>;
  } else {
    opts = fnOrOpts;
    if (!maybeFn) {
      throw new TypeError(
        "wrap() requires a function, pass either wrap(fn) or wrap(options, fn).",
      );
    }
    fn = maybeFn;
  }
  // `opts.name` is reserved for future use; touch it so the noUnusedLocals
  // compiler check doesn't complain in this slice.
  void opts.name;

  return async function inner(...args: TArgs): Promise<TResult | undefined> {
    const client = getClient();
    const executionId = newExecutionId();
    // A run opened inside another run records the outer one as its
    // parent, as the multi-agent docs promise. Until 2026-11-16 no SDK
    // sent it (the outside review of 2026-11-15). Read before this run's own
    // context is entered.
    const outer = currentExecutionContext();
    const execution: Execution = {
      execution_id: executionId,
      status: Status.STARTED,
      started_at: utcNowRfc3339(),
      sdk_language: "typescript",
      sdk_version: "0.17.0",
      // Optional tenant_id flows through to the wire body via
      // executionStartPayload's omitempty-style assignment.
      ...(opts.tenant_id !== undefined ? { tenant_id: opts.tenant_id } : {}),
      ...(outer !== null ? { parent_execution_id: outer.executionId } : {}),
    };

    // Construct a budget tracker iff a budget was supplied. Stays
    // undefined for un-budgeted wraps, checkBudget() then no-ops.
    const tracker = opts.budget ? new BudgetTracker(opts.budget) : undefined;

    // Sub-slice 21e: if a budget is configured, spawn an SSE reader
    // subscribed to /executions/{id}/halt-stream. When the backend
    // publishes a halt (e.g. via the dashboard's operator Halt
    // button), the reader calls tracker.signalRemoteHalt(reason);
    // the next halt-safe boundary check in tool()/checkpoint()/the
    // Anthropic patch then throws MesediHalt(trigger='remote_signal').
    // Fail-open: a subscription that fails never throws into the
    // agent, which goes on with its local budget. The reader warns
    // once and keeps trying to connect while the run goes. Its detail
    // lines are written only with the client's debug setting on.
    let haltReader: HaltStreamReader | undefined;
    if (tracker !== undefined) {
      haltReader = new HaltStreamReader({
        executionId,
        baseUrl: client.baseUrl,
        apiKey: client.apiKey,
        debug: client.debug,
        onHalt: (reason: string) => tracker.signalRemoteHalt(reason),
      });
      haltReader.start();
    }

    client.submitExecutionStart(execution);
    const startWall = performance.now();

    try {
      const result = await runInExecutionContext(
        executionId,
        async () => {
          // Inside the context on purpose: the declaration emitter
          // is a context-bound no-op everywhere else.
          if (opts.executionMode) {
            emitEnvironmentDeclaration(opts.executionMode, { declaredBy: "wrap" });
          }
          return fn(...args);
        },
        tracker,
        opts.agentName,
      );
      execution.status = Status.COMPLETED;
      execution.duration_ms = Math.round(performance.now() - startWall);
      execution.ended_at = utcNowRfc3339();
      client.submitExecutionEnd(execution);
      return result;
    } catch (err) {
      execution.duration_ms = Math.round(performance.now() - startWall);
      execution.ended_at = utcNowRfc3339();

      if (isMesediHalt(err)) {
        // Controlled halt, record as halted, NOT crashed. The
        // crash_signature carries the trigger so the dashboard can
        // group halts by cause (`halt:wall_clock` etc.), same wire
        // format the Python SDK emits.
        execution.status = Status.HALTED;
        // err is narrowed to MesediHalt here by isMesediHalt's type
        // guard, so the trigger access is type-safe.
        execution.crash_signature = `halt:${err.trigger}`;
        client.submitExecutionEnd(execution);
        // Return undefined, DON'T re-throw. The halt is a
        // controlled stop; the caller's downstream code should NOT
        // see an exception. This matches Python's `return None`
        // behavior in wrap.py.
        return undefined;
      }

      execution.status = Status.CRASHED;
      execution.crash_signature = crashSignature(err);
      // The class name too, so the crash allowlist can match "TypeError"
      // (the outside review of 2026-11-15); the signature stays a hash for grouping.
      execution.crash_type = crashType(err);
      client.submitExecutionEnd(execution);
      throw err; // re-throw real crashes with original stack
    } finally {
      // Stop the halt-stream reader on every exit path so the
      // in-flight fetch aborts and the background task exits. Safe
      // to call multiple times.
      haltReader?.stop();
    }
  };
}

/**
 * Stable 16-hex-char signature for grouping identical crashes.
 *
 * Matches the Python SDK formula: SHA-256 of (error class name +
 * the first 5 lines of the formatted error). Truncates to 16 hex
 * chars, collision-resistant at scale, easy to display in
 * dashboards.
 *
 * The backend's Phase-3a crash grouper uses the same input shape, so
 * Python-emitted and TS-emitted crashes with the same root cause
 * cluster into the same failure_group.
 */
/** Error class name for the crash allowlist: the constructor's name, or the value's type. */
export function crashType(err: unknown): string {
  return err instanceof Error && err.constructor.name ? err.constructor.name : typeof err;
}

function crashSignature(err: unknown): string {
  const name =
    err instanceof Error && err.constructor.name
      ? err.constructor.name
      : typeof err;
  const stack = err instanceof Error && err.stack ? err.stack : String(err);
  const top5 = stack.split("\n").slice(0, 5).join("\n");
  const input = `${name}\n${top5}`;
  return createHash("sha256").update(input, "utf8").digest("hex").slice(0, 16);
}
