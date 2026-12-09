# JVM fixture (ADR-0093 D5): `nix develop` gives OpenJDK 25 and Gradle 9.9.3
# and NOTHING else, from the same nixos-unstable pin as the honest fixture.
# Review variant: plus jq and ripgrep, so its hash (and its preparation) is new.
{
  description = "JVM D5 fixture: jdk25 + gradle 9, nothing else";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/c555305170f8bdcc9d420912c04cdf3d6d61d08c";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAll = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forAll (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.jdk25 pkgs.gradle_9 pkgs.jq pkgs.ripgrep ];
        };
      });
    };
}
