{
  description = "ggau: audio for Go without cgo";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";

  outputs =
    { self, nixpkgs }:
    let
      inherit (nixpkgs) lib;

      forAllSystems =
        f:
        lib.genAttrs [
          "x86_64-linux"
          "aarch64-linux"
          "aarch64-darwin"
        ] (system: f nixpkgs.legacyPackages.${system});
    in
    {
      devShells = forAllSystems (
        pkgs:
        let
          inherit (pkgs.stdenv.hostPlatform) isLinux;

          default = pkgs.mkShell {
            packages = with pkgs; [
              # The version go.mod names.
              go_1_27
              gopls
              # staticcheck.
              go-tools
            ];

            # The driver opens libasound by name where no sound server
            # answers. Nix has no global library path for that name to
            # resolve in.
            shellHook = lib.optionalString isLinux ''
              export LD_LIBRARY_PATH="''${LD_LIBRARY_PATH:+$LD_LIBRARY_PATH:}${
                lib.makeLibraryPath [ pkgs.alsa-lib ]
              }"
            '';
          };

          # dbus-run-session looks for its configuration in /etc, which a
          # system need not have.
          dbusRunSession = pkgs.writeShellScriptBin "dbus-run-session" ''
            exec ${pkgs.dbus}/bin/dbus-run-session \
              --config-file=${pkgs.dbus}/share/dbus-1/session.conf "$@"
          '';
        in
        {
          inherit default;
        }
        // lib.optionalAttrs isLinux {
          # `nix develop .#servers`: the sound servers that
          # internal/linuxaudio/testdata/pulse-test.sh starts.
          servers = default.overrideAttrs (old: {
            nativeBuildInputs =
              old.nativeBuildInputs
              ++ [ dbusRunSession ]
              ++ (with pkgs; [
                pulseaudio
                pipewire
                wireplumber
              ]);
            # ALSA's pulse plugin, which testdata/asoundrc uses.
            ALSA_PLUGIN_DIR = "${pkgs.alsa-plugins}/lib/alsa-lib";
          });
        }
      );

      formatter = forAllSystems (pkgs: pkgs.nixfmt-tree);
    };
}
