# ADR-0012: deck reads and summarises T3's threads

**Status:** Accepted
**Date:** 2026-10-20, updated 2026-10-24 (summary interval, per #642), 2026-11-04 (final message length), 2026-12-27 (reports to another service, per [ADR-0020](0020-deck-reports-threads.md)), 2026-12-28 (deck shows no threads itself any more)
**History:** [replaced text](archive/0012-deck-t3-thread-dashboard-history.md)
**Applies to:** `tools/deck/`

## Context

The user runs many T3 Code threads at once and needs to see which wait on
them, which have stalled, which are ready to settle, and which settled
threads may not really be done. Until October 2026 an agent skill built that
overview on request, which cost minutes and several agent runs per look and
read threads again that had not changed. The facts are cheap; only the
summaries are expensive.

deck first showed the threads on a page of its own. Since December 2026 another
service shows them beside everything else that needs the user, from the reports
deck sends (ADR-0020), and deck's page, its backlog view and its page
collections were removed.

The consumer configuration has commands that own every query against T3's
database (`t3-thread-inventory`, `t3-thread-status`, `t3-thread-messages`) and
the overview's grouping rules (`t3-thread-overview-group`). Tracked in
nix-packages #595.

## Decision

`deck` is a Go program in `tools/deck`, run as a user service on the host that
runs T3. It keeps the threads' facts and summaries current and reports them,
and it relays credential approvals
([ADR-0018](0018-passkey-credential-approvals.md)), the only pages it serves.
Either part works without the other.

- **The adapter commands are deck's only view of T3.** deck runs the five
  commands, and an optional one that settles a thread (ADR-0020), with paths
  from its configuration, and parses their JSON; it has no SQL of its own, so a
  T3 schema change is fixed in the consumer's commands and their contract
  tests. Arguments are passed as separate argv entries, never through a shell,
  and IDs are checked against the commands' own patterns first. Each command
  runs in its own process group under a deadline, and the whole group is killed
  when it expires, so a child that keeps the output open cannot hold deck.
- **Facts are refreshed on a timer and kept in memory.** Every 60 seconds deck
  runs inventory, status and the grouping per configured instance, and
  publishes the three together only when all succeeded. A failed or slow
  command keeps the last good facts with the time they were read. Refreshes and
  the regroups that follow new summaries are serialised per instance, so an
  older grouping never replaces a newer one. Checking threads for new messages
  runs beside the facts loop, so a slow messages command delays summaries,
  never facts.
- **Summaries are cached per thread and made incrementally.** Each summary
  records what it was made from: the thread's message revision, its bucket and
  its settle time. A thread gets a new one only when one of those changes (so a
  thread that settles without new messages gets a settled summary with a
  verdict), it has been quiet for a while (or is settled), its last attempt,
  failed or not, is at least the summary interval old (six hours by default, so
  at most four attempts a day at a thread that keeps changing; retries of an
  unchanged thread follow the backoff below), and its facts do not already
  settle it (settled and done, or accepted). A worker makes one model call per
  thread through a shared role (`summaryRole`, `light` by default) of the LLM
  configuration devlog uses (ADR-0002), over the CLI transport, trying the
  role's backups in turn, under a concurrency cap and an hourly call budget. A
  queued thread that turns active again waits for the quiet period before its
  call. A failed command or model call is retried after 15 minutes, doubling up
  to six hours; invalid output is not retried until the thread changes. A
  cached verdict made for another settlement than the thread's current one is
  withheld from the grouping, so it cannot mark a reopened thread done. Model
  output is validated strictly against the summary schema; invalid output keeps
  the previous summary. A report never waits for a model.
- **The model sees thread text as data.** The prompt carries deck's own facts,
  then everything written in the thread (its title, Settle line, waiting-on
  notes and messages) as JSON between markers, says that text is untrusted, and
  asks for one JSON object. A summary runs only on a client that can run with no
  tools at all: Claude Code with `--tools ""`, in safe and restricted mode,
  without MCP servers, hooks or a saved session, in an empty directory.
  `codex exec` keeps tools (its patch and image tools among them) even with its
  shell features off, and a read-only sandbox still lets it read files, so Codex
  entries of the role are skipped for summaries, with a log line saying so; so
  are API-only entries, since deck has no API client. The client gets a minimal
  environment (`PATH`, `HOME`, its own configuration directory, `TMPDIR`,
  `LANG`), never the service's.
- **deck checks the proxy's token itself.** Every route but the health check
  needs the OIDC ID token the proxy forwards: issuer, audience, expiry and a
  required group are verified against the issuer's published keys, so the proxy
  is not the only check. POST requests, the only requests to deck that change
  anything, also need an `Origin` equal to the configured public origin. A
  development flag turns the token check off, and only on a loopback listen
  address. What the answer to a report asks for does not come in as a request
  (ADR-0020).

## Alternatives Considered

- **Keep the in-thread frames** (the overview skill). Rejected: every look costs
  minutes and several agent runs, and summaries are recomputed for unchanged
  threads.
- **Show the threads here and on the other service.** Rejected: two pages for the
  same threads have to be kept alike, and the other one has more of what the user
  needs beside them.
- **Build the overview into a T3 fork.** Rejected: T3 is packaged from upstream
  builds, and carrying a UI feature in a fork means rebasing it on every release.
  The overview's rules also live in the consumer's commands, which a fork would
  have to duplicate.
- **Give deck its own SQL against T3's database.** Rejected: two places would have
  to follow T3's schema, and the commands already carry the schema checks and
  contract tests.
- **Trust the proxy alone.** Rejected: anything that reaches the listen address, or
  a proxy misconfiguration, could read and answer approval requests. Verifying the
  forwarded token is cheap.

## Consequences

- Looking at the threads costs no agent run; model calls happen only for threads
  with new activity, within a budget the configuration sets.
- deck depends on the adapter commands' JSON contracts. A change there needs a
  matching change here; the tests use fixtures and fake commands in `testdata/`
  that follow the contracts.
- Summaries can lag behind a busy thread by the quiet period, and longer when the
  budget is used up.
- The summary interval was added after a day of service logs: a thread that wakes
  on a schedule every 15 minutes outlasted the quiet period each time and took
  about 80 of 124 calls. With the interval a changed or newly settled thread can
  keep an outdated summary, or show no verdict, for up to six hours. Since the
  dashboard went, nothing can ask for a summary sooner; the thread itself is one
  link away.
- A role with no Claude CLI entry leaves summaries off, with a line in the log, and
  the facts still work. Summaries for such a role would need an API transport or a
  Codex app server restricted to no tools, neither of which deck has. In a blind
  comparison on 2026-11-04, Opus at medium effort was the best on verdicts and level
  on summaries, so a Codex transport is not worth building unless Opus use starts to
  show against the Claude limits.
- The prompt keeps the first three messages to 1,500 characters and later ones to
  500, but the thread's final message and the agent's final message to 4,000, since
  those hold the outcome and what is asked of the owner. In 60 recent threads, 54
  final agent messages were longer than 500 characters and 2 longer than 4,000.
- The `light` default does not suit summaries that the owner acts on: in that
  comparison Haiku at high effort scored 1.21 of 2 against Opus's 1.59. A host sets
  `summaryRole` to `standard` for that, at about 20 times the list price.
- The OIDC issuer must be reachable from the host for discovery and key refresh;
  while it is not, requests fail with 503 rather than falling back to no check.
- Its Go dependencies are fetched by a pinned `vendorHash`, not committed to
  `vendor/` as devlog's are: the OIDC and JOSE modules are about 470 kB of
  third-party code that would dominate every review diff. A dependency change
  therefore needs a new hash.
