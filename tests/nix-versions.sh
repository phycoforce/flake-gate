#!/usr/bin/env bash
# Runs `flake-gate check` on tests/flake under several Nix and Lix versions,
# and `flake-gate update` on a flake that imports from a package.
# Their plan and derivation formats differ; the answer must not.
#
# Usage: tests/nix-versions.sh <flake-gate binary>
set -euo pipefail
gate="$(realpath "$1")"
cd "$(dirname "${BASH_SOURCE[0]}")"
work="$(mktemp -d)"
trap 'rc=$?; [ "$rc" = 0 ] || tail -n 20 "$work/log"; rm -rf "$work"' EXIT

old="github:NixOS/nixpkgs/b6018f87da91d19d0ab4cf979885689b469cdd41" # nixos-25.11
new="github:NixOS/nixpkgs/23bf3288d87fd6d46b0f2ef6e7050b770839f5d6"
versions=(
  "$old#nixVersions.nix_2_28"
  "$old#nixVersions.nix_2_30"
  "$old#nixVersions.nix_2_31"
  "$old#nixVersions.nix_2_32"
  "$old#nixVersions.nix_2_33"
  "$new#nixVersions.nix_2_34"
  "$new#nixVersions.nix_2_35"
  "$new#nixVersions.nix_2_36"
  "$old#lixPackageSets.stable.lix" # 2.93
  "$new#lixPackageSets.lix_2_95.lix"
  "$new#lixPackageSets.lix_2_96.lix"
)

# The new version of input "tool" makes the flake import from a package no
# cache has. Nix builds that for the batch, and is silent about it when "tool" is
# tried alone, which is before "unrelated". By then its .drv is another one with
# the same output, because of how its source is fetched. Every version mentions
# the package, which must not hold "unrelated". $1 is what makes it new.
import_flake() {
  rm -rf "$work/flakes"
  mkdir -p "$work/flakes"/{tool,unrelated,system}
  cd "$work/flakes"
  for input in tool unrelated; do
    git init --quiet $input
    echo '{ outputs = _: { new = false; }; }' >$input/flake.nix
    commit $input
  done
  cat >system/flake.nix <<EOF
{
  inputs.tool.url = "git+file://$PWD/tool";
  inputs.unrelated.url = "git+file://$PWD/unrelated";
  outputs = { tool, unrelated, ... }:
    let
      sh = name: script: derivation {
        inherit name;
        system = "x86_64-linux";
        builder = "/bin/sh";
        args = [ "-c" script ];
      };
      src = derivation {
        name = "test-src";
        system = "x86_64-linux";
        builder = "/bin/sh";
        args = [ "-c" "echo $1 >\$out" ];
        mirror = toString unrelated.new;
        outputHash = builtins.hashString "sha256" "$1\n";
        outputHashAlgo = "sha256";
      };
      dep = sh "test-dep-1.0" "read x <\${src}; echo \$x >\$out";
      tool' = sh "test-tool-1.0" "read x <\${dep}; echo 1 >\$out";
    in {
      x = sh "nixos-system-test" ": \${builtins.unsafeDiscardStringContext tool'.drvPath}; echo \${toString (if tool.new then import tool' else 0)} \${toString unrelated.new} >\$out";
    };
}
EOF
  echo '{"toplevel": ".#x", "hydra": {"url": "http://127.0.0.1:1"}}' >system/policy.json
  git init --quiet system
  (cd system && git add . && nix flake lock)
  commit system
  for input in tool unrelated; do
    echo '{ outputs = _: { new = true; }; }' >$input/flake.nix
    commit $input
  done
}

commit() {
  git -C "$1" add .
  git -C "$1" -c user.name=test -c user.email=test@localhost -c commit.gpgsign=false commit --quiet --message=test
}

failed=0
for spec in "${versions[@]}"; do
  nix="$(nix build "$spec^out" --no-link --print-out-paths --max-jobs 0)"
  version="$("$nix/bin/nix" --version | sed -n 1p)"
  rc=0
  PATH="$nix/bin:$PATH" "$gate" check --cold --repo flake --policy flake/policy.json --json "$work/result.json" \
    >"$work/log" 2>&1 || rc=$?
  jq -S '{verdict, counts: (.counts | del(.fetched)), violations: [.violations[] | {pname, kind, system}], tolerated, trivial}' \
    "$work/result.json" >"$work/got.json" || true
  if [ "$rc" -eq 1 ] && diff -u expected.json "$work/got.json"; then
    echo "ok    $version"
  else
    echo "FAIL  $version (exit $rc)"
    tail -n 20 "$work/log"
    failed=1
  fi

  (import_flake "$(date +%s%N)") >"$work/log" 2>&1 # else the trap prints into the log
  rc=0
  PATH="$nix/bin:$PATH" RUNNER_TEMP="$work" GITHUB_OUTPUT='' "$gate" update --ci --wait 0 --repo "$work/flakes/system" \
    --policy "$work/flakes/system/policy.json" >>"$work/log" 2>&1 || rc=$?
  if [ "$rc" -eq 0 ] && grep -q '^kept: unrelated' "$work/commit-message.txt" &&
    grep -q '^held: tool .*test-dep.*test-tool' "$work/commit-message.txt"; then
    echo "ok    $version, import from a package"
  else
    echo "FAIL  $version, import from a package (exit $rc)"
    tail -n 40 "$work/log"
    failed=1
  fi
done
exit "$failed"
