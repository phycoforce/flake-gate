{
  lib,
  buildGoModule,
  git,
  makeWrapper,
  symlinkJoin,
  writeText,
}:
let
  flake-gate = buildGoModule (finalAttrs: {
    pname = "flake-gate";
    version = "0.8.5";
    src = lib.fileset.toSource {
      root = ../.;
      fileset = lib.fileset.unions [
        ../go.mod
        ../cmd
        ../internal
        ../testdata
      ];
    };
    vendorHash = null; # standard library only
    ldflags = [ "-X main.version=${finalAttrs.version}" ]; # for the commands in hints
    nativeBuildInputs = [ makeWrapper ];
    nativeCheckInputs = [ git ];
    # nix comes from PATH on purpose: it has to match the host's daemon.
    postInstall = ''
      wrapProgram $out/bin/flake-gate --suffix PATH : ${lib.makeBinPath [ git ]}
    '';
    passthru = { inherit withPolicy; };
    meta = {
      description = "Updates a NixOS flake, holding back the inputs that would break it or compile what no cache has";
      homepage = "https://github.com/phycoforce/flake-gate";
      license = lib.licenses.mit;
      mainProgram = "flake-gate";
      platforms = lib.platforms.linux;
    };
  });

  # The same program with its policy built in, so it runs without --policy.
  withPolicy =
    policy:
    symlinkJoin {
      name = "flake-gate-with-policy";
      paths = [ flake-gate ];
      nativeBuildInputs = [ makeWrapper ];
      postBuild = ''
        wrapProgram $out/bin/flake-gate \
          --set-default FLAKE_GATE_POLICY ${writeText "flake-gate-policy.json" (builtins.toJSON policy)}
      '';
      passthru = { inherit policy; };
      inherit (flake-gate) meta;
    };
in
flake-gate
