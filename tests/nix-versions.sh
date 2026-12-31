#!/usr/bin/env bash
# Runs `flake-gate check` on tests/flake under several Nix and Lix versions,
# and `flake-gate update` on a flake that imports from a package. Then a local
# update has to keep the user's access tokens, and neither a stopped Nix, nor a
# killed build of an import, nor a machine that does not allow one, nor a feature
# that is switched off, nor an outage, nor a Nix that does not work, nor a repository
# of another user is a verdict. A server that is gone only holds what needs it.
# Their plan and derivation formats differ; the answer must not.
#
# Usage: tests/nix-versions.sh <flake-gate binary>
set -euo pipefail
gate="$(realpath "$1")"
cd "$(dirname "${BASH_SOURCE[0]}")"
work="$(mktemp -d)"
: >"$work/log"
trap 'rc=$?; [ "$rc" = 0 ] || tail -n 20 "$work/log"; [ -z "${server:-}" ] || kill "$server" 2>/dev/null || true; rm -rf "$work"' EXIT

old="github:NixOS/nixpkgs/b6018f87da91d19d0ab4cf979885689b469cdd41" # nixos-25.11
# The one of flake.lock, so that this moves along with it.
new="github:NixOS/nixpkgs/$(jq -er .nodes.nixpkgs.locked.rev ../flake.lock)" || { echo "FAIL  flake.lock has no nixpkgs"; exit 1; }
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

# Nobody would test a version that nixpkgs has and this list has not.
for set in nixVersions lixPackageSets; do
  # shellcheck disable=SC2016 # that is Nix, not bash
  names="$(nix eval --raw "$new#$set" --apply 'set: toString (builtins.filter
    (name: builtins.match "(nix|lix)_[0-9]+_[0-9]+" name != null && (builtins.tryEval (set.${name}.lix or set.${name}).version).success)
    (builtins.attrNames set))' 2>"$work/log")"
  for name in $names; do
    case "${versions[*]} " in
      *"#$set.$name "* | *"#$set.$name.lix "*) ;;
      *) echo "FAIL  nixpkgs also has $set.$name, add it to the versions" && exit 1 ;;
    esac
  done
done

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

# Takes long enough to evaluate that Nix can be stopped meanwhile.
mkdir "$work/slow" "$work/bin"
cat >"$work/slow/flake.nix" <<'EOF'
{ outputs = _: { x = let l = builtins.genList (n: n) 10000; in builtins.foldl' (a: _: builtins.foldl' (b: c: b + c) a l) 0 l; }; }
EOF
echo '{"toplevel": "path:.#x"}' >"$work/slow/policy.json"
# The kernel kills this build, as it does when memory runs out.
mkdir "$work/killed"
cat >"$work/killed/flake.nix" <<'EOF'
{ outputs = _: { x = import (derivation { name = "test-killed-1.0"; system = "x86_64-linux"; builder = "/bin/sh"; args = [ "-c" "ulimit -t 1; while :; do :; done" ]; }); }; }
EOF
printf '#!/bin/sh\necho borrowed\n' >"$work/bin/gh"
chmod +x "$work/bin/gh"

# Imports from a package, and is fine.
mkdir "$work/import"
cat >"$work/import/flake.nix" <<'EOF'
{
  outputs = _:
    let sh = name: script: derivation { inherit name; system = "x86_64-linux"; builder = "/bin/sh"; args = [ "-c" script ]; };
    in rec { x = sh "nixos-system-test" "echo ${toString (import dep)} >$out"; dep = sh "test-import-1.0" "echo 1 >$out"; };
}
EOF
echo test-import >"$work/import/flake-gate-baseline.txt"

# A mistake that may also be in nix.conf, but here only the flake has it.
mkdir "$work/mistake"
echo '{ nixConfig.sandbox = "maybe"; outputs = _: { }; }' >"$work/mistake/flake.nix"
echo '{"toplevel": "path:.#x", "acceptFlakeConfig": true}' >"$work/mistake/policy.json"

# Imports from a package for another machine, and from a file on a server that is down.
mkdir "$work/foreign" "$work/fetch"
sed 's/x86_64-linux/riscv64-linux/' "$work/import/flake.nix" >"$work/foreign/flake.nix"
cat >"$work/fetch/flake.nix" <<'EOF'
{ outputs = _: { x = import (derivation { name = "test-fetch"; builder = "builtin:fetchurl"; system = "builtin"; url = "http://127.0.0.1:1/x.nix"; outputHashAlgo = "sha256"; outputHash = "sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="; outputHashMode = "flat"; }); }; }
EOF

