**History of** [ADR-0012](../0012-deck-t3-thread-dashboard.md): text replaced on 2026-12-27.

# ADR-0012: deck, a live T3 thread dashboard

## Text replaced on 2026-12-27

Two passages of the decision, before deck could report its threads to another
service and do what comes back
([ADR-0020](../0020-deck-reports-threads.md)):

- **The adapter commands are deck's only view of T3.** deck runs the five
  commands, with paths from its configuration, and parses their JSON; it has
  no SQL of its own, so a T3 schema change is fixed in the consumer's
  commands and their contract tests.

- **deck checks the proxy's token itself.** [...] POST requests, the only ones
  that change anything, also need an `Origin` equal to the configured public
  origin. A development flag turns the token check off, and only on a loopback
  listen address.
