{
  description = "altmount dev environment";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { nixpkgs, ... }:
    let
      forAllSystems = nixpkgs.lib.genAttrs [ "x86_64-linux" "aarch64-linux" ];
    in {
      devShells = forAllSystems (system:
        let pkgs = nixpkgs.legacyPackages.${system};
        in {
          # golangci-lint, govulncheck, mockgen and swag come from go.mod (`go tool`)
          default = pkgs.mkShell {
            packages = with pkgs; [
              go_1_27
              protobuf # protoc, for `make proto`
              protoc-gen-go
              bun
              nodejs # shebang of vite / tsc / biome CLIs
            ];

            # nixpkgs' default -D_FORTIFY_SOURCE breaks unoptimized cgo builds (delve)
            hardeningDisable = [ "fortify" ];
          };
        });
    };
}
