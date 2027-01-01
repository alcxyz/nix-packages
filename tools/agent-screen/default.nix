{
  bubblewrap,
  buildGoModule,
  chromium,
  dbus,
  ffmpeg,
  grim,
  lib,
  makeWrapper,
  sway,
  wev,
  wf-recorder,
  writableTmpDirAsHomeHook,
}:
let
  tools = [
    bubblewrap
    dbus
    ffmpeg
    grim
    sway
    wf-recorder
  ];
in
buildGoModule (finalAttrs: {
  pname = "agent-screen";
  version = "0.1.0";

  src = ./.;

  vendorHash = null; # no external dependencies

  ldflags = [ "-X main.version=${finalAttrs.version}" ];

  # The go command writes telemetry under $HOME, which unsandboxed CI builds
  # would create as /homeless-shelter (#603).
  nativeBuildInputs = [
    makeWrapper
    writableTmpDirAsHomeHook
  ];

  # A test runs a real screen with these.
  nativeCheckInputs = tools ++ [ wev ];

  postCheck = ''
    [ "$("$GOPATH/bin/agent-screen" -version)" = "agent-screen ${finalAttrs.version}" ]
  '';

  # In a variable of their own, so they stay out of the PATH of what runs on
  # the screen.
  postInstall = ''
    wrapProgram $out/bin/agent-screen \
      --set AGENT_SCREEN_TOOLS ${lib.makeBinPath (tools ++ [ chromium ])}
  '';

  meta = {
    description = "Private screens for coding agents, with a mouse, a keyboard, pictures and recordings, apart from the desktop";
    mainProgram = "agent-screen";
    platforms = [ "x86_64-linux" ];
  };
})
