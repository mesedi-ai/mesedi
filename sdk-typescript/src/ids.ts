import { randomBytes } from "node:crypto";

/**
 * Ids must be unique within a project (a Mesedi server keeps each
 * project's ids apart since 20 December 2026), so they are 32 random
 * hex characters (16 bytes from the operating system's secure source):
 * a chance clash, or a guessed id, is practically impossible at any
 * scale. Until 0.16.2 they were 12 characters (48 bits), where a clash
 * becomes likely at about 16 million events (owner decision, 18
 * December 2026). The Python SDK makes the same ids.
 */
export const ID_RANDOM_BYTES = 16;

/**
 * Generate a fresh execution_id: `exec-<32 hex chars>`.
 */
export function newExecutionId(): string {
  return "exec-" + randomBytes(ID_RANDOM_BYTES).toString("hex");
}

/**
 * Generate a fresh event_id: `evt-<32 hex chars>`.
 */
export function newEventId(): string {
  return "evt-" + randomBytes(ID_RANDOM_BYTES).toString("hex");
}
