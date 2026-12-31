{
  buildGoModule,
  coreutils,
  git,
  lib,
  makeWrapper,
  nix,
  sqlite,
  systemd,
  writableTmpDirAsHomeHook,
}:

buildGoModule {
  pname = "t3-update";
  version = "0.1.0";

  src = ./.;
  vendorHash = null;

  # The go command writes telemetry under $HOME, which unsandboxed CI builds
  # would create as /homeless-shelter (#603).
  nativeBuildInputs = [
    makeWrapper
    writableTmpDirAsHomeHook
  ];
  nativeCheckInputs = [ sqlite ];

  postInstall = ''
    wrapProgram "$out/bin/t3-update" --prefix PATH : ${
      lib.makeBinPath [
        coreutils
        git
        nix
        sqlite
        systemd
      ]
    }
  '';

  meta = {
    description = "Keep a host's T3 Code servers on the current package, with a backup of their data";
    mainProgram = "t3-update";
    platforms = [ "x86_64-linux" ];
  };
}
