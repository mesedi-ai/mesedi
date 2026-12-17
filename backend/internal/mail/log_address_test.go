package mail

import (
	"strings"
	"testing"
)

// An address hiding a key is logged with the key replaced; an ordinary
// address is logged as it is (batch 12 attack review).
func TestLogAddressRemovesKeys(t *testing.T) {
	key := "gh" + "p_" + strings.Repeat("m", 36)
	if got := logAddress(key + "@example.com"); strings.Contains(got, key) {
		t.Errorf("logAddress kept the key: %q", got)
	}
	if got := logAddress("ana@example.com"); got != "ana@example.com" {
		t.Errorf("an ordinary address changed: %q", got)
	}
}
