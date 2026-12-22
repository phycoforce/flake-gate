# flake-parts module: `flake-gate.policy` becomes `packages.<system>.flake-gate`.
{ config, lib, ... }:
let
  inherit (lib) mkOption types;

  # null leaves a setting to the program's own default.
  optional =
    type: description:
    mkOption {
      type = types.nullOr type;
      default = null;
      inherit description;
    };

  policy = types.submodule {
    options = {
      toplevel = mkOption {
        type = types.str;
        example = ".#nixosConfigurations.myhost.config.system.build.toplevel";
        description = "What a switch would build.";
      };
      substituters = mkOption {
        type = types.nonEmptyListOf types.str;
        default = [ "https://cache.nixos.org" ];
        description = "Caches to probe, in order.";
      };
      acceptFlakeConfig = mkOption {
        type = types.bool;
        default = false;
        description = "Trust the flake's own nixConfig (--accept-flake-config). Needed when your extra caches are only named there.";
      };
      baseline = optional types.str "File listing packages that are expected to build locally, relative to the flake.";
      ownCache = optional types.str "Your CI's cache, one of `substituters`. Left out while measuring the baseline.";
      maxBuilds = optional types.ints.positive "More builds than this look like an unreachable cache, not a lock problem.";
      maxI686 = optional types.ints.unsigned "How many unserved 32-bit builds to tolerate.";
      configArtifactRegex = optional types.str "Names of per-configuration artifacts no cache can have. Replaces the built-in pattern.";
      kmodClosureRegex = optional types.str "Full names of kernel-module closures. Replaces the built-in pattern.";
      block = mkOption {
        default = [ ];
        description = "Packages that must never build locally, by name prefix. First match wins.";
        type = types.listOf (
          types.submodule {
            options = {
              prefix = mkOption { type = types.str; };
              hint = mkOption {
                type = types.str;
                default = "";
                description = "Where it should come from, shown when it is missing.";
              };
            };
          }
        );
      };
      hydra = {
        url = optional types.str "Hydra to ask why a package is missing.";
        jobset = optional types.str "Its project/jobset, for example nixos/unstable.";
        maxLookups = optional types.ints.unsigned "How many packages to look up per run.";
      };
      commands = {
        checkTip = optional types.str "Command the hints suggest for judging another nixpkgs revision.";
        writeBaseline = optional types.str "Command the hints suggest for re-measuring the baseline.";
        hydraCheck = optional types.str "Command the hints suggest for looking a package up. Its name is appended.";
      };
      update = {
        commitSubject = optional types.str "First line of the commit message `update --ci` writes.";
        checks = mkOption {
          default = [ ];
          description = "Your own tests a new lock must pass, run with sh in a scratch copy of the repository. Files they regenerate are kept with the lock.";
          type = types.listOf (
            types.submodule {
              options = {
                name = mkOption { type = types.str; };
                run = mkOption { type = types.str; };
                ciOnly = mkOption {
                  type = types.bool;
                  default = false;
                  description = "Skip it unless updating with --ci.";
                };
              };
            }
          );
        };
      };
    };
  };
in
{
  options.flake-gate.policy = mkOption {
    type = policy;
    description = "Rules for `flake-gate check` and `flake-gate update`.";
  };

  config.perSystem =
    { pkgs, ... }:
    {
      # Your flake may serve a Mac too; this only runs on Linux.
      packages = lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
        flake-gate = (pkgs.callPackage ./package.nix { }).withPolicy (
          lib.filterAttrsRecursive (_: v: v != null) config.flake-gate.policy
        );
      };
    };
}
