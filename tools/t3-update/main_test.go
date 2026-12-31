package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	oldVersion = "0.1.18-nightly.20261230.7001"
	newVersion = "0.1.19-nightly.20261231.7058"
	unitName   = "t3code.service"
)

// fakeSystemctl keeps a unit's state in files. Starting a server on the new
// version changes its database, as T3 Code's own upgrades do.
const fakeSystemctl = `#!/bin/sh
echo "$*" >> "$FAKE/calls"
[ "$1" = --user ] && shift
case "$1" in
show)
  if [ "$2" = off.service ]; then
    case "$3" in
    --property=ActiveState) cat "$FAKE/off" ;;
    *) echo 0 ;;
    esac
    # Somebody starts it right after this answer. It works a little and ends,
    # now or after the copy.
    echo >> "$FAKE/off-shows"
    if [ "$(wc -l < "$FAKE/off-shows")" = "$(cat "$FAKE/off-start-after")" ]; then
      if [ -e "$FAKE/off-until-copied" ]; then
        echo active > "$FAKE/off"
      else
        sqlite3 "$FAKE/other/userdata/statev2.sqlite" "CREATE TABLE work (x)"
      fi
    fi
    exit
  fi
  case "$3" in
  --property=ActiveState) cat "$FAKE/state" ;;
  --property=NRestarts)
    if [ "$(readlink "$FAKE/profile")" = "$FAKE/new" ]; then cat "$FAKE/restarts"; else echo 0; fi ;;
  --property=MainPID) cat "$FAKE/pid" ;;
  esac ;;
reset-failed) rm -f "$FAKE/limit" ;;
stop) echo inactive > "$FAKE/state" ;;
start)
  # systemd's start limit after a crash loop.
  if [ -e "$FAKE/limit" ]; then echo "start request repeated too quickly" >&2; exit 1; fi
  echo active > "$FAKE/state"
  if [ "$(readlink "$FAKE/profile")" = "$FAKE/new" ]; then
    if [ -e "$FAKE/result" ]; then cat "$FAKE/result" > "$FAKE/state"; fi
    if [ -e "$FAKE/hang" ]; then exec sleep 60; fi
  fi
  if [ -e "$FAKE/refuse" ] && [ "$(readlink "$FAKE/profile")" = "$FAKE/new" ]; then
    echo "Job for other.service failed" >&2; exit 1
  fi
  if [ "$(readlink "$FAKE/profile")" = "$FAKE/new" ]; then
    sqlite3 "$FAKE/base/userdata/statev2.sqlite" "CREATE TABLE IF NOT EXISTS upgraded (x);"
    if [ "$(cat "$FAKE/restarts")" != 0 ]; then touch "$FAKE/limit"; fi
  fi ;;
esac
`

const fakeNixEnv = `#!/bin/sh
echo "nix-env $*" >> "$FAKE/calls"
ln -sfn "$4" "$2"
`

// fakeChange notes a command that changes files, or a flush with the marker's
// state, and then runs the real one.
const fakeChange = `#!/bin/sh
marker=without; [ -e "$FAKE/backups/unfinished" ] && marker=with
echo "%[1]s $marker marker $*" >> "$FAKE/calls"
exec %[2]s "$@"
`

const schema = `
CREATE TABLE orchestration_v2_projection_runs (status TEXT, payload_json TEXT);
CREATE TABLE orchestration_v2_projection_provider_threads (status TEXT, payload_json TEXT);
INSERT INTO orchestration_v2_projection_runs VALUES ('completed', '{}'), ('queued', '{"queueHeld": true}');
INSERT INTO orchestration_v2_projection_provider_threads VALUES ('idle', '{"pendingBackgroundTasks": []}');
`

type fixture struct {
	*host
	root string
	// broken keeps the new version from opening its port.
	broken bool
}

func (f *fixture) onNew() bool {
	target, _ := os.Readlink(f.path("profile"))
	return target == f.path("new")
}

// RoundTrip reaches the servers, or finds the port of a stopped or broken one
// closed.
func (f *fixture) RoundTrip(request *http.Request) (*http.Response, error) {
	state, _ := os.ReadFile(f.path("state"))
	if !strings.HasPrefix(string(state), "activ") || f.broken && f.onNew() {
		return nil, syscall.ECONNREFUSED
	}
	return http.DefaultTransport.RoundTrip(request)
}

func (f *fixture) path(name string) string { return filepath.Join(f.root, name) }

func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) sql(t *testing.T, path, statement string) string {
	t.Helper()
	text, err := exec.Command("sqlite3", path, statement).CombinedOutput()
	if err != nil {
		t.Fatalf("%s: %s", err, text)
	}
	return strings.TrimSpace(string(text))
}

func (f *fixture) database() string { return f.path("base/userdata/statev2.sqlite") }

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{root: root}
	t.Setenv("FAKE", root)
	t.Setenv("PATH", filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
	t.Setenv("T3CODE_ALLOW_DOWNGRADE", "")
	t.Setenv("T3CODE_ALLOW_ACTIVE_RESTART", "")
	write(t, f.path("bin/systemctl"), fakeSystemctl, 0o755)
	write(t, f.path("bin/nix-env"), fakeNixEnv, 0o755)
	for _, name := range []string{"cp", "sync"} {
		real, err := exec.LookPath(name)
		if err != nil {
			t.Fatal(err)
		}
		write(t, f.path("bin/"+name), fmt.Sprintf(fakeChange, name, real), 0o755)
	}
	write(t, f.path("old/bin/t3"), "#!/bin/sh\necho t3 v"+oldVersion+"\n", 0o755)
	write(t, f.path("new/bin/t3"), "#!/bin/sh\necho t3 v"+newVersion+"\n", 0o755)
	write(t, f.path("state"), "active\n", 0o644)
	write(t, f.path("off"), "inactive\n", 0o644)
	write(t, f.path("off-start-after"), "never\n", 0o644)
	write(t, f.path("restarts"), "0\n", 0o644)
	write(t, f.path("pid"), "42\n", 0o644)
	write(t, f.path("calls"), "", 0o644)
	write(t, f.path("proc/42/cmdline"), "t3\x00serve\x00--base-dir\x00"+f.path("base")+"\x00", 0o644)
	write(t, f.path("proc/self/cgroup"), "0::/user.slice/t3-update.service\n", 0o644)
	if err := os.Symlink(f.path("old"), f.path("profile")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(f.path("base/userdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.sql(t, f.database(), schema)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		version := oldVersion
		if target, _ := os.Readlink(f.path("profile")); target == f.path("new") {
			version = newVersion
		}
		fmt.Fprintf(w, `{"serverVersion":%q}`, version)
	}))
	t.Cleanup(server.Close)
	f.host = newHost(Config{
		User: true, Flake: "test", Bundle: "bundle",
		Profile:       f.path("profile"),
		Instances:     []Instance{{Unit: unitName, BaseDir: f.path("base"), URL: server.URL}},
		BackupDir:     f.path("backups"),
		RestartLog:    f.path("log/restarts"),
		SettleSeconds: 1, StartMinutes: 1,
	})
	f.proc = f.path("proc")
	f.client.Transport = f
	f.tick = 0
	f.settle, f.startLimit, f.poll = 20*time.Millisecond, 10*time.Second, 5*time.Millisecond
	return f
}

