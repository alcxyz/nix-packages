# deck

A user service beside T3 Code with two jobs, each of which works without the
other:

- It reads the T3 threads of its host, summarises them and
  [reports them to another service](#reports-to-another-service), which shows
  them: which ones wait on you, which have stalled, which are ready to settle,
  and which settled threads may not be done. See
  [ADR-0012](../../docs/adr/0012-deck-t3-thread-dashboard.md) and
  [ADR-0020](../../docs/adr/0020-deck-reports-threads.md).
- It [relays credential approvals](#credential-approvals) between the browser and
  [credential-approval](../credential-approval/README.md). See
  [ADR-0018](../../docs/adr/0018-passkey-credential-approvals.md). These are the
  only pages it serves.

Up to 0.16 deck also showed the threads and a backlog itself and served page
collections. That is gone, and the configuration refuses the keys for it.

## Threads

deck holds no queries against T3's database. It runs five adapter commands,
which the consumer installs, and parses their JSON:

| Command | Used for |
| --- | --- |
| `t3-thread-inventory --days N --db PATH` | the threads of the last N days |
| `t3-thread-status --db PATH ID...` | each thread's verdict, Settle line and idle time |
| `t3-thread-messages --db PATH --head N --tail N --max-chars N ID` | a thread's message revision, and its first and latest messages for a summary |
| `t3-thread-overview-group REPORT.json STATUS.json` | the overview's sections and counts |
| `t3-thread-overview-ack ID@SETTLED_AT` | accepting a settled thread as done |

A sixth, `t3-thread-settle --db PATH ID`, is optional.

Every 60 seconds deck refreshes each instance's facts. When a command fails or is
slow it keeps the last good facts and the time they were read, and logs the error.

Each thread that needs one gets a summary, cached in
`$XDG_STATE_HOME/deck/threads/summaries.json` against the thread's message
revision, bucket and settle time. A thread is summarised again only when one
of those changes, it has been quiet for `quietMinutes` (0 for no wait; it
need not wait once settled) and its last attempt, failed or not, is at least
`summaryIntervalMinutes` old (default 360, so at most four attempts a day for a
thread that keeps changing; settled threads wait too), by one model call through
`summaryRole` (default `light`) from `$XDG_CONFIG_HOME/llm/config.toml` (the format
devlog reads; only CLI transports are used), trying its backups in turn on failure.
A failed command or model call is retried after 15 minutes, doubling up to six hours;
invalid model output waits for the thread to change.
A worker runs `refreshConcurrency` calls at a time within `callsPerHour`.
Settled threads the facts call done or left for you, and accepted ones, need
no summary.

Summaries run only on a client that can run with no tools at all, which is
Claude Code; Codex entries of the role are skipped (logged at start), since
`codex exec` cannot turn off all of its tools, and so are `api` entries.
If the role has no usable entry, summaries are off, with a line in the log, and the
facts still work. Codex and API
transports remain deferred per [#617](https://git.alc.xyz/alcxyz/nix-packages/issues/617).
The call is

```sh
claude -p --model M --effort E --safe-mode --restricted --tools "" \
  --strict-mcp-config --disable-slash-commands --no-session-persistence \
  --permission-mode dontAsk --output-format json
```

in an empty directory, with only `PATH`, `HOME`, `CLAUDE_CONFIG_DIR`,
`TMPDIR` and `LANG` from deck's environment. Every command and model call
runs in its own process group, killed as a whole at its deadline.

Since a call saves no session, deck appends what each one spent to
`$XDG_STATE_HOME/deck/model-usage.jsonl`, one JSON line of the time, `summary`,
the model and its token counts, with no prompt or answer. Only a
call that reaches a result reports its usage, so one killed at its deadline or
crashing partway isn't counted, and the file can undercount.

## Configuration

`deck serve -config PATH` (default `$XDG_CONFIG_HOME/deck/config.toml`):

```toml
listen = "127.0.0.1:3775"            # default
publicOrigin = "https://deck.example.com"

[auth]
issuer = "https://id.example.com"
clientID = "deck"
groups = ["admins"]           # the older group = "admins" still works

[consent]                # optional; see Credential approvals
spoolDir = "/run/user/1000/credential-consent"

[report]                 # optional; see Reports to another service
url = "https://collect.example.com/v1/report"
tokenFile = "/run/secrets/deck-report"
instances = ["main"]     # required: only these instances' threads are sent
validMinutes = 15        # default

[threads]
windowDays = 3           # default
quietMinutes = 10        # default; 0 for no quiet period
summaryIntervalMinutes = 360 # default; least time between attempts at a changed thread
refreshConcurrency = 2   # default
callsPerHour = 60        # default
summaryRole = "light"    # default

[commands]               # each defaults to its name on PATH
inventory = "t3-thread-inventory"
status = "t3-thread-status"
messages = "t3-thread-messages"
group = "t3-thread-overview-group"
ack = "t3-thread-overview-ack"
# settle = "t3-thread-settle"  # optional, no default; see Reports to another service

[[threads.instance]]     # needs [report]
name = "main"                                   # [a-z0-9-]
label = "Main"                                  # optional
db = "/home/user/.t3/userdata/statev2.sqlite"
webURL = "https://t3.example.com"
# environmentID = "..."   # optional; overrides the inventory's environmentId
```

At least one of `[consent]` and `[report]` is needed. Thread links are
`{webURL}/{environmentId}/{threadId}`.

## Reports to another service

deck sends what it knows of the threads to another service every 30 seconds, and
does the two things that service may ask
for in return ([ADR-0020](../../docs/adr/0020-deck-reports-threads.md)).
Without the section it reads no threads and sends nothing.

- `instances` names the instances to send and has no default, so the threads of
  an instance added later stay on the host until it is named here. Each needs an
  `https` `webURL`.
- `url` is an `https` address. `http` works only for a loopback host.
- `tokenFile` holds one bearer token. deck reads it for every report, never logs
  it and follows no redirect.

A report is a `PUT` with everything deck knows, and replaces the one before it:

```json
{
  "version": 1,
  "madeAt": "2026-10-20T12:00:00Z",
  "validMinutes": 15,
  "items": [
    {
      "id": "thread-main:thread-a1",
      "cause": "since-2026-10-20T09:00:00Z",
      "from": "Thread",
      "title": "Roll out the widget service",
      "why": "You pick a rollout window",
      "needs": true,
      "since": "2026-10-20T09:00:00Z",
      "action": "Answer",
      "thread": "main:thread-a1"
    }
  ],
  "threads": [
    {
      "id": "main:thread-a1",
      "state": "waiting",
      "title": "Roll out the widget service",
      "area": "widgets",
      "since": "2026-10-20T09:00:00Z",
      "ask": "You pick a rollout window",
      "facts": [["Progress", "60 %"], ["Pull request", "#7, open"]],
      "link": "https://t3.example.com/environment/thread-a1"
    }
  ]
}
```

- `madeAt` is when the oldest facts in the report were read. When the facts stop
  refreshing it stands still, so the receiver sees a report that grows old and
  passes `validMinutes`. Another report from the same facts is a microsecond later
  than the one before, so that no two have the same time and the receiver can tell
  which is newer. deck sends nothing until every listed instance has facts.
- `state` is `waiting`, `stalled`, `running`, `settle` (ready to be settled) or
  `settled` (settled, but maybe not done). Settled threads that are done are left
  out. A group deck does not know stops the reports, with a line in the log.
- A thread carries its title, project, link and times, its open PRs, and the
  short texts about it: those of its summary, its `Settle:` line, what it
  left for you and what it waits for. Messages are never sent. Long texts are cut.
- `items` has one entry for each waiting thread that is not snoozed, and one each
  for all stalled, all finished and all maybe not done threads. `cause` changes
  when a thread stops again, or one joins the others, and not when one leaves.
  After a restart of deck the cause of the last three may change once.
- At most 500 threads and 200 items are sent, those that wait on you first. The
  log says how many threads were left out.

The receiver answers 204, or 200 with what the owner asks for:

```json
{"asks": [{"id": "K3", "do": "settle", "thread": "main:thread-c3", "mark": "9c1f"}]}
```

- `do` is `settle` for a thread in the state `settle`, or `accept`, as done, for
  one in the state `settled`. deck does nothing else.
- `mark` is the one the thread had in the report. deck reads the threads again
  first and does nothing when the mark or the state is another one by now, such as
  after a new run, message or settlement.
- `accept` runs the `ack` command. `settle` runs `commands.settle` as
  `t3-thread-settle --db PATH ID`. That command returns once T3's database shows
  the thread as settled, and fails for a thread that is working, with a first
  line on stderr that says why. Without `commands.settle` the finished threads
  carry no `mark`, so nobody can ask.
- deck then reports again at once. When it could not do something, that report
  says so once: `"refused": [{"ask": "K3", "why": "It failed: the thread is working"}]`.

## Credential approvals

With `[consent]`, deck relays credential approvals to a person: `/consent/`, where
`/` leads too, lists the requests waiting in `spoolDir`, `/consent/ID` shows one and
asks for a passkey, and `/consent/enroll` creates that passkey. deck only passes files
between the browser and [credential-approval](../credential-approval/README.md),
which verifies the signature; deck holds no key. The pages load their script and style
from `/static/`, so a proxy that sends only some paths to deck needs `/`, `/consent/`
and `/static/`.

Serve deck over HTTPS at its `publicOrigin`, since passkeys need a secure context and
are bound to a host name. A passkey made at `deck.example.com` also works at
`approve.deck.example.com`, while one made at the longer name works only there.

## Authentication

Every route except `/healthz` needs `Authorization: Bearer <ID token>`, as an
oauth2-proxy sends it with `pass_authorization_header = true`. deck checks
the token itself against the issuer's discovery document and keys: issuer,
audience (`clientID`), expiry, and the `groups` claim. It answers 401 without
a valid token and 403 without a configured group. At least one group must be
configured. POST requests also need an `Origin` header equal to `publicOrigin`.

## Development

```sh
go test ./...
nix build .#deck
```

To look at the approval pages, turn the token check off, which deck allows only on a
loopback address:

```sh
tmp=$(mktemp -d) && mkdir "$tmp/spool"
cat > "$tmp/deck.toml" <<END
publicOrigin = "http://127.0.0.1:3775"
[consent]
spoolDir = "$tmp/spool"
END
XDG_STATE_HOME=$tmp/state go run . serve -config "$tmp/deck.toml" -dev-no-auth
# open http://127.0.0.1:3775/
```

To run the thread part, add a `[[threads.instance]]`, a `[report]` section that
names it with a receiver on this host, and point `[commands]` at the fake ones in
`testdata/bin`. Give it its own
`XDG_CONFIG_HOME` too, so that it does not call the role's real models. On macOS Go
reads the config from `~/Library/Application Support` whatever `XDG_CONFIG_HOME`
says, so run it there with a `HOME` that has no `llm/config.toml`.
