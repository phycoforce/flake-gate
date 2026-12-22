# flake-gate

Update your NixOS flake without surprise compiles.

`nixos-unstable` regularly ships a package that no binary cache can serve: its build failed on Hydra, or has not finished. `nix flake update` takes it anyway, `--dry-run` exits 0, and your next switch compiles a browser. flake-gate finds that out first, and holds back only the input that causes it.

- **`flake-gate check`** answers one question about a lock: would anything compile locally that should have come from a cache?
- **`flake-gate update`** bumps your inputs, keeps the ones that pass, and holds back the ones that don't, each with a reason.

```console
$ flake-gate update
   kept     home-manager  69436795f4d7
   held     nixpkgs       failed upstream on Hydra: lutris-unwrapped - self-heals once nixos-unstable ships a fix, never re-baseline
   current  disko         -
```

## Try it

Save this as `flake-gate.json` in your flake, with your host's name and any other caches you use:

```json
{
  "toplevel": ".#nixosConfigurations.myhost.config.system.build.toplevel",
  "substituters": ["https://cache.nixos.org"]
}
```

Then check the lock you have now:

```console
$ nix run github:phycoforce/flake-gate/v0.5.0 -- check --policy flake-gate.json --cold
```

`--cold` plans against an empty store. Without it, a system you have already built has nothing left to judge.

The first run usually lists a few packages that no cache ever has, such as unfree ones. If you are fine with building those yourself, record them as your baseline:

```console
$ nix run github:phycoforce/flake-gate/v0.5.0 -- check --policy flake-gate.json --cold --write-baseline
```

This writes `flake-gate-baseline.txt`. Everything in it is tolerated from then on, so read it before you commit it. Packages that Hydra failed to build, or has not finished, are left out, because waiting fixes those.

## Update inputs

```console
$ nix run github:phycoforce/flake-gate/v0.5.0 -- update --policy flake-gate.json
```

Get `check` to pass on your current lock first. As long as it fails, every input is held for the same reason.

`update` tries all inputs together. If that fails, it tries them one at a time, then looks for held inputs that pass together, because some only work with each other's new version. All of this happens in a scratch copy, and your `flake.lock` only changes once a lock has passed.

It works on the files git tracks, so `flake.lock` has to be one of them.

Name inputs to update just those: `update --policy flake-gate.json nixpkgs home-manager`. Add `--build` to really build the system before accepting the lock.

### In GitHub Actions

```yaml
name: Update flake
on:
  schedule:
    - cron: "17 4 * * *"
  workflow_dispatch:

permissions:
  contents: write

jobs:
  update:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v7
      - uses: cachix/install-nix-action@v32
        with:
          github_access_token: ${{ secrets.GITHUB_TOKEN }}
      - id: update
        run: nix run github:phycoforce/flake-gate/v0.5.0 -- update --ci --policy flake-gate.json
      - if: steps.update.outputs.changed == 'true'
        run: |
          git config user.name 'github-actions[bot]'
          git config user.email '41898282+github-actions[bot]@users.noreply.github.com'
          git add --all
          git commit --file "$RUNNER_TEMP/commit-message.txt"
          git push
      - if: always()
        run: cat "$RUNNER_TEMP/flake-update-summary.md" >>"$GITHUB_STEP_SUMMARY" || true
```

`--ci` sets the step outputs `changed` and `held`, and writes a commit message and a job summary that name every kept and held input. A push made with `GITHUB_TOKEN` does not start other workflows, so put your own tests in `update.checks` (below).

A cache that does not answer only matters if something is missing that it might have. Then `--ci` waits up to 15 minutes for it to come back before it gives up with exit 2. Change that with `--wait`, or switch it off with `--wait 0`.

## With flake-parts

```nix
# flake.nix
inputs.flake-gate = {
  url = "github:phycoforce/flake-gate/v0.5.0";
  inputs.nixpkgs.follows = "nixpkgs";
};
```

```nix
# a flake-parts module
{ inputs, ... }:
{
  imports = [ inputs.flake-gate.flakeModules.default ];

  flake-gate.policy = {
    toplevel = ".#nixosConfigurations.myhost.config.system.build.toplevel";
    block = [
      {
        prefix = "firefox-unwrapped";
        hint = "cache.nixos.org (multi-hour build)";
      }
    ];
    update.checks = [
      {
        name = "flake check";
        run = "nix flake check";
        ciOnly = true;
      }
    ];
  };
}
```