func (f *fixture) calls(t *testing.T, verb string) int {
	t.Helper()
	text, err := os.ReadFile(f.path("calls"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count("\n"+string(text), "\n--user "+verb+" ")
}

func (f *fixture) expect(t *testing.T, bundle, state string, upgraded bool) {
	t.Helper()
	if target, _ := os.Readlink(f.path("profile")); target != f.path(bundle) {
		t.Errorf("profile is %s, want %s", target, bundle)
	}
	if found, _ := os.ReadFile(f.path("state")); strings.TrimSpace(string(found)) != state {
		t.Errorf("server is %s, want %s", found, state)
	}
	tables := f.sql(t, f.database(), "SELECT count(*) FROM sqlite_master WHERE name = 'upgraded'")
	if (tables == "1") != upgraded {
		t.Errorf("database upgraded: %s, want %v", tables, upgraded)
	}
}

func TestSwitch(t *testing.T) {
	f := newFixture(t)
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
	saved, _ := filepath.Glob(f.path("backups/t3-update-*/" + unitName + "/" + database))
	if len(saved) != 1 {
		t.Fatalf("backups: %v", saved)
	}
	if tables := f.sql(t, saved[0], "SELECT count(*) FROM sqlite_master WHERE name = 'upgraded'"); tables != "0" {
		t.Error("the backup was made after the upgrade")
	}
	log, _ := os.ReadFile(f.path("log/restarts"))
	if fields := strings.Split(strings.TrimSpace(string(log)), "\t"); len(fields) != 4 ||
		fields[1] != "t3-update" || fields[2] != unitName || fields[3] != "T3 "+oldVersion+" -> "+newVersion {
		t.Errorf("restart log: %q", log)
	}
	// Nothing happens once it is current.
	stops := f.calls(t, "stop")
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	if f.calls(t, "stop") != stops {
		t.Error("a current server was restarted")
	}
}

// A new version that does not work stays, with all it did, until a person says
// otherwise. That holds however it fails and whatever it did, because nothing
// here ever writes to a server's database.
func TestFailedVersionStays(t *testing.T) {
	for name, prepare := range map[string]func(*fixture){
		"no answer":          func(f *fixture) { f.broken, f.startLimit = true, 300*time.Millisecond },
		"keeps crashing":     func(f *fixture) { write(t, f.path("restarts"), "3\n", 0o644) },
		"does not start":     func(f *fixture) { write(t, f.path("refuse"), "", 0o644) },
		"unit fails":         func(f *fixture) { write(t, f.path("result"), "failed\n", 0o644) },
		"start does not end": func(f *fixture) { write(t, f.path("hang"), "", 0o644); f.startLimit = 300 * time.Millisecond },
		"start is unfinished": func(f *fixture) {
			write(t, f.path("result"), "activating\n", 0o644)
			f.startLimit = 300 * time.Millisecond
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.useNew(t)
			prepare(f)
			f.command(t, "failed", "run")
			f.sql(t, f.database(), `INSERT INTO orchestration_v2_projection_runs VALUES ('completed', '{}')`)
			// Later runs change nothing and fail.
			stops, starts := f.calls(t, "stop"), f.calls(t, "start")
			f.command(t, "did not finish", "run")
			f.command(t, "old bundle: "+f.path("old"), "switch", f.path("new"))
			if f.calls(t, "stop") != stops || f.calls(t, "start") != starts {
				t.Error("the servers were touched again")
			}
			if !f.onNew() {
				t.Error("went back by itself")
			}
			if turns := f.sql(t, f.database(), "SELECT count(*) FROM orchestration_v2_projection_runs"); turns != "3" {
				t.Errorf("%s turns are left", turns)
			}
			f.copiesOnlyToBackups(t)

			// Once a person went back, in either way, the timer leaves the failed
			// version out.
			if err := os.Remove(f.path("backups/unfinished")); err != nil {
				t.Fatal(err)
			}
			if name == "unit fails" {
				write(t, f.path("pid"), "0\n", 0o644)
				t.Setenv("T3CODE_ALLOW_DOWNGRADE", "1")
				f.command(t, "", "switch", f.path("old"))
				write(t, f.path("pid"), "42\n", 0o644)
			} else if err := f.setProfile(context.Background(), f.path("old")); err != nil {
				t.Fatal(err)
			}
			write(t, f.path("state"), "active\n", 0o644)
			stops = f.calls(t, "stop")
			f.command(t, "", "run")
			if f.onNew() || f.calls(t, "stop") != stops {
				t.Error("tried the failed version again")
			}
		})
	}
}

// Wherever a switch is cut off, a note stays, later runs touch nothing, and the
// databases are only read.
func TestCutOffLeavesANote(t *testing.T) {
	for _, step := range []string{"stop", "cp", "nix-env", "start"} {
		t.Run(step, func(t *testing.T) {
			f := newFixture(t)
			f.dieAt(t, step, func() error { return f.switchTo(context.Background(), f.path("new"), true) })
			before, err := os.ReadFile(f.path("calls"))
			if err != nil {
				t.Fatal(err)
			}
			f.command(t, "did not finish", "switch", f.path("new"))
			after, err := os.ReadFile(f.path("calls"))
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(before) {
				t.Errorf("a later run did something: %s", after[len(before):])
			}
			f.copiesOnlyToBackups(t)
			// The backup has its name before the profile changes, and the version
			// counts as failed before it starts.
			saved, _ := filepath.Glob(f.path("backups/t3-update-*T??????.???"))
			if changed := step == "nix-env" || step == "start"; (len(saved) == 1) != changed || f.failedBefore(f.path("new")) != changed {
				t.Errorf("backups: %v, counts as failed: %v", saved, f.failedBefore(f.path("new")))
			}
		})
	}
}

// copiesOnlyToBackups checks the only command here that writes databases.
func (f *fixture) copiesOnlyToBackups(t *testing.T) {
	t.Helper()
	text, err := os.ReadFile(f.path("calls"))
	if err != nil {
		t.Fatal(err)
	}
	for _, call := range strings.Split(string(text), "\n") {
		if strings.HasPrefix(call, "cp ") && !strings.Contains(call, " --target-directory="+f.path("backups/")) {
			t.Errorf("wrote outside the backups: %s", call)
		}
	}
}

// dieAt runs an update that ends without another action at a command, like a
// power loss.
func (f *fixture) dieAt(t *testing.T, step string, update func() error) {
	t.Helper()
	path := f.path("bin/" + step)
	if step == "stop" || step == "start" {
		path = f.path("bin/systemctl")
	}
	real, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Everything after the step fails too, so nothing can clean up.
	write(t, path, `#!/bin/sh
case "$0 $*" in *"/`+step+`"*|*" `+step+` "*) touch "$FAKE/dead" ;; esac
if [ -e "$FAKE/dead" ]; then exit 1; fi
`+strings.TrimPrefix(string(real), "#!/bin/sh\n"), 0o755)
	others := map[string][]byte{}
	for _, name := range []string{"systemctl", "nix-env", "cp", "sync"} {
		other := f.path("bin/" + name)
		if other == path {
			continue
		}
		text, err := os.ReadFile(other)
		if err != nil {
			t.Fatal(err)
		}
		others[other] = text
		write(t, other, "#!/bin/sh\nif [ -e \"$FAKE/dead\" ]; then exit 1; fi\n"+strings.TrimPrefix(string(text), "#!/bin/sh\n"), 0o755)
	}
	if err := update(); err == nil {
		t.Fatalf("%s was not needed", step)
	}
	if err := os.Remove(f.path("dead")); err != nil {
		t.Fatal(err)
	}
	write(t, path, string(real), 0o755)
	for other, text := range others {
		write(t, other, string(text), 0o755)
	}
}

func TestInterruptionDoesNotLeaveTheServersOff(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.client.Transport = cancelAfter(f, 2, cancel)
	if err := f.switchTo(ctx, f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
}

// A shutdown of the host stops the servers. The update must not hold it up.
func TestStoppedServerEndsTheWait(t *testing.T) {
	f := newFixture(t)
	f.broken = true
	f.client.Transport = roundTripper(func(request *http.Request) (*http.Response, error) {
		if f.onNew() {
			write(t, f.path("state"), "inactive\n", 0o644)
		}
		return f.RoundTrip(request)
	})
	f.command(t, "is inactive", "switch", f.path("new"))
}

// command runs t3-update and expects an error with this text, or none.
func (f *fixture) command(t *testing.T, want string, args ...string) {
	t.Helper()
	err := run(context.Background(), f.host, args)
	if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
		t.Fatalf("%s: %v, want %q", args[0], err, want)
	}
}

// useNew makes "run" build the new version.
func (f *fixture) useNew(t *testing.T) {
	t.Helper()
	f.registry = f.path("registry.json")
	write(t, f.registry, `{"version":2,"flakes":[{"from":{"id":"nixpkgs","type":"indirect"},"to":{"type":"path","path":"/nix/store/x-source"}}]}`, 0o644)
	write(t, f.path("bin/nix"), `#!/bin/sh
if [ "$1" = flake ]; then echo '{"url":"git+https://example.org/p?rev=1"}'; else echo "$*" > "$FAKE/build"; echo "$FAKE/new"; fi
`, 0o755)
}

// Whatever a switch changes is on the disk before its note goes, and the note
// is there before the first change.
func TestMarkerCoversEveryChange(t *testing.T) {
	for name, prepare := range map[string]func(*fixture){
		"works": func(*fixture) {},
		"no profile": func(f *fixture) {
			write(t, f.path("bin/nix-env"), "#!/bin/sh\necho \"nix-env $*\" >> \"$FAKE/calls\"\n[ \"$4\" = \"$FAKE/old\" ]\n", 0o755)
		},
		"no backup": func(f *fixture) { write(t, f.path("bin/cp"), "#!/bin/sh\nexit 1\n", 0o755) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			prepare(f)
			err := f.switchTo(context.Background(), f.path("new"), true)
			if (err == nil) != (name == "works") {
				t.Fatalf("error: %v", err)
			}
			text, err := os.ReadFile(f.path("calls"))
			if err != nil {
				t.Fatal(err)
			}
			marked, flushed, changes := false, true, 0
			for _, call := range strings.Split(string(text), "\n") {
				switch {
				case strings.HasPrefix(call, "sync with marker --file-system "):
					marked, flushed = true, true
					for _, path := range []string{"backups", "base/userdata"} {
						if !strings.Contains(call+" ", " "+f.path(path)+" ") {
							t.Errorf("%s is not flushed: %s", path, call)
						}
					}
				case strings.HasPrefix(call, "sync without marker "):
					if !flushed {
						t.Error("the marker went before the changes were on the disk")
					}
					marked = false
				case strings.HasPrefix(call, "cp "), strings.HasPrefix(call, "nix-env "),
					strings.HasPrefix(call, "--user stop "), strings.HasPrefix(call, "--user start "):
					if !marked {
						t.Errorf("changed without a marker on the disk: %s", call)
					}
					flushed = false
					changes++
				}
			}
			if marked || !flushed || changes < 2 {
				t.Errorf("marker left: %v, flushed: %v, changes: %d", marked, flushed, changes)
			}
			if note, err := f.readUnfinished(); note != "" || err != nil {
				t.Errorf("a note is left: %v %v", note, err)
			}
		})
	}
}

