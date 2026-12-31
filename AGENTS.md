# flake-gate

Guidance for coding agents, and a short tour for everyone else. People stay
responsible for what their agent produces: see the contributing guidelines.

`flake-gate check` says whether switching to a `flake.lock` would compile
something no cache serves. `flake-gate update` bumps inputs in a scratch copy,
holds back what fails, and writes back only a lock that passed. It is Go with
the standard library only.

People run it with write access to their repositories. A wrong pass is the
worst bug it can have, a false alarm the second worst.

## How a check works

1. Ask Nix for its plan with `nix build --dry-run`, and read which packages it
   would build or fetch. Packages it built just to evaluate count as builds.
2. Sort the builds. Downloads of sources, `preferLocalBuild`, wrappers and
   per-machine files cost nothing and never count.
3. Ask every cache in the policy whether it has the rest, and whether Nix uses
   that cache and trusts its key.
4. What no cache has is a violation, unless the baseline lists it. Hydra is
   asked why it is missing.

`update` does this for all inputs together. If that fails, it tries them one at
a time, then in combinations. After a pass it runs the repository's own checks.

## Layout

- `cmd/flake-gate`: the commands, and the I/O around the gate
  - `evalbuilds.go`: packages Nix built while evaluating, kept for a whole run
  - `hints.go`: the commands that messages suggest
  - `signals.go`: Ctrl-C and the like, so that temporary files are deleted
  - `wait.go`: `--wait`, for outages
- `internal/gate`: the decision, from nix output that was already captured.
  `logins.go` works out who lacks the password of a cache.
- `internal/nixexec`: the only place that runs `nix`
- `internal/nixplan`, `classify`, `probe`: read the plan, sort the
  derivations, ask the caches
- `internal/nixconf`: which caches and keys Nix really goes by
- `internal/policy`, `baseline`, `lockfile`: the files a user has
- `internal/hydra`: explains why something is missing. It never changes a
  verdict.
- `internal/update`: which inputs to keep or hold
- `internal/workspace`: the scratch copy, and writing back all or nothing
- `internal/cachetest`: a binary cache for tests
- `nix/`: the package and the flake-parts module
- `tests/`: the flake-parts module, and real runs under every Nix and Lix

## Commands

- `nix develop`, then `go vet ./... && go test -timeout 60s ./...`
- `nix flake check`: package, module and lint, as in CI. Nix only sees new
  files after `git add -N`.
- `nix build && tests/nix-versions.sh result/bin/flake-gate`: a real check and
  a real update under every supported Nix and Lix version

## Rules

- The exit codes are a contract: 0 pass, 1 violation, 2 cannot judge.
- Never save a lock unless exactly what is written back was judged.
- New behaviour needs a test that fails without it: take the change out once
  and see. Try it with real Nix too.
- No answer from a cache or from Hydra is not a "no".
- Output that is not recognized is "cannot judge", never a guess.
- A password only goes to the host it is for, and never into a message.
- Messages are short and plain, and say what to do next. A suggested command
  has to work when pasted.
- Comments are one line and say why, not what.
- PR titles follow Conventional Commits. PRs are squash-merged.

## What Nix does that is easy to miss

Most wrong passes so far came from one of these.

- A flake can import a file from a package. Nix builds that package while it
  evaluates, says so once, and never lists it in the plan. An evaluation from
  its cache says nothing at all, so that cache is switched off.
- Nix looks at output paths. The same package can have another `.drv`.
- A dry run does not check signatures. Nix compiles what a cache signed with a
  key it does not trust.
- A daemon that does not trust the user ignores their caches and passwords, but
  not a shorter list of caches. `--cold` does not go through the daemon, but a
  switch does.
- Nix sets a flake's `nixConfig` in alphabetical order, so `substituters` throws
  away what `extra-substituters` added.
- Ctrl-C reaches Nix too. It then exits 1, as it does for a broken flake.
- When memory runs out, the kernel often kills a build and not Nix. If the flake
  imports from that package, Nix calls it a failed evaluation.
- To build in the store of `--cold`, Nix needs user namespaces. Without them it
  refuses, or drops the sandbox and builds into the real `/nix/store`, which
  fails like a broken package. So `sandbox-fallback` is switched off there.
- Before it builds, Nix only tests for user, mount and PID namespaces. If anything
  else is forbidden that a sandbox needs, it fails halfway, with another message.
- Nix takes no store below a symlink. As root, Nix 2.30 and newer do not build
  below a directory that others can write to, and `/tmp` is one.
- A mistake in `nix.conf` and one in a flake's `nixConfig` get the same words, and a
  missing daemon gets many. So `Works` in `nixexec` lets Nix plan something else.
- A download that breaks off is `HTTP error 200` to Nix, or a truncated archive. That
  can be so every night, so it only holds the input, unlike an outage of a cache. In
  Lix 2.95, an outage is only a warning before `some substitutes ... failed`.
- A server that is gone for good looks like an outage. If the current lock does
  without it, `update` only holds the input that needs it, or it would stop every night.
- Nix 2.33 and newer say that git failed, but not why. Git said that before, maybe
  after a `\r` behind its progress. Its own lines start with `error: ` too.
- A builder that downloads says in its log why it failed. Any other has no network, so
  the same words in its log are the package's fault. Only the `.drv` tells them apart.
- That a remote builder is offline only stands in a line above, `cannot build on`. The
  error itself is about `max-jobs` or the system, and 2.33 does not even name `max-jobs`.
- Nix reads no git repository of another user, not even as root. Lix does. Only the
  path of the worktree counts in `safe.directory`, although Nix may name its `.git`.
- `experimental-features` in a flake's `nixConfig` replaces the user's, and can
  switch `flakes` off in Nix, not in Lix. On the command line, a feature only
  counts for that one call.
- Nix can wait for a stalled download for ever (2.34.9 and 2.35.6 with curl 8.24.0, unless
  patched), and a build may take hours. Nobody can tell which it is, so `stillRuns` in
  `nixexec` only says that Nix still runs, and never stops it.
- Wording and formats differ between versions, and between Nix and Lix.
  `FORCE_COLOR`, `IN_SYSTEMD`, the language and a setting in `nix.conf` can change
  them too.

## Releases

The version is in `nix/package.nix` and in every `vX.Y.Z` in `README.md`,
except the one under Origin. Merge, wait for CI on `main` to pass, then tag:
GitHub refuses a `v*` tag on a commit that has not passed. Releases are
immutable, so check the version in both files before that. The notes say what
may change for users.
[den-nix](https://github.com/phycoforce/den-nix) pins a release and is the first
real user of each one.

With `nix run`, a release keeps the Go of its `flake.lock`. The weekly `govulncheck`
looks at the newest release, and stays red until one with a fixed Go is out. The
flake-parts module and `inputs.nixpkgs.follows` build with the Go of the user's own
nixpkgs, which that scan does not see. So the notes have to say it if Go was the reason.
