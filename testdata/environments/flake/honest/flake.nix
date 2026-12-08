# Honest fixture (ADR-0093 D5): `nix develop` gives go 1.27 + nodejs 24 and
# NOTHING else. Styled after the repository root's flake.nix, pinned to the
# same nixos-unstable commit so every machine resolves the same store paths
# from cache.nixos.org.
{
  description = "Honest D5 fixture: go 1.27 + node 24, nothing else";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/c555305170f8bdcc9d420912c04cdf3d6d61d08c";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAll = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go_1_27 pkgs.nodejs_24 ];
        };
      });
    };
}