// Success always means that every server that should be up is up, in whatever
// state systemd has the unit and for whatever reason there is nothing to do.
func TestDownServerIsNeverSuccess(t *testing.T) {
	for _, state := range []string{"active", "activating", "reloading", "failed"} {
		for _, pid := range []string{"0", "42"} {
			for name, versions := range map[string][2]string{
				"current":                {"old", "old"},
				"failed before":          {"old", "new"},
				"failed, but still used": {"new", "new"},
			} {
				t.Run(strings.Join([]string{state, pid, name}, " "), func(t *testing.T) {
					f := newFixture(t)
					installed, bundle := versions[0], versions[1]
					if err := os.Remove(f.path("profile")); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(f.path(installed), f.path("profile")); err != nil {
						t.Fatal(err)
					}
					if err := os.MkdirAll(f.config.BackupDir, 0o755); err != nil {
						t.Fatal(err)
					}
					if name != "current" {
						if err := f.setFailed(context.Background(), f.path(bundle), true); err != nil {
							t.Fatal(err)
						}
					}
					write(t, f.path("state"), state+"\n", 0o644)
					write(t, f.path("pid"), pid+"\n", 0o644)
					f.client.Transport = roundTripper(func(*http.Request) (*http.Response, error) { return nil, errors.New("silent") })
					if err := f.switchTo(context.Background(), f.path(bundle), false); err == nil {
						t.Error("no error for a server that is down")
					}
					if f.calls(t, "stop") != 0 {
						t.Error("the server was stopped")
					}
				})
			}
		}
	}
}

