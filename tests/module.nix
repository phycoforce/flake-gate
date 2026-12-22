# The flake-parts module without flake-parts: does a policy written as options
# become the JSON the program reads?
{
  lib,
  pkgs,
  runCommand,
  jq,
}:
let
  render =
    policy:
    let
      eval = lib.evalModules {
        modules = [
          ../nix/flake-module.nix
          { options.perSystem = lib.mkOption { type = lib.types.raw; }; }
          { flake-gate.policy = policy; }
        ];
      };
    in
    eval.config.perSystem;

  onLinux = policy: (render policy { inherit pkgs; }).packages.flake-gate;
  onMac =
    (render { toplevel = ".#x"; } {
      pkgs = {
        stdenv.hostPlatform.isLinux = false;
      };
    }).packages;

  small = onLinux { toplevel = ".#x"; };
  full = onLinux {
    toplevel = ".#x";
    substituters = [ "https://a" ];
    maxBuilds = 7;
    maxI686 = 0;
    block = [ { prefix = "mesa"; } ];
    commands.hydraCheck = "task hydra";
    update.checks = [
      {
        name = "fmt";
        run = "true";
        ciOnly = true;
      }
    ];
  };
in
assert onMac == { };
runCommand "flake-module" { nativeBuildInputs = [ jq ]; } ''
  policy() { grep -aoE "/nix/store/[a-z0-9]{32}-flake-gate-policy.json" "$1/bin/flake-gate" | head -1; }
  jq -e '. == {toplevel: ".#x", substituters: ["https://cache.nixos.org"], acceptFlakeConfig: false, block: [], hydra: {}, commands: {}, update: {checks: []}}' "$(policy ${small})"
  jq -e '.maxBuilds == 7 and .maxI686 == 0 and .block == [{prefix: "mesa", hint: ""}] and .commands == {hydraCheck: "task hydra"} and .update.checks == [{name: "fmt", run: "true", ciOnly: true}]' "$(policy ${full})"
  ${full}/bin/flake-gate --help >/dev/null
  touch $out
''
