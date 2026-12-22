# One derivation per shape the check tells apart. Nothing here is ever built.
{
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { nixpkgs, ... }:
    let
      pkgs = nixpkgs.legacyPackages.x86_64-linux;
      package =
        name: extra:
        pkgs.stdenv.mkDerivation (
          {
            name = "test-${name}-1.0";
            src = ./src;
          }
          // extra
        );
    in
    {
      packages.x86_64-linux.default = pkgs.linkFarmFromDrvs "test-all" [
        # No cache has these.
        (package "plain" { })
        (package "blocked" { })
        (package "tolerated" { })
        (package "structured" { __structuredAttrs = true; })
        (package "outputs" {
          outputs = [
            "bin"
            "lib"
          ];
        })
        # These cost nothing to build, or must be built locally anyway.
        (package "local" { preferLocalBuild = true; })
        (package "structured-local" {
          __structuredAttrs = true;
          preferLocalBuild = true;
        })
        (pkgs.runCommand "test-trivial" { } "echo hi > $out")
        (pkgs.stdenvNoCC.mkDerivation {
          name = "test-structured-trivial";
          __structuredAttrs = true;
          buildCommand = "echo hi > $out";
        })
        (pkgs.fetchurl {
          url = "https://example.invalid/test.tar.gz";
          hash = "sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=";
        })
        # A cache has this one.
        pkgs.hello
      ];
    };
}