func TestNewVersionReplacesACrashedServer(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("state"), "failed\n", 0o644)
	write(t, f.path("pid"), "0\n", 0o644)
	if err := f.switchTo(context.Background(), f.path("new"), false); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
}

func TestFailedProfileChangeIsRetried(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("bin/nix-env"), "#!/bin/sh\n[ -e \"$FAKE/tried\" ] || { touch \"$FAKE/tried\"; exit 1; }\nln -sfn \"$4\" \"$2\"\n", 0o755)
	if err := f.switchTo(context.Background(), f.path("new"), false); err == nil {
		t.Fatal("no error")
	}
	f.expect(t, "old", "active", false)
	if err := f.switchTo(context.Background(), f.path("new"), false); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
}

func TestNoWayBackIsRefused(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(f.path("profile")); err != nil {
		t.Fatal(err)
	}
	if err := f.switchTo(context.Background(), f.path("new"), true); err == nil || !strings.Contains(err.Error(), "no version to go back to") {
		t.Fatalf("error: %v", err)
	}
	if f.calls(t, "stop") != 0 {
		t.Error("the server was stopped")
	}
}

func TestOneSwitchAtATime(t *testing.T) {
	f := newFixture(t)
	lock, err := f.lock()
	if err != nil {
		t.Fatal(err)
	}
	var busy busyError
	if err := f.switchTo(context.Background(), f.path("new"), true); !errors.As(err, &busy) {
		t.Fatalf("error: %v", err)
	}
	lock.Close()
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
}

func TestSilentServerIsReported(t *testing.T) {
	for _, bundle := range []string{"old", "new"} {
		f := newFixture(t)
		f.client.Transport = roundTripper(func(*http.Request) (*http.Response, error) { return nil, errors.New("silent") })
		if err := f.switchTo(context.Background(), f.path(bundle), true); err == nil || !strings.Contains(err.Error(), "silent") {
			t.Fatalf("switch to %s: %v", bundle, err)
		}
		f.expect(t, "old", "active", false)
		if f.calls(t, "stop") != 0 {
			t.Error("the server was stopped")
		}
	}
}

type roundTripper func(*http.Request) (*http.Response, error)

func (r roundTripper) RoundTrip(request *http.Request) (*http.Response, error) { return r(request) }

// cancelAfter cancels the update after a number of requests.
func cancelAfter(next http.RoundTripper, limit int, cancel func()) http.RoundTripper {
	count := 0
	return roundTripper(func(request *http.Request) (*http.Response, error) {
		if count++; count == limit {
			cancel()
		}
		return next.RoundTrip(request)
	})
}

func TestBusyServerIsLeftAlone(t *testing.T) {
	for name, statement := range map[string]string{
		"running turn":    `INSERT INTO orchestration_v2_projection_runs VALUES ('running', '{}')`,
		"queued turn":     `INSERT INTO orchestration_v2_projection_runs VALUES ('queued', '{}')`,
		"active agent":    `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('active', '{}')`,
		"background task": `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('idle', '{"pendingBackgroundTasks": [1]}')`,
		"damaged details": `INSERT INTO orchestration_v2_projection_provider_threads VALUES ('idle', '{"pending')`,
		"unknown layout":  `DROP TABLE orchestration_v2_projection_runs`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.sql(t, f.database(), statement)
			var busy busyError
			if err := f.switchTo(context.Background(), f.path("new"), true); !errors.As(err, &busy) {
				t.Fatalf("error: %v", err)
			}
			f.expect(t, "old", "active", false)
			if f.calls(t, "stop") != 0 {
				t.Error("the server was stopped")
			}
		})
	}
}

// Flushing the disk can take long, and work can arrive meanwhile.
func TestWorkThatArrivesLateIsLeftAlone(t *testing.T) {
	f := newFixture(t)
	real, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.path("bin/sync"), fmt.Sprintf(`#!/bin/sh
[ -e "$FAKE/late" ] || %s "$FAKE/base/userdata/statev2.sqlite" "INSERT INTO orchestration_v2_projection_runs VALUES ('running', '{}')"
touch "$FAKE/late"
`, real), 0o755)
	var busy busyError
	if err := f.switchTo(context.Background(), f.path("new"), true); !errors.As(err, &busy) {
		t.Fatalf("error: %v", err)
	}
	f.expect(t, "old", "active", false)
	if f.calls(t, "stop") != 0 {
		t.Error("the server was stopped")
	}
	if note, err := f.readUnfinished(); note != "" || err != nil {
		t.Errorf("a note is left: %v %v", note, err)
	}
}

