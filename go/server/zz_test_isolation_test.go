package server

import (
	"os"
	"strings"

	// Keeps this package's tests off the installed runtime.
	"github.com/openabstractions/abstraction-identity/testisolation"
)

// A stand-in lemond or llama-server is this test program again, and the
// isolation gives each process without an endpoint one of its own. A stand-in
// drops the value it gave itself, so it records what its parent handed over.
func init() {
	if strings.Contains(strings.Join(os.Args, " "), "-- helper-") &&
		testisolation.OwnUnserved(os.Getenv(testisolation.Endpoint)) {
		_ = os.Unsetenv(testisolation.Endpoint)
	}
}
