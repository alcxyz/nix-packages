{
  acl,
  bash,
  buildGoModule,
  coreutils,
  darwin,
  git,
  hostname,
  lib,
  makeWrapper,
  openssh,
  python3,
  procps,
  stdenv,
  writableTmpDirAsHomeHook,
}:
let
  deployPath = lib.makeBinPath (
    [
      bash
      coreutils
      hostname
      openssh
    ]
    ++ lib.optionals stdenv.hostPlatform.isLinux [ procps ]
  );
in
buildGoModule (finalAttrs: {
  pname = "nixfleet";
  # Bump with every change to the tool and record it in CHANGELOG.md.
  version = "0.39.0";

  src = ./.;

  vendorHash = null; # no external dependencies

  ldflags = [
    "-X main.version=${finalAttrs.version}"
    "-X main.reportACLInspector=${coreutils}/bin/ls"
  ];

  # The go command writes telemetry under $HOME, which unsandboxed CI builds
  # would create as /homeless-shelter (#603).
  nativeBuildInputs = [
    writableTmpDirAsHomeHook
    makeWrapper
  ];
  nativeCheckInputs = [
    bash
    coreutils
    git
    python3
  ]
  ++ lib.optionals stdenv.hostPlatform.isLinux [
    acl
    procps
  ]
  # Controller identity reads ps. A deployed Darwin host finds its system ps on
  # the inherited PATH, but the build PATH has no /bin.
  ++ lib.optionals stdenv.hostPlatform.isDarwin [ darwin.ps ];

  # One program answers to nixfleet, deploy and runners, by the name it is
  # invoked as. The black-box contract mocks deployment commands, so it
  # runs against the unwrapped binary, under those names, before the runtime
  # PATH is added (ADR-0006).
  postCheck = ''
    names=$(mktemp -d)
    for name in nixfleet deploy runners; do
      ln -s "$GOPATH/bin/nix-deploy" "$names/$name"
    done
    python3 ${./test-deploy.py} "$names/deploy"
    [ "$("$names/deploy" --version)" = "deploy ${finalAttrs.version}" ]
    [ "$("$names/nixfleet" --version)" = "nixfleet ${finalAttrs.version}" ]
  '';

  # Each name is a wrapper that sets argv[0], so the program knows which
  # command it is wherever a consumer links or wraps it, and puts deploy's
  # runtime commands on its search path.
  postInstall = ''
    mkdir -p $out/libexec
    mv $out/bin/nix-deploy $out/libexec/nixfleet
    # nixfleet triage finds its playbook at <exe dir>/../share/nixfleet.
    install -Dm644 ${./triage-playbook.md} $out/share/nixfleet/triage-playbook.md
    makeWrapper $out/libexec/nixfleet $out/bin/deploy \
      --argv0 deploy \
      --prefix PATH : ${deployPath}
    makeWrapper $out/libexec/nixfleet $out/bin/runners \
      --argv0 runners \
      --prefix PATH : ${deployPath}
    makeWrapper $out/libexec/nixfleet $out/bin/nixfleet \
      --argv0 nixfleet \
      --prefix PATH : ${deployPath}
  '';

  meta = with lib; {
    description = "Inventory-driven NixOS/darwin and Home Manager deploy, fleet reboot and status tool";
    mainProgram = "nixfleet";
    platforms = platforms.unix;
  };
})