// A note that may be left ends every later run, so this is no "try later".
func TestNoteThatStaysIsNotBusy(t *testing.T) {
	f := newFixture(t)
	f.addOff(t)
	write(t, f.path("off"), "deactivating\n", 0o644)
	flush, err := os.ReadFile(f.path("bin/sync"))
	if err != nil {
		t.Fatal(err)
	}
	// The third flush is the first one after the note is complete.
	write(t, f.path("bin/sync"), strings.Replace(string(flush), "exec",
		`echo >> "$FAKE/flushes"; [ "$(wc -l < "$FAKE/flushes")" -ge 3 ] && exit 1`+"\nexec", 1), 0o755)
	var busy busyError
	if err := f.switchTo(context.Background(), f.path("new"), true); err == nil || errors.As(err, &busy) {
		t.Fatalf("error: %v", err)
	}
	if note, _ := f.readUnfinished(); note == "" {
		t.Error("the test left no note")
	}
}

func TestBypassedIdleCheck(t *testing.T) {
	f := newFixture(t)
	f.sql(t, f.database(), `INSERT INTO orchestration_v2_projection_runs VALUES ('running', '{}')`)
	t.Setenv("T3CODE_ALLOW_ACTIVE_RESTART", "1")
	if err := f.idle(context.Background(), nil); err != nil {
		t.Errorf("idle: %v", err)
	}
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
}

func TestRefusesToRunInsideAServer(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("proc/self/cgroup"), "0::/user.slice/app.slice/"+f.config.Instances[0].Unit+"\n", 0o644)
	if err := f.switchTo(context.Background(), f.path("new"), true); err == nil || !strings.Contains(err.Error(), "runs inside") {
		t.Fatalf("got %v", err)
	}
	f.expect(t, "old", "active", false)
	if f.calls(t, "stop") != 0 {
		t.Fatal("a server was stopped")
	}
}

func TestIdleUsesTheRunningBaseDirectory(t *testing.T) {
	f := newFixture(t)
	f.sql(t, f.database(), `INSERT INTO orchestration_v2_projection_runs VALUES ('running', '{}')`)
	f.config.Instances[0].BaseDir = f.path("elsewhere")
	var busy busyError
	if err := f.idle(context.Background(), []string{unitName}); !errors.As(err, &busy) {
		t.Errorf("busy server: %v", err)
	}
	if err := f.idle(context.Background(), []string{"other.service"}); !errors.As(err, &busy) {
		t.Errorf("unknown server: %v", err)
	}
	// It does not wait for the settle time.
	f.settle = time.Hour
	f.config.Instances[0].BaseDir = f.path("base")
	f.sql(t, f.database(), `DELETE FROM orchestration_v2_projection_runs WHERE status = 'running'`)
	if err := f.idle(context.Background(), []string{unitName}); err != nil {
		t.Errorf("idle server: %v", err)
	}
	write(t, f.path("pid"), "43\n", 0o644)
	if err := f.idle(context.Background(), []string{unitName}); !errors.As(err, &busy) {
		t.Errorf("unreadable process: %v", err)
	}
	write(t, f.path("state"), "inactive\n", 0o644)
	if err := f.idle(context.Background(), []string{unitName}); err != nil {
		t.Errorf("stopped server: %v", err)
	}
}

func TestOlderVersionNeedsPermission(t *testing.T) {
	f := newFixture(t)
	if err := os.Remove(f.path("profile")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.path("new"), f.path("profile")); err != nil {
		t.Fatal(err)
	}
	if err := f.switchTo(context.Background(), f.path("old"), true); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("error: %v", err)
	}
	f.expect(t, "new", "active", false)
	t.Setenv("T3CODE_ALLOW_DOWNGRADE", "1")
	if err := f.switchTo(context.Background(), f.path("old"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "old", "active", false)
}

func TestOlderVersionThanTheRunningServerNeedsPermission(t *testing.T) {
	f := newFixture(t)
	f.client.Transport = roundTripper(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"serverVersion":"` + newVersion + `"}`))}, nil
	})
	// The profile went back to the old version, but the server still runs the new one.
	if err := f.switchTo(context.Background(), f.path("old"), true); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("error: %v", err)
	}
	// Neither may a newer version replace it, since going back would not work.
	write(t, f.path("next/bin/t3"), "#!/bin/sh\necho t3 v0.1.20-nightly.20270101.7100\n", 0o755)
	if err := f.switchTo(context.Background(), f.path("next"), true); err == nil || !strings.Contains(err.Error(), "refusing") {
		t.Fatalf("error: %v", err)
	}
}

func TestServerWithoutAVersionIsLeftAlone(t *testing.T) {
	for _, answer := range []string{`{}`, `{"serverVersion":null}`, `{"serverVersion":""}`, `{"serverVersion":"next"}`, `[]`} {
		f := newFixture(t)
		f.client.Transport = roundTripper(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(answer))}, nil
		})
		f.command(t, unitName, "switch", f.path("new"))
		if f.calls(t, "stop") != 0 {
			t.Errorf("%s: the server was stopped", answer)
		}
	}
}

func TestStoppedServerStaysStopped(t *testing.T) {
	f := newFixture(t)
	// There is no server to wait for.
	f.settle, f.startLimit = 100*time.Millisecond, 50*time.Millisecond
	write(t, f.path("state"), "inactive\n", 0o644)
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "inactive", false)
	if f.calls(t, "start") != 0 {
		t.Error("something was started")
	}
	f.savedOnce(t, unitName)
}

// The next start of a server that is off changes its database as well.
func TestStoppedServerIsSavedWithTheOthers(t *testing.T) {
	f := newFixture(t)
	off := f.addOff(t)
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
	f.savedOnce(t, unitName)
	f.savedOnce(t, off.Unit)
	calls, _ := os.ReadFile(f.path("calls"))
	for _, call := range strings.Split(string(calls), "\n") {
		if strings.Contains(call, off.Unit) && !strings.HasPrefix(call, "--user show ") && !strings.HasPrefix(call, "cp ") {
			t.Errorf("the server that is off was touched: %s", call)
		}
	}
}

// Whenever a server that was off runs before the last look at it, the update
// either has its work in the backup or does not happen.
func TestStartAtAnyMomentIsSavedOrRefused(t *testing.T) {
	updated, refused := 0, 0
	for _, untilCopied := range []bool{false, true} {
		for moment := 1; ; moment++ {
			f := newFixture(t)
			off := f.addOff(t)
			write(t, f.path("off-start-after"), fmt.Sprintln(moment), 0o644)
			if untilCopied {
				write(t, f.path("off-until-copied"), "", 0o644)
				write(t, f.path("bin/cp"), strings.Replace(f.read(t, "bin/cp"), "exec ", "", 1)+untilCopy, 0o755)
			}
			err := f.switchTo(context.Background(), f.path("new"), true)
			if moment >= strings.Count(f.read(t, "off-shows"), "\n") {
				break
			}
			if err != nil {
				refused++
				f.expect(t, "old", "active", false)
				f.nothingLeft(t)
				continue
			}
			updated++
			saved, _ := filepath.Glob(f.path("backups/t3-update-*/" + off.Unit + "/" + database))
			if len(saved) != 1 || f.sql(t, saved[0], "SELECT count(*) FROM sqlite_master WHERE name = 'work'") != "1" {
				t.Errorf("started after look %d (until copied: %v): its work is not in the backup", moment, untilCopied)
			}
		}
	}
	if updated == 0 || refused == 0 {
		t.Errorf("updated %d times and refused %d times, want both", updated, refused)
	}
}

// untilCopy goes after a cp. It makes a server that was started work and end
// once its database is copied. systemd then answers as if it never ran.
const untilCopy = `
case "$*" in *"$FAKE/other/"*)
  if [ "$(cat "$FAKE/off")" = active ]; then
    echo inactive > "$FAKE/off"
    sqlite3 "$FAKE/other/userdata/statev2.sqlite" "CREATE TABLE work (x)"
  fi ;;
