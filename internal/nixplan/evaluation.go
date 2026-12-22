package nixplan

import (
	"maps"
	"regexp"
	"slices"
	"strings"
)

// Evaluation is what nix -vvv names while it evaluates, built already or not.
type Evaluation struct {
	Instantiated []string // all it would build or fetch, or that this was once built with
	Imported     []string // what it had to have before it could go on
}

var reDrv = regexp.MustCompile(`/nix/store/[0-9a-z]{32}-[0-9a-zA-Z+._?=-]+\.drv`)

// ParseEvaluation tells the two apart by the one line an instantiation gets.
// Whatever else names a derivation is about realising it, in any version's words.
func ParseEvaluation(said string) Evaluation {
	instantiated, imported := map[string]bool{}, map[string]bool{}
	for line := range strings.Lines(said) {
		if strings.HasPrefix(line, " ") {
			continue // the plan
		}
		to := imported
		if strings.HasPrefix(line, "instantiated ") {
			to = instantiated
		}
		for _, drv := range reDrv.FindAllString(line, -1) {
			to[drv] = true
		}
	}
	return Evaluation{slices.Sorted(maps.Keys(instantiated)), slices.Sorted(maps.Keys(imported))}
}
