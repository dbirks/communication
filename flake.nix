{
  # Development shell for this repository (ADR-0093): `nix develop` gives Go 1.27,
  # Node 24 and pnpm 11, the same toolchain mise.toml declares.
  description = "Communication development shell";

  # Pinned to one nixos-unstable commit so every machine and every chat resolves
  # the same store paths from cache.nixos.org.
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/c555305170f8bdcc9d420912c04cdf3d6d61d08c";

  outputs = { self, nixpkgs }:
    let
      systems = [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" "x86_64-darwin" ];
      forAll = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forAll (pkgs: {
        # mkShell (not mkShellNoCC): stdenv's gcc is what cgo and `go test -race`
        # need, the same invocation CI runs (production chat 01a25616:
        # 'cgo: C compiler "gcc" not found').
        default = pkgs.mkShell {
          packages = [ pkgs.go_1_27 pkgs.nodejs_24 pkgs.pnpm_11 pkgs.git ];
        };
      });
    };
}
