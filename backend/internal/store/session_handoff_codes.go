package store

// One-time codes that hand a finished sign-in from the dashboard server
// to the API, which then creates the session and sets the session
// cookie for its own address alone. See
// migrations/074_session_handoff_codes.sql for the reasons.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// SessionHandoffCode is one row of session_handoff_codes. CodeHash is
// the SHA-256 hex of the raw code, which is shown once, to the
// dashboard server, and carried by the browser to the API.
type SessionHandoffCode struct {
	CodeHash        string
	UserID          string
	ProjectID       string
	PassedTwoFactor bool
	CreatedAt       time.Time
	ExpiresAt       time.Time
	UsedAt          time.Time // zero until redeemed
}

// handoffTimeLayout writes SQLite times with a fixed width, so that
// comparing two of them as text orders them as times.
const handoffTimeLayout = "2006-01-02T15:04:05.000000000Z07:00"

func validHandoffCode(c *SessionHandoffCode) error {
	if c == nil || c.CodeHash == "" || c.UserID == "" || c.ProjectID == "" {
		return errors.New("session handoff code missing required field (code_hash, user_id, project_id)")
	}
	if c.CreatedAt.IsZero() || c.ExpiresAt.IsZero() {
		return errors.New("session handoff code needs created_at and expires_at")
	}
	return nil
}

// ─────────────────────────────────────────────────────────────────────
// SQLite impl
// ─────────────────────────────────────────────────────────────────────

// CreateSessionHandoffCode stores a new code. Codes past their expiry
// are removed first, so the table holds only codes of the last minute.
func (s *SQLiteStore) CreateSessionHandoffCode(ctx context.Context, c *SessionHandoffCode) error {
	if err := validHandoffCode(c); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin session handoff code tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM session_handoff_codes WHERE expires_at < ?`,
		c.CreatedAt.UTC().Format(handoffTimeLayout)); err != nil {
		return fmt.Errorf("remove expired session handoff codes: %w", err)
	}
	passed := 0
	if c.PassedTwoFactor {
		passed = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_handoff_codes
			(code_hash, user_id, project_id, passed_2fa, created_at, expires_at, used_at)
		VALUES (?, ?, ?, ?, ?, ?, NULL)
	`, c.CodeHash, c.UserID, c.ProjectID, passed,
		c.CreatedAt.UTC().Format(handoffTimeLayout),
		c.ExpiresAt.UTC().Format(handoffTimeLayout)); err != nil {
		return fmt.Errorf("insert session handoff code: %w", err)
	}
	return tx.Commit()
}

// UseSessionHandoffCode marks the code used and returns its row. Only
// the first call for a code succeeds: a code that does not exist or
// was already used returns ErrNotFound. Expiry is the caller's check,
// on the returned ExpiresAt; an expired code is used up all the same.
func (s *SQLiteStore) UseSessionHandoffCode(ctx context.Context, codeHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	if codeHash == "" {
		return nil, ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE session_handoff_codes SET used_at = ?
		WHERE code_hash = ? AND used_at IS NULL
	`, usedAt.UTC().Format(handoffTimeLayout), codeHash)
	if err != nil {
		return nil, fmt.Errorf("use session handoff code: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	c := &SessionHandoffCode{}
	var passed int
	var created, expires string
	var used sql.NullString
	if err := s.db.QueryRowContext(ctx, `
		SELECT code_hash, user_id, project_id, passed_2fa, created_at, expires_at, used_at
		FROM session_handoff_codes WHERE code_hash = ?
	`, codeHash).Scan(&c.CodeHash, &c.UserID, &c.ProjectID, &passed, &created, &expires, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read session handoff code: %w", err)
	}
	c.PassedTwoFactor = passed != 0
	c.CreatedAt = parseFlexTime(created)
	c.ExpiresAt = parseFlexTime(expires)
	if used.Valid {
		c.UsedAt = parseFlexTime(used.String)
	}
	return c, nil
}

// ─────────────────────────────────────────────────────────────────────
// Postgres impl
// ─────────────────────────────────────────────────────────────────────

// CreateSessionHandoffCode is the Postgres twin.
func (s *PostgresStore) CreateSessionHandoffCode(ctx context.Context, c *SessionHandoffCode) error {
	if err := validHandoffCode(c); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin session handoff code tx (postgres): %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM session_handoff_codes WHERE expires_at < $1`, c.CreatedAt.UTC()); err != nil {
		return fmt.Errorf("remove expired session handoff codes (postgres): %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO session_handoff_codes
			(code_hash, user_id, project_id, passed_2fa, created_at, expires_at, used_at)
		VALUES ($1, $2, $3, $4, $5, $6, NULL)
	`, c.CodeHash, c.UserID, c.ProjectID, c.PassedTwoFactor, c.CreatedAt.UTC(), c.ExpiresAt.UTC()); err != nil {
		return fmt.Errorf("insert session handoff code (postgres): %w", err)
	}
	return tx.Commit()
}

// UseSessionHandoffCode is the Postgres twin: one statement marks the
// code used and returns it, so two redemptions cannot both succeed.
func (s *PostgresStore) UseSessionHandoffCode(ctx context.Context, codeHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	if codeHash == "" {
		return nil, ErrNotFound
	}
	c := &SessionHandoffCode{}
	var used sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		UPDATE session_handoff_codes SET used_at = $1
		WHERE code_hash = $2 AND used_at IS NULL
		RETURNING code_hash, user_id, project_id, passed_2fa, created_at, expires_at, used_at
	`, usedAt.UTC(), codeHash).Scan(
		&c.CodeHash, &c.UserID, &c.ProjectID, &c.PassedTwoFactor, &c.CreatedAt, &c.ExpiresAt, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("use session handoff code (postgres): %w", err)
	}
	if used.Valid {
		c.UsedAt = used.Time
	}
	return c, nil
}
