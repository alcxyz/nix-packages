# ADR-0010: Fleet reboots by policy and constraint group

**Status:** Accepted
**Date:** 2026-10-16, updated 2026-12-28 (no Kubernetes nodes)
**Amended:** 2026-10-16 (core singletons and reboot marks; interactive hosts, this machine and the boot check), 2026-10-17 (every question before the start; only streaming, caught-up replicas take over; room before the drain; a hook around planned reboots), 2026-10-27 (replica spread before the drain), 2026-11-03 (the single-node command replaces the Bash `kreboot`, `koff` and `kon`), 2026-11-05 (ambiguous reboot outcomes and recorded runner recovery), 2026-12-28 (an inventory without a cluster; the Kubernetes node policy removed)
**History:** [replaced text](archive/0010-fleet-reboot-policies-history.md)
**Applies to:** `tools/nix-deploy/` (`nixfleet reboot`)

## Context

After a deploy that moves the kernel, every host needs a reboot, and each
kind of host needs different care. Members of a serial group, such as a
redundant DNS pair, must not be down together. A host running CI runners
should let its admitted jobs finish. Hosts people use at the screen, and the
machine running `nixfleet`, need care too, because a reboot there can end
someone's work, or the run itself. Rebooting the fleet meant rebooting each
host by hand and checking it before the next.

`nixfleet status` already tells which hosts need a reboot, and the
inventory (ADR-0006) already records the serial groups and their ready
commands for `deploy`. Rebooting the whole fleet one host at a time is slow
when most hosts do not depend on each other.

The fleet had a Kubernetes cluster until 2026-12-26, and this command then
also drained and gated its nodes. With the cluster gone, that code had no
user and no way to be tested against a real one, so 0.39.0 removed it.

## Decision

`nixfleet reboot [--all | host...]` reboots inventory hosts, each under the
policies its inventory entries give it:

- **Serial group member:** before the host goes down, every other member
  must pass the group's ready command; after the host returns, it must pass
  the ready command itself.
