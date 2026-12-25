package store

// What the last step of a sign-in needs from the store, on both
// databases: a one-time code can be read without being used and keeps
// the tie of the browser that began the sign-in; a code can be taken
// out of use and held, once, for the page that asks before a sign-in
// continues; a held row is not a code and a code is not a held row; and
// an emailed link and a paused two-step sign-in keep the tie between
// the request that made them and the code issued after them.

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"
)

// tieFixture is a project and a person on one database, with names of
// their own.
type tieFixture struct {
	st         Store
	sfx        string
	proj, user string
	now        time.Time
}

func newTieFixture(t *testing.T, c cascadeTarget) *tieFixture {
	t.Helper()
	sfx := fmt.Sprintf("%d", time.Now().UnixNano())
	f := &tieFixture{st: c.st, sfx: sfx, proj: "proj-tie-" + sfx, user: "person-" + sfx + "@example.com",
		now: time.Now().UTC().Truncate(time.Microsecond)}
	if err := c.st.CreateProject(context.Background(), &Project{ProjectID: f.proj, Name: f.proj, Tier: "hobby", CreatedAt: f.now}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.st.DeleteProject(context.Background(), f.proj) })
	return f
}

// code saves a code that passed the second step, tied to tie.
func (f *tieFixture) code(t *testing.T, hash, tie string) {
	t.Helper()
	if err := f.st.CreateSessionHandoffCode(context.Background(), &SessionHandoffCode{
		CodeHash: hash, UserID: f.user, ProjectID: f.proj, PassedTwoFactor: true, BrowserTieHash: tie,
		CreatedAt: f.now, ExpiresAt: f.now.Add(time.Minute),
	}); err != nil {
		t.Fatalf("create: %v", err)
	}
}

func TestAHandoffCodeIsReadWithoutBeingUsedAndKeepsItsTie(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash, tie := "code-"+f.sfx, "tie-"+f.sfx
			f.code(t, hash, tie)

			for range 2 {
				got, err := c.st.GetSessionHandoffCode(ctx, hash)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if got.CodeHash != hash || got.UserID != f.user || got.ProjectID != f.proj || !got.PassedTwoFactor ||
					got.BrowserTieHash != tie || got.AwaitsConfirmation || !got.UsedAt.IsZero() ||
					!got.ExpiresAt.Equal(f.now.Add(time.Minute)) {
					t.Fatalf("read returned %+v", got)
				}
			}
			used, err := c.st.UseSessionHandoffCode(ctx, hash, f.now.Add(time.Second))
			if err != nil {
				t.Fatalf("a code that was only read could not be used: %v", err)
			}
			if used.BrowserTieHash != tie || used.AwaitsConfirmation || used.UsedAt.IsZero() {
				t.Fatalf("use returned %+v", used)
			}
			after, err := c.st.GetSessionHandoffCode(ctx, hash)
			if err != nil || after.UsedAt.IsZero() {
				t.Fatalf("a used code must read as used: %+v, %v", after, err)
			}
			if _, err := c.st.GetSessionHandoffCode(ctx, "unknown-"+f.sfx); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown code: %v, want ErrNotFound", err)
			}
			if _, err := c.st.GetSessionHandoffCode(ctx, ""); !errors.Is(err, ErrNotFound) {
				t.Fatalf("empty code: %v, want ErrNotFound", err)
			}

			// A code saved with no tie reads back with none.
			f.code(t, "untied-"+f.sfx, "")
			untied, err := c.st.GetSessionHandoffCode(ctx, "untied-"+f.sfx)
			if err != nil || untied.BrowserTieHash != "" {
				t.Fatalf("untied code: %+v, %v", untied, err)
			}
		})
	}
}

