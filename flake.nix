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
        # Bazel on NixOS. MODULE.bazel's hermetic C toolchain is prebuilt
        # generic-Linux LLVM: toolchains_llvm's cc_wrapper.sh starts with
        # #!/bin/bash, and the LLVM binaries load libstdc++, libgcc_s, libz and
        # (ld.lld) libxml2.so.2 from the host's standard library paths. NixOS
        # has none of these, so every cgo action that misses the remote cache
        # fails to build. This shell runs in an FHS sandbox that provides them
        # at the standard paths. Nothing is passed through the environment, so
        # action keys stay the same as on CI and remote-cache hits still apply.
        # Keep the libraries in step with LLVM_VERSION in MODULE.bazel:
        # libxml2_13 is the last nixpkgs libxml2 with the .so.2 soname.
        #
        #   nix develop .#bazel --command beads-fhs make test
        #   nix develop .#bazel --command beads-fhs     # interactive shell
        // pkgs.lib.optionalAttrs pkgs.stdenv.hostPlatform.isLinux {
          bazel = pkgs.mkShell {
            packages = [
              (pkgs.buildFHSEnv {
                name = "beads-fhs";
                targetPkgs =
                  p: with p; [
                    bazelisk
                    bazelCommand
                    bash
                    coreutils
                    curl
                    diffutils
                    findutils
                    gawk
                    git
                    gnugrep
                    gnumake
                    gnused
                    gnutar
                    go_1_27
                    gzip
                    jq
                    openssl
                    perl
                    procps
                    python3
                    unzip
                    which
                    xz
                    yq-go
                    # Libraries the prebuilt LLVM binaries link against.
                    libxml2_13
                    stdenv.cc.cc.lib
                    zlib
                    # The released bd binaries the upgrade and migration tests
                    # download are built on Ubuntu 24.04 and link its ICU.
                    icu74
                  ];
                # beads-fhs <command> runs it in the sandbox; no arguments, a shell.
                runScript = pkgs.writeShellScript "beads-fhs-run" ''
                  if [ "$#" -gt 0 ]; then exec "$@"; fi
                  exec bash
                '';
              })
            ];
          };
        }
      );
    };
}