# A git server without any repository.
mkdir "$work/served"
for _ in {1..20}; do
  port=$((20000 + RANDOM % 10000))
  "$(git --exec-path)/git-daemon" --listen=127.0.0.1 --port="$port" --base-path="$work/served" "$work/served" 2>"$work/log" &
  server=$!
  sleep 0.5
  if kill -0 "$server" 2>/dev/null; then break; fi
  server=""
done
[ -n "$server" ]

# The new version of "tool" reads a file from the git repository $1.
gone_flake() {
  rm -rf "$work/gone"
  mkdir -p "$work/gone"/{tool,unrelated,system}
  cd "$work/gone"
  for input in tool unrelated; do
    git init --quiet $input
    echo '{ outputs = _: { new = ""; }; }' >$input/flake.nix
    commit $input
  done
  cat >system/flake.nix <<EOF
{
  inputs.tool.url = "git+file://$PWD/tool";
  inputs.unrelated.url = "git+file://$PWD/unrelated";
  outputs = { tool, unrelated, ... }: {
    x = derivation { name = "nixos-system-test"; system = "x86_64-linux"; builder = "/bin/sh"; args = [ "-c" "echo \${tool.new} \${unrelated.new} >\$out" ]; };
  };
}
EOF
  git init --quiet system
  (cd system && git add . && nix flake lock)
  commit system
  echo '{ outputs = _: { new = "yes"; }; }' >unrelated/flake.nix
  commit unrelated
  echo "{ outputs = _: { new = builtins.readFile ((builtins.fetchGit { url = \"$1\"; rev = \"0123456789012345678901234567890123456789\"; }) + \"/f\"); }; }" >tool/flake.nix
  commit tool
}

# Nix takes no store below a symlink, so a TMPDIR like this one has to be resolved.
mkdir "$work/real"
ln -s real "$work/link"

# Runs a command on a machine with user namespaces ("allowed"), with some that
# Nix cannot use, as on Ubuntu ("unusable"), or without any ("none"). Nix does not
# test for network namespaces ("no network") or terminals ("no terminals"). In an
# "outage", no cache answers any more. Lix 2.95 only notices that if it knows them.
namespaces() {
  local how="$1"
  shift
  case "$how" in
  allowed) "$@" ;;
  unusable)
    unshare --user --map-root-user --mount sh -c 'mount --bind /dev/null /proc/version && exec unshare --user "$@"' sh \
      --map-user="$(id -u)" --map-group="$(id -g)" "$@"
    ;;
  none)
    unshare --user --map-current-user --keep-caps sh -c 'echo 0 >/proc/sys/user/max_user_namespaces && exec "$@"' sh "$@"
    ;;
  "no network")
    unshare --user --map-current-user --keep-caps sh -c 'echo 0 >/proc/sys/user/max_net_namespaces && exec "$@"' sh "$@"
    ;;
  "no terminals")
    unshare --user --map-root-user --mount sh -c 'mount -t tmpfs none /dev/pts && exec unshare --user "$@"' sh \
      --map-user="$(id -u)" --map-group="$(id -g)" "$@"
    ;;
  outage) # without any address, Nix knows that it is offline, and asks no cache
    unshare --user --map-current-user --keep-caps --net sh -c 'ip address add 192.0.2.1/32 dev lo && ip link set lo up && exec "$@"' sh "$@"
    ;;
  esac
}

# Runs a command as a root with build users, and fails if something is left where only
# root can write. That takes no rights, only an entry in /etc/subuid.
as_root() {
  # shellcheck disable=SC2016 # the inner shell expands these
  unshare --user --map-root-user --map-auto --mount --pid --fork --mount-proc bash -c '
    set -e
    mount -t devpts -o newinstance,ptmxmode=0666,mode=620 none /dev/pts
    mount --bind /dev/pts/ptmx /dev/ptmx
    mount -t tmpfs -o mode=755 none /var/lib
    mount -t tmpfs -o mode=755 none /nix/var/nix
    [ ! -e /etc/gitconfig ] || mount --bind /dev/null /etc/gitconfig # trusts every repository in CI
    rc=0
    "$@" || rc=$?
    left="$(ls -A /var/lib)"
    [ -z "$left" ] || { echo "left in /var/lib: $left"; rc=99; }
    exit "$rc"' bash env -u TMPDIR -u XDG_CONFIG_HOME -u GIT_CONFIG_GLOBAL HOME="$work/root" XDG_CACHE_HOME="$work/root" "$@"
}
# What is missing for that, "" if nothing. In CI, that is a failure.
no_root="$( (getent group nixbld >/dev/null || echo "there is no group nixbld"; as_root true) 2>&1 || true)"

