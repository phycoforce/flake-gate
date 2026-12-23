package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// asProgram makes the test binary behave like flake-gate, for tests that need
// a process of their own.
const asProgram = "FLAKE_GATE_TEST_AS_PROGRAM"

// saysConfig is the part of a stub nix that names the caches nix goes by: the
// one in $STUB_CACHE, and whatever this user adds.
const saysConfig = `
case "$1 $2 $3" in
"config show --json") echo "{\"substituters\":{\"value\":[\"$STUB_CACHE\"]},\"require-sigs\":{\"value\":false}}"; exit ;;
"store info --json") echo '{"trusted":true}'; exit ;;
"eval --json "*) echo '{}'; exit ;;
esac
`

// works is the part of a stub nix that can build something else than the flake.
const works = `
case "$1 $2" in "build --expr") eval "${STUB_WORKS:-exit 0}" ;; esac
`

func TestMain(m *testing.M) {
	// Git sets these for a hook, and then every test would work on that repository.
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); strings.HasPrefix(name, "GIT_") {
			os.Unsetenv(name)
		}
	}
	os.Unsetenv("NIX_CONFIG") // hints depend on it
	retryPause = time.Millisecond
	if d, err := time.ParseDuration(os.Getenv("FLAKE_GATE_TEST_GIVE_UP")); err == nil {
		giveUp = d
	}
	if os.Getenv(asProgram) != "" {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}
