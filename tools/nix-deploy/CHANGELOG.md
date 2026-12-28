# nixfleet (nix-deploy) changelog

`nixfleet --version` (or `deploy --version`) and the `version` field of the
`--json` reports name the running release. Bump `version` in `default.nix`
with every change to the tool and add an entry here:

- major: an incompatible change to the command line, the inventory schema or
  the JSON report;
- minor: a new option or a change in what a run does;
- patch: a fix that keeps the intended behaviour.

Until 1.0.0 an incompatible change raises the minor number, and its entry says
so.

## 0.39.0 (2026-12-28)

nixfleet no longer handles Kubernetes nodes: the fleet it was written for has
no cluster any more. An incompatible change.

- `nixfleet off|on` and the `k8s-node-power` command are gone, and with them
  the package `k8s-node-reboot` (`kreboot`, `koff`, `kon` and the node network
  audit).
- `nixfleet reboot` has no node policy and no node options. `--check-only`
  and `--ssh-timeout` stay, for every host.
- An inventory with `kubernetesNodes`, `kubernetesContext` or
  `kubernetesCorePriorityClass` is refused, so an old one cannot turn a gated
  node reboot into a plain one. Remove the fields only when those hosts are no
  longer cluster nodes. While they are, stay on 0.38.0: without the fields
  `reboot --all` would restart them side by side, with no drain and no check
  of the cluster's storage and databases. `nixfleet triage`, which changes no
  host, goes on without the inventory.
- `nixfleet status` has no `node` column, and its `--json` report no `cluster`
  object and no `node` field.
- A reboot hook's `NIXFLEET_KIND` is `host` or `self`.

The last version with these is 0.38.0.

## 0.38.0 (2026-12-28)

An inventory with neither `kubernetesNodes` nor `kubernetesContext` has no
Kubernetes cluster. `nixfleet status` and `nixfleet reboot` then ask none, and
`reboot` treats every host as a plain one. Until now both asked the current
kubeconfig context, `status` waited up to 15 seconds for it, and `reboot`
refused every host when no cluster answered. In the `--json` reports the
`cluster` object then has `"none": true`. An inventory that names nodes or a
context behaves as before.

## 0.37.0 (2026-11-16)

The heavy build profile runs fewer builds with more cores each: max-jobs 4
and cores 16 (`DEPLOY_HEAVY_MAX_JOBS`, `DEPLOY_HEAVY_CORES`), instead of 6
and 8. A fleet run after a flake update spent long stretches on one large
build, a cross-compiled kernel, using 8 cores while the rest of the CPU sat
idle. The worst case rises from 48 to 64 compiler processes, and with it the
memory C and C++ builds can use; a host short of memory lowers
`DEPLOY_HEAVY_CORES`. Each value is still capped at the machine's own setting,
and both variables still override it.

## 0.36.0 (2026-11-10)

