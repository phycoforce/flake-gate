package nixplan

import (
	"slices"
	"testing"
)

// Lines captured from nix 2.28 to 2.36 and Lix 2.93 to 2.96, for a flake that
// imports from tool and only mentions idle.
func TestParseEvaluation(t *testing.T) {
	const tool, idle = "/nix/store/6j5zh7w6p4xa01g41a7rcvr9k7qmmbbh-tool-1.0.drv", "/nix/store/i4dvbinccd2lkik5fh61pnjn3n5dndvs-idle-1.0.drv"
	const instantiated = "instantiated 'tool-1.0' -> '" + tool + "'\ninstantiated 'idle-1.0' -> '" + idle + "'\n"
	for what, line := range map[string]string{
		"a goal":            "obtaining derivation from '" + tool + "' and then building outputs 'out': woken up",
		"Nix's own warning": "warning: built '" + tool + "^out' during evaluation due to an import from derivation",
		"Lix's own warning": "warning: building '" + tool + "^out' during evaluation due to the use of import from derivation",
		"a build":           "building '" + tool + "'...",
	} {
		e := ParseEvaluation(instantiated + line + "\nthis derivation will be built:\n  " + idle + "\n")
		if !slices.Equal(e.Instantiated, []string{tool, idle}) || !slices.Equal(e.Imported, []string{tool}) {
			t.Errorf("%s: got %+v", what, e)
		}
	}
	if e := ParseEvaluation("this derivation will be built:\n  " + idle + "\n"); len(e.Instantiated)+len(e.Imported) != 0 {
		t.Errorf("only a plan: got %+v", e)
	}
}
