{
  description = "beads (bd) - An issue tracker designed for AI-supervised coding workflows";

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-26.05";
  };

  outputs =
    {
      self,
      nixpkgs,
      ...
    }:
    let
      systems = [
        "aarch64-darwin"
        "aarch64-linux"
        "x86_64-darwin"
        "x86_64-linux"
      ];

      overlay = import ./overlay.nix self;

      forAllSystems =
        f:
        nixpkgs.lib.genAttrs systems (
          system:
          f (
            import nixpkgs {
              inherit system;
              overlays = [ overlay ];
            }
          )
        );
    in
    {
      overlays.default = overlay;

      packages = forAllSystems (import ./packages.nix);


      apps = nixpkgs.lib.genAttrs systems (
        system:
        rec {
          bd = {
            type = "app";
            program = "${self.packages.${system}.default}/bin/bd";
          };
          default = bd;
        }
      );

      devShells = forAllSystems (
        pkgs:
        let
          # The Makefile, the git hooks and engdocs call `bazel`; nixpkgs'
          # bazelisk installs only `bazelisk`.
          bazelCommand = pkgs.writeShellScriptBin "bazel" ''exec ${pkgs.bazelisk}/bin/bazelisk "$@"'';
        in
        {
          default = pkgs.mkShell {
            buildInputs = with pkgs; [
              go_1_27
              git
              gopls
              gotools
              golangci-lint
              # Bazel is beads' build and test system, and the pre-commit and
              # pre-push hooks call it (CLAUDE.md "Build, test, lint").
              bazelisk
              bazelCommand
            ];
            shellHook = ''
              echo "beads development shell"
              echo "Go version: $(go version)"
            '';
          };
        }
      );
    };
}
