package classify

import (
	"cmp"
	"maps"
	"slices"
	"strings"
)

// Reach returns those of built that a lock needs: what it imports, what its
// planned builds take in, and what those in turn were built with. A .drv may
// differ from the one in built and still have its outputs, which is all nix
// looks at. What served (.drv names) has is fetched, whatever it was built with.
func Reach(derivs map[string]Derivation, built []string, served map[string]bool, imported, planned []string) []string {
	maker := map[string]string{} // of an output or .drv
	for _, drv := range built {
		maker[storeName(drv)] = drv
		for _, o := range derivs[storeName(drv)].Outputs {
			maker[o.id(drv)] = drv
		}
	}
	queue := slices.Clone(imported)
	for _, drv := range planned {
		queue = append(queue, derivs[storeName(drv)].inputs()...)
	}
	seen, needed := map[string]bool{}, map[string]bool{}
	for ; len(queue) > 0; queue = queue[1:] {
		name := storeName(queue[0])
		if seen[name] {
			continue
		}
		seen[name] = true
		made := []string{maker[name]}
		for _, o := range derivs[name].Outputs {
			made = append(made, maker[o.id(name)])
		}
		for _, drv := range made {
			if drv != "" {
				needed[drv] = true
				if !served[storeName(drv)] {
					queue = append(queue, derivs[name].inputs()...)
				}
			}
		}
	}
	return slices.Sorted(maps.Keys(needed))
}

func (d Derivation) inputs() []string {
	return slices.Concat(slices.Collect(maps.Keys(d.InputDrvs)), slices.Collect(maps.Keys(d.Inputs.Drvs)))
}

// id is the same for two outputs only if their path is. Nix 2.32 and newer
// leave that out if the contents decide it.
func (o Output) id(drv string) string {
	if o.Path != "" || o.Hash == nil {
		return cmp.Or(o.Path, drv)
	}
	_, name, _ := strings.Cut(storeName(drv), "-")
	return strings.Join([]string{name, o.Method, *o.Hash}, " ")
}
