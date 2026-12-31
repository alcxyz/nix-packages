# T3 Code from upstream's own Linux release files (ADR-0005): the standalone
# `t3` server archive and the desktop app from the Debian package.
{
  autoPatchelfHook,
  callPackage,
  claude-code,
  cloudflared,
  codex-cli,
  fetchurl,
  gh-app-gh,
  git,
  installShellFiles,
  lib,
  makeBinaryWrapper,
  stdenv,
  symlinkJoin,
}:

let
  source = lib.importJSON ./source.json;
  inherit (source) version;
  release = "https://github.com/pingdotgg/t3code/releases/download/v${version}";

  meta = {
    description = "Minimal web GUI for coding agents";
    homepage = "https://t3.codes";
    changelog = "https://github.com/pingdotgg/t3code/releases/tag/v${version}";
    license = lib.licenses.mit;
    platforms = [ "x86_64-linux" ];
    sourceProvenance = [ lib.sourceTypes.binaryNativeCode ];
  };

  previewBrowser = callPackage ./preview-browser.nix {
    inherit (source.previewBrowser) version hash;
  };

  # The server is a Node.js single executable that finds its web client and
  # native modules beside itself.
  server = stdenv.mkDerivation {
    pname = "t3code-server";
    inherit version;
    src = fetchurl {
      url = "${release}/t3-${version}-linux-x64.tar.gz";
      hash = source.serverHash;
    };

    nativeBuildInputs = [
      autoPatchelfHook
      installShellFiles
    ];
    buildInputs = [ stdenv.cc.cc.lib ];
    # Speech recognition's optional Vulkan backend, and prebuilt modules for
    # musl that Node.js never loads here.
    autoPatchelfIgnoreMissingDeps = [
      "libvulkan.so.1"
      "libc.musl-x86_64.so.1"
    ];

    dontConfigure = true;
    dontBuild = true;
    # Stripping would remove the application from the executable.
    dontStrip = true;

    installPhase = ''
      runHook preInstall
      mkdir -p "$out/libexec/t3code" "$out/bin"
      cp -r . "$out/libexec/t3code/server"
      ln -s "$out/libexec/t3code/server/t3" "$out/bin/t3"
      # T3 never looks here itself; host modules link this into each base
      # directory's tools/chrome-headless-shell so previews skip the download.
      ln -s ${previewBrowser} "$out/libexec/t3code/preview-browser"
      runHook postInstall
    '';

    # Runs after autoPatchelf, when the executable can start.
    doInstallCheck = true;
    installCheckPhase = ''
      runHook preInstallCheck
      export HOME="$TMPDIR"
      test "$("$out/bin/t3" --version)" = "t3 v${version}"
      for shell in bash fish zsh; do
        installShellCompletion --cmd t3 --"$shell" <("$out/bin/t3" --completions "$shell")
      done
      runHook postInstallCheck
    '';

    inherit meta;
  };

  desktop = callPackage ./desktop.nix {
    inherit meta version;
    src = fetchurl {
      url = "${release}/T3-Code-${version}-amd64.deb";
      hash = source.desktopHash;
    };
  };

  wrapperArgs = [
    "--prefix"
    "PATH"
    ":"
    # gh-app's gh runs plain gh until the App is configured in T3's environment.
    (lib.makeBinPath [
      claude-code
      codex-cli
      gh-app-gh
      git
    ])
    # Use the packaged cloudflared instead of downloading a copy at runtime.
    "--set-default"
    "T3CODE_CLOUDFLARED_PATH"
    (lib.getExe cloudflared)
    # Official builds report usage unless this is off.
    "--set-default"
    "T3CODE_TELEMETRY_ENABLED"
    "false"
    # Nix replaces the app; its own updater must not.
    "--set-default"
    "T3CODE_DISABLE_AUTO_UPDATE"
    "1"
  ];
in
symlinkJoin {
  pname = "t3code";
  inherit version;

  paths = [
    server
    desktop
  ];
  nativeBuildInputs = [ makeBinaryWrapper ];
  postBuild = ''
    for program in "$out/bin"/*; do
      wrapProgram "$program" ${lib.escapeShellArgs wrapperArgs}
    done
  '';

  passthru = {
    inherit desktop previewBrowser server;
    # nix-config's package check still builds these two names first.
    pnpmDeps = server.src;
    resourceMonitor = desktop.src;
    embeddedProviderVersions = {
      claudeCode = claude-code.version;
      codexCli = codex-cli.version;
    };
  };

  meta = meta // {
    mainProgram = "t3code-desktop";
  };
}
