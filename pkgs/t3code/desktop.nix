# The T3 Code desktop app from upstream's Debian package, with the libraries
# its bundled Electron loads taken from the store.
{
  alsa-lib,
  at-spi2-atk,
  autoPatchelfHook,
  cairo,
  cups,
  dbus,
  dpkg,
  expat,
  gdk-pixbuf,
  glib,
  gnome-keyring,
  gtk3,
  lib,
  libdrm,
  libgbm,
  libGL,
  libnotify,
  libpulseaudio,
  libsecret,
  libx11,
  libxcb,
  libxcomposite,
  libxdamage,
  libxext,
  libxfixes,
  libxkbcommon,
  libxkbfile,
  libxrandr,
  libxshmfence,
  meta,
  nspr,
  nss,
  pango,
  pciutils,
  pipewire,
  src,
  stdenv,
  systemd,
  version,
  vulkan-loader,
  wayland,
  wrapGAppsHook3,
  xvfb-run,
}:

stdenv.mkDerivation {
  pname = "t3code-desktop";
  inherit version src;

  nativeBuildInputs = [
    autoPatchelfHook
    dpkg
    wrapGAppsHook3
  ];
  buildInputs = [
    alsa-lib
    at-spi2-atk
    cairo
    cups
    dbus
    expat
    gdk-pixbuf
    glib
    gtk3
    libdrm
    libgbm
    libsecret
    libx11
    libxcb
    libxcomposite
    libxdamage
    libxext
    libxfixes
    libxkbcommon
    libxkbfile
    libxrandr
    libxshmfence
    nspr
    nss
    pango
    stdenv.cc.cc.lib
    systemd
    wayland
  ];
  # Loaded by name while running, so the app's binary does not list them.
  # Without libsecret it cannot decrypt the connections it saved.
  runtimeDependencies = map lib.getLib [
    libGL
    libnotify
    libpulseaudio
    libsecret
    pciutils
    pipewire
    systemd
    vulkan-loader
  ];
  autoPatchelfIgnoreMissingDeps = [ "libc.musl-x86_64.so.1" ];

  dontConfigure = true;
  dontBuild = true;
  dontStrip = true;
  dontWrapGApps = true;

  installPhase = ''
    runHook preInstall
    mkdir -p "$out/libexec/t3code" "$out/share"
    cp -r opt/*/ "$out/libexec/t3code/desktop"
    # Without its setuid bit this helper only stops Electron from starting;
    # the sandbox uses user namespaces instead.
    rm "$out/libexec/t3code/desktop/chrome-sandbox"
    rm "$out/libexec/t3code/desktop/libvulkan.so.1"
    ln -s ${lib.getLib vulkan-loader}/lib/libvulkan.so.1 "$out/libexec/t3code/desktop/"
    cp -r usr/share/icons usr/share/applications "$out/share/"
    substituteInPlace "$out/share/applications/t3code.desktop" \
      --replace-fail '"/opt/T3 Code (Nightly)/t3code"' t3code-desktop
    runHook postInstall
  '';

  # Electron's native Wayland startup is not reliable yet (ADR-0005).
  preFixup = ''
    makeWrapper "$out/libexec/t3code/desktop/t3code" "$out/bin/t3code-desktop" \
      "''${gappsWrapperArgs[@]}" \
      --add-flags --ozone-platform=x11
  '';

  # The app keeps its server connections encrypted with a key from the desktop
  # keyring, and silently shows none of them when it cannot reach that key.
  # Run a small program in the same Electron, with a throwaway keyring, so an
  # update that breaks this fails to build.
  doInstallCheck = true;
  installCheckPhase = ''
    runHook preInstallCheck
    # Not as check inputs: the wrapper would then refer to the keyring.
    PATH="${
      lib.makeBinPath [
        dbus
        glib
        gnome-keyring
        xvfb-run
      ]
    }:$PATH" \
      DBUS_CONFIG=${dbus}/share/dbus-1/session.conf \
      bash ${./safe-storage-check}/run.sh "$out/libexec/t3code/desktop"
    runHook postInstallCheck
  '';

  meta = meta // {
    mainProgram = "t3code-desktop";
  };
}