esac
`

func (f *fixture) read(t *testing.T, name string) string {
	t.Helper()
	text, err := os.ReadFile(f.path(name))
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// On a file system with coarse times, a write right after the first reading
// looks like none. The copy has to begin late enough to include it.
func TestCopyWaitsForTheFileTimes(t *testing.T) {
	f := newFixture(t)
	f.tick = 300 * time.Millisecond
	write(t, f.path("bin/cp"), strings.Replace(f.read(t, "bin/cp"), "exec",
		`touch -r "$FAKE/state" "$FAKE/stopped"; touch "$FAKE/copying"`+"\nexec", 1), 0o755)
	if err := f.switchTo(context.Background(), f.path("new"), true); err != nil {
		t.Fatal(err)
	}
	stopped, err := os.Stat(f.path("stopped"))
	if err != nil {
		t.Fatal(err)
	}
	copying, err := os.Stat(f.path("copying"))
	if err != nil {
		t.Fatal(err)
	}
	if waited := copying.ModTime().Sub(stopped.ModTime()); waited < f.tick {
		t.Errorf("the copy began %v after the stop", waited)
	}
}

// addOff configures a second server, whose unit is off.
func (f *fixture) addOff(t *testing.T) Instance {
	t.Helper()
	off := Instance{Unit: "off.service", BaseDir: f.path("other"), URL: "http://127.0.0.1:1"}
	f.config.Instances = append(f.config.Instances, off)
	if err := os.MkdirAll(off.userdata(), 0o755); err != nil {
		t.Fatal(err)
	}
	f.sql(t, filepath.Join(off.userdata(), database), schema)
	return off
}

// nothingLeft expects no backup and no note.
func (f *fixture) nothingLeft(t *testing.T) {
	t.Helper()
	if saved, _ := filepath.Glob(f.path("backups/t3-update-*")); len(saved) != 0 {
		t.Errorf("backups left: %v", saved)
	}
	if note, err := f.readUnfinished(); note != "" || err != nil {
		t.Errorf("a note is left: %v %v", note, err)
	}
}

// A server that is not off, or not any more, can write to its database during
// the copy.
func TestServerThatIsNotOffIsNotCopied(t *testing.T) {
	t.Run("still stopping", func(t *testing.T) {
		f := newFixture(t)
		f.addOff(t)
		write(t, f.path("off"), "deactivating\n", 0o644)
		var busy busyError
		if err := f.switchTo(context.Background(), f.path("new"), true); !errors.As(err, &busy) {
			t.Fatalf("error: %v", err)
		}
		f.expect(t, "old", "active", false)
		if f.calls(t, "stop") != 0 {
			t.Error("the other server was stopped")
		}
		f.nothingLeft(t)
	})
	for name, state := range map[string]string{
		"started during the copy": "active",
		"ended during the copy":   "inactive",
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.addOff(t)
			copy, err := os.ReadFile(f.path("bin/cp"))
			if err != nil {
				t.Fatal(err)
			}
			write(t, f.path("bin/cp"), strings.Replace(string(copy), "exec",
				"echo "+state+" > \"$FAKE/off\"\ntouch \"$FAKE/other/userdata/statev2.sqlite\"\nexec", 1), 0o755)
			var busy busyError
			if err := f.switchTo(context.Background(), f.path("new"), true); err == nil || errors.As(err, &busy) {
				t.Fatalf("error: %v", err)
			}
			f.expect(t, "old", "active", false)
			f.nothingLeft(t)
		})
	}
}

// Older backups only go once a newer one is checked, so no failed update can
// take the last good one away.
func TestFailedUpdatesKeepOlderBackups(t *testing.T) {
	for name, prepare := range map[string]func(*fixture){
		"no copy":        func(f *fixture) { write(t, f.path("bin/cp"), "#!/bin/sh\nexit 1\n", 0o755) },
		"no profile":     func(f *fixture) { write(t, f.path("bin/nix-env"), "#!/bin/sh\nexit 1\n", 0o755) },
		"damaged":        func(f *fixture) { f.damage(t) },
		"works":          func(*fixture) {},
		"does not start": func(f *fixture) { write(t, f.path("refuse"), "", 0o644) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			older := []string{f.path("backups/t3-update-20260101T000000"), f.path("backups/t3-update-20260102T000000"), f.path("backups/t3-update-20260103T000000")}
			for _, directory := range older {
				if err := os.MkdirAll(directory, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			prepare(f)
			err := f.switchTo(context.Background(), f.path("new"), true)
			if (err == nil) != (name == "works") {
				t.Fatalf("error: %v", err)
			}
			for index, directory := range older {
				_, err := os.Stat(directory)
				if kept := err == nil; kept != (name != "works" || index == 2) {
					t.Errorf("%s kept: %v", directory, kept)
				}
			}
		})
	}
}

// An update that changed nothing leaves no copy behind to fill the disk.
func TestUnusedBackupIsRemoved(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("state"), "inactive\n", 0o644)
	if err := os.MkdirAll(f.path("backups/failed.new"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.command(t, "failed.new", "switch", f.path("new"))
	f.expect(t, "old", "inactive", false)
	f.nothingLeft(t)
}

// Without an earlier profile there is nothing to set again, but the command
// can still have installed the new one before it failed.
func TestBackupStaysWithAChangedProfile(t *testing.T) {
	f := newFixture(t)
	write(t, f.path("state"), "inactive\n", 0o644)
	if err := os.Remove(f.path("profile")); err != nil {
		t.Fatal(err)
	}
	write(t, f.path("bin/nix-env"), fakeNixEnv+"exit 1\n", 0o755)
	f.command(t, "the profile now holds", "switch", f.path("new"))
	f.savedOnce(t, unitName)
	if note, _ := f.readUnfinished(); note == "" {
		t.Error("no note is left")
	}
}

func (f *fixture) savedOnce(t *testing.T, unit string) {
	t.Helper()
	saved, _ := filepath.Glob(f.path("backups/t3-update-*/" + unit + "/" + database))
	if len(saved) != 1 {
		t.Fatalf("backups of %s: %v", unit, saved)
	}
	if runs := f.sql(t, saved[0], "SELECT count(*) FROM orchestration_v2_projection_runs"); runs != "2" {
		t.Errorf("the backup of %s holds %s runs", unit, runs)
	}
}

func (f *fixture) damage(t *testing.T) {
	t.Helper()
	f.sql(t, f.database(), `CREATE TABLE extra (x); CREATE INDEX i ON extra (x); INSERT INTO extra VALUES (1), (2);`)
	// Point the index at another table's page.
	command := exec.Command("sqlite3", "-cmd", ".dbconfig defensive off", f.database(),
		`PRAGMA writable_schema = ON; UPDATE sqlite_master SET rootpage = 2 WHERE name = 'i';`)
	if text, err := command.CombinedOutput(); err != nil {
		t.Fatalf("%s: %s", err, text)
	}
}

func TestDamagedDatabaseIsReported(t *testing.T) {
	f := newFixture(t)
	f.damage(t)
	err := f.switchTo(context.Background(), f.path("new"), true)
	if err == nil || !strings.Contains(err.Error(), "database of "+unitName) {
		t.Fatalf("error: %v", err)
	}
	if target, _ := os.Readlink(f.path("profile")); target != f.path("new") {
		t.Error("a damaged database must not undo the update")
	}
	// The older backup is safe until a person has looked.
	note, _ := f.readUnfinished()
	if !strings.Contains(note, "backup: ") || !strings.Contains(note, "is damaged") {
		t.Errorf("note: %q", note)
	}
	f.useNew(t)
	f.command(t, "did not finish", "run")
}

// A copy that is not complete never passes for a backup and takes nothing from
// an earlier one, also when both would have the same name.
func TestIncompleteBackup(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	taken := f.path("backups/t3-update-20260101T000000")
	write(t, taken+"/kept", "", 0o644)
	if err := f.backup(ctx, taken, f.config.Instances); err == nil || !strings.Contains(err.Error(), "rename") {
		t.Errorf("name that is taken: %v", err)
	}
	// Cut off while copying, before anything could clean up.
	write(t, f.path("backups/t3-update-20260102T000000.partial/"+unitName+"/"+database), "half", 0o644)
	if err := f.prune(context.Background(), "none"); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(f.path("backups/t3-update-*"))
	if _, err := os.Stat(taken + "/kept"); err != nil || len(left) != 1 {
		t.Errorf("left: %v %v", left, err)
	}
	// Nor does one that is being removed.
	flush, err := os.ReadFile(f.path("bin/sync"))
	if err != nil {
		t.Fatal(err)
	}
	write(t, f.path("bin/sync"), "#!/bin/sh\nexit 1\n", 0o755)
	if err := f.removeBackup(ctx, taken); err == nil {
		t.Error("no error")
	}
	if _, err := os.Stat(taken + ".partial/kept"); err != nil {
		t.Errorf("removed before its name was gone from the disk: %v", err)
	}
	if err := os.Rename(taken+".partial", taken); err != nil {
		t.Fatal(err)
	}
	write(t, f.path("bin/sync"), string(flush), 0o755)
	write(t, f.path("bin/cp"), "#!/bin/sh\nexit 1\n", 0o755)
	f.command(t, "backup", "switch", f.path("new"))
	if after, _ := filepath.Glob(f.path("backups/t3-update-*")); len(after) != 1 || after[0] != taken {
		t.Errorf("left after a failed copy: %v", after)
	}
	f.expect(t, "old", "active", false)
}

// Without a backup, a server is only started again on the version and database
// it ran on. A rejected version stays rejected.
func TestNoStartOnAnUnknownDatabaseWithoutABackup(t *testing.T) {
	for _, step := range []string{"stop", "cp", "nix-env"} {
		for name, prepare := range map[string]func(*fixture){
			"other version": func(f *fixture) {
				f.client.Transport = roundTripper(func(*http.Request) (*http.Response, error) {
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"serverVersion":"` + oldVersion + `"}`))}, nil
				})
			},
			"down": func(f *fixture) {
				write(t, f.path("state"), "failed\n", 0o644)
				write(t, f.path("pid"), "0\n", 0o644)
			},
			"other directory": func(f *fixture) {
				write(t, f.path("proc/42/cmdline"), "t3\x00serve\x00--base-dir\x00"+f.path("before")+"\x00", 0o644)
				if err := os.MkdirAll(f.path("before/userdata"), 0o755); err != nil {
					t.Fatal(err)
				}
				f.sql(t, f.path("before/userdata/statev2.sqlite"), schema)
			},
			"unknown directory": func(f *fixture) {
				t.Setenv("T3CODE_ALLOW_ACTIVE_RESTART", "1")
				write(t, f.path("proc/42/cmdline"), "t3\x00serve\x00", 0o644)
			},
		} {
			t.Run(step+" "+name, func(t *testing.T) {
				f := newFixture(t)
				ctx := context.Background()
				if err := f.setProfile(ctx, f.path("new")); err != nil {
					t.Fatal(err)
				}
				write(t, f.path("next/bin/t3"), "#!/bin/sh\necho t3 v0.1.20-nightly.20270101.7100\n", 0o755)
				if err := errors.Join(os.MkdirAll(f.config.BackupDir, 0o700), f.setFailed(ctx, f.path("next"), true)); err != nil {
					t.Fatal(err)
				}
				t.Setenv("T3CODE_ALLOW_DOWNGRADE", "1")
				prepare(f)
				for _, command := range []string{"cp", "systemctl", "nix-env"} {
					real, err := os.ReadFile(f.path("bin/" + command))
					if err != nil {
						t.Fatal(err)
					}
					write(t, f.path("bin/"+command), `#!/bin/sh
case "`+step+` $0 $*" in "cp "*/bin/cp*|"stop "*" stop "*|"nix-env "*/bin/nix-env*/next) exit 1 ;; esac
`+strings.TrimPrefix(string(real), "#!/bin/sh\n"), 0o755)
				}
				f.command(t, "not every server was started again", "switch", f.path("next"))
				if f.calls(t, "start") != 0 {
					t.Error("a server was started")
				}
				if !f.failedBefore(f.path("next")) {
					t.Error("the rejected version is no longer rejected")
				}
				f.command(t, "did not finish", "switch", f.path("next"))
				note, err := f.readUnfinished()
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]string{
					"other version":     " ran " + oldVersion,
					"down":              " ran an unknown version",
					"other directory":   " ran " + newVersion + " in " + f.path("before"),
					"unknown directory": " ran " + newVersion + " in an unknown directory",
				}[name]
				if !strings.HasSuffix(note, want) {
					t.Errorf("note: %s", note)
				}
			})
		}
	}
}

