package store

// One-time codes that hand a finished sign-in from the dashboard server
// to the API, which then creates the session and sets the session
// cookie for its own address alone. See
// migrations/074_session_handoff_codes.sql for the reasons, and
// migrations/081_sign_in_browser_tie.sql for the tie to the browser
// that began the sign-in and for the row that waits for a person to
// press continue.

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
//
// BrowserTieHash is the SHA-256 hex of the tie of the browser that
// began the sign-in, empty when the sign-in carried none.
//
// AwaitsConfirmation is true once a browser that is not tied to the
// sign-in arrived with the code: CodeHash is then the SHA-256 hex of a
// value only that browser's cookie holds, ExpiresAt is when the page
// that asks to continue stops working, and the row can be used only by
// UseSessionHandoffConfirmation.
type SessionHandoffCode struct {
	CodeHash           string
	UserID             string
	ProjectID          string
	PassedTwoFactor    bool
	BrowserTieHash     string
	AwaitsConfirmation bool
	CreatedAt          time.Time
	ExpiresAt          time.Time
	UsedAt             time.Time // zero until redeemed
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

// CreateSessionHandoffCode stores a new code, never one that already
// awaits confirmation. Rows past their expiry are removed first, so the
// table holds only codes of the last minute and rows whose page is
// still usable.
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
			(code_hash, user_id, project_id, passed_2fa, browser_tie_hash, awaits_confirmation, created_at, expires_at, used_at)
		VALUES (?, ?, ?, ?, ?, 0, ?, ?, NULL)
	`, c.CodeHash, c.UserID, c.ProjectID, passed, c.BrowserTieHash,
		c.CreatedAt.UTC().Format(handoffTimeLayout),
		c.ExpiresAt.UTC().Format(handoffTimeLayout)); err != nil {
		return fmt.Errorf("insert session handoff code: %w", err)
	}
	return tx.Commit()
}

// UseSessionHandoffCode marks the code used and returns its row. Only
// the first call for a code succeeds: a code that does not exist, was
// already used, or was handed to a page that awaits confirmation
// returns ErrNotFound. Expiry is the caller's check, on the returned
// ExpiresAt; an expired code is used up all the same.
func (s *SQLiteStore) UseSessionHandoffCode(ctx context.Context, codeHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	return s.useHandoffRow(ctx, codeHash, false, usedAt)
}

// UseSessionHandoffConfirmation marks used the row a page's continue
// stands for and returns it. Only the first call succeeds: a hash that
// names no row, a used row, or a code no page was shown for returns
// ErrNotFound. Expiry is the caller's check, as for a code.
func (s *SQLiteStore) UseSessionHandoffConfirmation(ctx context.Context, confirmHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	return s.useHandoffRow(ctx, confirmHash, true, usedAt)
}

// useHandoffRow marks one unused row used, a code or a row that awaits
// confirmation as asked, and returns it.
func (s *SQLiteStore) useHandoffRow(ctx context.Context, hash string, awaiting bool, usedAt time.Time) (*SessionHandoffCode, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	kind := 0
	if awaiting {
		kind = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE session_handoff_codes SET used_at = ?
		WHERE code_hash = ? AND used_at IS NULL AND awaits_confirmation = ?
	`, usedAt.UTC().Format(handoffTimeLayout), hash, kind)
	if err != nil {
		return nil, fmt.Errorf("use session handoff code: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrNotFound
	}
	return s.GetSessionHandoffCode(ctx, hash)
}

// GetSessionHandoffCode returns the row with this hash, used or not,
// and changes nothing. ErrNotFound when there is none.
func (s *SQLiteStore) GetSessionHandoffCode(ctx context.Context, codeHash string) (*SessionHandoffCode, error) {
	if codeHash == "" {
		return nil, ErrNotFound
	}
	c := &SessionHandoffCode{}
	var passed, awaiting int
	var created, expires string
	var used sql.NullString
	if err := s.db.QueryRowContext(ctx, `
		SELECT code_hash, user_id, project_id, passed_2fa, browser_tie_hash, awaits_confirmation,
			created_at, expires_at, used_at
		FROM session_handoff_codes WHERE code_hash = ?
	`, codeHash).Scan(&c.CodeHash, &c.UserID, &c.ProjectID, &passed, &c.BrowserTieHash, &awaiting,
		&created, &expires, &used); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("read session handoff code: %w", err)
	}
	c.PassedTwoFactor = passed != 0
	c.AwaitsConfirmation = awaiting != 0
	c.CreatedAt = parseFlexTime(created)
	c.ExpiresAt = parseFlexTime(expires)
	if used.Valid {
		c.UsedAt = parseFlexTime(used.String)
	}
	return c, nil
}

