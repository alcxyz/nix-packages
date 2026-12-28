package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"nix-deploy/internal/runcmd"
)

// nixfleet reboot against a fake fleet: host state served over a fake ssh,
// and fake ready commands. Nothing reaches a real host.

const rebootInventory = `{
  "schemaVersion": 1, "operatorHost": "op", "homeManagerUser": "user", "homeOutputPrefix": "user-",
  "knownHosts": ["op", "server-a", "server-b", "server-c", "server-d", "dns-a", "dns-b", "host-a", "host-b", "mac"],
  "homeManagerHosts": [],
  "remoteHosts": ["server-a", "server-b", "server-c", "server-d", "dns-a", "dns-b", "host-a", "host-b", "mac"],
  "deployAllHosts": ["op", "server-a", "server-b", "server-c", "server-d", "dns-a", "dns-b", "host-a", "host-b", "mac"],
  "aliases": {"alias-a": "host-a"},
  "sshHosts": {},
  "systemSshUsers": {"host-b": "admin"},
  "systemRemoteSudoHosts": ["host-b"],
  "systemActivationModes": {},
  "serialGroups": [
    {"hosts": ["server-a", "server-b", "server-c"], "readyCommand": "ready {host}", "readyTimeoutSeconds": 25},
    {"hosts": ["dns-a", "dns-b"], "readyCommand": "ready {host}", "readyTimeoutSeconds": 25}
  ]
}`

// fakeHost is one host's state as the fake serves it.
type fakeHost struct {
	// os is the kernel name; empty for Linux.
	os          string
	unreachable bool
	// verdict is the reboot verdict, yes, no or unknown; after replaces it
	// once the host rebooted.
	verdict string
	after   string
	boots   int
	// down counts the boot ID probes that still fail after a reboot.
	down int
	// runners maps runner units to their state; runnerReport, when set, is
	// the host's nixfleet-runner-status output in their place.
	runners        map[string]string
	runnerReport   string
	stoppedRunners []string
	// runnersStayDown keeps the runner units inactive after a reboot, and
	// neverReturns the host down.
	runnersStayDown bool
	neverReturns    bool

	notReady    bool
	stopFails   bool
	rebootFails bool
	// noSystem serves a Linux host without NixOS system links, and
	// rebootLost drops the reboot command before it arrives, and
	// rebootKeepsBoot drops SSH once after it but keeps the old boot.
	noSystem        bool
	rebootLost      bool
	rebootKeepsBoot bool
	// guards are the guard's answers in turn, the last one repeating;
	// guardFails makes it exit 1. bootChecks are the boot check results
	// read after a reboot in turn, the last one repeating; "" is a host
	// without the check.
	guards     []string
	guardFails bool
	bootChecks []string
}

type rebootFake struct {
	t     *testing.T
	self  string
	lock  sync.Mutex
	hosts map[string]*fakeHost
	// events records every change and ready check, commands every remote
	// command that changes a host.
	events   []string
	commands []string
	// busy is the member of each serial group between its first change and
	// its ready gate after the reboot; overlaps records any other member
	// changing meanwhile.
	busy     map[string]string
	overlaps []string
	// stopCancels interrupts the run while runner units stop, and
	// rebootCancels as the reboot command is sent.
	stopCancels   bool
	rebootCancels bool
	// rebootTerminates interrupts it as a shutdown's SIGTERM would, and
	// rebootQueuedCancels after this machine's command queued the reboot.
	rebootTerminates     bool
	rebootQueuedCancels  bool
	rebootInFlightCancel bool
	rebootNotStarted     bool
	cancel               context.CancelFunc

	// sudos records the local sudo calls; sudoFails fails them.
	sudos     []string
	sudoFails bool
	// hooks records the reboot hook's calls, each its environment joined
	// by spaces; hookFails fails them.
	hooks     []string
	hookFails bool
	// hookCancels interrupts the run when the hook is told this event.
	hookCancels string

	inv          *inventory
	out          lockedBuffer
	errOut       lockedBuffer
	terminal     bool
	confirmation string
}

func newRebootFake(t *testing.T) *rebootFake {
	t.Helper()
	inv, err := parseInventory([]byte(rebootInventory))
	if err != nil {
		t.Fatal(err)
	}
	f := &rebootFake{t: t, self: "op", inv: inv, hosts: map[string]*fakeHost{}, busy: map[string]string{}}
	for _, host := range inv.KnownHosts {
		f.hosts[host] = &fakeHost{verdict: "yes", after: "no"}
	}
	f.hosts["mac"].os = "Darwin"
	f.hosts["host-a"].runners = map[string]string{"forgejo-actions-runner.service": "active", "gitea-runner-spare.service": "inactive"}
	return f
}

// endpointHost is the host of user@host.
func endpointHost(endpoint string) string {
	_, host, _ := strings.Cut(endpoint, "@")
	return host
}

// statusRun answers nixfleet status's reads.
func (f *rebootFake) statusRun(timeout time.Duration, argv ...string) (string, string, int) {
	f.lock.Lock()
	defer f.lock.Unlock()
	switch {
	case f.inv.RebootGuardCommand != "" && (argv[len(argv)-1] == f.inv.RebootGuardCommand ||
		argv[len(argv)-1] == "sudo -n sh -c "+shellQuote(f.inv.RebootGuardCommand)):
		if argv[0] == "ssh" && strings.HasPrefix(argv[len(argv)-1], "sudo -n ") != f.inv.usesRemoteSudo(endpointHost(argv[len(argv)-2])) {
			f.t.Errorf("guard with or without sudo: %v", argv)
		}
		host := f.self
		if argv[0] == "ssh" {
			host = endpointHost(argv[len(argv)-2])
		}
		h := f.hosts[host]
		f.events = append(f.events, "guard "+host)
		answer := ""
		if len(h.guards) > 0 {
			answer = h.guards[0]
			if len(h.guards) > 1 {
				h.guards = h.guards[1:]
			}
		}
		if h.guardFails {
			return answer, "guard: cannot read the sessions\n", 1
		}
		return answer, "", 0
	case (argv[0] == "ssh" || argv[0] == "sh") && strings.Contains(argv[len(argv)-1], runnerScript):
		host := f.self
		if argv[0] == "ssh" {
			host = endpointHost(argv[len(argv)-2])
		}
		h := f.hosts[host]
		if h == nil {
			return "", "unexpected host\n", 97
		}
		if h.unreachable {
			return "", "ssh: connect to host port 22: No route to host\n", 255
		}
		if h.os != "" {
			return "os=" + h.os + "\n", "", 0
		}
		if h.noSystem {
			return "os=Linux\nbooted=-\ncurrent=-\nprofile=-\n", "", 0
		}
		var output string
		switch h.verdict {
		case "yes":
			output = systems("/nix/store/bbb-nixos-system-new", "k2", "i1")
		case "no":
			output = systems("/nix/store/aaa-nixos-system-booted", "k1", "i1")
		default:
			output = systems("/nix/store/aaa-nixos-system-booted", "k1", "-")
		}
		for _, unit := range sortedUnits(h.runners) {
			output += fmt.Sprintf("runner=%s loaded %s running runner\n", unit, h.runners[unit])
		}
		return output + h.runnerReport, "", 0
	}
	f.t.Errorf("unexpected status command: %v", argv)
	return "", "unexpected command\n", 97
}

