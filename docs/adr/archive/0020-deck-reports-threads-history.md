**History of** [ADR-0020](../0020-deck-reports-threads.md): text replaced on 2026-12-28.

# ADR-0020: deck reports its threads to another service and takes two requests back

## Text replaced on 2026-12-28

The whole record, from when deck also served a thread dashboard and pages

**Status:** Accepted
**Date:** 2026-12-27
**Applies to:** `tools/deck/`

### Context

deck reads T3's threads on the host that runs T3 and shows them there
([ADR-0012](../0012-deck-t3-thread-dashboard.md)). An operator may want one page
for everything that needs them, with threads beside items from other hosts, on
a host that stays up. That page cannot read T3's state database, and the host
that runs T3 should not have to accept connections from it.

ADR-0012 rejected a cluster-hosted dashboard fed by snapshots, because its data
is only as new as the last push and because acknowledging a thread needs a path
back to the host. deck now runs beside T3 anyway and keeps current facts in
memory, so a push costs one request, and the answer to it can be the path back.

### Decision

With an optional `[report]` section, deck's dashboard mode sends its threads to
one configured address. Without the section nothing is sent.

- **deck only calls out.** It sends the full state every 30 seconds with a
  bearer token from a file. The receiver answers with what the owner asked for,
  so it needs no access to the host.
- **The operator lists the instances to send.** The list is required and has no
  default. An instance can hold work that must stay on the host, so adding one
  to deck must not send it anywhere.
- **Short texts only.** A report has titles, projects, links, times, open PRs,
  and the summary, `Settle:` and waiting texts the page shows, each cut to a
  limit. Messages are never sent.
- **A report is as old as its facts.** It carries the time its oldest facts
  were read, not the time it was sent, and how long it counts. When a command
  keeps failing or the host is off, the receiver sees the report expire.
  Another report from the same facts is a microsecond later, so the receiver can
  tell which of two is newer.
- **Two requests are possible: settle, and accept as done.** Both only change
  how T3 or the overview files a thread, and the owner can undo both. deck runs
  the existing acknowledge command for one and a new optional
  `commands.settle` for the other, so it still holds no T3 access of its own.
- **deck checks each request against the thread as it is now.** Each thread that
  can be asked for carries a mark that changes when it runs again, gets a message
  or settles again. deck reads the facts again before it acts, and does nothing
  when the mark or state differs from what the owner saw. T3 itself has the last
  word on settling a thread that is working.
- **Failures are reported once and never repeated by deck.** A request that
  failed or took too long goes back as refused, with the first line the command
  wrote. A request deck did not get to, because the facts could not be read, the
  time was used up or deck stopped, is done when the receiver repeats it.

### Alternatives Considered

- **Let the receiver call deck on the host.** Rejected: it opens a path into the
  host that runs the agents, and fails whenever that host is asleep, where a
  report simply expires.
- **A separate collector program beside deck.** Rejected: it would need the same
  commands, grouping and summaries, and either run every model call twice or read
  deck's cache.
- **Send every configured instance unless told otherwise.** Rejected: a mistake
  would publish threads, while forgetting an instance only leaves them out.
- **Use T3's `updatedAt` as the mark.** Rejected: it also moves when T3 syncs a
  PR, which would drop a request for a reason the owner cannot see.

### Consequences

- Whoever holds the receiver can settle threads and accept them as done on the
  listed instances, and nothing more. Requests reach deck only over the
  connection it opened, so the receiver's TLS certificate and its own sign-in
  protect them.
- Thread titles and summaries leave the host for the receiver's store. What it
  keeps, and who may read it, is the receiver's to guard.
- A request takes up to 30 seconds to arrive, plus the time the commands need.
- The receiver's limits (500 threads, 200 items, text lengths) are repeated in
  deck. A change there needs a matching change here, as with the commands' JSON
  contracts.
- A new group in the group command's output stops the reports until deck knows
  it, which the receiver shows as a report that expired.
