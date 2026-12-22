// Package cachetest is a binary cache for tests.
package cachetest

import (
	"fmt"
	"net/http"
	"path"
	"strings"
)

// Answer says to r what a cache would that has the store paths whose hash
// passes has.
func Answer(w http.ResponseWriter, r *http.Request, has func(hash string) bool) {
	hash, isPath := strings.CutSuffix(path.Base(r.URL.Path), ".narinfo")
	switch {
	case path.Base(r.URL.Path) == "nix-cache-info":
		fmt.Fprint(w, "StoreDir: /nix/store\nWantMassQuery: 1\n")
	case isPath && has(hash):
		fmt.Fprintf(w, "StorePath: /nix/store/%s-x\nURL: nar/x.nar.xz\nNarSize: 1\n", hash)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

// Everything and Nothing are the two simple caches.
func Everything(string) bool { return true }
func Nothing(string) bool    { return false }