func sortedUnits(runners map[string]string) []string {
	var units []string
	for unit := range runners {
		units = append(units, unit)
	}
	slices.Sort(units)
	return units
}

// begin marks host as changing; the lock is held.
func (f *rebootFake) begin(host string) {
	g := f.inv.group(host)
	if g == nil {
		return
	}
	if other, ok := f.busy[g.Hosts[0]]; ok && other != host {
		f.overlaps = append(f.overlaps, other+" and "+host)
	}
	f.busy[g.Hosts[0]] = host
}

// command answers the host commands and ready checks of a fleet reboot.
func (f *rebootFake) command(c runcmd.Command) runcmd.Result {
	f.lock.Lock()
	defer f.lock.Unlock()
	argv := c.Argv
	switch argv[0] {
	case "bash":
		host := strings.TrimPrefix(argv[2], "ready ")
		f.events = append(f.events, "ready "+host)
		if f.hosts[host].notReady {
			return runcmd.Result{Stderr: host + " is not ready\n", Status: 1}
		}
		if g := f.inv.group(host); g != nil && f.busy[g.Hosts[0]] == host {
			delete(f.busy, g.Hosts[0])
		}
		return runcmd.Result{Stdout: host + " is ready\n"}
	case "ssh", "sh":
	default:
		f.t.Errorf("unexpected command: %v", argv)
		return runcmd.Result{Status: 97}
	}
	host := f.self
	if argv[0] == "ssh" {
		if !slices.Contains(argv, "BatchMode=yes") {
			f.t.Errorf("ssh without BatchMode: %v", argv)
		}
		host = endpointHost(argv[len(argv)-2])
	}
	h := f.hosts[host]
	remote := argv[len(argv)-1]
	if remote != "cat /proc/sys/kernel/random/boot_id" && !strings.Contains(remote, "nixfleet-boot-check") {
		where := argv[len(argv)-2]
		if argv[0] == "sh" {
			where = "local"
		}
		f.commands = append(f.commands, where+" "+remote)
	}
	switch {
	case strings.Contains(remote, "reboot refused: outstanding runner stop record"):
		return runcmd.Result{}
	case strings.Contains(remote, "/run/nixfleet-boot-check/result"):
		f.events = append(f.events, "boot check "+host)
		answer := "status=ok"
		if len(h.bootChecks) > 0 {
			answer = h.bootChecks[0]
			if len(h.bootChecks) > 1 {
				h.bootChecks = h.bootChecks[1:]
			}
		}
		var lines []string
		for _, line := range strings.Split(answer, ";") {
			if line != "" {
				lines = append(lines, "bootcheck."+line+"\n")
			}
		}
		return runcmd.Result{Stdout: strings.Join(lines, "")}
	case remote == "cat /proc/sys/kernel/random/boot_id":
		if h.unreachable {
			return runcmd.Result{Status: 255}
		}
		if h.down > 0 {
			h.down--
			return runcmd.Result{Status: 255}
		}
		return runcmd.Result{Stdout: fmt.Sprintf("boot-%d\n", h.boots)}
	case strings.Contains(remote, "systemctl stop"):
		f.events = append(f.events, "stop "+host)
		f.begin(host)
		if f.stopCancels {
			f.cancel()
		}
		if h.stopFails {
			return runcmd.Result{Status: 1}
		}
		h.stoppedRunners = nil
		for unit, state := range h.runners {
			if strings.Contains(remote, unit) && state == "active" {
				h.stoppedRunners = append(h.stoppedRunners, unit)
				h.runners[unit] = "inactive"
			}
		}
		return runcmd.Result{}
	case strings.Contains(remote, "systemctl start"):
		f.events = append(f.events, "start "+host)
		for _, unit := range h.stoppedRunners {
			h.runners[unit] = "active"
		}
		h.stoppedRunners = nil
		return runcmd.Result{}
	case strings.Contains(remote, "systemctl reboot"):
		if f.rebootNotStarted {
			f.cancel()
			return runcmd.Result{Status: runcmd.StatusNotStarted}
		}
		f.events = append(f.events, "reboot "+host)
		f.begin(host)
		if h.rebootFails {
			return runcmd.Result{Stderr: "Failed to reboot\n", Status: 1}
		}
		if f.rebootCancels || f.rebootTerminates {
			f.cancel()
			if argv[0] == "sh" {
				// This machine: the signal ended the reboot command.
				return runcmd.Result{Status: 130}
			}
		}
		if h.rebootLost {
			return runcmd.Result{Status: 255}
		}
		if h.rebootKeepsBoot {
			h.down = 1
			return runcmd.Result{Status: 255}
		}
		f.boot(h)
		if f.rebootInFlightCancel {
			f.cancel()
			return runcmd.Result{Status: 130}
		}
		if argv[0] == "sh" {
			// This machine: systemctl returns before the shutdown.
			if f.rebootQueuedCancels {
				f.cancel()
				return runcmd.Result{Status: 130}
			}
			return runcmd.Result{}
		}
		h.down = 1
		if h.neverReturns {
			h.down = 1 << 30
		}
		return runcmd.Result{Status: 255}
	}
	f.t.Errorf("unexpected remote command: %v", argv)
	return runcmd.Result{Status: 97}
}

// boot reboots a fake host; the lock is held.
func (f *rebootFake) boot(h *fakeHost) {
	h.boots++
	h.verdict = h.after
	for unit := range h.runners {
		if !h.runnersStayDown {
			h.runners[unit] = "active"
		}
	}
}

// fleet prepares a run with the arguments of nixfleet reboot.
func (f *rebootFake) fleet(args ...string) (*fleetReboot, []string) {
	f.t.Helper()
	opts, err := parseRebootArgs(args)
	if err != nil {
		f.t.Fatal(err)
	}
	status := &statusCheck{inv: f.inv, self: f.self, connectTimeout: "5", run: f.statusRun}
	r := newFleetReboot(f.inv, f.self, opts, status)
	r.out = &f.out
	r.errOut = &f.errOut
	r.in = strings.NewReader(f.confirmation)
	r.terminal = f.terminal
	r.sleep = func(ctx context.Context, d time.Duration) error { return ctx.Err() }
	r.fake = f.command
	r.hook = func(ctx context.Context, command string, env []string) error {
		f.lock.Lock()
		defer f.lock.Unlock()
		f.hooks = append(f.hooks, command+": "+strings.Join(env, " "))
		if f.hookCancels != "" && strings.Contains(strings.Join(env, " "), f.hookCancels) {
			f.cancel()
		}
		if f.hookFails {
			return errors.New("exit status 1: no route to the chat")
		}
		return ctx.Err()
	}
	r.sudo = func(ctx context.Context, args ...string) error {
		f.lock.Lock()
		defer f.lock.Unlock()
		f.sudos = append(f.sudos, strings.Join(args, " "))
		if f.sudoFails {
			return errors.New("exit status 1")
		}
		return nil
	}
	hosts, err := selectHosts(f.inv, f.self, statusOptions{all: opts.all, hosts: opts.hosts})
	if err != nil {
		f.t.Fatal(err)
	}
	return r, hosts
}

func (f *rebootFake) run(args ...string) int {
	f.t.Helper()
	r, hosts := f.fleet(args...)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cancel = cancel
	return r.run(ctx, hosts)
}

