# The Chrome for Testing headless shell that T3's server-side previews run.
# T3 pins one build in its source and downloads it into its base directory on
# first use; that prebuilt binary cannot find its libraries on NixOS. This
# fetches the same archive, whose version and hash the updater copies from that
# source into source.json, and links its libraries from the store, so hosts can
# provide it without exposing those libraries to anything else.
{
  alsa-lib,
  at-spi2-atk,
  at-spi2-core,
  atk,
  autoPatchelfHook,
  dbus,
  expat,
  fetchurl,
  glib,
  hash,
  lib,
  libgbm,
  libx11,
  libxcb,
  libxcomposite,
  libxdamage,
  libxext,
  libxfixes,
  libxkbcommon,
  libxrandr,
  nspr,
  nss,
  stdenv,
  systemdLibs,
  unzip,
  version,
}:

let
  platform = "linux64";
in
stdenv.mkDerivation {
  pname = "t3code-preview-browser";
  inherit version;

  src = fetchurl {
    url = "https://storage.googleapis.com/chrome-for-testing-public/${version}/${platform}/chrome-headless-shell-${platform}.zip";
    inherit hash;
  };
  sourceRoot = "chrome-headless-shell-${platform}";

  nativeBuildInputs = [
    autoPatchelfHook
    unzip
  ];
  buildInputs = [
    alsa-lib
    at-spi2-atk
    at-spi2-core
    atk
    dbus
    expat
    glib
    libgbm
    libx11
    libxcb
    libxcomposite
    libxdamage
    libxext
    libxfixes
    libxkbcommon
    libxrandr
    nspr
    nss
    systemdLibs
  ];

  dontConfigure = true;
  dontBuild = true;

  # Mirror T3's install layout below its tools/chrome-headless-shell directory.
  installPhase = ''
    runHook preInstall
    mkdir -p "$out/${platform}"
    cp -r . "$out/${platform}/${version}"
    runHook postInstall
  '';

  doInstallCheck = true;
  installCheckPhase = ''
    runHook preInstallCheck
    test -x "$out/${platform}/${version}/chrome-headless-shell"
    runHook postInstallCheck
  '';

  passthru = {
    inherit platform;
  };

  meta = {
    description = "Chrome for Testing headless shell pinned by T3 Code for previews";
    homepage = "https://developer.chrome.com/blog/chrome-headless-shell";
    license = lib.licenses.unfreeRedistributable;
    platforms = [ "x86_64-linux" ];
    sourceProvenance = [ lib.sourceTypes.binaryNativeCode ];
  };
}