func TestACodeHeldForConfirmationIsNoLongerACode(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash, ticket, tie := "code-"+f.sfx, "ticket-"+f.sfx, "tie-"+f.sfx
			until := f.now.Add(10 * time.Minute)
			f.code(t, hash, tie)

			// A code that is not held cannot be used as a held row, and
			// stays a code.
			if _, err := c.st.UseSessionHandoffConfirmation(ctx, hash, f.now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a code was used as a held row: %v", err)
			}
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, hash, ticket, until); err != nil {
				t.Fatalf("hold: %v", err)
			}

			// The code is gone, from reading and from use.
			if _, err := c.st.GetSessionHandoffCode(ctx, hash); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the code still reads after it was held: %v", err)
			}
			if _, err := c.st.UseSessionHandoffCode(ctx, hash, f.now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the code was used after it was held: %v", err)
			}
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, hash, "second-"+f.sfx, until); !errors.Is(err, ErrNotFound) {
				t.Fatalf("the code was held twice: %v", err)
			}

			// The held row keeps what the code stood for, until the new
			// time, and is not a code.
			held, err := c.st.GetSessionHandoffCode(ctx, ticket)
			if err != nil {
				t.Fatalf("read held row: %v", err)
			}
			if !held.AwaitsConfirmation || held.UserID != f.user || held.ProjectID != f.proj || !held.PassedTwoFactor ||
				held.BrowserTieHash != tie || !held.UsedAt.IsZero() || !held.ExpiresAt.Equal(until) {
				t.Fatalf("held row: %+v", held)
			}
			if _, err := c.st.UseSessionHandoffCode(ctx, ticket, f.now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a held row was used as a code: %v", err)
			}
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, ticket, "third-"+f.sfx, until); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a held row was held again: %v", err)
			}

			// It is used once.
			got, err := c.st.UseSessionHandoffConfirmation(ctx, ticket, f.now.Add(time.Second))
			if err != nil {
				t.Fatalf("use held row: %v", err)
			}
			if got.UserID != f.user || got.ProjectID != f.proj || !got.PassedTwoFactor || got.UsedAt.IsZero() || !got.ExpiresAt.Equal(until) {
				t.Fatalf("use held row returned %+v", got)
			}
			if _, err := c.st.UseSessionHandoffConfirmation(ctx, ticket, f.now.Add(2*time.Second)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a held row was used twice: %v", err)
			}

			// A used code cannot be held.
			f.code(t, "spent-"+f.sfx, tie)
			if _, err := c.st.UseSessionHandoffCode(ctx, "spent-"+f.sfx, f.now); err != nil {
				t.Fatal(err)
			}
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, "spent-"+f.sfx, "fourth-"+f.sfx, until); !errors.Is(err, ErrNotFound) {
				t.Fatalf("a used code was held: %v", err)
			}
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, "", "fifth-"+f.sfx, until); !errors.Is(err, ErrNotFound) {
				t.Fatalf("an empty code was held: %v", err)
			}
		})
	}
}

// Of many browsers arriving at once with one code, each wanting either
// to use it or to hold it for its own page, exactly one gets it.
func TestOneCodeGoesToOneArrivalOnly(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash := "code-" + f.sfx
			f.code(t, hash, "tie-"+f.sfx)

			const arrivals = 12
			var wg sync.WaitGroup
			won := make([]bool, arrivals)
			for i := range arrivals {
				wg.Add(1)
				go func() {
					defer wg.Done()
					var err error
					if i%2 == 0 {
						_, err = c.st.UseSessionHandoffCode(ctx, hash, f.now)
					} else {
						err = c.st.HoldSessionHandoffCodeForConfirmation(ctx, hash, fmt.Sprintf("ticket-%d-%s", i, f.sfx), f.now.Add(time.Minute))
					}
					if err != nil && !errors.Is(err, ErrNotFound) {
						t.Errorf("arrival %d: %v", i, err)
					}
					won[i] = err == nil
				}()
			}
			wg.Wait()
			winners := 0
			for _, w := range won {
				if w {
					winners++
				}
			}
			if winners != 1 {
				t.Fatalf("%d arrivals got the code, want exactly 1", winners)
			}
		})
	}
}

