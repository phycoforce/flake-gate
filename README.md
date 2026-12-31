# flake-gate

Update your NixOS flake without breaking it, or compiling a browser.

`nix flake update` takes the newest version of everything, and you find out at the next switch what does not work. flake-gate tries the update in a scratch copy first. It keeps every input that works, and holds back only the ones that

- **break your configuration:** an option or a package is gone, or a package is now marked as broken, insecure or unfree.
- **do not fit together yet:** home-manager already needs something from a newer nixpkgs, for example. Inputs that need each other's new version are updated together.
- **would make you compile** a package that no binary cache has, because its build on Hydra failed or has not finished. `nix build --dry-run` exits 0 in that case.
- **fail your own tests,** if you give it any.

```console
$ flake-gate update
   kept     disko         3f1c5e0b9a27
   held     home-manager  eval failed: attribute 'mkSomething' missing - see the run log
   held     nixpkgs       failed upstream on Hydra: lutris-unwrapped - self-heals once nixos-unstable ships a fix, never re-baseline
   current  sops-nix      -
```

The next run tries the held inputs again, so they catch up by themselves once upstream is ready.

There are two commands:

- **`flake-gate update`** bumps your inputs as above, by hand or every night in CI. Your `flake.lock` only changes once the new one has passed.
- **`flake-gate check`** judges the lock you have: does the system evaluate, and would anything compile that should have come from a cache?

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
$ nix run github:phycoforce/flake-gate/v0.8.8 -- check --policy flake-gate.json --cold
```

The first run downloads Go and builds flake-gate from source, because no cache has it. That is about 300 MB and takes a minute or two.

`--cold` plans against an empty store. Without it, a system you have already built has nothing left to judge.

The first run usually lists a few packages that no cache ever has, such as unfree ones. If you are fine with building those yourself, record them as your baseline:

```console
$ nix run github:phycoforce/flake-gate/v0.8.8 -- check --policy flake-gate.json --cold --write-baseline
```

This writes `flake-gate-baseline.txt`. Everything in it is tolerated from then on, so read it before you commit it. Packages that Hydra failed to build, or has not finished, are left out, because waiting fixes those.

## Update inputs

```console
$ nix run github:phycoforce/flake-gate/v0.8.8 -- update --policy flake-gate.json
```

Get `check` to pass on your current lock first. As long as it fails, every input is held for the same reason.

`update` tries all inputs together. If that fails, it tries them one at a time, then looks for held inputs that pass together, because some only work with each other's new version. An input that cannot be fetched is held too. So is one that imports from a package whose build was killed, usually because memory ran out, or whose download is damaged. One whose new version needs a server that does not answer is held as well, unless your current lock needs that server too. All of this happens in a scratch copy, and your `flake.lock` only changes once a lock has passed.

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
    timeout-minutes: 180
    steps:
      - uses: actions/checkout@v7
      - uses: cachix/install-nix-action@v32
        with:
          github_access_token: ${{ secrets.GITHUB_TOKEN }}
      - id: update
        run: nix run github:phycoforce/flake-gate/v0.8.8 -- update --ci --policy flake-gate.json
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

A cache that does not answer only matters if something is missing that it might have. Then `--ci` waits up to 15 minutes for it to come back before it gives up with exit 2. It waits as long for any other server that evaluation needs, and then holds the inputs that need it. Change that with `--wait`, or switch it off with `--wait 0`.

## With flake-parts

```nix
# flake.nix
inputs.flake-gate = {
  url = "github:phycoforce/flake-gate/v0.8.8";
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

Without flake-parts, `inputs.flake-gate.packages.${system}.default.withPolicy { toplevel = "..."; }` gives you the same package. Call it `flake-gate` in your flake's `packages`, because the commands in messages use that name.

## Policy

Only `toplevel` is required. An unknown setting is an error.

| Setting | Default | |
| --- | --- | --- |
| `toplevel` | | What a switch would build |
| `substituters` | `["https://cache.nixos.org"]` | Caches to probe, in order. List the ones your machine uses: naming a cache here does not make Nix use it. Passwords come from Nix's `netrc-file`. |
| `acceptFlakeConfig` | `false` | Trust the flake's own `nixConfig`. Turn it on if your extra caches are only named there. |
| `baseline` | `flake-gate-baseline.txt` | Packages that are expected to build locally. The path starts where your `flake.nix` is, or in the current directory (`--repo`) if `toplevel` names another flake. |
| `block` | none | Packages that must never build locally, baseline or not: a name `prefix`, with a version if you like (`electron-38`), and optionally a `hint` on where it should come from |
| `ownCache` | none | Your CI's cache, ignored while measuring the baseline |
| `maxBuilds` | `2000` | More builds than this look like an outage, not a lock problem |
| `maxI686` | `25` | Unserved 32-bit builds to tolerate, `0` for none |
| `hydra.url`, `hydra.jobset`, `hydra.maxLookups` | hydra.nixos.org, `nixos/unstable`, `10` | Where to ask why a package is missing, and for how many packages per run (`0` for none). On a stable channel, set its jobset, for example `nixos/release-26.11`. |
| `commands.*` | flake-gate's own | Commands the hints suggest, if you wrap them in a task runner |
| `configArtifactRegex`, `kmodClosureRegex` | built in | Names of per-machine files that no cache can have |
| `update.checks` | none | Your own tests (`name`, `run`, `ciOnly`). They run in the scratch copy. Files they regenerate are written back with the lock, so commit those too. Regenerate files in one check and evaluate the flake in another, because flake-gate judges the new files in between. |
| `update.commitSubject` | `chore(lock): update flake inputs` | |

## How it decides

flake-gate reads the plan of `nix build --dry-run` and looks at every derivation in it. It sets aside what costs nothing or can never be cached: source downloads, `preferLocalBuild`, wrappers without a compiler, and per-machine files such as systemd units. For the rest it asks each cache directly. A package counts as cached only if a cache has every part that is needed. Whatever none of the caches has is a violation, unless your baseline lists it.

Some configurations import a file from a package. Nix has to build such a package before it can evaluate the rest, so it is not in the plan, and flake-gate cannot stop Nix from building it. It counts like any other build.

A cache is no help if Nix does not use it, or does not trust the key it signs with: Nix would still compile. flake-gate checks both, and exits 2 with what to change. In CI, which usually judges for another machine, a cache that only the runner does not use is just a note.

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
| `2` | Could not judge, for example because a package is missing while a cache is down, or because Nix does not work on this machine. Nothing is blamed, and `update` changes nothing. `--wait 10m` gives an outage that long to pass first. After `--write-baseline` it also means that no baseline was written. |

`check --json FILE` writes the full result for scripts.

## Requirements and limits

- Linux, with `nix-command` and `flakes` enabled: `extra-experimental-features = nix-command flakes` in your `nix.conf`. Switching them on for one `nix run`, on its command line, is not enough, because flake-gate runs Nix too. Nix comes from your `PATH`.
- nixpkgs 26.05 or newer, if you use the flake-parts module or `inputs.nixpkgs.follows`. flake-gate is then built with the Go of your own nixpkgs, so a security fix in Go only reaches you when you update that. Older ones have a Go that gets no fixes any more.
- `check --cold` needs user namespaces if your configuration imports a file from a package that no cache has, because Nix then has to build it in the empty store. Ubuntu restricts them. `sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0` allows them until the next restart. In a systemd service, settings such as `ProtectHostname`, `PrivateDevices` and `SystemCallFilter` can get in the way too.
- `check --cold` puts the empty store into `$TMPDIR`. Without one that is `/tmp`, or `/var/lib` for root, because as root Nix 2.30 and newer refuse to build below a directory that others can write to. The store is deleted afterwards. If flake-gate itself is killed, a `flake-gate.*` stays there, which you can delete. Lix can leave an empty `nix-builds-*` there.
- `check` is tested in CI under Nix 2.28 to 2.36 and Lix 2.93 to 2.96. Output it does not recognize is exit 2, not a guess.
- Nix does not read a git repository that belongs to another user, for example as root in a container. The message has the command that allows it, `git config --global --add safe.directory <path>`. `update` needs the same for `<path>/.git`, because it clones the repository.
- `update` needs the flake and its `flake.lock` in a git repository, and a `toplevel` that starts with `.#`, or `.?submodules=1#`.
- `update` uses submodules as they are checked out, and Nix needs all of them to be. In GitHub Actions, set `submodules: recursive` on `actions/checkout`. If one of your checks changes a file in a submodule, `update` stops, because it never writes there.
- With five or more inputs held at once, `update` does not try every combination of them.
- `update` evaluates your system and looks at what a switch would build. Apart from packages your configuration imports from, it builds nothing unless you add `--build`, and it cannot tell whether a program still works once it runs.

## Origin

This grew out of the updater in [phycoforce/den-nix](https://github.com/phycoforce/den-nix), which has the history up to v0.1.0 under `tools/flake-gate`. That repository uses flake-gate and is a complete example: see [`modules/flake-gate.nix`](https://github.com/phycoforce/den-nix/blob/main/modules/flake-gate.nix) and [`flake-update.yml`](https://github.com/phycoforce/den-nix/blob/main/.github/workflows/flake-update.yml).

MIT licensed.