// HoldSessionHandoffCodeForConfirmation takes an unused code out of use
// and leaves in its place a row that awaits confirmation: the row is
// then found only by confirmHash and works until until. One statement,
// so of two browsers that arrive with the same code only one is given
// the page; the other, and a code that is unknown, used or already
// held, gets ErrNotFound.
func (s *SQLiteStore) HoldSessionHandoffCodeForConfirmation(ctx context.Context, codeHash, confirmHash string, until time.Time) error {
	if codeHash == "" || confirmHash == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE session_handoff_codes
		SET code_hash = ?, awaits_confirmation = 1, expires_at = ?
		WHERE code_hash = ? AND used_at IS NULL AND awaits_confirmation = 0
	`, confirmHash, until.UTC().Format(handoffTimeLayout), codeHash)
	if err != nil {
		return fmt.Errorf("hold session handoff code for confirmation: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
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
			(code_hash, user_id, project_id, passed_2fa, browser_tie_hash, awaits_confirmation, created_at, expires_at, used_at)
		VALUES ($1, $2, $3, $4, $5, FALSE, $6, $7, NULL)
	`, c.CodeHash, c.UserID, c.ProjectID, c.PassedTwoFactor, c.BrowserTieHash, c.CreatedAt.UTC(), c.ExpiresAt.UTC()); err != nil {
		return fmt.Errorf("insert session handoff code (postgres): %w", err)
	}
	return tx.Commit()
}

// UseSessionHandoffCode is the Postgres twin: one statement marks the
// code used and returns it, so two redemptions cannot both succeed.
func (s *PostgresStore) UseSessionHandoffCode(ctx context.Context, codeHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	return s.useHandoffRow(ctx, codeHash, false, usedAt)
}

// UseSessionHandoffConfirmation is the Postgres twin.
func (s *PostgresStore) UseSessionHandoffConfirmation(ctx context.Context, confirmHash string, usedAt time.Time) (*SessionHandoffCode, error) {
	return s.useHandoffRow(ctx, confirmHash, true, usedAt)
}

// useHandoffRow is the Postgres twin.
func (s *PostgresStore) useHandoffRow(ctx context.Context, hash string, awaiting bool, usedAt time.Time) (*SessionHandoffCode, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	c := &SessionHandoffCode{}
	var used sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		UPDATE session_handoff_codes SET used_at = $1
		WHERE code_hash = $2 AND used_at IS NULL AND awaits_confirmation = $3
		RETURNING code_hash, user_id, project_id, passed_2fa, browser_tie_hash, awaits_confirmation,
			created_at, expires_at, used_at
	`, usedAt.UTC(), hash, awaiting).Scan(
		&c.CodeHash, &c.UserID, &c.ProjectID, &c.PassedTwoFactor, &c.BrowserTieHash, &c.AwaitsConfirmation,
		&c.CreatedAt, &c.ExpiresAt, &used)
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

// GetSessionHandoffCode is the Postgres twin.
func (s *PostgresStore) GetSessionHandoffCode(ctx context.Context, codeHash string) (*SessionHandoffCode, error) {
	if codeHash == "" {
		return nil, ErrNotFound
	}
	c := &SessionHandoffCode{}
	var used sql.NullTime
	err := s.db.QueryRowContext(ctx, `
		SELECT code_hash, user_id, project_id, passed_2fa, browser_tie_hash, awaits_confirmation,
			created_at, expires_at, used_at
		FROM session_handoff_codes WHERE code_hash = $1
	`, codeHash).Scan(
		&c.CodeHash, &c.UserID, &c.ProjectID, &c.PassedTwoFactor, &c.BrowserTieHash, &c.AwaitsConfirmation,
		&c.CreatedAt, &c.ExpiresAt, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read session handoff code (postgres): %w", err)
	}
	if used.Valid {
		c.UsedAt = used.Time
	}
	return c, nil
}

// HoldSessionHandoffCodeForConfirmation is the Postgres twin.
func (s *PostgresStore) HoldSessionHandoffCodeForConfirmation(ctx context.Context, codeHash, confirmHash string, until time.Time) error {
	if codeHash == "" || confirmHash == "" {
		return ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE session_handoff_codes
		SET code_hash = $1, awaits_confirmation = TRUE, expires_at = $2
		WHERE code_hash = $3 AND used_at IS NULL AND awaits_confirmation = FALSE
	`, confirmHash, until.UTC(), codeHash)
	if err != nil {
		return fmt.Errorf("hold session handoff code for confirmation (postgres): %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
