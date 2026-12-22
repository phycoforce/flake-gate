package main

import (
	"os"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	retryPause = time.Millisecond
	os.Exit(m.Run())
}
