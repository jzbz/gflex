{
  description = "Program Werewolf VFLEX USB-C PD adapters over USB-MIDI";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs =
    { self, nixpkgs }:
    let
      systems = [
        "x86_64-linux"
        "aarch64-linux"
      ];
      forAllSystems = f: nixpkgs.lib.genAttrs systems (system: f nixpkgs.legacyPackages.${system});

      mkGflex =
        pkgs:
        let
          inherit (pkgs) lib stdenv;
          version = self.shortRev or self.dirtyShortRev or "dev";
        in
        pkgs.buildGoModule (finalAttrs: {
          pname = "gflex";
          inherit version;

          src = self;

          vendorHash = "sha256-P6866QziKScrTC48pxLKr2cS57t0dHzonDVOQDM7DNo=";

          env.CGO_ENABLED = 0;

          ldflags = [
            "-s"
            "-w"
            "-X github.com/jzbz/gflex/internal/cli.Version=${finalAttrs.version}"
          ]
          ++ lib.optionals (self ? rev) [
            "-X github.com/jzbz/gflex/internal/cli.Commit=${self.rev}"
          ];

          nativeBuildInputs = [ pkgs.installShellFiles ];

          postInstall = ''
            install -Dm644 packaging/udev/70-gflex.rules $out/lib/udev/rules.d/70-gflex.rules
          ''
          + lib.optionalString (stdenv.buildPlatform.canExecute stdenv.hostPlatform) ''
            installShellCompletion --cmd gflex \
              --bash <($out/bin/gflex completion bash) \
              --fish <($out/bin/gflex completion fish) \
              --zsh <($out/bin/gflex completion zsh)
          '';

          nativeInstallCheckInputs = [ pkgs.versionCheckHook ];
          versionCheckProgramArg = "version";
          doInstallCheck = true;

          meta = {
            description = "Program Werewolf VFLEX USB-C PD adapters over USB-MIDI";
            homepage = "https://github.com/jzbz/gflex";
            license = lib.licenses.mit;
            mainProgram = "gflex";
            platforms = lib.platforms.linux;
          };
        });
    in
    {
      packages = forAllSystems (pkgs: rec {
        gflex = mkGflex pkgs;
        default = gflex;
      });

      overlays.default = final: _prev: {
        gflex = mkGflex final;
      };

      devShells = forAllSystems (pkgs: {
        default = pkgs.mkShell {
          packages = [ pkgs.go ];
        };
      });

      formatter = forAllSystems (pkgs: pkgs.nixfmt);
    };
}
