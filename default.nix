{
  lib,
  self,
  buildGoModule,
  git,
  ...
}:
buildGoModule {
  pname = "beads";
  version = "1.4.0";

  src = self;

  # Point to the main Go package
  subPackages = [ "cmd/bd" ];
  tags = [ "gms_pure_go" ];
  doCheck = false;

  # proxyVendor avoids vendor/modules.txt consistency checks when the vendored
  # tree lags go.mod/go.sum.
  proxyVendor = true;
  vendorHash = "sha256-bRmNJUeSRSqdH4uVfw6DpOFdeb7vpwbCqN674s+HO8c=";

  # Lower go.mod's `go` line when the Nix Go toolchain is older than it.
  # buildGoModule also builds vendored dependencies in the Nix sandbox, where
  # toolchain downloads are not available (GOTOOLCHAIN=local below).
  #
  # Never raise it: go.mod already builds with any newer Go, and raising it
  # changes the language version and GODEBUG defaults the code was written
  # against. Raising also broke the build whenever the Nix Go equalled the
  # `toolchain` line: go then considers that line redundant, and the
  # read-only module build fails with "go: updates to go.mod needed".
  postPatch = ''
    goVer="$(go env GOVERSION | sed 's/^go//')"
    modVer="$(awk '$1 == "go" { print $2; exit }' go.mod)"
    if [ "$(printf '%s\n' "$goVer" "$modVer" | sort -V | head -n 1)" != "$modVer" ]; then
      go mod edit -go="$goVer"
    fi
  '';

  env.GOTOOLCHAIN = "local";

  # Git is required for tests
  nativeBuildInputs = [ git ];

  meta = with lib; {
    description = "beads (bd) - An issue tracker designed for AI-supervised coding workflows";
    homepage = "https://github.com/gastownhall/beads";
    license = licenses.mit;
    mainProgram = "bd";
    maintainers = [ ];
  };
}
