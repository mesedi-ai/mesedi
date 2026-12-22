package store

// A session handoff code is used once, on either database, is gone once
// it has expired and another code is issued, and goes when its user's
// sessions are revoked or its project is closed (migration 074).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"
)

func handoffStores(t *testing.T) map[string]Store {
	t.Helper()
	sq, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = sq.Close() })
	return map[string]Store{"sqlite": sq, "postgres": newTestPostgresStore(t)}
}

func TestASessionHandoffCodeIsUsedOnce(t *testing.T) {
	stores := handoffStores(t)
	for _, name := range []string{"sqlite", "postgres"} {
		st := stores[name]
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			sfx := fmt.Sprintf("%d", time.Now().UnixNano())
			proj, user := "proj-handoff-"+sfx, "person-"+sfx+"@example.com"
			now := time.Now().UTC().Truncate(time.Microsecond)
			if err := st.CreateProject(ctx, &Project{ProjectID: proj, Name: proj, Tier: "hobby", CreatedAt: now}); err != nil {
				t.Fatal(err)
			}
			code := func(hash string, created time.Time, twoStep bool) *SessionHandoffCode {
				return &SessionHandoffCode{CodeHash: hash, UserID: user, ProjectID: proj,
					PassedTwoFactor: twoStep, CreatedAt: created, ExpiresAt: created.Add(time.Minute)}
			}

			if err := st.CreateSessionHandoffCode(ctx, code("hash-a-"+sfx, now, true)); err != nil {
				t.Fatalf("create: %v", err)
			}
			got, err := st.UseSessionHandoffCode(ctx, "hash-a-"+sfx, now.Add(time.Second))
			if err != nil {
				t.Fatalf("first use: %v", err)
			}
			if got.UserID != user || got.ProjectID != proj || !got.PassedTwoFactor ||
				!got.ExpiresAt.Equal(now.Add(time.Minute)) || got.UsedAt.IsZero() {
				t.Fatalf("first use returned %+v", got)
			}
			if _, err := st.UseSessionHandoffCode(ctx, "hash-a-"+sfx, now.Add(2*time.Second)); !errors.Is(err, ErrNotFound) {
				t.Fatalf("second use: %v, want ErrNotFound", err)
			}
			if _, err := st.UseSessionHandoffCode(ctx, "hash-unknown-"+sfx, now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("unknown code: %v, want ErrNotFound", err)
			}

			// An expired code is removed when the next one is issued.
			if err := st.CreateSessionHandoffCode(ctx, code("hash-old-"+sfx, now.Add(-time.Hour), false)); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateSessionHandoffCode(ctx, code("hash-b-"+sfx, now, false)); err != nil {
				t.Fatal(err)
			}
			if _, err := st.UseSessionHandoffCode(ctx, "hash-old-"+sfx, now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("expired code after a new one was issued: %v, want ErrNotFound", err)
			}

			// Revoking the user's sessions takes a code not yet used.
			if _, err := st.DeleteSessionsByUserID(ctx, user); err != nil {
				t.Fatal(err)
			}
			if _, err := st.UseSessionHandoffCode(ctx, "hash-b-"+sfx, now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("code after the user's sessions were revoked: %v, want ErrNotFound", err)
			}

			// Closing the project takes its codes.
			if err := st.CreateSessionHandoffCode(ctx, code("hash-c-"+sfx, now, false)); err != nil {
				t.Fatal(err)
			}
			if err := st.DeleteProject(ctx, proj); err != nil {
				t.Fatalf("close project: %v", err)
			}
			if _, err := st.UseSessionHandoffCode(ctx, "hash-c-"+sfx, now); !errors.Is(err, ErrNotFound) {
				t.Fatalf("code after its project was closed: %v, want ErrNotFound", err)
			}
		})
	}
}
