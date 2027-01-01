{
  description = "Custom packages and flake inputs";

  inputs = {
    # Locked at the revision nix-config's hosts run
    # (scripts/update-packages/update-nixpkgs.sh), so a package is tested on
    # what it is built with there.
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    # An alias for consumers that override both.
    nixpkgs-unstable.follows = "nixpkgs";
    flake-utils.url = "github:numtide/flake-utils";
  };

  outputs =
    {
      self,
      nixpkgs,
      flake-utils,
      ...
    }:
    let
      openzfs71Overlay =
        final: prev:
        prev.lib.optionalAttrs prev.stdenv.hostPlatform.isLinux {
          openzfs_7_1 = final.callPackage ./pkgs/openzfs-7_1 {
            nixpkgsPath = final.path;
          };
        };
    in
    {
      overlays.openzfs-7-1 = openzfs71Overlay;
    }
    // flake-utils.lib.eachSystem [ "x86_64-linux" "aarch64-linux" "aarch64-darwin" ] (
      system:
      let
        pkgs = import nixpkgs {
          inherit system;
          config.allowUnfree = true;
          overlays = [ openzfs71Overlay ];
        };
        lib = pkgs.lib;
        isLinux = pkgs.stdenv.hostPlatform.isLinux;

        # All packages — some are platform-specific
        allPackages = {
          forge-mirror = pkgs.callPackage ./tools/forge-mirror { };
          forgejo-deploy-key = pkgs.callPackage ./tools/forgejo-deploy-key { };
          gh-app = pkgs.callPackage ./tools/gh-app { };
          # gh routed through gh-app.
          gh-app-gh = pkgs.callPackage ./tools/gh-app/gh.nix {
            inherit (allPackages) gh-app;
          };
          credential-approval = pkgs.callPackage ./tools/credential-approval { };
          deck = pkgs.callPackage ./tools/deck { };
          desk = pkgs.callPackage ./tools/desk { };
          git-identity-guard = pkgs.callPackage ./tools/git-identity-guard { };
          herdr = pkgs.callPackage ./pkgs/herdr { };
          kdash = pkgs.callPackage ./pkgs/kdash { };
          claude-code = pkgs.callPackage ./pkgs/claude-code { };
          codex-app-server = pkgs.callPackage ./pkgs/codex-app-server { };
          codex-cli = pkgs.callPackage ./pkgs/codex-cli { };
          nixfleet = pkgs.callPackage ./tools/nix-deploy { };
          # The same package under its earlier name, whose main program stays
          # deploy, so `nix run .#nix-deploy` keeps its command line.
          nix-deploy = lib.addMetaAttrs { mainProgram = "deploy"; } allPackages.nixfleet;
          nix-gc-maintenance = pkgs.callPackage ./tools/nix-gc-maintenance { };
          revkit = pkgs.callPackage ./tools/revkit { };
          workmux = pkgs.callPackage ./pkgs/workmux { };
        }
        //
          lib.optionalAttrs
            (builtins.elem system [
              "x86_64-linux"
              "aarch64-darwin"
            ])
            {
              workspace-sync = pkgs.callPackage ./tools/workspace-sync { };
            }
        // lib.optionalAttrs pkgs.stdenv.hostPlatform.isDarwin {
          ghostty = pkgs.callPackage ./pkgs/ghostty { };
        }
        // lib.optionalAttrs (system == "x86_64-linux") {
          t3code = pkgs.callPackage ./pkgs/t3code {
            inherit (allPackages) claude-code codex-cli gh-app-gh;
          };
          # Profile-installable AI stack, so consumers can update T3 and its
          # providers without rebuilding anything else.
          ai-stack-upstream = pkgs.buildEnv {
            name = "ai-stack-upstream";
            paths = [
              allPackages.t3code
              allPackages.claude-code
              allPackages.codex-cli
              allPackages.codex-app-server
            ];
          };
        }
        // lib.optionalAttrs (system == "aarch64-darwin") {
          omniwm = pkgs.callPackage ./pkgs/omniwm { };
        }
        // lib.optionalAttrs (system == "x86_64-linux") {
          ledger-live = pkgs.callPackage ./pkgs/ledger-live { };
          zen-browser = pkgs.callPackage ./pkgs/zen-browser { };
          wcap = pkgs.callPackage ./tools/wcap { };
          t3-update = pkgs.callPackage ./tools/t3-update { };
          agent-screen = pkgs.callPackage ./tools/agent-screen { };
        }
        // lib.optionalAttrs isLinux {
          openzfs_7_3 = pkgs.callPackage ./pkgs/openzfs-7_3 {
            nixpkgsPath = pkgs.path;
            tests = { };
          };
          forgejo-runner-cancellation = pkgs.callPackage ./pkgs/forgejo-runner-cancellation { };
          forgejo-runner-orphan-check = pkgs.callPackage ./tools/forgejo-runner-orphan-check { };
          ndrop = pkgs.callPackage ./pkgs/ndrop { };
          inherit (pkgs) openzfs_7_1;
          stash = pkgs.callPackage ./pkgs/stash { };
          zfs-auto-unlock = pkgs.callPackage ./tools/zfs-auto-unlock { };
          devlog = pkgs.callPackage ./tools/devlog { };
        };
      in
      {
        packages = allPackages;
        checks.nix-gc-maintenance-contract =
          pkgs.runCommand "nix-gc-maintenance-contract"
            {
              nativeBuildInputs = [
                pkgs.bash
                pkgs.coreutils
                pkgs.diffutils
                pkgs.findutils
                pkgs.gawk
                pkgs.gnugrep
                pkgs.shellcheck
              ];
              source = lib.cleanSource ./tools/nix-gc-maintenance;
            }
            ''
              shellcheck "$source/nix-gc-maintenance.sh" "$source/test"
              MAINTENANCE="$source/nix-gc-maintenance.sh" bash "$source/test"
              touch "$out"
            '';
        # The package build runs the Go tests and the black-box contract
        # against the unwrapped binary.
        checks.nix-deploy-contract = allPackages.nix-deploy;
        # The package build runs revkit's Go tests, with fake reviewer clients.
        checks.revkit = allPackages.revkit;
        # The package build runs credential-approval's Go tests, with a software passkey.
        checks.credential-approval = allPackages.credential-approval;
        # The package build runs deck's Go tests, with fake adapter commands.
        checks.deck = allPackages.deck;
        # The package build runs a real private screen.
        checks.${if allPackages ? agent-screen then "agent-screen" else null} = allPackages.agent-screen;
        # The package build runs desk's Go tests, with a fake ssh and viewer.
        checks.desk = allPackages.desk;
        # The package build runs forgejo-deploy-key's Go tests, with fake ssh and sops.
        checks.forgejo-deploy-key = allPackages.forgejo-deploy-key;
        # The package build runs gh-app's Go tests, with a fake GitHub API.
        checks.gh-app = allPackages.gh-app;
        # Unconfigured, the wrapped gh is plain gh.
        checks.gh-app-gh = pkgs.runCommand "gh-app-gh-passthrough" { } ''
          export HOME="$TMPDIR"
          ${lib.getExe allPackages.gh-app-gh} --version | grep -q '^gh version'
          touch "$out"
        '';
        checks.${if allPackages ? workspace-sync then "workspace-sync-contract" else null} =
          allPackages.workspace-sync;
        checks.git-identity-guard-contract =
          pkgs.runCommand "git-identity-guard-contract"
            {
              nativeBuildInputs = [
                pkgs.git
                pkgs.python3
              ];
            }
            ''
              python3 ${./tools/git-identity-guard/test_git_identity_guard.py} \
                ${allPackages.git-identity-guard}/share/git-identity-guard/hooks
              touch "$out"
            '';
      }
    );
}
