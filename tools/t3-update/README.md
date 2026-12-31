# t3-update

Keeps the T3 Code servers of one host on the current package. Host modules can
run it from a timer, the same way on every host.

```sh
t3-update --config t3-update.json run
```

`run` builds the package bundle from the followed branch with the system's own
nixpkgs. If a running server is not on it yet:

1. It waits for a moment without live work. A running turn, a queued message
   or a background task ends the attempt with exit status 75, and the timer
   tries again later. State it cannot read counts as live work.
2. It looks once more, stops the servers together and copies the databases of
   all configured servers, sharing blocks where the file system can. One that is
   off is copied too, because its next start uses the new version, and one that
   is still stopping ends the attempt. New versions change the database in ways an
   older one cannot read, so this copy is the only way back.
3. It switches the Nix profile, starts the servers and waits until each answers
   with the new version, which includes its database changes.
4. If one does not answer in time or keeps crashing, it stops there with exit
   status 1 and leaves the new version in place.
5. It checks the databases it just copied, and only then removes older backups,
   except the one before this. T3 Code keeps running on a damaged database, so
   damage ends the run with exit status 1 while the new version stays. Later runs
   then wait for a person, like after a failed update, and the older backups stay.

A run also fails, without stopping anything, if a server does not answer, if one
is down and there is no other version to try, if one runs a newer version than the
profile, or if servers run and there is no profile yet.

Servers that are off stay off. Going back to an older version needs
`T3CODE_ALLOW_DOWNGRADE=1`, and `T3CODE_ALLOW_ACTIVE_RESTART=1` skips the check
for live work. `switch PATH` does the same with a bundle that is already built,
and `idle [UNIT]` only looks for live work once, for example before a reboot.

A changed unit takes effect at the next update, or when it is restarted by hand.
With another port, restart it by hand: until then the updater asks for the version
at the new one, gets no answer and fails without touching anything.

## After a failed update

It never goes back by itself and never writes to a server's database, because
that would lose what the servers did on the new version, down to a webhook they
took. After a failed update, one that found a damaged database, or one that was
cut off, for example by a power loss, every later run fails without touching anything until a person has decided
and deleted `unfinished` in `backupDir`. That file names the old and the new
bundle, the backup and each server's directory. A backup only has that name once
it is complete, and until then neither the profile nor a
database has changed.

If it cannot make a backup, it only starts the servers again that ran the
profile's version on their configured `baseDir`. One that ran something else, or
was already down, stays off, because starting it could change its database without
a way back.

Later runs skip the version that failed until there is a newer one.

## Configuration

| Key | Meaning |
| --- | --- |
| `user` | `true` for the operator's own systemd units, `false` for system units |
| `flake`, `bundle` | the package flake with its branch, and the attribute to build |
| `profile` | the Nix profile the units start `bin/t3` from |
| `instances` | for each server its `unit`, `baseDir` and local `url` |
| `backupDir` | where the copies and the notes between runs go; on the databases' file system for shared blocks |
| `restartLog` | optional: a line per restart (time, tool, units, change) |
| `settleSeconds` | how long the servers must stay idle, 10 by default |
| `startMinutes` | how long a version may take to start and answer, 30 by default |

It refuses to run inside a server's own unit, for example from an agent's shell.
Once it has stopped the servers it finishes even when told to stop, so give its
unit `KillMode=mixed` and enough `TimeoutStopSec` for that.