# Runs a command without any setting but those in $USER_CONF.
mkdir "$work/no-conf"
echo "experimental-features = nix-command" >"$work/half.conf"
without_features() {
  env -u NIX_CONFIG PATH="$nix/bin:$PATH" NIX_CONF_DIR="$work/no-conf" NIX_USER_CONF_FILES="${USER_CONF:-/dev/null}" "$@"
}

failed=0
for spec in "${versions[@]}"; do
  nix="$(nix build "$spec^out" --no-link --print-out-paths --max-jobs 0)"
  version="$("$nix/bin/nix" --version | sed -n 1p)"
  rc=0
  # CI often sets FORCE_COLOR, Lix knows log-format, and IN_SYSTEMD puts a level before
  # each line. Any of them could hide what Nix says, its plan included.
  PATH="$nix/bin:$PATH" FORCE_COLOR=1 CLICOLOR_FORCE=1 IN_SYSTEMD=1 NIX_CONFIG="log-format = internal-json" "$gate" check --cold --repo flake --policy flake/policy.json --json "$work/result.json" \
    >"$work/log" 2>&1 || rc=$?
  jq -S '{verdict, counts: (.counts | del(.fetched)), violations: [.violations[] | {pname, kind, system}], tolerated, trivial}' \
    "$work/result.json" >"$work/got.json" || true
  if [ "$rc" -eq 1 ] && diff -u expected.json "$work/got.json" && ! grep "signatures were not checked" "$work/log"; then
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

  echo '{ outputs = _: { new = 2; }; }' >"$work/flakes/unrelated/flake.nix"
  commit "$work/flakes/unrelated"
  jq --arg run "nix config show access-tokens >'$work/tokens'" '.update.checks = [{name: "tokens", run: $run}]' \
    "$work/flakes/system/policy.json" >"$work/tokens.json"
  rm -f "$work/tokens"
  rc=0
  PATH="$work/bin:$nix/bin:$PATH" NIX_CONFIG="access-tokens = gitlab.example=own" "$gate" update \
    --repo "$work/flakes/system" --policy "$work/tokens.json" unrelated >"$work/log" 2>&1 || rc=$?
  if [ "$rc" -eq 0 ] && grep -q gitlab.example=own "$work/tokens" && grep -q github.com=borrowed "$work/tokens"; then
    echo "ok    $version, access tokens"
  else
    echo "FAIL  $version, access tokens (exit $rc)"
    tail -n 20 "$work/log"
    failed=1
  fi

  rc=0
  PATH="$nix/bin:$PATH" "$gate" check --repo "$work/slow" --policy "$work/slow/policy.json" >"$work/log" 2>&1 &
  sleep 1
  for _ in {1..100}; do
    if pkill -TERM -P $!; then break; fi
    sleep 0.1
  done
  wait $! || rc=$?
  if [ "$rc" -eq 2 ]; then
    echo "ok    $version, stopped"
  else
    echo "FAIL  $version, stopped (exit $rc)"
    tail -n 20 "$work/log"
    failed=1
  fi

  rc=0
  PATH="$nix/bin:$PATH" "$gate" check --cold --repo "$work/killed" --policy "$work/slow/policy.json" >"$work/log" 2>&1 || rc=$?
  if [ "$rc" -eq 2 ] && grep -q "the build of .*-test-killed-1.0.drv was killed" "$work/log"; then
    echo "ok    $version, killed build"
  else
    echo "FAIL  $version, killed build (exit $rc)"
    tail -n 20 "$work/log"
    failed=1
  fi

  # Older versions would go on without a sandbox if they may.
  for how in allowed unusable none "no network" "no terminals" outage; do
    rc=0 want=2 says="is not allowed the namespaces it needs" tmp="$work"
    case "$how" in
    allowed) want=0 says="" tmp="$work/link" ;;
    no\ *) says="could not start a process it needs to evaluate this flake" ;;
    outage) says="nix failed on a network error, not on this lock" ;;
    esac
    PATH="$nix/bin:$PATH" TMPDIR="$tmp" NIX_CONFIG=$'sandbox-fallback = true\ndownload-attempts = 1' namespaces "$how" \
      "$gate" check --cold --repo "$work/import" --policy "$work/slow/policy.json" >"$work/log" 2>&1 || rc=$?
    if [ "$rc" -eq "$want" ] && grep -q "$says" "$work/log"; then
      echo "ok    $version, user namespaces: $how"
    else
      echo "FAIL  $version, user namespaces: $how (exit $rc)"
      tail -n 20 "$work/log"
      failed=1
    fi
  done

  # As root, Nix 2.30 and newer refuse to build below /tmp.
  check=(check --cold --repo "$work/import" --policy "$work/slow/policy.json")
  if [ -n "$no_root" ]; then
    echo "$([ -n "${CI:-}" ] && echo FAIL || echo skip)  $version, as root: $no_root"
    [ -z "${CI:-}" ] || failed=1
  else
    rc=0 tmp=0
    PATH="$nix/bin:$PATH" as_root "$gate" "${check[@]}" >"$work/log" 2>&1 || rc=$?
    PATH="$nix/bin:$PATH" as_root env TMPDIR=/tmp "$gate" "${check[@]}" >>"$work/log" 2>&1 || tmp=$?
    if [ "$tmp" -eq 2 ] && grep -q "refuses to: Path .* is world-writable or a symlink" "$work/log"; then tmp=0; fi
    if [ "$rc $tmp" = "0 0" ]; then
      echo "ok    $version, as root"
    else
      echo "FAIL  $version, as root (exit $rc, in /tmp $tmp)"
      tail -n 20 "$work/log"
      failed=1
    fi
  fi

  # Nor does Nix read the repository of another user, until it is told to. Lix does.
  if [ -z "$no_root" ]; then
    rc=0
    # shellcheck disable=SC2016 # the inner shell expands these
    PATH="$nix/bin:$PATH" as_root bash -c '
      mkdir -p "$HOME" && cp -r "$1" /nix/var/nix/repo && cd /nix/var/nix/repo && git init --quiet . && git add . && chown -R 1:1 .
      echo "{\"toplevel\": \".#x\"}" >policy.json
      "$2" check --cold --policy policy.json >"$3" 2>&1 && exit 100
      eval "$(sed -n "s/.*nothing was judged; if you trust it, run: //p" "$3")" && "$2" check --cold --policy policy.json >>"$3" 2>&1' \
      bash "$work/import" "$gate" "$work/log" || rc=$?
    asked="$(grep -c "nix does not read a git repository of another user: " "$work/log" || true)"
    rm -f "$work/root/.gitconfig"
    case "$version, $rc $asked" in
    *Lix*", 100 0" | *"(Nix)"*", 0 1") echo "ok    $version, repository of another user" ;;
    *)
      echo "FAIL  $version, repository of another user (exit $rc)"
      tail -n 20 "$work/log"
      failed=1
      ;;
    esac
  fi

  # No machine may build it, or its file cannot be downloaded.
  jobs=0 system=0 fetch=0
  PATH="$nix/bin:$PATH" NIX_CONFIG="max-jobs = 0" "$gate" "${check[@]}" >"$work/log" 2>&1 || jobs=$?
  PATH="$nix/bin:$PATH" "$gate" check --cold --repo "$work/foreign" --policy "$work/slow/policy.json" >>"$work/log" 2>&1 || system=$?
  PATH="$nix/bin:$PATH" NIX_CONFIG="download-attempts = 1" "$gate" check --cold --repo "$work/fetch" --policy "$work/slow/policy.json" >>"$work/log" 2>&1 || fetch=$?
  if [ "$jobs $system $fetch" = "2 2 2" ] && [ "$(grep -c "but has no machine that can: " "$work/log")" = 2 ] &&
    grep -q "nix failed on a network error, not on this lock" "$work/log"; then
    echo "ok    $version, no builder and no download"
  else
    echo "FAIL  $version, no builder and no download (exit $jobs with max-jobs = 0, $system for another system, $fetch in an outage)"
    tail -n 40 "$work/log"
    failed=1
  fi

  # A repository can be gone for good, and so can its server.
  for address in "git://127.0.0.1:$port/gone" git://127.0.0.1:1/gone; do
    (gone_flake "$address") >"$work/log" 2>&1
    rc=0 why="eval failed: "
    if [ "$address" = git://127.0.0.1:1/gone ]; then why="a server that its new version needs does not answer "; fi
    PATH="$nix/bin:$PATH" GITHUB_OUTPUT='' "$gate" update --ci --wait 0 --out "$work" --repo "$work/gone/system" \
      --policy "$work/flakes/system/policy.json" >>"$work/log" 2>&1 || rc=$?
    if [ "$rc" -eq 0 ] && grep -q '^kept: unrelated' "$work/commit-message.txt" && grep -q "^held: tool ($why" "$work/commit-message.txt"; then
      echo "ok    $version, gone: $address"
    else
      echo "FAIL  $version, gone: $address (exit $rc)"
      tail -n 40 "$work/log"
      failed=1
    fi
  done

  # The end of the package is missing in the only cache.
  if [ ! -e "$work/cache" ]; then
    "$nix/bin/nix" build --no-link "path:$work/import#dep" >"$work/log" 2>&1
    "$nix/bin/nix" copy --to "file://$work/cache?compression=none" --no-check-sigs "path:$work/import#dep" >>"$work/log" 2>&1
    truncate --size=-8 "$work/cache"/nar/*.nar
  fi
  rc=0
  PATH="$nix/bin:$PATH" NIX_CONFIG="substituters = file://$work/cache?trusted=1" "$gate" "${check[@]}" >"$work/log" 2>&1 || rc=$?
  if [ "$rc" -eq 2 ] && grep -q "a download that nix needs to evaluate this flake is damaged" "$work/log"; then
    echo "ok    $version, damaged download"
  else
    echo "FAIL  $version, damaged download (exit $rc)"
    tail -n 20 "$work/log"
    failed=1
  fi

  # No daemon, or a mistake in nix.conf. The last one is in the flake's own settings. A
  # store in the wrong place stays there, so it is not worth waiting.
  daemon=0 config=0 update=0 flake=0 stores=""
  PATH="$nix/bin:$PATH" NIX_REMOTE=unix:///nowhere "$gate" check --repo "$work/import" --policy "$work/slow/policy.json" >"$work/log" 2>&1 || daemon=$?
  PATH="$nix/bin:$PATH" NIX_CONFIG="sandbox = maybe" "$gate" "${check[@]}" >>"$work/log" 2>&1 || config=$?
  PATH="$nix/bin:$PATH" NIX_CONFIG="sandbox = maybe" "$gate" update --repo "$work/flakes/system" \
    --policy "$work/flakes/system/policy.json" >>"$work/log" 2>&1 || update=$?
  PATH="$nix/bin:$PATH" "$gate" check --repo "$work/mistake" --policy "$work/mistake/policy.json" >>"$work/log" 2>&1 || flake=$?
  for store in "$work/link/store" nosuch://x; do
    PATH="$nix/bin:$PATH" FLAKE_GATE_STORE="$store" "$gate" check --repo "$work/import" --policy "$work/slow/policy.json" --json "$work/result.json" >>"$work/log" 2>&1 || true
    stores+=" $(jq -r '"\(.exitCode) \(.permanent)"' "$work/result.json")"
  done
  if [ "$daemon $config $update $flake$stores" = "2 2 2 1 2 true 2 true" ] && grep -q "nix cannot reach its store or a cache: " "$work/log" &&
    [ "$(grep -c "nix fails without this flake too: option 'sandbox' has invalid value 'maybe'" "$work/log")" = 2 ]; then
    echo "ok    $version, Nix does not work"
  else
    echo "FAIL  $version, Nix does not work (exit $daemon without a daemon, $config with a mistake in nix.conf, update $update, $flake with one in the flake, stores$stores)"
    tail -n 40 "$work/log"
    failed=1
  fi

  # What the message suggests has to help, and so do the arguments Nix suggests.
  rc=0 suggested=0 arguments=0 update=0
  without_features "$gate" "${check[@]}" >"$work/log" 2>&1 || rc=$?
  sed -n 's/.*add this line at the end of .*nix\.conf: //p' "$work/log" >"$work/suggested.conf"
  USER_CONF="$work/suggested.conf" without_features "$gate" "${check[@]}" >>"$work/log" 2>&1 || suggested=$?
  without_features "$gate" "${check[@]}" -- --extra-experimental-features "nix-command flakes" >>"$work/log" 2>&1 || arguments=$?
  USER_CONF="$work/half.conf" without_features "$gate" update --repo "$work/flakes/system" \
    --policy "$work/flakes/system/policy.json" >>"$work/log" 2>&1 || update=$?
  if [ "$rc $suggested $arguments $update" = "2 0 0 2" ] && grep -q "feature 'nix-command' is switched off" "$work/log" &&
    grep -q "cannot judge - nix's experimental feature 'flakes' is switched off" "$work/log"; then
    echo "ok    $version, features switched off"
  else
    echo "FAIL  $version, features switched off (exit $rc, as suggested $suggested, with arguments $arguments, update $update)"
    tail -n 40 "$work/log"
    failed=1
  fi
done
exit "$failed"
