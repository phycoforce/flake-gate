#!/usr/bin/env bash
# Runs `flake-gate check` on tests/flake under several Nix and Lix versions.
# Their plan and derivation formats differ; the answer must not.
#
# Usage: tests/nix-versions.sh <flake-gate binary>
set -euo pipefail
gate="$(realpath "$1")"
cd "$(dirname "${BASH_SOURCE[0]}")"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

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
done
exit "$failed"
