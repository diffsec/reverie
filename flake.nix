{
  description = "Reverie — persistent memory system for LLM coding agents";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
        "aarch64-darwin"
      ];

      # Build each package natively when the host matches the target;
      # otherwise instantiate a cross toolchain rooted at the host.
      # `currentSystem` needs an `or` fallback so pure flake evaluation
      # does not blow up on Nix builds where the attribute is masked.
      hostSystem = builtins.currentSystem or "x86_64-linux";
      pkgsFor =
        system:
        if system == hostSystem then
          nixpkgs.legacyPackages.${system}
        else
          import nixpkgs {
            localSystem = hostSystem;
            crossSystem = system;
          };

      mkReverie =
        pkgs:
        pkgs.buildGoModule {
          pname = "reverie";
          version = "0.1.0";

          src = pkgs.lib.fileset.toSource {
            root = ./.;
            fileset = pkgs.lib.fileset.unions [
              ./go.mod
              ./go.sum
              ./cmd
              ./internal
              ./pkg
            ];
          };

          vendorHash = "sha256-3AoRweAs30BDZhBA/8gMC8GddFU5FqYFmNLTYygPHfo=";

          ldflags = [
            "-s"
            "-w"
          ];

          meta = with pkgs.lib; {
            description = "Persistent memory system for LLM coding agents (MCP server)";
            homepage = "https://github.com/diffsec/reverie";
            license = licenses.mit;
            mainProgram = "reverie";
          };
        };
    in
    {
      overlays.default = final: prev: {
        reverie = self.packages.${prev.system}.default;
      };

      homeManagerModules.default = import ./home-manager/reverie.nix;

      packages = nixpkgs.lib.genAttrs systems (system: {
        default = mkReverie (pkgsFor system);
      });
    };
}