`nixfleet triage` applies the findings of its fourth real session
(nix-packages#810).

- A run records which tracked files differed from the flake's revision, at
  most 50 (`gitDirtyFiles` in `run.json`), and whether the flake's own
  `flake.lock` was among them (`gitLockDirty`), also for a flake in a
  subdirectory of its repository. The triage context names the files and
  says when the deployed lock was not the committed one.
- After a nixpkgs update, a failed build's context has a "Toolchain changes"
  section: the default toolchains the old and new nixpkgs choose in
  `pkgs/top-level/all-packages.nix` (such as `go = go_1_26` -> `go_1_27`)
  and the files changed under `pkgs/build-support`. Both are read from the
  files; triage evaluates nothing, since evaluating an input's code cannot be
  confined.
- An attempted derivation that names no locked input is matched by its
  `pname` to the own inputs and the flake: the context names the files that
  define it, or says it is upstream's package or an override of it.
- A failed `go generate` directive counts as an error, with a note that
  `go generate` prints only its exit status and how to see the cause, and
  the log's last lines stay in view.
- Baselines whose lock diffs are identical share one diff.
- The playbook adds: checking an upstream fix against the branch the input
  follows, evaluating targets that `--all` does not build, placing overrides
  by the platforms the cause affects, starting the package promoter by hand,
  handing a local switch's sudo prompt to the operator, never cloning or
  fetching upstream repositories into a checkout, and preferring the last
  working version over a build-only port for hardware-qualified behaviour.

## 0.35.1 (2026-11-09)

A reboot that may be queued but was not seen keeps the runner units stopped
(nix-packages#592).

- `k8s-node-power reboot` exits with the new status 3 once the remote reboot
  command may have queued the reboot (it was accepted, or a signal or an
  interrupt ended it) and the run then fails or is interrupted before the
  host answers on a new boot: SSH did not drop or return, or the boot ID did
  not change. Status 3 wins over an interrupt's 130 or 143. A reboot command
  that failed on its own queued no reboot: it now says so and still exits
  with status 1, as do failures after the new boot was seen.
- `nixfleet reboot` no longer starts the runner units of a host whose reboot
  may still be queued, even while its old boot ID answers: a node whose
  reboot exits with status 3, and a host that is not a node whose accepted
  reboot command was not followed by an SSH drop or a new boot. It prints
  the `nixfleet runners resume` command that restores them, also for this
  machine's interrupted reboot. Runner units start again only when the
  reboot was never queued: the command did not start or failed on its own,
  or an earlier step failed or was interrupted.

## 0.35.0 (2026-11-08)

Deploy asks before activating the rest when some targets fail to build
(nix-packages#796).

- New option `--on-failure ask|continue|stop`, with `DEPLOY_ON_FAILURE` as
  its default; the option wins. It applies when some selected targets failed
  to evaluate or build and others built, a host's system and Home Manager
  counting as two targets, and is decided after the build, before any
  reservation, serial group check or switch.
- `ask` lists the failed targets and asks `activate the N targets that
  built? [y/N]`; only `y` or `yes` activates. `continue` activates them.
  `stop`, or declining, activates nothing, records the targets that built as
  `skipped` in the summary and the `--json` report, and fails the run; the
  triage offer follows as before.
- The default is `ask` with standard input and output on a terminal.
  Otherwise a run behaves as before: `continue` for `--all`, `stop` for a
  single host. `ask` without a terminal is an error. `--dry-run` and
  `--build-only` accept and ignore the option.
- A single-host run that asks or continues plans and builds the phase that
  evaluated even when the other did not, as `--build-only` already did, and
  a single host stopped after a failed build now reports the phase that
  built as `skipped` instead of `-`.

## 0.34.0 (2026-11-07)

Triage hands runs from other hosts to the triage host (nix-packages#787).

- The inventory's triage object takes an optional `triageHost`, the host
  whose agent triages every host's runs, and `sshHint`, a line saying how
  to let it reach this host. The triage host itself and inventories without
  the field behave as before.
- On another host, `nixfleet triage` checks that it reaches the triage host
  over SSH and that the triage host reaches back, one line each with its
  duration (`--no-launch` runs only the checks). It copies the run record to
  the triage host's `nix-deploy/handoffs/<host>/<run>` with
  `nixfleet triage --receive` there and runs
  `nixfleet triage --from-host <host> <copy>` there over `ssh -t`, which
  launches the triage host's own agent in its checkout of the flake at the
  same place relative to the home directory.
- An unreachable triage host, one that cannot take the run (an older
  nixfleet, no agent command, no checkout) or a flake directory outside the
  home directory keeps triage local, with the reason printed. When the
  triage host cannot reach back, triage prints the hint and hands over
  anyway, telling the agent.
- The copy's context gains a hand-off section naming the source host and how
  to reach it, and the triage host's own input checkouts; the prompt names
  the source host. The playbook gains a section on runs from another host.

## 0.33.0 (2026-11-07)

Findings of the first three triage sessions (nix-packages#783).

- A failed build names each attempted derivation in `build.log` and marks the
  fixed-output ones, then builds those again with Nix's output captured in
  `nix-rebuild.log` (at most 2 minutes), so a hash mismatch, which Nix reports
  outside the builder's log, reaches the record.
- A failed activation records `nix store diff-closures` from the generation
  the host ran to the failed one, when both are in the local store.
- `nixfleet triage` extracts failed units (`Failed to start`, `the following
  units failed`) and Go test failures grouped by message from logs, and says
  plainly when a log holds no error instead of presenting its tail as the
  cause. It shows identical build logs once.
- Its context adds the attempted derivations with the inputs behind them and
  the commits between their locked revisions, earlier runs of the same lock,
  the closure diff and live state (`nixfleet status` and failed units with
  their first failure) for failed activations, and notes when the failing
  package is nixfleet itself or builds for a system nix-packages does not
  build natively before promotion.
- The context lists only the inputs that matter, gives inputs that share
  a store path and source one row, writes every locked input to `inputs.md`, folds own inputs not
  cloned on this machine into one line and flags a repository-local Git
  identity.
- The playbook gains paths for activation failures, upstream fixes with
  guarded overrides, retries and long builds, verifying an own input's fix
  with `--override-input` and at the commit that lands, getting a fix to the
  deploy, Git hygiene, an unreachable forge and flake checks. It no longer
  assumes the operator is at the terminal, since the agent command may hand
  the session to a T3 Code thread.

## 0.32.1 (2026-11-06)

- The package builds on Darwin again. Its build now provides `ps` to the tests,
  which controller identity has needed since 0.31.0, and the contract test
  reads its terminal while the controller exits instead of hanging.

## 0.32.0 (2026-11-05)

- Reboot runs record the active runner subset and controller identity on the
  host before stopping units. Unknown outcomes keep the record across lost
  connections and controller exits. A real boot clears it automatically.
- `nixfleet runners status` names reboot-stopped runners and prints an exact
  `nixfleet runners resume` command. Resume checks controller exit, reserves
  the host against deployments, and refuses pending shutdown, active reboot
  commands, holds, gate refusals and unavailable inspection. It starts only
  recorded units, through their existing systemd start gates.

## 0.31.0 (2026-11-05)

- Serial deployments from every controller reserve the group's members on the
  inventory's operator host before checking readiness, and hold them through
  activation and readiness. SSH or reservation failures block the rollout.
  Ambiguous activations retain durable reservations, so a disconnected
  controller cannot admit a second activation. Definitely completed failures
  release automatically when controller and member work inspections report idle.
- `nixfleet reservations` lists held IDs, group, controller, process, age and
  reason. Its release command verifies stopped work, refuses positive activity,
  requires explicit confirmation for unavailable inspection, rechecks ownership
  and audits releases. Blocked deployments print the exact recovery command.
- Terminal and parent-only interrupts reach every subcommand's command context.
  Noninteractive SSH refuses credential prompts instead of hanging in a
  background process group.
- Interrupted retries keep incomplete run records, so triage still selects the
  latest completed failure. Background jobs do not claim the terminal.
- A cancelled in-flight reboot has an unknown outcome and leaves runners
  stopped; only a command known not to have started permits immediate cleanup.
- Interrupts and deadlines cancel command process groups and wait for forced
  termination before releasing local protection. Parent-only signals are handled.
- Maintenance fails on failed integration discovery or resource inspection.
  A successful absent-object read is the only optional-resource fallback.

## 0.30.0 (2026-11-05)

- `nixfleet runners restart` restarts the members of a serial group one at a
  time, in the groups `nixfleet reboot` uses, so a fleet restart leaves the
  other hosts taking jobs. A member that fails in the plan or does not finish
  stops the rest of its group (ADR-0017).

## 0.29.1 (2026-11-05)

- `nixfleet runners restart` and its help say that a restart happens once the
  running jobs finish, since hosts now pause their runners instead of waiting
  for an idle moment (ADR-0017).

## 0.29.0 (2026-11-03)

- The Go node power command replaces the Bash tool (#552): the
  `k8s-node-reboot` package's `kreboot`, `koff` and `kon` now run
  `k8s-node-power reboot|off|on`, and the Bash script and its tests are gone.
- Four gate behaviours kept from the Bash tool are fixed: a
  PodDisruptionBudget blocks only Pods in its own namespace; the Longhorn
  instance-manager, which the drain leaves, no longer counts as displaced or
  as a workload; when the agent's stop leaves no API-server time, a
  baseline is written so only a later heartbeat passes the return gate,
  which now always requires one; and `on --check-only` checks the power-on
  gates once without changing anything, instead of failing on the cordon.
- `k8s-node-power <action> --version` (so `kreboot --version`) prints the
  version.
- A `runners` command is `nixfleet runners`: `runners`, `runners restart
  --all`.

## 0.28.1 (2026-11-03)

- `nixfleet status`, `nixfleet runners` and `nixfleet reboot` color each
  host's name as deploy does (the inventory's `hostColors`), in their tables
  and on their notes; status and runners notes start with `[host]`.
- `nixfleet status` counts the units that need a restart instead of listing
  them on one line, and `nixfleet runners restart` lists them one per line
  under each host, so long lists no longer wrap. A restart's outcome names
  a single unit and counts several, its progress shows only the status and
  reason, and durations read `1h`, not `1h0m0s`.

## 0.28.0 (2026-11-02)

- `nixfleet runners [status]` lists every CI runner unit of the selected
  hosts, and the engine APIs and resource policy their hosts track, with
  why a runner does not run and whether a unit needs a restart (ADR-0017).
- `nixfleet runners restart [--all | <host>...] [--dry-run] [--yes]` starts
  each host's `forgejo-runner-restart.service`, which restarts the units a
  switch left on an older definition once every runner on the host is idle,
  and gives up without restarting when they stay busy; nixfleet follows it
  and reports each host's outcome.
- `nixfleet status` reads the host's `nixfleet-runner-status` where it is
  installed: the runner count covers every runner, and notes explain each
  runner that does not run, name the units that need a restart and report a
  restart under way, busy or failed. `--json` gains each runner's
  sub-state, restart flag, labels and reason, the tracked services, the
  runner hold and the last restart. Without it, runner units named
  `forgejo-*-runner-*` (such as `forgejo-podman-runner-fast`) now count too,
  so `nixfleet reboot` stops and starts them like the others. A report
  that fails, stops early or has an unknown version is an error, and
  `nixfleet reboot` fails such a host instead of rebooting it.

## 0.27.0 (2026-10-31)

- Each remote target's activated generation stays rooted on the operator, in
  `$XDG_STATE_HOME/nix-deploy/roots/<phase>-<host>`, replacing the generation
  it activated before (ADR-0008). Until now the build roots ended with the
  run, so the operator's next garbage collection removed the closures of
  remote hosts, and a later run rebuilt their unchanged derivations that no
  binary cache holds, such as Raspberry Pi kernels and packages built under
  emulation. The root is added through `nix-store --add-root` once the
  activation succeeds, also when a serial member then fails its ready gate,
  since the host runs it; a root that cannot be made is a warning. The
  operator's own targets are not rooted here: its profiles root them.
- A run that can activate (not `--dry-run` or `--build-only`) removes the
  deployed roots of targets the inventory no longer deploys from this
  machine, so a retired host does not pin its last closure. Known limit: the
  directory is one per user, whatever inventory a run reads, so a user who
  deploys two inventories has each run remove the other's roots.

## 0.26.0 (2026-10-31)

- A failed `deploy` offers triage (#673, ADR-0016 phase 3). Any run that
  records itself (including `--dry-run` and `--build-only`) and fails, with
  standard input and output on a terminal, an `agentCommand` in the
  inventory's `triage` object and `NIXFLEET_TRIAGE` unset, asks
  `deploy: start nixfleet triage on this run? [y/N]`. `y` or `yes`
  (any case) runs triage on that run in the same process, which writes
  `context.md` and launches the agent; anything else, end of input, a read
  error or an answer of 64 bytes without a newline declines, so an endless
  byte source such as `/dev/zero` cannot keep it reading. An idle character
  device that is not a terminal can still block the read. Known limit: keystrokes typed during a long
  deploy stay buffered and can answer the question; the default is No, so a
  stray Enter declines. deploy then exits with its own failure status, not the
  agent's. `--json` does not change the gate: a terminal on both ends is an
  operator. Without the offer, output and status are unchanged.
- The run record releases its `run.lock` once the record is finished,
  rather than at exit, so triage can read the run before deploy ends. The
  roots of built paths are released before the offer.
- Triage launches the agent with `NIXFLEET_TRIAGE=1`, so a deploy the agent
  runs during repair does not offer triage again.

## 0.25.0 (2026-10-31)

- `nixfleet triage --warnings [<run>]` triages a run's evaluation warnings
  (#673, ADR-0016). It takes the newest finished run whatever its result,
  or the one named. `context.md` lists each distinct `evaluation warning:`
  and `trace: warning:` message of the evaluation logs with the targets that
  printed it, its kind, the option paths and files it names, each file
  mapped to its locked input and marked own or upstream, and per target its
  flake attribute with a trace re-evaluation (`abort-on-warn`), which
  nixfleet does not run. A warning ends at the next message, a Nix
  progress or status line, or the evaluation's own result. Names the
  message calls options are listed as hints; the playbook says how to find
  an option's definitions, also inside submodules. A flake reference in a
  trace maps to an input by its revision and source, and a revision that
  several inputs share is reported as ambiguous. The context compares the flake checkout now
  with the run's revision, dirty state and lock, since the commands
  evaluate the checkout. Own and locked inputs follow; there is no lock
  diff. The launch prompt says it is warning triage.
- The playbook's Warnings section gives the attribution procedure, the four
  outcomes and how to verify a fix.

## 0.24.0 (2026-10-31)

- `nixfleet triage [--config FILE] [--no-launch] [<run>]` launches the
  operator's agent CLI (#673, ADR-0016). The inventory gains an optional
  `triage` object, read only by triage: `agentCommand`, `inputCheckouts`
  and `playbookAddendum` (ADR-0006). With an agent command, a terminal and
  no `--no-launch`, triage runs the agent in the run's flake directory with
  one prompt argument naming `context.md`, the playbook and the addendum,
  and exits with its status; otherwise it prints why it did not launch.
- `context.md` gains an "Own inputs" section: each configured checkout's
  branch, HEAD, whether tracked files differ, the revision the run's lock
  pins and whether HEAD is it. The "Locked inputs" table marks own inputs.
- A public playbook ships in `share/nixfleet/triage-playbook.md`.

## 0.23.0 (2026-10-31)

- `nixfleet triage` adds the lock diff to `context.md` (#673, ADR-0016).
  Each failed target's baseline is the `flake.lock` of the newest earlier
  run of the same flake directory that shows it ok or unchanged.
  Without one, it is the newest `flake.lock` in Git history at or before
  the run's commit that differs from the run's lock, labelled as an
  approximation. Targets with the same baseline share one diff of added,
  removed and changed inputs, with their locked revisions, dates, sources
  and store paths. A table lists every locked input with its store path,
  computed offline from its `narHash`, and whether it is in the local store.

## 0.22.0 (2026-10-31)

- `nixfleet triage [<run>]` writes `context.md` into a
  recorded run's directory and prints its path (#673, ADR-0016). It takes
  the newest failed run, or the one named by ID or path. The context holds
  the run's facts from `run.json`, each failed target with the step that
  failed, the paths of its logs, and the first `error:` of each log with the
  store paths and flake references it names. It refuses a run that is still
  going on or has no `report.json`. It launches no agent yet and has no lock
  diff.

## 0.21.0 (2026-10-31)

- `deploy --build-only [<host> | --all]` evaluates, plans and builds the
  system and Home Manager targets like a real run, then stops before
  activation (#673, ADR-0016). It skips preflight (and with it the remote
  garbage collection), the local sudo prompt, switches, serial group checks
  and ready gates. Built targets report `built`, and targets that already
  run their result report `unchanged`; with `--force` those are built too.
  A target that fails to evaluate or build does not stop the others, on a
  single host as in a fleet, and the run then exits non-zero. `run.json`
  records `buildOnly`. It cannot be combined with `--dry-run`, or with
  `--fail-unreachable`, since it skips preflight.

## 0.20.0 (2026-10-27)

- A node reboot, power-off and `--check-only` stop before the database
  switchover and the cordon when an attached Longhorn volume keeps running,
  unfailed replicas on fewer than two nodes besides the target, listing
  those volumes (ADR-0010 amendment
  "replica spread before the drain"). Longhorn can report such a volume
  healthy, and the one-node-down gate after the drain then waited its whole
  settle timeout with the node cordoned and drained.

## 0.19.0 (2026-10-27)

- Every deploy run, dry runs included, keeps a record under
  `$XDG_STATE_HOME/nix-deploy/runs/<id>/` (#673, ADR-0016): `run.json` (the
  deploy arguments, the flake directory Nix resolves `.` to and its Git
  state, the lock hashes and the result), the
  `flake.lock` it deployed (read again after evaluation, which may rewrite
  it; the one it started with is then kept as `flake.start.lock`), the
  `--json` report as `report.json`, and under `logs/` the raw output of each
  evaluation, each parallel fleet job and each system switch staged with
  `switch`, which deploy already read through a pipe or buffer. Every other
  command keeps the terminal as before and is not logged: single-host Home
  Manager, boot-mode and nix-darwin activations, ready gates and pre-checks.
  The shared build keeps its terminal too:
  `build.log` summarises it, and after a failure the logs this machine's Nix
  kept of the derivations the build attempted for the failed targets (none
  of whose inputs is left to build or to fetch) are written as
  `build-<derivation>.log` (up to 20 logs and 200 lookups, without asking
  substituters, and 60 seconds for the listing and lookups together). A
  failed run prints the record's directory.
- The newest `DEPLOY_RUN_KEEP` (default 30) records are kept, and records of
  runs still going on. A record that cannot be written only prints a warning.

## 0.18.3 (2026-10-25)

- An interrupt removes the temporary files of reports still being written
  before it exits, instead of leaving `.nixfleet-report-*` files beside the
  report.
- Note for 0.18.1 and later, not new here: atomic publication replaces the
  report by rename, so it needs write access to the report's directory and
  gives the report a new inode. Since 0.18.1, a writable report in a
  directory the run cannot write is no longer updated.

## 0.18.2 (2026-10-22)

- Atomic report publication refuses existing access ACLs and ACLs inherited
  by temporary files, preserving the prior report rather than potentially
  granting access through a changed ACL mask or owning-group permissions.
  ACL inspection failures also prevent publication.

## 0.18.1 (2026-10-22)

- Deployment JSON reports are published atomically, so interruption cannot
  leave an empty or partially written report when the signal handler and normal
  exit race. Existing regular-file ownership and permissions are preserved;
  new reports use mode 0600.
  Symbolic links and other non-regular report destinations are rejected.

## 0.18.0 (2026-10-17)

- `nixfleet reboot` runs the inventory's new `rebootHookCommand`, when set,
  at the start and end of a run and of each host (#578, ADR-0010
  amendment), with the event in `NIXFLEET_*` environment variables, so the
  operator's setup can quiet monitoring and announce progress. A host's
  finish follows its start even after a failure or an interrupt; a failing
  hook is only a warning; `--check-only` and `--dry-run` call none.

## 0.17.0 (2026-10-17)

- A node's maintenance checks, before anything changes, that the Pods the
  availability gate needs after its drain fit on the remaining nodes by
  their CPU and memory requests (#548, ADR-0010 amendment). It honours
  node selectors, required node affinity, taints and required hostname
  anti-affinity both ways, searches for a placement when spreading leaves one out
  (warning when the search cannot settle it), and warns when the drain's
  other Pods lack room after them; `--check-only` runs it too. It reads
  ReplicaSets, StatefulSets, ControllerRevisions and, for a template that
  relies on namespace defaults, LimitRanges.
- After the drain, the availability gate fails once a controller's Pods
  that have not each been Unschedulable for five minutes can no longer
  reach its minimum, instead of waiting out the settle timeout.
- A drain or availability gate that fails before the storage detach now
  uncordons the node, which still runs, instead of leaving it cordoned and
  short of room; later failures, an interrupt, `--resume-maintenance` and
  `--leave-cordoned` keep the cordon.
- Without `--drain-timeout`, the drain timeout grows to the longest grace
  period of the node's evictable Pods plus two minutes; a chosen timeout
  that is shorter is kept with a warning.

## 0.16.0 (2026-10-17)

- Database switchovers and health gates ask each CloudNativePG primary which
  replicas stream (#548, ADR-0010 amendment). A switchover takes only a
  replica that streams and is at most one WAL segment behind; one that is
  Ready but stopped streaming would roll the database back. Full health and
  the one-node-down gate require the replicas to stream, so such a replica
  stops the run before it changes anything, or after the node returns, with
  a hint to rebuild it. A replica trailing under load is waited for up to
  the settle timeout, and a primary that cannot be asked is reported with
  the reason, without that hint. The operator's kubeconfig now needs
  `pods/exec` on the database primaries.

## 0.15.0 (2026-10-17)

- `nixfleet reboot` asks every question before anything starts (#548,
  ADR-0010 amendment): each busy interactive host, then this machine with
  `--include-self` (even with `--yes`), then the run's confirmation, so a
  question is no longer buried under the output of concurrent groups. A
  host the guard blocks is skipped in the plan. At its turn the guard runs
  again and skips the host for a block or a busy reason that was not
  confirmed, without asking. With `--include-self`, sudo takes this
  machine's password before the start and is renewed until its reboot.

## 0.14.0 (2026-10-16)

- Interactive hosts (#548, phase 4, ADR-0010 amendment): new optional
  inventory fields `interactiveHosts` and `rebootGuardCommand`. `nixfleet
  reboot` runs the guard on those hosts for the plan and again at their
  turn; a busy host is asked about on a terminal and skipped without one or
  with `--yes`, a blocked one is skipped, and a failed guard counts as busy.
- `nixfleet reboot --include-self` reboots this machine last, only on a
  terminal, only when no other host failed, after its guard (a block
  refuses) and its own confirmation even with `--yes`; the summary comes
  first. A Kubernetes node or a member of a gated serial group is refused.
  Without the flag the message says how to include it.
- New optional inventory field `bootCheck`: `nixfleet status` gains a `boot`
  column with each host's check after its current boot (and a note for a
  failed one, and `bootCheck` in `--json`), and `nixfleet reboot` waits up to
  12 minutes for a rebooted host's check to pass.

## 0.13.0 (2026-10-16)

- New optional inventory field `kubernetesCorePriorityClass`: the
  PriorityClass of the cluster's core services. `nixfleet reboot` counts the
  Pods of that class that are the only Pod of their workload (core
  singletons; not those of a DaemonSet, a Job or a node) on each node, lists them in the plan, and reboots nodes holding
  fewer primaries and core singletons first (ADR-0010 amendment). It reads
  the cluster's Pods for this; a group with nodes fails when they cannot be
  read.
- With two or more nodes to reboot, each waits for its turn with the
  `nixfleet/reboot-pending:PreferNoSchedule` taint, so Pods a drain evicts
  prefer nodes that already rebooted. The taint comes off as the node's turn
  ends, or at the end of the run when that failed, and a run that reboots a
  node removes every mark it does not set. A run that cannot set it warns
  and goes on.
- A primary switchover (also of `k8s-node-power`) prefers a replica on a node
  without that taint.

## 0.12.0 (2026-10-16)

- New optional inventory field `kubernetesContext`: the kubeconfig context of
  the Kubernetes nodes' cluster. `nixfleet status` reads the cluster there,
  `nixfleet reboot` reads it and reboots every node there, and `nixfleet off`
  and `on` default to it, so the current context no longer picks the
  cluster. Without the field, the current context is used as before.
- `k8s-node-power`, `nixfleet off` and `nixfleet on` accept
  `--context <name>`; `nixfleet reboot` rejects it, since its ready gates and
  status reads follow the inventory. `nixfleet off` and `on` stop when the
  inventory in `NIX_DEPLOY_CONFIG` cannot be read. The kubectl cnpg plugin takes
  the context after its name, since kubectl finds a plugin only before the
  first flag.

## 0.11.0 (2026-10-16)

- `nixfleet reboot [--all | <host>...]` reboots the fleet by policy and
  constraint group (#548, phase 3, ADR-0010). Kubernetes nodes, listed in the
  new optional inventory field `kubernetesNodes`, reboot behind every gate of
  `k8s-node-power reboot`, with its node options; members of a serial group
  wait for the others' ready command before they go down and pass it
  themselves after they return; active Forgejo or Gitea runner units are
  stopped first, so admitted jobs finish, and must be active again after the
  reboot. Every rebooted host must come back with a new boot ID and run the
  system it was meant to boot.
- Each serial group is a constraint group and every other host a group of
  its own. Groups run concurrently and members one at a time, nodes with fewer
  database primaries first; node reboots never overlap, even across groups.
  A failure stops its own group and leaves the host as it is; a summary of
  every host ends the run, which exits 1 when one failed.
- The run prints its plan first. `--dry-run` stops there; otherwise a
  terminal confirms, or `--yes`. `--needed` skips hosts whose verdict is a
  clear "no" (a node only when it is not cordoned). The operator host and this
  machine are not rebooted, hosts that are not NixOS are reported, and a host
  the cluster lists as a node but `kubernetesNodes` does not is refused, as is
  every host when the cluster's nodes cannot be read.
- `k8s-node-power reboot` stays the single-node reboot; `nixfleet off` and
  `nixfleet on` are unchanged.

## 0.10.0 (2026-10-16)

- One program, `nixfleet` (#548, phase 2), with the subcommands `deploy`,
  `reboot`, `off`, `on` and `status`. Installed as `deploy` and
  `k8s-node-power` it is those commands with their command lines unchanged,
  and `nix run .#nix-deploy` still runs `deploy`. The package is also exported
  as `.#nixfleet`, whose main program is `nixfleet`. `kreboot`, `koff` and
  `kon` stay with the k8s-node-reboot package.
- `nixfleet status [--all | <host>...] [--json FILE]`: reads, over SSH with
  BatchMode or locally for this machine, each host's booted, current and
  next-boot systems, whether it needs a reboot, its Kubernetes node's cordon
  state (one `kubectl get nodes`) and its Forgejo or Gitea runner units.
  Unreachable hosts and clusters are reported, and the exit status is 0 unless
  the arguments, the inventory or the report fail.
- `reboot --needed` (also `k8s-node-power reboot --needed`): skips the reboot,
  before any cluster or host change, when the booted kernel, initrd, kernel
  modules and kernel parameters match those of the current and next-boot
  systems and the node is not cordoned. A host that cannot be read or compared
  is rebooted, and a cordoned node goes through the normal gates.
- `k8s-node-power` now uses the same search path as `deploy` and `nixfleet`,
  so all three run the same ssh.

## 0.9.0 (2026-10-16)

- `k8s-node-power reboot|off|on` (#548, phase 1): a Go port of the
  k8s-node-reboot Bash tool (`kreboot`, `koff`, `kon`) with the same options,
  gates and messages (nix-config ADR-0068 and ADR-0082). It ships beside
  `deploy` for qualification runs; the Bash tool stays the supported command
  until then. kubectl JSON is decoded in Go instead of jq, and output that
  does not decode fails the gate rather than taking a fallback. Durations are
  validated before any cluster change and bare seconds reach kubectl as `Ns`.
  An interrupt stops new commands, restores a raised Longhorn rebuild limit
  and reports a stopped self-fence agent.

## 0.8.0 (2026-10-15)

- Build profiles (#548): before the shared build, count the derivations it
  would build (`nix build --dry-run`). From `DEPLOY_HEAVY_BUILDS` (default 50)
  the run is heavy and builds with `max-jobs` `DEPLOY_HEAVY_MAX_JOBS` (default
  6) and `cores` `DEPLOY_HEAVY_CORES` (default 8), each capped at this
  machine's own setting (one that cannot be read is left alone); below it, light keeps this machine's Nix settings. A
  count that fails or cannot be read picks heavy.
- `--heavy` / `--light`, or `DEPLOY_BUILD_PROFILE=auto|light|heavy`, choose
  the profile without counting.
- `--dry-run` prints the profile a run would use, and the JSON report gains
  `buildProfile` and `pendingBuilds`.

## 0.7.1 (2026-10-14)

- Drop Nix's "waiting for another Nix process to finish fetching input" lines
  from the evaluate phase. Nix takes a lock to fetch the flake for every
  evaluation, even one already in the store, so parallel evaluations always
  queue briefly and report it; the wait is expected and short.

## 0.7.0 (2026-10-13)

- Plan before building: each target's store path is compared with what its
  host runs straight after evaluation, and only changed targets are built. An
  unchanged host is no longer rebuilt on this machine, which recompiled its
  packages (under emulation for other architectures) whenever they had left
  the local store (ADR-0008).
- `--dry-run` stops after the plan and skips the build phase.

## 0.6.0 (2026-10-13)

- `deploy --version` prints the release, and the JSON report gains a
  `version` field.

## 0.5.0 (2026-10-12)

- Build every selected target once, compare it with what each host runs, and
  activate only changed targets (#526).
- `--dry-run`, `--force` and `--json FILE`; per-host timings in the summary.
- `serialGroups`: independent groups of hosts that switch one at a time behind
  a ready command.
- Failed or interrupted activations are remembered and retried.

## 0.4.0 (2026-10-12)

- Rewritten in Go at parity with the Bash tool (ADR-0008, #524).

## 0.3.0 (2026-10-01)

- Switch quorum hosts serially behind a ready gate (#456).

## 0.2.0 (2026-09-09)

- Configured at runtime by a versioned JSON inventory (ADR-0006).

## 0.1.0 (2026-04-26)

- First release: one command for NixOS, nix-darwin and Home Manager hosts.
