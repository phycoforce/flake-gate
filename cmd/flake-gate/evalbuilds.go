package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/phycoforce/flake-gate/internal/classify"
	"github.com/phycoforce/flake-gate/internal/nixconf"
	"github.com/phycoforce/flake-gate/internal/nixexec"
	"github.com/phycoforce/flake-gate/internal/nixplan"
	"github.com/phycoforce/flake-gate/internal/probe"
)

// evalBuilds are the derivations nix built to evaluate, in this run. It builds
// each only once, so they are kept from one lock to the next: true while one
// may count against a lock, false once it cannot.
type evalBuilds map[string]bool

func (b evalBuilds) add(drvs []string) {
	for _, drv := range drvs {
		if _, known := b[drv]; !known {
			b[drv] = true
		}
	}
}

func (b evalBuilds) settle(drvs []string) {
	for _, drv := range drvs {
		b[drv] = false
	}
}

func (b evalBuilds) open() bool { return slices.Contains(slices.Collect(maps.Values(b)), true) }

// errSilent is a nix that does not say what it instantiates.
var errSilent = errors.New("nix does not name what it evaluates")

// needed returns the open ones that this lock needs too. Nix is silent about
// them by now, so it has to evaluate again and name everything.
// What served says a cache has by now is judged, but not what it was built with.
func (b evalBuilds) needed(ctx context.Context, opts nixexec.DryRunOptions, planned []string, served func([]probe.Candidate) map[string]bool) ([]string, error) {
	derivs := map[string]classify.Derivation{}
	show := func(drvs []string) error {
		docs, err := nixexec.DerivationShow(ctx, opts.Dir, opts.Store, drvs, 300)
		if err != nil {
			return fmt.Errorf("nix derivation show failed: %w", err)
		}
		more, err := classify.Parse(docs...)
		maps.Copy(derivs, more)
		return err
	}
	if err := show(slices.Sorted(maps.Keys(b))); err != nil {
		return nil, err
	}
	var ask []probe.Candidate
	for _, row := range classify.Classify(derivs, slices.Collect(maps.Keys(b))...) {
		if row.Kind != classify.Check { // never counts, and is most of what flakes import
			b.settle([]string{"/nix/store/" + row.Drv})
		} else if len(row.Outs) > 0 {
			ask = append(ask, probe.Candidate{Drv: row.Drv, Outs: row.Outs})
		}
	}
	if !b.open() {
		return nil, nil
	}

	said, rc, err := nixexec.Evaluate(ctx, opts)
	if err != nil {
		return nil, err
	}
	if rc != 0 {
		last := fmt.Sprintf("exit status %d", rc)
		if lines := errorLine.FindAllString(said, -1); len(lines) > 0 {
			last = nixconf.WithoutPasswords(strings.TrimSpace(lines[len(lines)-1]))
		}
		return nil, errors.New(last)
	}
	evaluation := nixplan.ParseEvaluation(said)
	if len(evaluation.Instantiated) == 0 {
		return nil, errSilent
	}

	names := map[string]bool{}
	for drv := range b {
		names[nameOf(drv)] = true
	}
	more := slices.Clone(planned)
	for _, drv := range slices.Concat(evaluation.Instantiated, evaluation.Imported) {
		if names[nameOf(drv)] { // the same outputs have the same name
			more = append(more, drv)
		}
	}
	slices.Sort(more)
	if err := show(slices.Compact(more)); err != nil {
		return nil, err
	}
	out := classify.Reach(derivs, slices.Collect(maps.Keys(b)), served(ask), evaluation.Imported, planned)
	return slices.DeleteFunc(out, func(drv string) bool { return !b[drv] }), nil
}

// nameOf drops the store directory and the hash.
func nameOf(drv string) string {
	_, name, _ := strings.Cut(path.Base(drv), "-")
	return name
}