The policy is then built in: `nix run .#flake-gate -- update`.

Without flake-parts, `inputs.flake-gate.packages.${system}.default.withPolicy { toplevel = "..."; }` gives you the same package.

## Policy

Only `toplevel` is required. An unknown setting is an error.

| Setting | Default | |
| --- | --- | --- |
| `toplevel` | | What a switch would build |
| `substituters` | `["https://cache.nixos.org"]` | Caches to probe, in order |
| `acceptFlakeConfig` | `false` | Trust the flake's own `nixConfig`. Turn it on if your extra caches are only named there. |
| `baseline` | `flake-gate-baseline.txt` | Packages that are expected to build locally |
| `block` | none | Packages that must never build locally, baseline or not: a name `prefix`, and optionally a `hint` on where it should come from |
| `ownCache` | none | Your CI's cache, ignored while measuring the baseline |
| `maxBuilds` | `2000` | More builds than this look like an outage, not a lock problem |
| `maxI686` | `25` | Unserved 32-bit builds to tolerate, `0` for none |
| `hydra.url`, `hydra.jobset`, `hydra.maxLookups` | hydra.nixos.org, `nixos/unstable`, `10` | Where to ask why a package is missing, and for how many packages per run. On a stable channel, set its jobset, for example `nixos/release-26.11`. |
| `commands.*` | flake-gate's own | Commands the hints suggest, if you wrap them in a task runner |
| `configArtifactRegex`, `kmodClosureRegex` | built in | Names of per-machine files that no cache can have |
| `update.checks` | none | Your own tests (`name`, `run`, `ciOnly`). They run in the scratch copy. Files they regenerate are written back with the lock, so commit those too. |
| `update.commitSubject` | `chore(lock): update flake inputs` | |

## How it decides

flake-gate reads the plan of `nix build --dry-run` and looks at every derivation in it. It sets aside what costs nothing or can never be cached: source downloads, `preferLocalBuild`, wrappers without a compiler, and per-machine files such as systemd units. For the rest it asks each cache directly. Whatever none of them has is a violation, unless your baseline lists it.

For each violation it looks up that exact build on Hydra, so you know whether waiting will help:

| | |
| --- | --- |
| `failed-upstream` | The build failed, or something it needs did. Wait for a fix. |
| `hydra-pending` | Being built, or built but not in the cache yet. Wait. |
| `no-hydra-job` | Hydra has no job for it, under this name or in the package sets it could belong to (`python314Packages.*`, `kdePackages.*` and so on), and no build log. It probably never builds it, for example because it is unfree. Look it up before you add it to the baseline. |
| `inconclusive` | Hydra could not say |

Exit codes, for both commands:

| | |
| --- | --- |
| `0` | `check`: nothing unexpected. `update`: done, held inputs included. |
| `1` | `check`: violations, or the system does not evaluate. `update`: the run itself broke. |
| `2` | Could not judge, for example because a package is missing while a cache is down. Nothing is blamed, and `update` changes nothing. `--wait 10m` gives an outage that long to pass first. |

`check --json FILE` writes the full result for scripts.

## Requirements and limits

- Linux, with `nix-command` and `flakes` enabled. Nix comes from your `PATH`.
- nixpkgs 25.11 or newer, if you use `inputs.nixpkgs.follows`.
- `check` is tested in CI under Nix 2.28 to 2.36 and Lix 2.93 to 2.96. Output it does not recognize is exit 2, not a guess.
- `update` needs the flake and its `flake.lock` in a git repository, and a `toplevel` that starts with `.#`, or `.?submodules=1#`.
- `update` uses submodules as they are checked out, and Nix needs all of them to be. In GitHub Actions, set `submodules: recursive` on `actions/checkout`. If one of your checks changes a file in a submodule, `update` stops, because it never writes there.
- With five or more inputs held at once, `update` does not try every combination of them.

## Origin

This grew out of the updater in [phycoforce/den-nix](https://github.com/phycoforce/den-nix), which has the history up to v0.1.0 under `tools/flake-gate`. That repository uses flake-gate and is a complete example: see [`modules/flake-gate.nix`](https://github.com/phycoforce/den-nix/blob/main/modules/flake-gate.nix) and [`flake-update.yml`](https://github.com/phycoforce/den-nix/blob/main/.github/workflows/flake-update.yml).

MIT licensed.