- **Runner host:** the runner units that were active are stopped first,
  which lets the runner finish its admitted jobs within its own shutdown
  timeout and admit no new ones. If the host then is not rebooted, they are
  started again; after the reboot they must be active.
  An interrupted or timed-out reboot command that already started has an
  uncertain outcome, so runners remain stopped. A command known not to have
  started permits restoring them. A matching old boot ID alone cannot exclude
  a shutdown that was queued but has not begun.
  The host records the stop set before stopping it. Unknown outcomes keep
  that record, and `nixfleet runners status` prints the supported
  `nixfleet runners resume` command. Resume checks controller exit, shared
  reservations, shutdown, runner holds and start gates; a real reboot clears
  the record with `/run`. See
  [ADR-0019](0019-shared-deployment-reservations.md#runner-recovery-after-an-unknown-reboot-outcome).
- **Interactive host:** a host in `interactiveHosts` runs the inventory's
  guard before its reboot ([Interactive hosts and
  questions](#interactive-hosts-and-questions)).
- **Every host:** the boot ID must change, and the host must then run the
  system it was meant to boot (`bootcheck` reports no reboot needed). With
  the inventory's `bootCheck`, the host's own check after the boot must
  also pass ([Boot check](#boot-check)).
- **This machine** (the machine running `nixfleet`): only with
  `--include-self`, from a terminal, and last ([This machine](#this-machine)).
- **Not rebooted:** the operator host from another machine (it reboots only
  from itself, with `--include-self`), this machine without
  `--include-self`, and hosts that do not show a NixOS system, which are
  reported only.

Hosts are rebooted by **constraint group**: each serial group is one group
and every other host is a group of its own. Groups run concurrently;
members of a group reboot one at a time, in inventory order. A failure stops
its own group and leaves that host as it is; the other groups finish, and
the run exits non-zero with a summary of every host.

An inventory that still has `kubernetesNodes`, `kubernetesContext` or
`kubernetesCorePriorityClass` is refused by `deploy`, `reboot`, `status`,
`runners` and `reservations`, so an old inventory cannot turn a gated node
reboot into a plain one. `triage` changes no host and goes on without the
inventory. The fields may go only when those hosts are no longer cluster
nodes.

`--needed` skips hosts whose verdict is a clear "no"; an unknown verdict
reboots. Every run first prints the
plan: groups, order, policies and skips with their reasons. `--dry-run`
stops there; a run that changes anything needs a confirmation on a
terminal, or `--yes`. Every question comes after the plan and before
anything changes ([Interactive hosts and
questions](#interactive-hosts-and-questions)).

### Interactive hosts and questions

The operator agreed on these rules (#548, phase 4). The first fleet run with
interactive hosts showed that a question asked at a host's turn does not
work: groups run concurrently, so a busy host was asked at the very start of
the run, and the other groups' output buried the
question on the same line, so the run waited on the operator without making
that visible.

- **Interactive hosts.** The inventory lists them in `interactiveHosts`
  and names a `rebootGuardCommand` that runs on them, read-only, over SSH
  (through `sudo -n` on hosts reached with sudo, so it can read every
  user's session; locally on this machine). It prints one finding per line: `busy
  <reason>` (someone uses the host: an unlocked desktop session, a game, a
  stream), `block <reason>` (it must not reboot now) and `note <text>`. The
  guard runs for the plan and again at the host's turn. A guard that fails
  counts as busy. The host configuration owns the detectors, so the tool
  stays generic.
- **Questions come first.** After the plan, a run puts every busy
  interactive host to the operator, then this machine with
  `--include-self`, then asks for the confirmation of the whole run, before
  anything changes. Once confirmed, the run needs no attention. A declined
  host, or a busy one with `--yes`, is skipped. A host the guard blocks is
  skipped when the plan is made (a `--check-only` run still checks it). An
  interrupt during the questions ends the run with nothing changed.
  Questions discard input typed before them and read the terminal only
  while they wait, so a stray line cannot answer one and sudo gets the
  password.
- **A turn checks, never asks.** The guard runs again at the host's turn,
  since the plan's reading may be stale. A block skips the host, and so does
  a busy reason the operator did not confirm before the start (a new
  session, say); the reasons the operator confirmed let it go on. Reasons
  are compared word for word, so a guard names them in stable words (no
  durations or counters in a busy reason).

### This machine

This machine reboots only with `--include-self` and only from a terminal,
never from a script or an agent session: a run with the flag and no
terminal is refused before it reads anything. It is confirmed before the
start, even with `--yes`, and sudo takes the password then, renewed every
minute until its reboot; when the renewal fails, sudo asks at the end, when
no group prints any more. It goes after every other group, and only when
none of their hosts failed, so a failure is still visible and fixable from
it; it is not asked about when another group already fails before it
starts, since it then cannot reboot. At its turn its guard runs again under
the rule above, so a block (a running game, even one started meanwhile)
refuses its reboot. The summary of the rest of the run comes before its
reboot, since its reboot ends the run. Its own reboot has no serial gate
around it, so a machine in a gated serial group is refused and reboots from
another machine.

### Boot check

With the inventory's `bootCheck`, every NixOS host runs its own check after
each boot (a unit of the host configuration): it booted its system profile,
no unit failed and its runners are back. It leaves the result in
`/run/nixfleet-boot-check/result`, readable by the hosts' system users and
replaced whole (a temporary file renamed over it); a result read without a
status is read again. `nixfleet status` shows it, and a fleet reboot waits
for it after each reboot (up to 12 minutes; a host without the check is
only warned about). For this machine the check is the only verification,
since nothing runs from it across its reboot; on hosts with the operator's
health checks, a failed check also alerts.

### Reboot hook

A planned fleet reboot trips the health alerts of every
host it reboots, and each fires again on recovery, so the operator learns
nothing the run does not already know and real alerts drown among them.
nixfleet knows when each host's maintenance starts and ends, but how the
operator's monitoring is quieted and where progress is announced is the
operator's setup, not this tool's.

- **The inventory names a hook.** `rebootHookCommand` runs on this machine
  through `sh`, at `run-start` (the hosts to reboot), `host-start`,
  `host-finish` (outcome, reason, duration) and `run-finish` (a line per
  host and whether one failed). The event and its data are environment
  variables (`NIXFLEET_EVENT`, `NIXFLEET_HOST`, `NIXFLEET_KIND`, and so on);
  `nixfleet reboot --help` lists them.
- **Events pair up and never overlap.** `host-finish` follows every
  `host-start`, after a failure or an interrupt too, so whatever a hook
  paused is resumed. A serial group's member starts only after the previous
  one finished. This machine's turn ends with its reboot, which comes
  after `run-finish`, so it gets `host-finish` only when the reboot does
  not happen. Cancellation or timeout while its reboot command runs can race
  with queued shutdown and sends no finish event; a command known not to have
  started finishes the turn normally. Calls are serialized, run
  on their own clock (so an interrupted run still reports) and are bounded
  at 60 seconds, plus up to 5 seconds for a hook that ignores the stop;
  each runs in its own process group, which the deadline stops and which
  is killed when the hook ends, so nothing left in that group acts after
  its event (a helper that leaves the group, say with `setsid`, is the
  hook's to stop).
- **A hook never stops a reboot.** A failing hook is a warning: quiet
  monitoring is a convenience, and a reboot that waited on it would make
  the monitoring a gate. `--check-only` and `--dry-run` change nothing and
  call none.

## Alternatives Considered

- **One host at a time across the fleet:** simplest, but the slowest group
  member's settle time is paid for every independent host too.
- **Rely on the shutdown to stop runners:** the runner already waits for its
  jobs when stopped, but during a shutdown SSH goes away while jobs still
  run, so the operator cannot see the wait or tell it from a hung boot.
- **Keep the Kubernetes node policy for a later cluster:** about 10,000
  lines with no user, that every change to this command would have to keep
  working; git keeps them (last in 0.38.0).
- **Ignore the old inventory fields:** a host that still needs its node
  gates would then reboot without them.
- **Reboot this machine from another host, such as the operator's
  laptop:** that host would need the operator's credentials and the run's
  state, and would have to be up and reachable; a check on the rebooted
  host itself needs neither.
- **Detect sessions, games and streams in the tool:** ties a public tool to
  one fleet's desktop, game and streaming setup; the guard command keeps
  that in the host configuration, next to the runner guard that already
  detects games.
- **Record the expected generation before the reboot:** the system profile
  already names what the boot should load, so the check compares against
  it and needs no state from the run.
- **Ask at a host's turn, holding the other groups' output while a question
  waits:** keeps the question visible but still stalls the run on the
  operator at an unpredictable moment, which is what the operator wants to
  avoid.
- **Silence monitoring from nixfleet itself:** would tie a public tool to
  one monitoring stack and its credentials, which belong to the operator's
  private configuration.

## Consequences

- One command reboots the fleet after a kernel bump, and the slowest group
  sets the total time instead of the sum of all hosts.
- The inventory gains `interactiveHosts`, `rebootGuardCommand`, `bootCheck`
  and `rebootHookCommand`.
- A fleet that runs a Kubernetes cluster cannot use `nixfleet reboot` for its
  nodes.
- Ready commands also gate reboots, so they must be safe to run before
  a member goes down as well as after it returns.
- Concurrent groups interleave their output, so each line names its host.
- Once confirmed, a run needs no attention; a guard names its busy reasons
  in stable words, since a turn compares them word for word.
- `deploy --all --reboot` is left for a later change.
