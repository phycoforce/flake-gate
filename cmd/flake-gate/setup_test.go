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

func TestMain(m *testing.M) {
	// Git sets these for a hook, and then every test would work on that repository.
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); strings.HasPrefix(name, "GIT_") {
			os.Unsetenv(name)
		}
	}
	retryPause = time.Millisecond
	if d, err := time.ParseDuration(os.Getenv("FLAKE_GATE_TEST_GIVE_UP")); err == nil {
		giveUp = d
	}
	if os.Getenv(asProgram) != "" {
		os.Exit(run(os.Args[1:]))
	}
	os.Exit(m.Run())
}
