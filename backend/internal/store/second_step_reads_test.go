package store

// The records of the second sign-in step read back what was saved, on
// both databases: a record that cannot be read back cannot ask anyone
// for a code.

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestTheSecondStepsRecordReadsBackAsSaved(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			t.Cleanup(func() { _ = c.st.DeleteUserTOTP(ctx, f.user) })
			if _, err := c.st.GetUserTOTP(ctx, f.user); !errors.Is(err, ErrNotFound) {
				t.Fatalf("before it is switched on: %v, want not found", err)
			}
			if err := c.st.UpsertUserTOTP(ctx, &UserTOTP{UserID: f.user, SecretEncrypted: []byte("sealed"), CreatedAt: f.now}); err != nil {
				t.Fatal(err)
			}
			got, err := c.st.GetUserTOTP(ctx, f.user)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if got.UserID != f.user || string(got.SecretEncrypted) != "sealed" || !got.CreatedAt.Equal(f.now) || !got.LastUsedAt.IsZero() {
				t.Fatalf("read back %+v, want what was saved at %v and never used", got, f.now)
			}
			used := f.now.Add(time.Minute)
			if err := c.st.TouchUserTOTP(ctx, f.user, used); err != nil {
				t.Fatal(err)
			}
			if got, err = c.st.GetUserTOTP(ctx, f.user); err != nil || !got.LastUsedAt.Equal(used) {
				t.Fatalf("after a use: %+v %v, want last used %v", got, err, used)
			}
		})
	}
}

func TestAPausedSignInReadsBackItsExpiryAndItsUse(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash, expires := "paused-"+f.sfx, f.now.Add(5*time.Minute)
			if err := c.st.CreatePending2FAToken(ctx, &Pending2FAToken{TokenHash: hash, UserID: f.user, CreatedAt: f.now, ExpiresAt: expires}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _, _ = c.st.DeleteExpiredPending2FATokens(ctx, expires.Add(time.Second)) })
			got, err := c.st.GetPending2FAToken(ctx, hash)
			if err != nil {
				t.Fatalf("read back: %v", err)
			}
			if got.UserID != f.user || !got.CreatedAt.Equal(f.now) || !got.ExpiresAt.Equal(expires) || !got.UsedAt.IsZero() {
				t.Fatalf("read back %+v, want made %v, good until %v, unused", got, f.now, expires)
			}
			used := f.now.Add(time.Minute)
			if err := c.st.MarkPending2FATokenUsed(ctx, hash, used); err != nil {
				t.Fatal(err)
			}
			if got, err = c.st.GetPending2FAToken(ctx, hash); err != nil || !got.UsedAt.Equal(used) {
				t.Fatalf("after a use: %+v %v, want used %v", got, err, used)
			}
			if err := c.st.MarkPending2FATokenUsed(ctx, hash, used); !errors.Is(err, ErrNotFound) {
				t.Fatalf("used a second time: %v, want not found", err)
			}
		})
	}
}

// A time SQLite holds that is no time at all never lengthens anything:
// the paused sign-in reads as long expired.
func TestAPausedSignInWithAnUnreadableExpiryIsExpired(t *testing.T) {
	for _, c := range cascadeTargets(t) {
		if c.postgre {
			continue // the column is a real time there
		}
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			f := newTieFixture(t, c)
			hash := "odd-" + f.sfx
			if _, err := c.db.Exec(`INSERT INTO pending_2fa_tokens (token_hash, user_id, created_at, expires_at)
				VALUES (?, ?, ?, 'tomorrow')`, hash, f.user, f.now); err != nil {
				t.Fatal(err)
			}
			got, err := c.st.GetPending2FAToken(ctx, hash)
			if err != nil || !got.ExpiresAt.Before(f.now) {
				t.Fatalf("%+v %v, want a row that has expired", got, err)
			}
		})
	}
}
