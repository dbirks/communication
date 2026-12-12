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
      # takes Go's official release archive (hashes from go.dev/dl). Without it,
      # `go test` tries to download the toolchain, which a chat's sandbox refuses.
      # Drop this for pkgs.go_1_27 once nixpkgs has 1.27.5.
      goVersion = "1.27.5";
      goArchives = {
        x86_64-linux = { name = "linux-amd64"; sha256 = "174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91"; };
        aarch64-linux = { name = "linux-arm64"; sha256 = "6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb"; };
        aarch64-darwin = { name = "darwin-arm64"; sha256 = "fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0"; };
        x86_64-darwin = { name = "darwin-amd64"; sha256 = "830cfc7aa9cac957f03908131bee2a0e0e5d5b22f1596e2b5dcdd8740e1ee597"; };
      };
      goFor = pkgs:
        let a = goArchives.${pkgs.stdenv.hostPlatform.system}; in
        pkgs.stdenvNoCC.mkDerivation {
          pname = "go";
          version = goVersion;
          src = pkgs.fetchurl {
            url = "https://go.dev/dl/go${goVersion}.${a.name}.tar.gz";
            sha256 = a.sha256;
          };
          dontConfigure = true;
          dontBuild = true;
          dontStrip = true;
          dontPatchELF = true;
          installPhase = ''
            mkdir -p $out/share/go $out/bin
            cp -r . $out/share/go
            ln -s $out/share/go/bin/go $out/share/go/bin/gofmt $out/bin/
          '';
        };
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