// Of many presses of continue on one page, exactly one is given the
// row.
func TestAHeldRowGoesToOnePressOnly(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash, ticket := "code-"+f.sfx, "ticket-"+f.sfx
			f.code(t, hash, "")
			if err := c.st.HoldSessionHandoffCodeForConfirmation(ctx, hash, ticket, f.now.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			const presses = 12
			var wg sync.WaitGroup
			won := make([]bool, presses)
			for i := range presses {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := c.st.UseSessionHandoffConfirmation(ctx, ticket, f.now)
					if err != nil && !errors.Is(err, ErrNotFound) {
						t.Errorf("press %d: %v", i, err)
					}
					won[i] = err == nil
				}()
			}
			wg.Wait()
			winners := 0
			for _, w := range won {
				if w {
					winners++
				}
			}
			if winners != 1 {
				t.Fatalf("%d presses got the row, want exactly 1", winners)
			}
		})
	}
}

func TestAnEmailedLinkKeepsTheTieOfTheBrowserThatAskedForIt(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			for _, tie := range []string{"tie-" + f.sfx, ""} {
				hash := "link-" + tie + f.sfx
				if err := c.st.CreateMagicLinkToken(ctx, &MagicLinkToken{
					TokenID: "mlt-" + tie + f.sfx, TokenHash: hash, Email: f.user, BrowserTieHash: tie,
					CreatedAt: f.now, ExpiresAt: f.now.Add(MagicLinkTTL),
				}); err != nil {
					t.Fatalf("create: %v", err)
				}
				got, err := c.st.GetMagicLinkTokenByHash(ctx, hash)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if got.BrowserTieHash != tie || got.Email != f.user {
					t.Fatalf("read returned %+v, want the tie %q", got, tie)
				}
			}
		})
	}
}

func TestAPausedTwoStepSignInKeepsTheTieOfItsBrowser(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			for _, tie := range []string{"tie-" + f.sfx, ""} {
				hash := "pending-" + tie + f.sfx
				if err := c.st.CreatePending2FAToken(ctx, &Pending2FAToken{
					TokenHash: hash, UserID: f.user, BrowserTieHash: tie,
					CreatedAt: f.now, ExpiresAt: f.now.Add(5 * time.Minute),
				}); err != nil {
					t.Fatalf("create: %v", err)
				}
				// What was saved, read straight from the table.
				var saved string
				if err := c.db.QueryRowContext(ctx, c.q(`SELECT browser_tie_hash FROM pending_2fa_tokens WHERE token_hash = ?`), hash).Scan(&saved); err != nil || saved != tie {
					t.Fatalf("the row holds the tie %q, want %q: %v", saved, tie, err)
				}
				// What the store's own read returns.
				got, err := c.st.GetPending2FAToken(ctx, hash)
				if err != nil {
					t.Fatalf("read: %v", err)
				}
				if got.BrowserTieHash != tie || got.UserID != f.user {
					t.Fatalf("read returned %+v, want the tie %q", got, tie)
				}
			}
		})
	}
}

// A row saved before the tie existed has none and awaits nothing, so it
// behaves as a code tied to no browser.
func TestARowFromBeforeTheTieReadsAsUntied(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash := "old-" + f.sfx
			if _, err := c.db.ExecContext(ctx, c.q(`
				INSERT INTO session_handoff_codes (code_hash, user_id, project_id, passed_2fa, created_at, expires_at)
				VALUES (?, ?, ?, ?, ?, ?)`), hash, f.user, f.proj, c.postgre, f.now, f.now.Add(time.Minute)); err != nil {
				t.Fatalf("insert the old way: %v", err)
			}
			got, err := c.st.GetSessionHandoffCode(ctx, hash)
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if got.BrowserTieHash != "" || got.AwaitsConfirmation {
				t.Fatalf("an old row reads as %+v", got)
			}
		})
	}
}
