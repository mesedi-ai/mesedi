package mail

import (
	"sync"

	"mesedi/backend/internal/dlp"
)

// logScanner removes secrets from addresses before they are logged.
var logScanner = sync.OnceValue(func() *dlp.Scanner {
	s, err := dlp.NewScanner(nil)
	if err != nil {
		return nil
	}
	return s
})

// logAddress returns an address for a log line with any secret replaced
// by its mark: an address such as "ghp_...@example.com" passes the email
// check and was logged as sent (batch 12 attack review).
func logAddress(addr string) string {
	s := logScanner()
	if s == nil {
		return addr
	}
	cleaned, _ := s.ScanAndRedactDecoded(addr)
	return cleaned
}