// A copy that cannot be read is not a checked one.
func TestUnreadableCopyIsNotChecked(t *testing.T) {
	f := newFixture(t)
	if err := os.MkdirAll(f.path("saved/"+unitName), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := verify(context.Background(), f.path("saved"), f.config.Instances); err != nil {
		t.Errorf("server without a database: %v", err)
	}
	// A file in place of the directory gives another error than "not there".
	if err := os.Remove(f.path("saved/" + unitName)); err != nil {
		t.Fatal(err)
	}
	write(t, f.path("saved/"+unitName), "", 0o644)
	if err := verify(context.Background(), f.path("saved"), f.config.Instances); err == nil {
		t.Error("no error")
	}
}

func TestPruneKeepsTheNewestBackups(t *testing.T) {
	f := newFixture(t)
	for _, name := range []string{"t3-update-20260101T000000", "t3-update-20260102T000000", "t3-update-20260103T000000", "20250101T000000"} {
		if err := os.MkdirAll(f.path("backups/"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// The clock went back since the others were made.
	if err := f.prune(context.Background(), f.path("backups/t3-update-20260101T000000")); err != nil {
		t.Fatal(err)
	}
	left, _ := filepath.Glob(f.path("backups/*"))
	if len(left) != 3 || filepath.Base(left[1]) != "t3-update-20260101T000000" || filepath.Base(left[2]) != "t3-update-20260103T000000" {
		t.Errorf("left: %v", left)
	}
}

func TestBuildUsesTheSystemNixpkgs(t *testing.T) {
	f := newFixture(t)
	f.useNew(t)
	if err := run(context.Background(), f.host, []string{"run"}); err != nil {
		t.Fatal(err)
	}
	f.expect(t, "new", "active", true)
	found, _ := os.ReadFile(f.path("build"))
	want := "build --no-link --print-out-paths git+https://example.org/p?rev=1#bundle " +
		"--override-input nixpkgs path:/nix/store/x-source --override-input nixpkgs-unstable path:/nix/store/x-source\n"
	if string(found) != want {
		t.Errorf("build: %s", found)
	}
	write(t, f.registry, `{"flakes":[]}`, 0o644)
	if err := run(context.Background(), f.host, []string{"run"}); err == nil {
		t.Error("built without the system's nixpkgs")
	}
}

func TestVersionOrder(t *testing.T) {
	ordered := []string{"0.1.9", "0.1.11-nightly.20261118.4864", "0.1.19-nightly.20261230.9999",
		"0.1.19-nightly.20261231.7058", "0.1.19-nightly.20261231.10000", "0.1.19", "0.2.0-nightly.20270101.1"}
	for index := range ordered[1:] {
		older, err := isOlder(ordered[index], ordered[index+1])
		if err != nil || !older {
			t.Errorf("%s is not older than %s: %v", ordered[index], ordered[index+1], err)
		}
		if newer, _ := isOlder(ordered[index+1], ordered[index]); newer {
			t.Errorf("%s is older than %s", ordered[index+1], ordered[index])
		}
	}
	if _, err := parseVersion("latest"); err == nil {
		t.Error("accepted a version without numbers")
	}
}

func TestConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	valid := `{"flake":"git+https://example.org/p?ref=promoted","bundle":"b","profile":"/p","backupDir":"/b",
		"instances":[{"unit":"t3code.service","baseDir":"/t3","url":"http://127.0.0.1:3773"}]}`
	write(t, path, valid, 0o644)
	config, err := loadConfig(path)
	if err != nil || config.SettleSeconds != 10 || config.StartMinutes != 30 {
		t.Fatalf("%+v: %v", config, err)
	}
	for from, to := range map[string]string{
		"?ref=promoted": "#fragment", `"/p"`: `"p"`, "t3code.service": "t3code", `"bundle"`: `"bundel"`, "http://": "ftp://",
	} {
		write(t, path, strings.Replace(valid, from, to, 1), 0o644)
		if _, err := loadConfig(path); err == nil {
			t.Errorf("accepted %s", to)
		}
	}
}
