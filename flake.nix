{
  description = "Decypharr — debrid mock qBittorrent with stable FUSE inodes";

  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";

  outputs = { self, nixpkgs }:
    let
      lib = nixpkgs.lib;
      systems = [ "x86_64-linux" "aarch64-linux" ];
      forAllSystems = lib.genAttrs systems;
    in
    {
      packages = forAllSystems (system:
        let pkgs = nixpkgs.legacyPackages.${system}; in rec {
          frontend = pkgs.callPackage ./nix/frontend.nix { nodejs = pkgs.nodejs_24; pnpm = pkgs.pnpm_12; };
          default = pkgs.buildGo127Module {
            pname = "decypharr";
            version = "2.3-minz";
            src = ./.;
            vendorHash = "sha256-bX8bgLCebQHf7Vlcgjd9/hvJUg4n6wANwd/huGnAS4I=";
            subPackages = [ "." ];
            ldflags = [ "-s" "-w" ];
            nativeBuildInputs = [ pkgs.pkg-config pkgs.makeBinaryWrapper ];
            buildInputs = [ pkgs.fuse3 ];
            tags = [ "fuse3" ];
            postConfigure = ''
              test -e ${lib.getLib pkgs.fuse3}/lib/libfuse3.so.4
              substituteInPlace vendor/github.com/winfsp/cgofuse/fuse/host_cgo.go \
                --replace-fail "<fuse.h>" "<fuse3/fuse.h>" \
                --replace-fail '"libfuse3.so.3"' '"${lib.getLib pkgs.fuse3}/lib/libfuse3.so.4"'
            '';
            preBuild = ''
              cp -r --no-preserve=mode ${frontend}/. pkg/server/assets/build/
            '';
            # The vendored-modules fetch needs no UI build.
            overrideModAttrs = _: { preBuild = ""; };
            postInstall = ''
              wrapProgram $out/bin/decypharr \
                --prefix PATH : /run/wrappers/bin \
                --suffix PATH : ${lib.makeBinPath [ pkgs.rclone ]} \
                --prefix LD_LIBRARY_PATH : ${lib.makeLibraryPath [ pkgs.fuse3 ]}
            '';
            meta = with lib; {
              description = "Debrid mock qBittorrent with stable FUSE inodes";
              homepage = "https://github.com/minz1/decypharr";
              license = licenses.mit;
              platforms = [ "x86_64-linux" "aarch64-linux" ];
              mainProgram = "decypharr";
            };
          };
        }
      );

      # Each UI gate runs one command over the frontend's source and pinned node_modules.
      checks = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          frontend = self.packages.${system}.frontend;
          tsgolint = pkgs.callPackage ./nix/tsgolint.nix { };
          uiCheck = name: tools: command: frontend.overrideAttrs (old: {
            pname = "decypharr-${name}";
            pnpmDeps = frontend.pnpmDeps;
            nativeBuildInputs = old.nativeBuildInputs ++ tools;
            buildPhase = command;
            installPhase = "touch $out";
          });
        in rec {
          typecheck = uiCheck "typecheck" [ pkgs.typescript ] "pnpm typecheck";
          lint = (uiCheck "lint" [ pkgs.oxlint ] "pnpm lint").overrideAttrs {
            OXLINT_TSGOLINT_PATH = lib.getExe tsgolint;
          };
          fmt = uiCheck "fmt" [ pkgs.oxfmt ] "pnpm fmt:check";
          # Vitest's wiring tests read pages rendered by TestRenderUIFixtures.
          test = uiCheck "test" [ ] ''
            mkdir -p pkg/server/testdata/rendered
            cp ${ui-fixtures}/* pkg/server/testdata/rendered/
            pnpm vitest
          '';
          ui-fixtures = self.packages.${system}.default.overrideAttrs (old: {
            pname = "decypharr-ui-fixtures";
            doCheck = false;
            buildPhase = ''
              runHook preBuild
              mkdir -p $out
              UI_FIXTURES_DIR=$out go test ./pkg/server -run '^TestRenderUIFixtures$' -count=1
              runHook postBuild
            '';
            installPhase = "true";
            postInstall = "";
          });
          inherit frontend;
          package = self.packages.${system}.default;
          # pkg/server's tests against the built UI: manifest entry names.
          go-ui = self.packages.${system}.default.overrideAttrs (old: {
            pname = "decypharr-go-ui";
            subPackages = [ "pkg/server" ];
            postInstall = "";
          });
          archtest = self.packages.${system}.default.overrideAttrs (old: {
            pname = "decypharr-archtest";
            nativeBuildInputs = old.nativeBuildInputs ++ [ pkgs.git ];
            preBuild = "";
            doCheck = false;
            buildPhase = ''
              runHook preBuild
              go test -count=1 ./internal/archtest
              runHook postBuild
            '';
            installPhase = "touch $out";
            postInstall = "";
          });
          module =
            let
              evaluate = service: (lib.nixosSystem {
                inherit system;
                modules = [
                  self.nixosModules.default
                  {
                    boot.isContainer = true;
                    system.stateVersion = lib.trivial.release;
                    services.decypharr = { enable = true; package = pkgs.hello; } // service;
                  }
                ];
              }).config;
              failures = held: lib.filter (check: !check.assertion) held.assertions;
              profiles = [
                {
                  name = "sonarr";
                  arr = { type = "sonarr"; host = "http://sonarr:8989"; apiKeyEnv = "SONARR_KEY"; importWebhook = true; };
                }
                { name = "manual"; category = "tools"; downloadAction = "download"; downloadUncached = true; }
              ];
              held = evaluate { inherit profiles; };
              arrNamed = name: apiKeyEnv: {
                inherit name;
                arr = { type = "sonarr"; host = "http://sonarr:8989"; inherit apiKeyEnv; };
              };
              colliding = evaluate { profiles = [ (arrNamed "sonarr-hd" "") (arrNamed "sonarr_hd" "") ]; };
              utf8Colliding = evaluate { profiles = [ (arrNamed "arr-é" "") (arrNamed "arr-ü" "") ]; };
              utf8Apart = evaluate { profiles = [ (arrNamed "arr-é" "") (arrNamed "arr-!" "") ]; };
              apart = evaluate {
                profiles = [ (arrNamed "sonarr-hd" "") (arrNamed "sonarr_hd" "SECOND_KEY") { name = "sonarr hd"; } ];
              };
              retired = evaluate { settings = { arrs = [ ]; hearsay = { }; }; };
              wanted = [
                {
                  name = "sonarr";
                  category = "sonarr";
                  download_action = "symlink";
                  download_uncached = false;
                  arr = {
                    type = "sonarr";
                    host = "http://sonarr:8989";
                    api_key_env = "SONARR_KEY";
                    auto_fail_bad_releases = false;
                    import_webhook = true;
                  };
                }
                { name = "manual"; category = "tools"; download_action = "download"; download_uncached = true; }
              ];
            in
            assert held.services.decypharr.settings.profiles == wanted;
            assert failures held == [ ];
            assert lib.length (failures retired) == 1;
            assert lib.hasInfix "arrs, hearsay" (lib.head (failures retired)).message;
            assert lib.length (failures colliding) == 1;
            assert lib.hasInfix "sonarr-hd and sonarr_hd all read DECYPHARR_PROFILES__SONARR_HD__API_KEY"
              (lib.head (failures colliding)).message;
            assert lib.length (failures utf8Colliding) == 1;
            assert lib.hasInfix "arr-é and arr-ü all read DECYPHARR_PROFILES__ARR_____API_KEY"
              (lib.head (failures utf8Colliding)).message;
            assert failures utf8Apart == [ ];
            assert failures apart == [ ];
            pkgs.runCommand "decypharr-module" { } "touch $out";
          templates = pkgs.runCommand "decypharr-templates" {
            nativeBuildInputs = [ pkgs.djlint ];
            src = lib.fileset.toSource {
              root = ./.;
              fileset = lib.fileset.unions [ ./.djlintrc ./pkg/server/templates ];
            };
          } ''
            export HOME=$TMPDIR
            cd $src
            djlint pkg/server/templates --lint
            djlint pkg/server/templates --check
            touch $out
          '';
        }
      );

      devShells = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          tsgolint = pkgs.callPackage ./nix/tsgolint.nix { };
        in {
          default = pkgs.mkShell {
            packages = with pkgs; [
              go_1_27
              golangci-lint
              nodejs_24
              pnpm_12
              typescript
              oxlint
              tsgolint
              oxfmt
              djlint
            ];
            OXLINT_TSGOLINT_PATH = lib.getExe tsgolint;
            GOFLAGS = "-tags=fuse3";
            CGO_CFLAGS = "-O2 -g -I${pkgs.fuse3.dev}/include/fuse3";
          };
        }
      );

      overlays.default = final: _prev: {
        decypharr = self.packages.${final.system}.default;
      };

      # Import this in your nixosConfigurations. It defines all options and
      # wires them to env vars. The package is auto-set to this flake's build.
      nixosModules.default = { pkgs, lib, ... }: {
        imports = [ ./nix/module.nix ];
        services.decypharr.package = lib.mkDefault self.packages.${pkgs.stdenv.hostPlatform.system}.default;
      };

      nixosModules.decypharr = self.nixosModules.default;
    };
}
