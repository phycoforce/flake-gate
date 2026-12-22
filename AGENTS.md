# flake-gate

Guidance for coding agents, and a short tour for everyone else. People stay
responsible for what their agent produces: see the contributing guidelines.

`flake-gate check` says whether switching to a `flake.lock` would compile
something no cache serves. `flake-gate update` bumps inputs in a scratch copy,
holds back what fails, and writes back only a lock that passed. It is Go with
the standard library only.

People run it with write access to their repositories. A wrong pass is the
worst bug it can have, a false alarm the second worst.

## Layout

- `cmd/flake-gate`: the commands, and the I/O around the gate
- `internal/gate`: the decision, from nix output that was already captured
- `internal/nixplan`, `classify`, `probe`: read the plan, sort the
  derivations, ask the caches
- `internal/hydra`: explains why something is missing. It never changes a
  verdict.
- `internal/update`: which inputs to keep or hold
- `internal/workspace`: the scratch copy, and writing back all or nothing
- `nix/`: the package and the flake-parts module

## Commands

- `nix develop`, then `go vet ./... && go test -timeout 60s ./...`
- `nix flake check`: package, module and lint, as in CI
- `nix build && tests/nix-versions.sh result/bin/flake-gate`: a real check
  under every supported Nix and Lix version

## Rules

- The exit codes are a contract: 0 pass, 1 violation, 2 cannot judge.
- Never save a lock unless exactly what is written back was judged.
- New behaviour needs a test that fails without it. Try it with real Nix too.
- No answer from a cache or from Hydra is not a "no".
- Messages are short and plain, and say what to do next.
- Comments are one line and say why, not what.
- PR titles follow Conventional Commits. PRs are squash-merged.

## Releases

The version is in `nix/package.nix` and in every `vX.Y.Z` in `README.md`.
Releases are immutable, so check both before you tag.
