package store

import (
	"context"
	"io"
	"log/slog"
	"testing"
)

// A write that arrives after the store is closed, as the background
// touch of a key's last use can, returns an error instead of panicking,
// and closing twice is harmless.
func TestAWriteAfterCloseReturnsAnErrorInsteadOfPanicking(t *testing.T) {
	st, err := OpenSQLite(":memory:", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchAPIKey(context.Background(), "key_after_close"); err == nil {
		t.Error("a write after Close returned no error")
	}
	if err := st.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}
