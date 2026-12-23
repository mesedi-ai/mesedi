package main

import (
	"os"
	"strings"
	"testing"
)

// The routes reached before there is a key are served behind
// api.NewPublicChain, the chain internal/api tests their size limit and
// their memory charges on. Put together any other way here, those tests
// would say nothing about the server that runs.
func TestTheRoutesBeforeAKeyRunBehindTheTestedChain(t *testing.T) {
	t.Parallel()

	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	const built = "signupHandler := api.NewPublicChain(logger, st)(signupMux)"
	if n := strings.Count(string(src), built); n != 1 {
		t.Errorf("main.go builds signupHandler with api.NewPublicChain %d times, want once: %s", n, built)
	}
	if strings.Contains(string(src), "api.PublicRequestBodyLimit") {
		t.Error("main.go sets the size limit of the routes before a key itself; it belongs in api.NewPublicChain")
	}
}
