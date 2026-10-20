package server

import (
	"os"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-provider-lemonade/go/internal/personfolders"
)

// TestMain runs this package's tests with the person's per-user folders
// inside a temporary folder (personfolders.Main). The stand-in lemond, this
// binary started with "-- helper-<mode>" (TestLemonadeHelperProcess), keeps
// the environment its launch gave it: the launch names USERPROFILE, a private
// folder of its own, and moving the folders would add the very names the
// allow-list tests check the child never sees.
func TestMain(m *testing.M) {
	if strings.Contains(strings.Join(os.Args, " "), "-- helper-") {
		os.Exit(m.Run())
	}
	os.Exit(personfolders.Main(m))
}