// summary reads the outcome of each host from the summary table, and the
// notes below it.
func (f *rebootFake) summary() (map[string]string, map[string]string) {
	f.t.Helper()
	lines := strings.Split(f.out.String(), "\n")
	start := slices.Index(lines, fmt.Sprintf("%-12s %-12s %-12s %s", "host", "group", "outcome", "duration"))
	if start < 0 {
		f.t.Fatalf("no summary in:\n%s", f.out.String())
	}
	outcomes, notes := map[string]string{}, map[string]string{}
	for _, line := range lines[start+1:] {
		if line == "" {
			continue
		}
		if host, note, ok := strings.Cut(line, ": "); ok {
			notes[host] = note
			continue
		}
		outcomes[strings.TrimSpace(line[:12])] = strings.TrimSpace(line[26:39])
	}
	return outcomes, notes
}

func (f *rebootFake) expectOutcomes(want map[string]string) {
	f.t.Helper()
	got, notes := f.summary()
	for host, outcome := range want {
		if got[host] != outcome {
			f.t.Errorf("%s: got %q (%s), want %q", host, got[host], notes[host], outcome)
		}
	}
}

func (f *rebootFake) expectNote(host, text string) {
	f.t.Helper()
	if _, notes := f.summary(); !strings.Contains(notes[host], text) {
		f.t.Errorf("%s: note %q does not contain %q", host, notes[host], text)
	}
}

// changes are the recorded events that change a host.
func (f *rebootFake) changes() []string {
	var changes []string
	for _, event := range f.events {
		if !strings.HasPrefix(event, "ready ") && !strings.HasPrefix(event, "check ") &&
			!strings.HasPrefix(event, "guard ") && !strings.HasPrefix(event, "boot check ") {
			changes = append(changes, event)
		}
	}
	return changes
}

func TestRebootArguments(t *testing.T) {
	t.Setenv("NIX_DEPLOY_CONFIG", "/env.json")
	opts, err := parseRebootArgs([]string{"host-a", "--check-only", "--ssh-timeout", "60", "--needed", "--config=/x.json", "alias-a", "--yes"})
	if err != nil || opts.configFile != "/x.json" || !slices.Equal(opts.hosts, []string{"host-a", "alias-a"}) || !opts.needed || !opts.yes {
		t.Fatalf("got %+v, %v", opts, err)
	}
	if !opts.checkOnly || opts.sshTimeoutSeconds != 60 {
		t.Errorf("options: %+v", opts)
	}
	if opts, err := parseRebootArgs([]string{"host-a"}); err != nil || opts.checkOnly || opts.sshTimeoutSeconds != 900 {
		t.Errorf("defaults: %+v, %v", opts, err)
	}
	cases := []struct {
		args []string
		want string
	}{
		{nil, "no host given"},
		{[]string{"--dry-run"}, "no host given"},
		{[]string{"--all", "host-a"}, "cannot be combined"},
		{[]string{"--bogus", "host-a"}, "unknown option: --bogus"},
		{[]string{"--skip-drain", "host-a"}, "unknown option: --skip-drain"},
		{[]string{"host-a", "--ssh-timeout"}, "--ssh-timeout requires a value"},
		{[]string{"--ssh-timeout", "soon", "host-a"}, "--ssh-timeout must be a whole number of seconds"},
		{[]string{"--ssh-timeout", "-1", "host-a"}, "--ssh-timeout must be a whole number of seconds"},
		{[]string{"--config"}, "--config requires a file"},
	}
	for _, c := range cases {
		if _, err := parseRebootArgs(c.args); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%v: got %v, want %q", c.args, err, c.want)
		}
	}
	if _, err := parseRebootArgs([]string{"host-a", "--help"}); err != errRebootHelp {
		t.Errorf("help: %v", err)
	}
}

func memberNames(g *rebootGroup) []string {
	var names []string
	for _, t := range g.members {
		names = append(names, t.host)
	}
	return names
}

func TestRebootPlanGroupsAndOrder(t *testing.T) {
	f := newRebootFake(t)
	r, hosts := f.fleet("--all")
	p := r.plan(hosts)
	var names []string
	for _, g := range p.groups {
		names = append(names, g.name)
	}
	if !slices.Equal(names, []string{"serial-1", "server-d", "serial-2", "host-a", "host-b", "mac"}) {
		t.Errorf("groups: %v", names)
	}
	if got := memberNames(p.groups[0]); !slices.Equal(got, []string{"server-a", "server-b", "server-c"}) {
		t.Errorf("serial-1 order: %v", got)
	}
	if got := memberNames(p.groups[2]); !slices.Equal(got, []string{"dns-a", "dns-b"}) {
		t.Errorf("serial-2 order: %v", got)
	}
	if len(p.notSelected) != 1 || p.notSelected[0].host != "op" || !strings.Contains(p.notSelected[0].skip, "operator host") {
		t.Errorf("not selected: %+v", p.notSelected)
	}
	if hosts, groups := p.size(); hosts != 8 || groups != 5 {
		t.Errorf("size: %d hosts in %d groups", hosts, groups)
	}
}

// A serial group's members keep the group's order, whatever order they are
// named in.
func TestRebootPlanNamedHosts(t *testing.T) {
	f := newRebootFake(t)
	r, hosts := f.fleet("dns-b", "alias-a", "dns-a")
	p := r.plan(hosts)
	if len(p.groups) != 2 || !slices.Equal(memberNames(p.groups[0]), []string{"dns-a", "dns-b"}) || !slices.Equal(memberNames(p.groups[1]), []string{"host-a"}) {
		t.Errorf("groups: %+v", p.groups)
	}
	if got := p.groups[1].members[0].policies(p.groups[1]); got != "plain host, runners forgejo-actions-runner.service" {
		t.Errorf("policies: %q", got)
	}
	if got := p.groups[0].members[0].policies(p.groups[0]); got != "plain host, ready gate" {
		t.Errorf("policies: %q", got)
	}
}

func TestRebootPlanDecisions(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["host-a"].verdict = "no"
	f.hosts["host-b"].verdict = "unknown"
	f.hosts["server-b"].verdict = "no"
	r, hosts := f.fleet("--all", "--needed")
	p := r.plan(hosts)
	decisions := map[string]*rebootTarget{}
	for _, g := range p.groups {
		for _, target := range g.members {
			decisions[target.host] = target
		}
	}
	for host, skip := range map[string]string{
		"host-a":   "no reboot needed: the current and next-boot systems use the booted kernel",
		"server-b": "no reboot needed",
		"mac":      "Darwin host, not NixOS",
		// An unknown verdict reboots.
		"host-b":   "",
		"server-c": "",
	} {
		target := decisions[host]
		if target.fail != "" || skip == "" && target.skip != "" || !strings.HasPrefix(target.skip, skip) {
			t.Errorf("%s: skip %q, fail %q; want skip %q", host, target.skip, target.fail, skip)
		}
	}
	// Without --needed, a clear "no" reboots too.
	r, hosts = f.fleet("host-a")
	if target := r.plan(hosts).groups[0].members[0]; target.skip != "" || target.fail != "" {
		t.Errorf("host-a without --needed: %+v", target)
	}
}

