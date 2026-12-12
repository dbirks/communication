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
      # go.mod requires Go 1.27.5 and nixpkgs still packages 1.27.4, so the shell
      # takes Go's official release archive. Nix itself fetches and unpacks it at
      # evaluation time (builtins.fetchTarball, hashed per system), so nothing is
      # built from it: a stdenv unpack ran `chmod -R` over the tree, which a
      # chat's environment preparation refuses. Without it, `go test` tries to
      # download the toolchain, which a chat's sandbox refuses too.
      # Drop this for pkgs.go_1_27 once nixpkgs has 1.27.5.
      goVersion = "1.27.5";
      goArchives = {
        x86_64-linux = { name = "linux-amd64"; sha256 = "03yabv4h9i2v716bcwkbjavvzcy4hahs0gij3l862s34bdm11b3q"; };
        aarch64-linux = { name = "linux-arm64"; sha256 = "02c7kg3gp4janbzp9zyr1dripc1ry09i3scfq23224v3dd20213g"; };
        aarch64-darwin = { name = "darwin-arm64"; sha256 = "1c13srrwimikprlnls6pxa943zy6b748gp39w8nd9drcdllz2z03"; };
        x86_64-darwin = { name = "darwin-amd64"; sha256 = "0iw9lkl5x1plxylidb1qyi5fbi2ljy78n72i0ff1vg92jlrpq5r1"; };
      };
      goFor = pkgs:
        let
          a = goArchives.${pkgs.stdenv.hostPlatform.system};
          root = builtins.fetchTarball {
            url = "https://go.dev/dl/go${goVersion}.${a.name}.tar.gz";
            sha256 = a.sha256;
          };
        in
        # Only symlinks: go finds its GOROOT through the link it was run by.
        pkgs.runCommandLocal "go-${goVersion}" { } ''
          mkdir -p $out/bin
          ln -s ${root}/bin/go ${root}/bin/gofmt $out/bin/
        '';
    in
    {
      devShells = forAll (pkgs: {
        # mkShell (not mkShellNoCC): stdenv's gcc is what cgo and `go test -race`
        # need, the same invocation CI runs (production chat 01a25616:
        # 'cgo: C compiler "gcc" not found').
        default = pkgs.mkShell {
          packages = [ (goFor pkgs) pkgs.nodejs_24 pkgs.pnpm_11 pkgs.git ];
          # The archive's own toolchain, never a download (the sandbox has none).
          GOTOOLCHAIN = "local";
        };
      });
    };
}
