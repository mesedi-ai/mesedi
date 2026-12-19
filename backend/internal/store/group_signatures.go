package store

import (
	"crypto/sha256"
	"encoding/hex"
	"unicode/utf8"
)

// maxGroupSignatureBytes bounds the signature a failure group keeps. A
// signature is built from what the run sent (a crash signature, a tool
// name), and Postgres cannot index one much past 2700 bytes, so a longer
// one failed to group at all. A signature over the bound keeps its first
// part and a hash of the whole, so two long signatures still group apart.
// Only the stored text is shortened: the group id is computed from the
// whole signature, so groups saved before the bound keep their ids.
const maxGroupSignatureBytes = 1000

// boundedSignature returns signature unchanged up to the bound, and
// otherwise its first part, cut at a character, and a hash of the whole.
func boundedSignature(signature string) string {
	if len(signature) <= maxGroupSignatureBytes {
		return signature
	}
	sum := sha256.Sum256([]byte(signature))
	tail := " [sha256 " + hex.EncodeToString(sum[:16]) + "]"
	cut := maxGroupSignatureBytes - len(tail)
	for cut > 0 && !utf8.RuneStart(signature[cut]) {
		cut--
	}
	return signature[:cut] + tail
}
