{
  description = "Updates a NixOS flake, holding back the inputs that would break it or compile what no cache has";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { nixpkgs, ... }:
    let
      forAllSystems =
        f:
        nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ] (
          system: f nixpkgs.legacyPackages.${system}
        );
    in
    {
      packages = forAllSystems (pkgs: rec {
        flake-gate = pkgs.callPackage ./nix/package.nix { };
        default = flake-gate;
      });

      flakeModules.default = ./nix/flake-module.nix;

      checks = forAllSystems (pkgs: {
        package = pkgs.callPackage ./nix/package.nix { };
        module = pkgs.callPackage ./tests/module.nix { };
        lint =
          pkgs.runCommand "lint"
            {
              nativeBuildInputs = [
                pkgs.actionlint
                pkgs.go
                pkgs.nixfmt
                pkgs.shellcheck
                pkgs.zizmor
              ];
              src = nixpkgs.lib.cleanSource ./.;
            }
            ''
              cp -r $src src && chmod -R u+w src && cd src
              export HOME=$TMPDIR CGO_ENABLED=0
              test -z "$(gofmt -l . | tee /dev/stderr)"
              go vet ./...
              find . -name '*.nix' -exec nixfmt --check {} +
              shellcheck tests/*.sh
              actionlint .github/workflows/*.yml
              zizmor --offline .github/workflows
              touch $out
            '';
      });

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [
            pkgs.go
            pkgs.gopls
          ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
