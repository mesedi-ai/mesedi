-- Migration 074: one-time codes that hand a new sign-in to the API.
--
-- The session cookie (mesedi_session) is set by the API for its own
-- address alone, with no Domain attribute, so the website, the
-- dashboard pages and the status page never receive it (owner
-- decision, 21 December 2026: API address only). The dashboard server
-- that completes a Google, GitHub, email-link or two-step sign-in
-- therefore never holds the session token. The API gives it a code
-- instead; the browser carries the code to GET /auth/session-handoff
-- on the API, which takes the code once, creates the session and sets
-- the cookie.
--
-- A code is valid for 60 seconds and works once: used_at is set by the
-- first redemption, and a second one finds it set. Only the SHA-256 of
-- the code is stored, as for sessions and every other sign-in token,
-- so a copy of this table cannot be redeemed. The row carries what the
-- session needs (who, which project, whether the second step was
-- passed); the session itself is created only when the code is taken.
-- Codes live in the database rather than in one machine's memory
-- because the browser's redemption may reach any API machine, and a
-- restart between issue and redemption must not lose them. Like a
-- session, a code goes with its project when the account is closed.

CREATE TABLE IF NOT EXISTS session_handoff_codes (
    code_hash    TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL,
    project_id   TEXT NOT NULL REFERENCES projects(project_id) ON DELETE CASCADE,
    passed_2fa   BOOLEAN NOT NULL DEFAULT FALSE,
    created_at   TIMESTAMPTZ NOT NULL,
    expires_at   TIMESTAMPTZ NOT NULL,
    used_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS idx_session_handoff_codes_expires_at
    ON session_handoff_codes (expires_at);

CREATE INDEX IF NOT EXISTS idx_session_handoff_codes_user
    ON session_handoff_codes (user_id);

-- Every session that existed before this change ends here, once. Their
-- cookies were set for all of mesedi.ai, so their tokens may have been
-- sent to the status page, which an outside provider hosts; clearing
-- the old cookie in the browser does not end the session it carried.
-- Everyone signs in again once.
DELETE FROM sessions;
