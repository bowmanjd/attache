{
  description = "Attaché: standalone Go gateway, HTTP API, and web chat application for pi --mode rpc";

  inputs.nixpkgs.url = "github:nixos/nixpkgs/nixos-unstable";

  outputs = {
    self,
    nixpkgs,
  }: let
    systems = ["x86_64-linux" "aarch64-linux" "x86_64-darwin" "aarch64-darwin"];
    forAllSystems = nixpkgs.lib.genAttrs systems;
  in {
    packages = forAllSystems (system: let
      pkgs = nixpkgs.legacyPackages.${system};
    in {
      default = pkgs.buildGoModule {
        pname = "attache";
        version = "0.1.0";
        src = self;
        env.CGO_ENABLED = 0;
        vendorHash = "sha256-yv0kNNsfBMroCNgNrxArmXDF2xto3uyKLtkY4EHrylA=";
        meta = {
          description = "Standalone Go gateway and web chat application for pi --mode rpc";
          mainProgram = "attache";
          license = pkgs.lib.licenses.mit;
        };
      };
    });

    devShells = forAllSystems (system: let
      pkgs = nixpkgs.legacyPackages.${system};
    in {
      default = pkgs.mkShell {
        packages = [pkgs.go pkgs.gopls];
      };
    });

    nixosModules.default = {
      config,
      lib,
      pkgs,
      ...
    }: let
      cfg = config.services.attache;
      json = pkgs.formats.json {};
      configFile = json.generate "attache.json" cfg.settings;
    in {
      options.services.attache = {
        enable = lib.mkEnableOption "Attaché gateway";
        package = lib.mkOption {
          type = lib.types.package;
          default = self.packages.${pkgs.stdenv.hostPlatform.system}.default;
          description = "The attache package to run.";
        };
        settings = lib.mkOption {
          type = lib.types.submodule {
            freeformType = json.type;
            options = {
              listen = lib.mkOption {
                type = lib.types.str;
                default = "127.0.0.1:8085";
                description = "Address and port for the HTTP server.";
              };
              state_dir = lib.mkOption {
                type = lib.types.str;
                default = "/var/lib/attache";
                description = "State directory for SQLite, agent session files, and attachments.";
              };
            };
          };
          default = {};
          description = "Contents of the JSON config file passed to attache serve --config.";
        };
        environmentFile = lib.mkOption {
          type = lib.types.nullOr (lib.types.either lib.types.path (lib.types.listOf lib.types.path));
          default = null;
          description = "Optional systemd EnvironmentFile path (or list of paths) holding gateway secrets.";
        };
        extraPath = lib.mkOption {
          type = lib.types.listOf lib.types.package;
          default = [];
          description = "Additional packages exposed on PATH to the Attaché service.";
        };
      };

      config = lib.mkIf cfg.enable {
        users.users.attache = {
          isSystemUser = true;
          group = "attache";
        };
        users.groups.attache = {};

        # Lets `attache show` and `attache token` find the service's state directory.
        environment.systemPackages = [
          (pkgs.writeShellScriptBin "attache" ''
            export ATTACHE_CONFIG="''${ATTACHE_CONFIG:-${configFile}}"
            exec ${lib.getExe cfg.package} "$@"
          '')
        ];

        systemd.services.attache = {
          description = "Attaché agent gateway";
          wantedBy = ["multi-user.target"];
          wants = ["network-online.target"];
          after = ["network-online.target"];
          path = cfg.extraPath;
          serviceConfig =
            {
              User = "attache";
              Group = "attache";
              ExecStart = "${lib.getExe cfg.package} serve --config ${configFile}";
              Restart = "on-failure";
              StateDirectory = "attache";
              StateDirectoryMode = "0750";
              OOMScoreAdjust = 500;
              NoNewPrivileges = true;
              PrivateTmp = true;
              PrivateUsers = false;
              RestrictNamespaces = false;
              ProtectSystem = "strict";
              ProtectKernelModules = true;
              # Leave ProtectKernelTunables and ProtectHostname disabled: both overmount /proc/sys
              # read-only, which causes Linux to deny mounting a fresh /proc inside bwrap user namespaces.
              ProtectControlGroups = true;
              ProtectClock = true;
              LockPersonality = true;
              RestrictRealtime = true;
              UMask = "0027";
            }
            // lib.optionalAttrs (cfg.environmentFile != null) {
              EnvironmentFile = cfg.environmentFile;
            };
        };
      };
    };
  };
}
