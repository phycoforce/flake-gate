package workspace

import (
	"os"
	"strings"
	"testing"
)

// Git sets these for a hook, and then every test would work on that repository.
func TestMain(m *testing.M) {
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); strings.HasPrefix(name, "GIT_") {
			os.Unsetenv(name)
		}
	}
	os.Exit(m.Run())
}