// A host whose runner report cannot be read may run runners a reboot would
// cut off, so it is not rebooted; one whose report reads is drained as usual.
func TestRebootNeedsReadableRunners(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["host-a"].runners = nil
	f.hosts["host-a"].runnerReport = "runners.version\t1\nrunners.exit\t1\n"
	f.hosts["host-b"].runners = nil
	f.hosts["host-b"].runnerReport = runnerReport([]string{primaryOK, fastHeld, policyOK}, "")
	f.run("host-a", "host-b", "--yes")
	f.expectOutcomes(map[string]string{"host-a": "failed", "host-b": "rebooted"})
	f.expectNote("host-a", "its runner units cannot be read: nixfleet-runner-status exited with status 1")
	// Only host-b's running runner is stopped; the held one is left alone.
	if got := f.changes(); !slices.Equal(got, []string{"stop host-b", "reboot host-b"}) {
		t.Errorf("changes: %v", got)
	}
	if !slices.ContainsFunc(f.commands, func(c string) bool {
		return strings.Contains(c, "systemctl stop -- $units") && strings.Contains(c, "forgejo-actions-runner.service") && !strings.Contains(c, "forgejo-podman-runner-fast.service")
	}) {
		t.Errorf("commands: %v", f.commands)
	}
}

func TestRebootRefusesOperatorAndSelf(t *testing.T) {
	f := newRebootFake(t)
	f.self = "host-a"
	if status := f.run("op", "alias-a", "host-b", "--yes"); status != 0 {
		t.Errorf("status %d\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"op": "skipped", "host-a": "skipped", "host-b": "rebooted"})
	f.expectNote("op", "refused: the operator host; it reboots only from itself, with --include-self")
	f.expectNote("host-a", "refused: this machine runs nixfleet; it reboots only with --include-self")
	if got := f.changes(); !slices.Equal(got, []string{"reboot host-b"}) {
		t.Errorf("changes: %v", got)
	}
	// host-b logs in as admin and reboots through sudo.
	if !slices.Contains(f.commands, "admin@host-b sudo -n systemctl reboot --no-block") {
		t.Errorf("commands: %v", f.commands)
	}
}

func TestRebootReportsOtherSystems(t *testing.T) {
	f := newRebootFake(t)
	if status := f.run("mac", "--yes"); status != 0 {
		t.Errorf("status %d", status)
	}
	f.expectOutcomes(map[string]string{"mac": "skipped"})
	f.expectNote("mac", "Darwin host, not NixOS")
	if len(f.events) != 0 {
		t.Errorf("events: %v", f.events)
	}
}

// Plan failures fail their group before anything in it happens; the other
// groups go on.
func TestRebootPlanFailures(t *testing.T) {
	cases := []struct {
		name   string
		change func(*rebootFake)
		args   []string
		want   map[string]string
		host   string
		note   string
	}{
		{"unreachable host", func(f *rebootFake) { f.hosts["server-c"].unreachable = true },
			[]string{"server-a", "server-b", "server-c", "host-b"},
			map[string]string{"server-a": "not started", "server-b": "not started", "server-c": "failed", "host-b": "rebooted"},
			"server-c", "unreachable: ssh: connect to host port 22: No route to host"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			c.change(f)
			if status := f.run(append(c.args, "--yes")...); status != 1 {
				t.Errorf("status %d", status)
			}
			f.expectOutcomes(c.want)
			f.expectNote(c.host, c.note)
			for _, event := range f.changes() {
				host := event[strings.Index(event, " ")+1:]
				if c.want[host] != "rebooted" {
					t.Errorf("%s changed: %v", host, f.events)
				}
			}
		})
	}
}

// Groups run concurrently: a failure stops its own group only, and members
// of a serial group never overlap.
func TestRebootGroupsRunConcurrently(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["server-b"].rebootFails = true
	if status := f.run("--all", "--yes"); status != 1 {
		t.Errorf("status %d", status)
	}
	f.expectOutcomes(map[string]string{
		"server-a": "rebooted", "server-b": "failed", "server-c": "not started", "server-d": "rebooted",
		"dns-a": "rebooted", "dns-b": "rebooted", "host-a": "rebooted", "host-b": "rebooted", "mac": "skipped",
	})
	f.expectNote("server-b", "the reboot command failed (ssh exited with status 1); the host was not rebooted")
	f.expectNote("server-c", "not started: group stopped after server-b failed")
	if len(f.overlaps) != 0 {
		t.Errorf("overlaps: %v", f.overlaps)
	}
	// Each serial member waits for the others before it goes down and for
	// itself after it returns.
	var serial []string
	for _, event := range f.events {
		if strings.HasSuffix(event, "server-a") || strings.HasSuffix(event, "server-b") || strings.HasSuffix(event, "server-c") {
			serial = append(serial, event)
		}
	}
	want := []string{"ready server-b", "ready server-c", "reboot server-a", "ready server-a", "ready server-a", "ready server-c", "reboot server-b"}
	if !slices.Equal(serial, want) {
		t.Errorf("serial-1 events: %v", serial)
	}

	// Every line a host printed starts with its name.
	output := f.out.String()
	start := strings.Index(output, "==> rebooting 8 host(s) in 5 group(s)\n")
	end := strings.Index(output, "\nhost ")
	if start < 0 || end < start {
		t.Fatalf("output:\n%s", output)
	}
	prefixed := regexp.MustCompile(`^\[(server-[abcd]|dns-[ab]|host-[ab])\]\t`)
	lines := strings.Split(strings.TrimSpace(output[start:end]), "\n")[1:]
	for _, line := range lines {
		if !prefixed.MatchString(line) {
			t.Errorf("unprefixed line %q", line)
		}
	}
	for _, want := range []string{
		"[dns-b]\tdns-a is ready\n",
		"[host-b]\t==> rebooting admin@host-b\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestRebootPreGateFailureStopsTheGroup(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["dns-b"].notReady = true
	if status := f.run("dns-a", "dns-b", "--yes"); status != 1 {
		t.Errorf("status %d", status)
	}
	f.expectOutcomes(map[string]string{"dns-a": "failed", "dns-b": "not started"})
	f.expectNote("dns-a", "dns-b did not pass the ready gate within 25s (3 attempt(s)); dns-a was not rebooted")
	if len(f.changes()) != 0 {
		t.Errorf("changes: %v", f.changes())
	}
}

func TestRebootRunners(t *testing.T) {
	cases := []struct {
		name    string
		change  func(*rebootFake, *fakeHost)
		outcome string
		note    string
		changes []string
	}{
		{"stopped before the reboot", func(*rebootFake, *fakeHost) {}, "rebooted", "",
			[]string{"stop host-a", "reboot host-a"}},
		{"reboot command fails", func(_ *rebootFake, h *fakeHost) { h.rebootFails = true }, "failed",
			"the reboot command failed (ssh exited with status 1); the host was not rebooted",
			[]string{"stop host-a", "reboot host-a", "start host-a"}},
		{"stop fails", func(_ *rebootFake, h *fakeHost) { h.stopFails = true }, "failed",
			"could not stop the runner units (ssh exited with status 1)",
			[]string{"stop host-a", "start host-a"}},
		{"interrupted while stopping", func(f *rebootFake, _ *fakeHost) { f.stopCancels = true }, "failed",
			"interrupted", []string{"stop host-a", "start host-a"}},
		{"runners do not return", func(_ *rebootFake, h *fakeHost) { h.runnersStayDown = true }, "failed",
			"runner units not active within 5m0s after the reboot: forgejo-actions-runner.service",
			[]string{"stop host-a", "reboot host-a"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			h := f.hosts["host-a"]
			c.change(f, h)
			f.run("host-a", "--yes")
			f.expectOutcomes(map[string]string{"host-a": c.outcome})
			if c.note != "" {
				f.expectNote("host-a", c.note)
			}
			if got := f.changes(); !slices.Equal(got, c.changes) {
				t.Errorf("changes: %v", got)
			}
			// The plan must never pass the hand-stopped spare to the stop record.
			for _, command := range f.commands {
				if strings.Contains(command, "systemctl stop") && strings.Contains(command, "gitea-runner-spare.service") {
					t.Errorf("hand-stopped unit selected: %s", command)
				}
			}
		})
	}
}

func TestRebootChecksTheBootedSystem(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["host-b"].after = "yes"
	f.hosts["dns-a"].after = "unknown"
	if status := f.run("host-b", "dns-a", "--yes"); status != 1 {
		t.Errorf("status %d", status)
	}
	f.expectOutcomes(map[string]string{"host-b": "failed", "dns-a": "rebooted"})
	f.expectNote("host-b", "did not boot the intended system: kernel differs")
	if !strings.Contains(f.out.String(), "[dns-a]\t==> warning: cannot tell whether dns-a booted the intended system: cannot compare initrd") {
		t.Errorf("no warning in:\n%s", f.out.String())
	}

	// A host that does not come back with a new boot ID fails.
	f = newRebootFake(t)
	f.hosts["host-b"].neverReturns = true
	f.run("host-b", "--yes", "--ssh-timeout", "30")
	f.expectNote("host-b", "admin@host-b did not return with a new boot ID within 30s")
}

func TestRebootDryRunChangesNothing(t *testing.T) {
	f := newRebootFake(t)
	if status := f.run("--all", "--dry-run"); status != 0 {
		t.Errorf("status %d", status)
	}
	if len(f.events) != 0 || len(f.commands) != 0 {
		t.Errorf("events %v, commands %v", f.events, f.commands)
	}
	output := f.out.String()
	for _, want := range []string{
		"plan: 8 host(s) to reboot in 5 group(s)",
		"group serial-1 (serial: server-a server-b server-c; ready gate: ready {host}):\n  1. server-a: plain host, ready gate\n",
		"group mac:\n  -  mac: skip: Darwin host, not NixOS\n",
		"not selected: op: the operator host and this machine; it reboots only with --include-self\n",
		"dry run: nothing was changed\n",
	} {
		if !strings.Contains(output, want) {
			t.Errorf("missing %q in:\n%s", want, output)
		}
	}
}

func TestRebootConfirmation(t *testing.T) {
	cases := []struct {
		name     string
		terminal bool
		answer   string
		status   int
		changes  int
	}{
		{"no terminal", false, "", 2, 0},
		{"declined", true, "n\n", 2, 0},
		{"no answer", true, "", 2, 0},
		{"confirmed", true, "y\n", 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			f.terminal = c.terminal
			f.confirmation = c.answer
			if status := f.run("host-b"); status != c.status {
				t.Errorf("status %d", status)
			}
			if len(f.changes()) != c.changes {
				t.Errorf("changes: %v", f.changes())
			}
			if c.terminal && !strings.Contains(f.out.String(), "reboot 1 hosts in 1 groups? [y/N] ") {
				t.Errorf("no question in:\n%s", f.out.String())
			}
		})
	}
	f := newRebootFake(t)
	f.run("host-b")
	if !strings.Contains(f.errOut.String(), "pass --yes") {
		t.Errorf("stderr: %s", f.errOut.String())
	}
}

// --check-only changes nothing anywhere and needs no confirmation.
func TestRebootCheckOnly(t *testing.T) {
	f := newRebootFake(t)
	if status := f.run("server-a", "server-b", "host-a", "--check-only"); status != 0 {
		t.Errorf("status %d\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"server-a": "checked", "server-b": "checked", "host-a": "checked"})
	if got := f.changes(); len(got) != 0 {
		t.Errorf("changes: %v", got)
	}
	if !slices.Contains(f.events, "ready server-a") || len(f.commands) != 0 {
		t.Errorf("events %v, commands %v", f.events, f.commands)
	}
}

// An interrupt before a member starts leaves it not started.
func TestRebootInterrupted(t *testing.T) {
	f := newRebootFake(t)
	r, hosts := f.fleet("host-a", "host-b", "--yes")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.run(ctx, hosts)
	f.expectOutcomes(map[string]string{"host-a": "not started", "host-b": "not started"})
	f.expectNote("host-a", "not started: interrupted")
	if len(f.events) != 0 {
		t.Errorf("events: %v", f.events)
	}
	if !errors.Is(pauseContext(ctx, time.Hour), errStopped) {
		t.Error("an interrupted pause must stop")
	}
}

// A Linux host without NixOS system links is reported, never rebooted.
func TestRebootReportsLinuxWithoutNixOS(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["host-b"].noSystem = true
	if status := f.run("host-a", "host-b", "--yes"); status != 0 {
		t.Errorf("status %d\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"host-a": "rebooted", "host-b": "skipped"})
	f.expectNote("host-b", "no NixOS booted and current system to read")
	for _, event := range f.changes() {
		if strings.HasSuffix(event, " host-b") {
			t.Errorf("host-b changed: %v", f.changes())
		}
	}
}

// An accepted reboot command that the run never sees take effect may still
// be queued, even while the old boot answers: SSH that does not drop, or a
// host that answers on its old boot, keeps the runners stopped for
// nixfleet runners resume (ADR-0010, ADR-0019).
func TestRebootUnseenKeepsRunnersStopped(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*fakeHost)
		note  string
		args  []string
	}{
		{"SSH did not drop", func(h *fakeHost) { h.rebootLost = true },
			"SSH did not drop and the boot ID did not change; reboot outcome unknown", nil},
		{"old boot answers", func(h *fakeHost) { h.rebootKeepsBoot = true },
			"root@host-a still runs its old boot after 30s; reboot outcome unknown", []string{"--ssh-timeout", "30"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			c.setup(f.hosts["host-a"])
			if status := f.run(append([]string{"host-a", "--yes"}, c.args...)...); status != 1 {
				t.Errorf("status %d", status)
			}
			f.expectOutcomes(map[string]string{"host-a": "failed"})
			f.expectNote("host-a", c.note)
			if got := f.changes(); !slices.Equal(got, []string{"stop host-a", "reboot host-a"}) {
				t.Errorf("changes: %v", got)
			}
			if f.hosts["host-a"].runners["forgejo-actions-runner.service"] != "inactive" {
				t.Errorf("runners: %v", f.hosts["host-a"].runners)
			}
			if !strings.Contains(f.out.String(), "outcome unknown, runner units remain stopped; next: nixfleet runners resume 'host-a'") {
				t.Errorf("no resume hint in:\n%s", f.out.String())
			}
		})
	}
}

// Every unknown outcome of a plain host's reboot names the resume command:
// a host that does not return in time, and an interrupt during either SSH
// wait while the old boot still answers.
func TestRebootUnknownOutcomesNameResume(t *testing.T) {
	const hint = "outcome unknown, runner units remain stopped; next: nixfleet runners resume 'host-a'"
	for _, c := range []struct {
		name      string
		setup     func(*fakeHost)
		interrupt bool
		line      string
	}{
		{"does not return", func(h *fakeHost) { h.neverReturns = true }, false,
			"root@host-a did not return with a new boot ID; " + hint},
		{"interrupted while SSH does not drop", func(h *fakeHost) { h.rebootLost = true }, true,
			"reboot wait interrupted; " + hint},
		{"interrupted while the old boot answers", func(h *fakeHost) { h.rebootKeepsBoot = true }, true,
			"reboot wait interrupted; " + hint},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			c.setup(f.hosts["host-a"])
			r, hosts := f.fleet("host-a", "--yes", "--ssh-timeout", "30")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			f.cancel = cancel
			if c.interrupt {
				r.sleep = func(ctx context.Context, d time.Duration) error {
					f.lock.Lock()
					rebooted := slices.Contains(f.events, "reboot host-a")
					f.lock.Unlock()
					if rebooted {
						cancel()
					}
					return ctx.Err()
				}
			}
			if status := r.run(ctx, hosts); status == 0 {
				t.Error("an unknown outcome passed")
			}
			if got := f.changes(); !slices.Equal(got, []string{"stop host-a", "reboot host-a"}) {
				t.Errorf("changes: %v", got)
			}
			if !strings.Contains(f.out.String(), c.line) {
				t.Errorf("no %q in:\n%s", c.line, f.out.String())
			}
		})
	}
}

// An interrupt while the question waits for an answer declines it.
func TestRebootConfirmationInterrupted(t *testing.T) {
	f := newRebootFake(t)
	f.terminal = true
	r, hosts := f.fleet("host-b")
	answer, _ := io.Pipe()
	r.in = answer
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if status := r.run(ctx, hosts); status != 2 {
		t.Errorf("status %d", status)
	}
	if len(f.changes()) != 0 {
		t.Errorf("changes: %v", f.changes())
	}
}

// A cancelled in-flight reboot has an unknown outcome, even when a fixture
// knows the command was lost. An old boot can still have shutdown queued.
func TestRebootInterruptedCommandLeavesRunnersStopped(t *testing.T) {
	f := newRebootFake(t)
	f.hosts["host-a"].rebootLost = true
	f.rebootCancels = true
	if status := f.run("host-a", "--yes"); status != 1 {
		t.Errorf("status %d", status)
	}
	if got := f.changes(); !slices.Equal(got, []string{"stop host-a", "reboot host-a"}) {
		t.Errorf("changes: %v", got)
	}
}

func TestRebootAcknowledgementCancellation(t *testing.T) {
	for _, started := range []bool{false, true} {
		f := newRebootFake(t)
		f.rebootInFlightCancel = started
		f.rebootNotStarted = !started
		if status := f.run("host-a", "--yes"); status != 1 {
			t.Fatalf("started=%t: exit %d", started, status)
		}
		want := []string{"stop host-a", "start host-a"}
		if started {
			want = []string{"stop host-a", "reboot host-a"}
		}
		if got := f.changes(); !slices.Equal(got, want) {
			t.Fatalf("started=%t: changes %v, want %v", started, got, want)
		}
	}
}

// interactive makes host-a and host-b interactive hosts with a guard.
func (f *rebootFake) interactive() {
	f.inv.InteractiveHosts = []string{"host-a", "host-b"}
	f.inv.RebootGuardCommand = "guard"
}

// An interactive host's guard runs for the plan and again at its turn. A
// blocked host is skipped; a busy one is put to the operator before the
// start, and skipped with --yes. Nothing is asked once the groups run: at
// its turn, a busy reason that was not confirmed skips the host. A guard
// that fails counts as busy.
func TestRebootInteractiveGuard(t *testing.T) {
	cases := []struct {
		name     string
		guards   []string
		fails    bool
		terminal bool
		answers  string
		outcome  string
		note     string
		// runs counts the guard's runs, asked whether the host was put to
		// the operator.
		runs  int
		asked bool
	}{
		{"clear", []string{"note desktop session of alc is locked"}, false, false, "", "rebooted", "", 2, false},
		{"busy without a terminal", []string{"busy desktop session of alc is active and unlocked"}, false, false, "", "skipped",
			"busy: desktop session of alc is active and unlocked", 1, false},
		{"busy, confirmed", []string{"busy Moonlight stream is running"}, false, true, "y\ny\n", "rebooted", "", 2, true},
		{"busy, declined", []string{"busy Moonlight stream is running"}, false, true, "n\n", "skipped",
			"busy, not confirmed: Moonlight stream is running", 1, true},
		{"blocked", []string{"block game Game.exe is running"}, false, true, "", "skipped", "blocked: game Game.exe is running", 1, false},
		{"guard fails", nil, true, false, "", "skipped", "busy: the guard failed: guard: cannot read the sessions", 1, false},
		{"busy only at its turn", []string{"", "busy desktop session of alc is active and unlocked"}, false, false, "", "skipped",
			"busy since the start: desktop session of alc is active and unlocked", 2, false},
		{"busy for a new reason at its turn", []string{"busy Moonlight stream is running",
			"busy Moonlight stream is running\nbusy desktop session of alc is active and unlocked"}, false, true, "y\ny\n", "skipped",
			"busy since the start: desktop session of alc is active and unlocked", 2, true},
		{"blocked only at its turn", []string{"busy Moonlight stream is running", "block game Game.exe is running"}, false, true, "y\ny\n",
			"skipped", "blocked: game Game.exe is running", 2, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			f.interactive()
			f.hosts["host-b"].guards = c.guards
			f.hosts["host-b"].guardFails = c.fails
			f.terminal = c.terminal
			f.confirmation = c.answers
			args := []string{"host-b"}
			if !c.terminal {
				args = append(args, "--yes")
			}
			if status := f.run(args...); status != 0 {
				t.Fatalf("status %d:\n%s", status, f.out.String())
			}
			f.expectOutcomes(map[string]string{"host-b": c.outcome})
			if c.note != "" {
				f.expectNote("host-b", c.note)
			}
			rebooted := slices.Contains(f.changes(), "reboot host-b")
			if rebooted != (c.outcome == "rebooted") {
				t.Errorf("changes: %v", f.changes())
			}
			if runs := strings.Count(strings.Join(f.events, ","), "guard host-b"); runs != c.runs {
				t.Errorf("the guard ran %d times: %v", runs, f.events)
			}
			output := f.out.String()
			question := strings.Index(output, "host-b is busy (")
			if (question >= 0) != c.asked {
				t.Errorf("asked %t in:\n%s", question >= 0, output)
			}
			// The question comes before the confirmation and the start.
			if start := strings.Index(output, "==> rebooting"); question >= 0 && (start < question ||
				c.outcome == "rebooted" && strings.Index(output, "reboot 1 hosts in 1 groups?") < question) {
				t.Errorf("question at %d, start at %d in:\n%s", question, start, output)
			}
		})
	}
	// --yes on a terminal skips a busy host without asking.
	f := newRebootFake(t)
	f.interactive()
	f.terminal = true
	f.hosts["host-b"].guards = []string{"busy Moonlight stream is running"}
	if status := f.run("host-b", "--yes"); status != 0 || strings.Contains(f.out.String(), "host-b is busy (") {
		t.Errorf("status %d:\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"host-b": "skipped"})

	// The plan shows what the guard found.
	f = newRebootFake(t)
	f.interactive()
	f.hosts["host-a"].guards = []string{"busy desktop session of alc is active and unlocked\nnote other hosts use it as a binary cache"}
	if status := f.run("host-a", "--dry-run"); status != 0 {
		t.Fatalf("status %d", status)
	}
	for _, want := range []string{
		"  1. host-a: plain host, runners forgejo-actions-runner.service, guard\n",
		"       busy: desktop session of alc is active and unlocked\n       note: other hosts use it as a binary cache\n",
	} {
		if !strings.Contains(f.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, f.out.String())
		}
	}
}

// This machine reboots only with --include-self, on a terminal, after every
// other group and only when none failed. It is confirmed before the start
// even with --yes, and sudo takes the password then. The summary comes
// before its reboot.
func TestRebootIncludeSelf(t *testing.T) {
	setup := func(t *testing.T) *rebootFake {
		f := newRebootFake(t)
		f.interactive()
		f.inv.InteractiveHosts = append(f.inv.InteractiveHosts, "op")
		f.hosts["op"].runners = map[string]string{"forgejo-actions-runner.service": "active"}
		f.terminal = true
		return f
	}

	f := setup(t)
	f.terminal = false
	if status := f.run("op", "host-b", "--include-self", "--yes"); status != 2 {
		t.Errorf("without a terminal: status %d", status)
	}
	if len(f.changes()) != 0 || !strings.Contains(f.errOut.String(), "--include-self needs a terminal") {
		t.Errorf("changes %v, stderr %s", f.changes(), f.errOut.String())
	}

	f = setup(t)
	f.confirmation = "y\n"
	f.hosts["op"].guards = []string{"note agent job docs is running\nbusy T3 Code main has a running turn"}
	if status := f.run("--all", "--include-self", "--yes"); status != 0 {
		t.Fatalf("status %d:\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"op": "next", "host-b": "rebooted", "server-a": "rebooted"})
	output := f.out.String()
	question := strings.Index(output, "op is busy (T3 Code main has a running turn); reboot it, this machine, last, when no other host failed?")
	start := strings.Index(output, "==> rebooting")
	summary := strings.Index(output, "host         group")
	rebooted := strings.Index(output, "op: rebooted: the boot check reports after the boot\n")
	if question < 0 || start < question || summary < start || rebooted < summary {
		t.Errorf("question at %d, start at %d, summary at %d, reboot at %d in:\n%s", question, start, summary, rebooted, output)
	}
	if !strings.Contains(output, "group op (after every other group, and only when none failed):\n  1. op: plain host, runners forgejo-actions-runner.service, guard, this machine, last\n") {
		t.Errorf("plan missing in:\n%s", output)
	}
	if !slices.Equal(f.sudos, []string{"-v"}) {
		t.Errorf("sudo: %v", f.sudos)
	}
	changes := f.changes()
	if changes[len(changes)-2] != "stop op" || changes[len(changes)-1] != "reboot op" {
		t.Errorf("changes: %v", changes)
	}
	for _, want := range []string{"local sudo flock -w 10 /run/nixfleet-reboot-runners.lock", "local sudo systemctl reboot"} {
		if !slices.ContainsFunc(f.commands, func(c string) bool { return strings.HasPrefix(c, want) }) {
			t.Errorf("no %q in %v", want, f.commands)
		}
	}

	cases := []struct {
		name    string
		change  func(*rebootFake)
		answers string
		status  int
		outcome string
		note    string
	}{
		{"another host failed", func(f *rebootFake) { f.hosts["host-b"].rebootFails = true }, "y\ny\n", 1, "not started",
			"host-b failed; this machine reboots only after a run without failures"},
		{"declined", func(f *rebootFake) {}, "n\ny\n", 0, "skipped", "not confirmed"},
		{"blocked by a game", func(f *rebootFake) { f.hosts["op"].guards = []string{"block game Game.exe is running"} }, "y\n", 0, "skipped",
			"blocked: game Game.exe is running"},
		{"blocked by a game at the end", func(f *rebootFake) {
			f.hosts["op"].guards = []string{"note agent job docs is running", "block game Game.exe is running"}
		}, "y\ny\n", 0, "skipped", "blocked: game Game.exe is running"},
		{"busy since the start", func(f *rebootFake) {
			f.hosts["op"].guards = []string{"note agent job docs is running", "busy T3 Code main has a running turn"}
		}, "y\ny\n", 0, "skipped", "busy since the start: T3 Code main has a running turn"},
		{"sudo declined", func(f *rebootFake) { f.sudoFails = true }, "y\ny\n", 0, "skipped", "sudo did not take the password"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := setup(t)
			c.change(f)
			f.confirmation = c.answers
			if status := f.run("op", "host-b", "--include-self"); status != c.status {
				t.Fatalf("status %d:\n%s", status, f.out.String())
			}
			if !strings.Contains(f.out.String(), "op: "+c.outcome+": "+c.note+"\n") {
				t.Errorf("no %q in:\n%s", c.note, f.out.String())
			}
			if slices.Contains(f.changes(), "reboot op") || slices.Contains(f.changes(), "stop op") {
				t.Errorf("changes: %v", f.changes())
			}
		})
	}

	// A dry run needs no terminal and shows this machine last.
	f = setup(t)
	f.terminal = false
	if status := f.run("op", "host-b", "--include-self", "--dry-run"); status != 0 {
		t.Fatalf("status %d", status)
	}
	if !strings.Contains(f.out.String(), "group op (after every other group") || strings.Index(f.out.String(), "group op") < strings.Index(f.out.String(), "group host-b") {
		t.Errorf("plan:\n%s", f.out.String())
	}
}

// cancelReader interrupts the run when a question reads its answer.
type cancelReader struct{ cancel context.CancelFunc }

func (r cancelReader) Read([]byte) (int, error) {
	r.cancel()
	return 0, io.EOF
}

// The questions before the start: an interrupt there changes nothing, even
// with --yes; this machine is not asked about when another group fails
// before it starts; a check still checks a blocked host.
func TestRebootQuestionsBeforeStart(t *testing.T) {
	f := newRebootFake(t)
	f.interactive()
	f.inv.InteractiveHosts = append(f.inv.InteractiveHosts, "op")
	f.terminal = true
	r, hosts := f.fleet("--all", "--include-self", "--yes")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.in = cancelReader{cancel}
	if status := r.run(ctx, hosts); status != 2 {
		t.Errorf("status %d:\n%s", status, f.out.String())
	}
	if len(f.changes()) != 0 || len(f.sudos) != 0 ||
		!strings.Contains(f.errOut.String(), "interrupted; nothing was changed") {
		t.Errorf("changes %v, sudo %v, stderr %s", f.changes(), f.sudos, f.errOut.String())
	}

	f = newRebootFake(t)
	f.interactive()
	f.terminal = true
	f.hosts["host-a"].unreachable = true
	f.confirmation = "y\n"
	if status := f.run("host-a", "host-b", "op", "--include-self"); status != 1 {
		t.Errorf("status %d:\n%s", status, f.out.String())
	}
	if strings.Contains(f.out.String(), "this machine, last, when") || len(f.sudos) != 0 ||
		!strings.Contains(f.out.String(), "reboot 1 hosts in 1 groups?") {
		t.Errorf("asked about op (sudo %v):\n%s", f.sudos, f.out.String())
	}
	f.expectOutcomes(map[string]string{"host-a": "failed", "host-b": "rebooted", "op": "not started"})

	f = newRebootFake(t)
	f.interactive()
	f.hosts["host-b"].guards = []string{"block game Game.exe is running"}
	if status := f.run("host-b", "--check-only"); status != 0 {
		t.Errorf("status %d:\n%s", status, f.out.String())
	}
	f.expectOutcomes(map[string]string{"host-b": "checked"})
}

// The sudo timestamp is renewed until the run stops it; a renewal that
// fails warns once and ends the renewals.
func TestRebootKeepsSudoFresh(t *testing.T) {
	f := newRebootFake(t)
	r, _ := f.fleet("host-a", "--yes")
	r.sudoRefresh = time.Millisecond
	renewed := make(chan struct{})
	r.sudo = func(ctx context.Context, args ...string) error {
		if strings.Join(args, " ") != "-n -v" {
			t.Errorf("sudo %v", args)
		}
		select {
		case renewed <- struct{}{}:
		case <-ctx.Done():
		}
		return nil
	}
	stop := r.keepSudo(context.Background())
	<-renewed
	<-renewed
	stop()

	calls := 0
	r.sudo = func(ctx context.Context, args ...string) error {
		calls++
		return errors.New("exit status 1")
	}
	stop = r.keepSudo(context.Background())
	for !strings.Contains(f.errOut.String(), "sudo could not be kept fresh (exit status 1)") {
		time.Sleep(time.Millisecond)
	}
	stop()
	if calls != 1 {
		t.Errorf("%d renewals after a failure", calls)
	}
}

// With the inventory's bootCheck a rebooted host must pass the check after
// its new boot; a host without the check is only warned about.
func TestRebootWaitsForBootCheck(t *testing.T) {
	cases := []struct {
		name    string
		checks  []string
		outcome string
		note    string
		output  string
	}{
		{"passes", []string{"status=pending", "status=running;time=1", "status=ok;time=2"}, "rebooted", "", "the boot check of host-b passed"},
		{"fails", []string{"status=running", "status=failed;reason=unit a.service failed;reason=booted x but the system profile is y"}, "failed",
			"the boot check failed: unit a.service failed; booted x but the system profile is y", ""},
		{"absent", []string{""}, "rebooted", "", "warning: host-b has no boot check; its result is not waited for"},
		{"read while written", []string{"present=1", "present=1;status=ok"}, "rebooted", "", "the boot check of host-b passed"},
		{"never ends", []string{"status=running"}, "failed", "the boot check gave no result within 12m0s (last: running)", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRebootFake(t)
			f.inv.BootCheck = true
			f.hosts["host-b"].bootChecks = c.checks
			f.run("host-b", "--yes")
			f.expectOutcomes(map[string]string{"host-b": c.outcome})
			if c.note != "" {
				f.expectNote("host-b", c.note)
			}
			if !strings.Contains(f.out.String(), c.output) {
				t.Errorf("missing %q in:\n%s", c.output, f.out.String())
			}
		})
	}
	// Without bootCheck nothing waits for it.
	f := newRebootFake(t)
	if status := f.run("host-b", "--yes"); status != 0 || slices.Contains(f.events, "boot check host-b") {
		t.Errorf("status %d, events %v", status, f.events)
	}
}

// This machine reboots itself only outside a serial gate, which it cannot
// pass from inside; without a guard command it is not called busy.
func TestRebootSelfRefusalsAndNoGuard(t *testing.T) {
	for self, note := range map[string]string{
		"dns-a": "refused: this machine is in serial group serial-2; reboot it from another machine, behind the ready gate",
	} {
		f := newRebootFake(t)
		f.self = self
		f.terminal = true
		f.confirmation = "y\n"
		if status := f.run(self, "host-b", "--include-self"); status != 0 {
			t.Fatalf("%s: status %d:\n%s", self, status, f.out.String())
		}
		f.expectOutcomes(map[string]string{self: "skipped", "host-b": "rebooted"})
		f.expectNote(self, note)
		if slices.ContainsFunc(f.changes(), func(c string) bool { return strings.HasSuffix(c, " "+self) }) {
			t.Errorf("%s changed: %v", self, f.changes())
		}
	}

	f := newRebootFake(t)
	f.terminal = true
	f.confirmation = "y\ny\n"
	if status := f.run("op", "--include-self"); status != 0 {
		t.Fatalf("status %d:\n%s", status, f.out.String())
	}
	if !strings.Contains(f.out.String(), "reboot op, this machine, last, when no other host failed?") || strings.Contains(f.out.String(), "busy") || slices.Contains(f.events, "guard op") {
		t.Errorf("without a guard command:\n%s", f.out.String())
	}
	if !slices.Contains(f.changes(), "reboot op") {
		t.Errorf("changes: %v", f.changes())
	}
}

// This machine's reboot command that an interrupt ended may have queued
// the shutdown: its runners stay stopped, and the resume command is named.
func TestRebootSelfInterruptedNamesResume(t *testing.T) {
	f := newRebootFake(t)
	f.terminal = true
	f.confirmation = "y\ny\n"
	f.hosts["op"].runners = map[string]string{"forgejo-actions-runner.service": "active"}
	f.rebootCancels = true
	if status := f.run("op", "--include-self"); status == 0 {
		t.Error("an interrupted reboot passed")
	}
	if got := f.changes(); !slices.Equal(got, []string{"stop op", "reboot op"}) {
		t.Errorf("changes: %v", got)
	}
	const line = "reboot command did not complete; outcome unknown, runner units remain stopped; next: nixfleet runners resume 'op'"
	if !strings.Contains(f.out.String(), line) {
		t.Errorf("no %q in:\n%s", line, f.out.String())
	}
}

// An answer is read a byte at a time: nothing after its line is taken from
// the input, and a long line is cut.
func TestReadLine(t *testing.T) {
	input := strings.NewReader("yes\nthe password\n")
	if got := readLine(input); got != "yes" {
		t.Errorf("first line: %q", got)
	}
	rest, _ := io.ReadAll(input)
	if string(rest) != "the password\n" {
		t.Errorf("left in the input: %q", rest)
	}
	if got := readLine(strings.NewReader(strings.Repeat("y", 100) + "\n")); len(got) != 64 {
		t.Errorf("long line kept %d bytes", len(got))
	}
	if got := readLine(strings.NewReader("")); got != "" {
		t.Errorf("empty input: %q", got)
	}
}

// shellQuote keeps a whole command line, quotes included, as one word.
func TestShellQuote(t *testing.T) {
	line := `test -x /bin/guard && guard --say 'it'"'"'s'; echo $HOME`
	out, err := exec.Command("sh", "-c", "printf %s "+shellQuote(line)).Output()
	if err != nil || string(out) != line {
		t.Errorf("got %q (%v), want %q", out, err, line)
	}
}
