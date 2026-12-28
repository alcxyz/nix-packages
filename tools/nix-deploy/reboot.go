package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"nix-deploy/bootcheck"
	"nix-deploy/internal/process"
	"nix-deploy/internal/runcmd"
)

const rebootUsage = `Usage: nixfleet reboot [--config FILE] [--all | <host>...] [--needed] [--dry-run]
                       [--yes] [--include-self] [--check-only]
                       [--ssh-timeout SECONDS]

Reboots the selected hosts, each under the policies the inventory gives it
(ADR-0010). Hosts may be named by alias; --all selects the hosts deploy --all
would. A run first reads every selected host as nixfleet status does and
prints the plan: groups, order, policies, and skips with their reasons.
--dry-run stops there. Otherwise a terminal is asked to confirm, and without
one the run needs --yes.

Policies:
  serial group      Before a member goes down, every other member of its
                    serial group must pass the group's readyCommand; after it
                    returns, the member itself must. Each gate is retried
                    every DEPLOY_SERIAL_READY_INTERVAL seconds (default 10)
                    within the group's readyTimeoutSeconds.
  runner host       Active Forgejo or Gitea runner units are stopped first,
                    which lets the runner finish its admitted jobs (for up to
                    3700 seconds) and admit no new ones. They are started
                    again when the host then is not rebooted, and must be
                    active within 5 minutes after it is.
  interactive host  A host in the inventory's interactiveHosts runs its
                    rebootGuardCommand (through sudo -n on hosts reached
                    with sudo) when the plan is made and again at its turn.
                    A blocked host is skipped. A busy host (someone at the
                    screen, a game, a stream) is put to the operator before
                    anything starts, and skipped with --yes; at its turn, a
                    busy reason that was not confirmed, in the same words,
                    skips it, so a guard names reasons in stable words. A
                    guard that fails counts as busy.
  every host        The boot ID must change, and the host must then run the
                    system it was meant to boot (reboot no; unknown warns).
                    With the inventory's bootCheck, the host's own check
                    after the boot must pass within 12 minutes; a host
                    without the check is only warned about.
  this machine      Only with --include-self, and only on a terminal: it is
                    put to the operator before anything starts, even with
                    --yes, and sudo takes its password then and is kept
                    fresh until the end. After every other group, when none
                    of their hosts failed, it runs its guard again (a block
                    or a busy reason that was not confirmed skips it), stops
                    its runner units and reboots. The summary comes first;
                    its boot check reports after the boot, in nixfleet
                    status. A member of a gated serial group is refused: it
                    has no gate around its own reboot.
  questions         Every question comes before anything starts, so the run
                    needs no attention once confirmed. Questions discard
                    input typed before them and read only while they wait.
  not rebooted      The operator host from another machine, and this machine
                    without --include-self: named, they are refused; --all
                    leaves them out. Hosts that are not NixOS are reported.

Each serial group is a constraint group, and every other host a group of its
own. Groups run concurrently and the members of a group one at a time, in
inventory order. A group fails before anything in it changes when a host
cannot be read. A failure stops the rest of its group and leaves the host as
it is; the other groups go on. Every line a host prints starts with its
name, and a summary of every host ends the run.

With the inventory's rebootHookCommand, a run that reboots hosts runs it on
this machine through sh, in its own process group (killed when the hook
ends), never overlapping and for up to 60 seconds (65 for one that
ignores the stop), at each event, with NIXFLEET_EVENT set to:
  run-start    NIXFLEET_HOSTS lists the hosts to reboot.
  host-start   A host's turn starts.
  host-finish  It ended, with NIXFLEET_OUTCOME, NIXFLEET_REASON and
               NIXFLEET_DURATION (seconds); it follows every host-start,
               even after a failure or an interrupt, except for this
               machine when it reboots, or may be rebooting (SIGTERM,
               as a shutdown sends, while its reboot command runs): its
               turn ends with the reboot.
  run-finish   NIXFLEET_SUMMARY has a line per host, and NIXFLEET_FAILED
               is true or false; it comes before this machine's reboot.
Host events set NIXFLEET_HOST, NIXFLEET_KIND (host or self) and
NIXFLEET_GROUP (the serial group, or empty). A hook that fails is a
warning; --check-only and --dry-run run none. A hook can quiet monitoring
between a host's start and finish and announce progress.

Options:
  --config FILE  The inventory; default NIX_DEPLOY_CONFIG.
  --all          Select the hosts deploy --all would.
  --needed       Skip hosts whose reboot verdict is no; an unknown verdict
                 reboots.
  --dry-run      Print the plan and change nothing.
  --yes          Reboot without asking; busy interactive hosts are skipped,
                 and this machine is still put to the operator.
  --include-self Reboot this machine too, last (see above).
  --check-only   Change nothing: run each host's guard, read its boot ID and
                 wait for the ready gate of the other hosts in its serial
                 group. For this machine only the guard runs.
  --ssh-timeout SECONDS
                 How long a rebooted host may take to return; default 900.
  -h, --help     Show this help.

The exit status is 0 when no host failed and 1 when one did; 2 for invalid
arguments, a run that was not confirmed or --include-self without a
terminal, 130 or 143 when interrupted.
`

// Bounds of the host steps of a fleet reboot. A runner's own shutdown
// timeout lets admitted jobs finish; the stop waits a little longer.
const (
	runnerStopTimeout   = 3700 * time.Second
	runnerStartTimeout  = 120 * time.Second
	runnerReturnTimeout = 5 * time.Minute
	bootIDTimeout       = 30 * time.Second
	rebootCommandBound  = 60 * time.Second
	sshDownAttempts     = 30
	// guardTimeout bounds an interactive host's guard command, and
	// bootCheckTimeout the wait for a host's boot check after its reboot:
	// the check starts two minutes after the boot and waits up to five
	// for the system to settle.
	guardTimeout     = 60 * time.Second
	bootCheckTimeout = 12 * time.Minute
)

// Outcomes of a host in a fleet reboot.
const (
	outcomeRebooted   = "rebooted"
	outcomeChecked    = "checked"
	outcomeSkipped    = "skipped"
	outcomeFailed     = "failed"
	outcomeNotStarted = "not started"
	// outcomeNext is this machine's while the rest of the run is summed
	// up, before its own reboot.
	outcomeNext = "next"
)

// safeUnit is a systemd service name that can be passed to a remote shell in
// single quotes.
var safeUnit = regexp.MustCompile(`^[A-Za-z0-9@._:\\-]+\.service$`)

var (
	errRebootHelp = errors.New("help requested")
	errNoHosts    = errors.New("no host given; name hosts or pass --all")
	errStopped    = errors.New("interrupted")
)

type rebootOptions struct {
	configFile string
	all        bool
	hosts      []string
	needed     bool
	dryRun     bool
	yes        bool
	// includeSelf lets this machine reboot, last and after a confirmation
	// on its terminal.
	includeSelf bool
	// checkOnly reads each host's boot ID and runs its ready gate, changing
	// nothing.
	checkOnly bool
	// sshTimeoutSeconds bounds the wait for a host's return.
	sshTimeoutSeconds int
}

func parseRebootArgs(args []string) (rebootOptions, error) {
	opts := rebootOptions{configFile: os.Getenv("NIX_DEPLOY_CONFIG"), sshTimeoutSeconds: 900}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch {
		case arg == "--all":
			opts.all = true
		case arg == "--needed":
			opts.needed = true
		case arg == "--dry-run":
			opts.dryRun = true
		case arg == "--yes":
			opts.yes = true
		case arg == "--include-self":
			opts.includeSelf = true
		case arg == "--config":
			if i+1 >= len(args) || args[i+1] == "" {
				return opts, fmt.Errorf("--config requires a file")
			}
			i++
			opts.configFile = args[i]
		case strings.HasPrefix(arg, "--config="):
			opts.configFile = strings.TrimPrefix(arg, "--config=")
			if opts.configFile == "" {
				return opts, fmt.Errorf("--config requires a file")
			}
		case arg == "-h" || arg == "--help":
			return opts, errRebootHelp
		case arg == "--check-only":
			opts.checkOnly = true
		case arg == "--ssh-timeout":
			if i+1 >= len(args) {
				return opts, fmt.Errorf("--ssh-timeout requires a value")
			}
			i++
			seconds, err := strconv.Atoi(args[i])
			if err != nil || seconds < 0 {
				return opts, fmt.Errorf("--ssh-timeout must be a whole number of seconds")
			}
			opts.sshTimeoutSeconds = seconds
		case strings.HasPrefix(arg, "-"):
			return opts, fmt.Errorf("unknown option: %s", arg)
		default:
			opts.hosts = append(opts.hosts, arg)
		}
	}
	if opts.all && len(opts.hosts) > 0 {
		return opts, fmt.Errorf("--all and host names cannot be combined")
	}
	if !opts.all && len(opts.hosts) == 0 {
		return opts, errNoHosts
	}
	return opts, nil
}

// runReboot is nixfleet reboot.
func runReboot(args []string) int {
	opts, err := parseRebootArgs(args)
	if errors.Is(err, errRebootHelp) {
		fmt.Print(rebootUsage)
		return 0
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "nixfleet reboot: %v\n", err)
		fmt.Fprint(os.Stderr, rebootUsage)
		return 2
	}
	if opts.configFile == "" {
		fmt.Fprintln(os.Stderr, "nixfleet reboot: no inventory configured; pass --config FILE or set NIX_DEPLOY_CONFIG")
		return 1
	}
	inv, err := loadInventory(opts.configFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "nixfleet reboot: %v\n", err)
		return 1
	}
	values, err := loadSettings()
	if err != nil {
		fmt.Fprintf(os.Stderr, "nixfleet reboot: %v\n", err)
		return 1
	}
	hostname, status := capture(0, "hostname", "-s")
	if status != 0 {
		fmt.Fprintln(os.Stderr, "nixfleet reboot: cannot determine the local host name")
		return 1
	}
	self := inv.canonical(strings.TrimSpace(hostname))
	hosts, err := selectHosts(inv, self, statusOptions{all: opts.all, hosts: opts.hosts})
	if err != nil {
		fmt.Fprintf(os.Stderr, "nixfleet reboot: %v\n", err)
		return 2
	}

	sshOptions := os.Getenv("NIX_SSHOPTS")
	if sshOptions == "" {
		sshOptions = defaultSSHOptions
	}
	f := newFleetReboot(inv, self, opts, makeStatusCheck(inv, self, sshOptions, values.sshCheckTimeout))
	f.ui = newUI(inv.HostColors)
	f.readyInterval = values.readyInterval
	f.terminal = stdinIsTerminal()

	// An interrupt stops new steps; runner units stopped for a reboot that
	// did not start are started again.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	received := make(chan os.Signal, 1)
	go func() {
		sig := <-signals
		received <- sig
		cancel()
	}()

	status = f.run(ctx, hosts)
	select {
	case sig := <-received:
		if sig == syscall.SIGTERM {
			return 143
		}
		return 130
	default:
		return status
	}
}

// fleetReboot is one run of nixfleet reboot.
type fleetReboot struct {
	inv    *inventory
	self   string
	opts   rebootOptions
	status *statusCheck
	ui     *ui

	out    io.Writer
	errOut io.Writer
	// in answers the confirmation when terminal says it is a terminal.
	in       io.Reader
	terminal bool

	readyInterval time.Duration
	sshPoll       time.Duration
	runnerPoll    time.Duration
	// sudoRefresh is how often this machine's sudo timestamp is renewed.
	sudoRefresh time.Duration
	// sleep pauses between polls; tests make it instant.
	sleep func(context.Context, time.Duration) error
	// fake, when set, answers the host and ready commands instead of
	// running them; tests set it.
	fake func(runcmd.Command) runcmd.Result
	// sudo runs sudo with the arguments on this machine's terminal; tests
	// replace it.
	sudo func(ctx context.Context, args ...string) error
	// hook runs the inventory's rebootHookCommand; tests replace it.
	hook func(ctx context.Context, command string, env []string) error
	// hookLock keeps hook calls from overlapping.
	hookLock sync.Mutex
	// outputLock keeps lines from concurrent hosts whole.
	outputLock sync.Mutex
}

func newFleetReboot(inv *inventory, self string, opts rebootOptions, status *statusCheck) *fleetReboot {
	return &fleetReboot{
		inv:           inv,
		self:          self,
		opts:          opts,
		status:        status,
		ui:            &ui{},
		out:           os.Stdout,
		errOut:        os.Stderr,
		in:            os.Stdin,
		readyInterval: 10 * time.Second,
		sshPoll:       5 * time.Second,
		runnerPoll:    10 * time.Second,
		sudoRefresh:   sudoRefresh,
		sleep:         pauseContext,
		sudo: func(ctx context.Context, args ...string) error {
			cmd := exec.Command("sudo", args...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
			return process.Run(ctx, cmd)
		},
		hook: runHookCommand,
	}
}

func pauseContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return errStopped
	case <-timer.C:
		return nil
	}
}

// rebootTarget is one host's part in a fleet reboot.
type rebootTarget struct {
	host string
	// interactive hosts run the inventory's guard before their reboot, and
	// self is this machine, rebooted last with --include-self. guard is
	// what the guard found when the plan was made, and confirmed the busy
	// reasons the operator then confirmed.
	interactive bool
	self        bool
	guard       *guardResult
	confirmed   []string
	// runners are the active runner units the reboot stops.
	runners []string
	// skip says why the host is not rebooted, fail why its group fails
	// before it starts.
	skip string
	fail string

	outcome  string
	reason   string
	duration time.Duration
}

// guardResult is what an interactive host's guard command reported: one
// finding per line, "busy <reason>" when someone uses the host, "block
// <reason>" when it must not reboot now, and "note <text>" to show.
type guardResult struct {
	busy  []string
	block []string
	notes []string
	// err says why the guard could not tell; it counts as busy.
	err string
}

// clear reports whether nothing keeps the host from its reboot.
func (g *guardResult) clear() bool {
	return len(g.busy) == 0 && len(g.block) == 0 && g.err == ""
}

// reasons are why the host counts as busy.
func (g *guardResult) reasons() []string {
	reasons := slices.Clone(g.busy)
	if g.err != "" {
		reasons = append(reasons, "the guard failed: "+g.err)
	}
	return reasons
}

// busyReason joins why the host counts as busy.
func (g *guardResult) busyReason() string {
	return strings.Join(g.reasons(), "; ")
}

// unconfirmed are the busy reasons the operator did not confirm.
func (g *guardResult) unconfirmed(confirmed []string) []string {
	var fresh []string
	for _, reason := range g.reasons() {
		if !slices.Contains(confirmed, reason) {
			fresh = append(fresh, reason)
		}
	}
	return fresh
}

// lines are the findings as the plan and a host's turn show them.
func (g *guardResult) lines() []string {
	var lines []string
	for _, reason := range g.block {
		lines = append(lines, "blocked: "+reason)
	}
	for _, reason := range g.busy {
		lines = append(lines, "busy: "+reason)
	}
	if g.err != "" {
		lines = append(lines, "busy: the guard failed: "+g.err)
	}
	for _, note := range g.notes {
		lines = append(lines, "note: "+note)
	}
	return lines
}

// parseGuard reads a guard's findings. A line in no known form is shown as
// a note.
func parseGuard(output string) *guardResult {
	g := &guardResult{}
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		kind, text, _ := strings.Cut(line, " ")
		text = strings.TrimSpace(text)
		switch {
		case line == "":
		case kind == "busy" && text != "":
			g.busy = append(g.busy, text)
		case kind == "block" && text != "":
			g.block = append(g.block, text)
		case kind == "note" && text != "":
			g.notes = append(g.notes, text)
		default:
			g.notes = append(g.notes, line)
		}
	}
	return g
}

// runGuard runs the inventory's guard command on an interactive host, over
// SSH or, for this machine, locally. It only reads.
func (f *fleetReboot) runGuard(t *rebootTarget) *guardResult {
	command := f.inv.RebootGuardCommand
	if command == "" {
		return &guardResult{err: "the inventory has no rebootGuardCommand"}
	}
	argv := []string{"sh", "-c", command}
	if !t.self {
		// A host reached as a user with sudo runs the whole guard line as
		// root, which can read every user's session; a refused sudo fails
		// the guard rather than leaving it empty.
		if f.inv.usesRemoteSudo(t.host) {
			command = "sudo -n sh -c " + shellQuote(command)
		}
		argv = []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10"}
		argv = append(argv, f.status.sshArgs...)
		argv = append(argv, f.inv.systemEndpoint(t.host), command)
	}
	stdout, stderr, status := f.status.run(guardTimeout, argv...)
	g := parseGuard(stdout)
	switch {
	case status == exitTimedOut:
		g.err = fmt.Sprintf("no answer within %s", guardTimeout)
	case status != 0:
		g.err = oneLine(lastLine(stderr))
		if g.err == "" {
			g.err = fmt.Sprintf("it exited with status %d", status)
		}
	}
	return g
}

// rebootGroup is a constraint group: a serial group's selected members, or
// a host of its own.
type rebootGroup struct {
	// name is serial-N for the inventory's Nth serial group, or the host.
	name    string
	serial  *serialGroup
	members []*rebootTarget
	// last is this machine's group, run after every other group finished.
	last bool
}

// failed reports whether the group fails before it starts.
func (g *rebootGroup) failed() bool {
	for _, t := range g.members {
		if t.fail != "" {
			return true
		}
	}
	return false
}

// label names the group in the summary; a host of its own has none.
func (g *rebootGroup) label() string {
	if g.serial == nil {
		return "-"
	}
	return g.name
}

type rebootPlan struct {
	groups []*rebootGroup
	// notSelected are the hosts --all leaves out, with the reason.
	notSelected []*rebootTarget
}

// selfTarget is this machine when --include-self planned its reboot.
func (p *rebootPlan) selfTarget() *rebootTarget {
	for _, g := range p.groups {
		if g.last {
			return g.members[0]
		}
	}
	return nil
}

// failsBeforeStart reports whether a group other than this machine's fails
// before it starts, which leaves this machine not started.
func (p *rebootPlan) failsBeforeStart() bool {
	for _, g := range p.groups {
		if !g.last && g.failed() {
			return true
		}
	}
	return false
}

// size counts the hosts that will be rebooted and the groups they are in.
// This machine does not count when another group fails before it starts.
func (p *rebootPlan) size() (int, int) {
	hosts, groups := 0, 0
	for _, g := range p.groups {
		if g.failed() || g.last && p.failsBeforeStart() {
			continue
		}
		counted := false
		for _, t := range g.members {
			if t.skip == "" {
				hosts++
				counted = true
			}
		}
		if counted {
			groups++
		}
	}
	return hosts, groups
}

// run plans the reboot, asks for confirmation, runs the groups and prints the
// summary. It returns the exit status.
func (f *fleetReboot) run(ctx context.Context, hosts []string) int {
	if f.opts.includeSelf && !f.opts.dryRun && !f.opts.checkOnly && !f.terminal {
		fmt.Fprintln(f.errOut, "nixfleet reboot: --include-self needs a terminal: this machine reboots only after a confirmation there, never from a script or an agent")
		return 2
	}
	p := f.plan(hosts)
	f.printPlan(p)
	if f.opts.dryRun {
		fmt.Fprintln(f.out, "dry run: nothing was changed")
		return 0
	}
	count, groups := p.size()
	if count > 0 && !f.opts.checkOnly {
		if !f.opts.yes && !f.terminal {
			fmt.Fprintln(f.errOut, "nixfleet reboot: standard input is not a terminal to confirm on; pass --yes to reboot without asking")
			return 2
		}
		if !f.askUpFront(ctx, p) {
			fmt.Fprintln(f.errOut, "nixfleet reboot: interrupted; nothing was changed")
			return 2
		}
		count, groups = p.size()
		if count > 0 {
			if status := f.confirm(ctx, count, groups); status != 0 {
				return status
			}
		}
		if t := p.selfTarget(); t != nil && t.skip == "" && t.fail == "" && !p.failsBeforeStart() {
			fmt.Fprintf(f.out, "==> sudo for the reboot of %s at the end\n", f.ui.hostName(t.host, t.host))
			if err := f.sudo(ctx, "-v"); err != nil {
				if ctx.Err() != nil {
					fmt.Fprintln(f.errOut, "nixfleet reboot: interrupted; nothing was changed")
					return 2
				}
				t.skip = "sudo did not take the password"
				fmt.Fprintf(f.out, "==> %s is skipped: %s\n", f.ui.hostName(t.host, t.host), t.skip)
				count, groups = p.size()
			} else {
				defer f.keepSudo(ctx)()
			}
		}
	}
	verb := "rebooting"
	if f.opts.checkOnly {
		verb = "checking"
	}
	fmt.Fprintf(f.out, "==> %s %d host(s) in %d group(s)\n", verb, count, groups)
	if hosts := p.rebootingHosts(); len(hosts) > 0 {
		f.callHook(hookRunStart, map[string]string{"HOSTS": strings.Join(hosts, " ")})
	}
	var wait sync.WaitGroup
	var last *rebootGroup
	for _, g := range p.groups {
		if g.last {
			last = g
			continue
		}
		wait.Add(1)
		go func() {
			defer wait.Done()
			f.runGroup(ctx, g)
		}()
	}
	wait.Wait()
	if last == nil {
		failed := f.printSummary(p)
		if len(p.rebootingHosts()) > 0 {
			f.callHook(hookRunFinish, p.summaryHookVars())
		}
		if failed {
			return 1
		}
		return 0
	}
	return f.runLast(ctx, p, last)
}

// askUpFront puts every question of the run to the operator before
// anything starts, so the groups never wait on the terminal or bury a
// question under their output: each busy interactive host, and this
// machine even with --yes, unless another group fails before it starts. A
// host declined, or busy with --yes, is skipped; a confirmation covers the
// busy reasons it named, which its turn checks again. It reports false when
// an interrupt ended the questions.
func (f *fleetReboot) askUpFront(ctx context.Context, p *rebootPlan) bool {
	for _, g := range p.groups {
		if g.failed() {
			continue
		}
		for _, t := range g.members {
			if t.skip != "" || t.fail != "" {
				continue
			}
			busy := t.guard != nil && !t.guard.clear()
			switch {
			case t.self && p.failsBeforeStart():
				continue
			case t.self:
				question := fmt.Sprintf("reboot %s, this machine, last, when no other host failed? Its sessions, agents and terminals end. [y/N] ", t.host)
				if busy {
					question = fmt.Sprintf("%s is busy (%s); reboot it, this machine, last, when no other host failed? Its sessions, agents and terminals end. [y/N] ", t.host, t.guard.busyReason())
				}
				if !f.ask(ctx, question) {
					t.skip = "not confirmed"
				}
			case !busy:
				continue
			case !f.canAsk():
				t.skip = "busy: " + t.guard.busyReason()
				continue
			case !f.ask(ctx, fmt.Sprintf("%s is busy (%s); reboot it at its turn? [y/N] ", t.host, t.guard.busyReason())):
				t.skip = "busy, not confirmed: " + t.guard.busyReason()
			}
			if ctx.Err() != nil {
				return false
			}
			if busy && t.skip == "" {
				t.confirmed = t.guard.reasons()
			}
		}
	}
	return true
}

// confirm asks on the terminal unless --yes was given. An interrupt while
// it waits for the answer declines.
func (f *fleetReboot) confirm(ctx context.Context, hosts, groups int) int {
	if f.opts.yes || f.ask(ctx, fmt.Sprintf("reboot %d hosts in %d groups? [y/N] ", hosts, groups)) {
		return 0
	}
	fmt.Fprintln(f.errOut, "nixfleet reboot: not confirmed; nothing was changed")
	return 2
}

// keepSudo keeps this machine's sudo timestamp fresh until the returned
// stop, so its reboot at the end of a long run asks for no password. When
// a refresh fails, the reboot's sudo may ask again.
func (f *fleetReboot) keepSudo(ctx context.Context) func() {
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for pauseContext(ctx, f.sudoRefresh) == nil {
			if err := f.sudo(ctx, "-n", "-v"); err != nil {
				if ctx.Err() == nil {
					f.outputLock.Lock()
					fmt.Fprintf(f.errOut, "nixfleet reboot: sudo could not be kept fresh (%v); this machine's reboot may ask for the password\n", err)
					f.outputLock.Unlock()
				}
				return
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// ask asks a yes or no question on the terminal and reports a yes. Input
// typed before it is discarded, so a stray line cannot answer it, and the
// input is read only while it waits, so a later prompt (sudo's password)
// gets its own. An interrupt, or the end of the input, declines.
func (f *fleetReboot) ask(ctx context.Context, question string) bool {
	if file, ok := f.in.(*os.File); ok && f.terminal {
		flushInput(file)
	}
	fmt.Fprint(f.out, question)
	answer := make(chan string, 1)
	go func() { answer <- readLine(f.in) }()
	select {
	case line := <-answer:
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "y", "yes":
			return true
		}
	case <-ctx.Done():
		fmt.Fprintln(f.out)
	}
	return false
}

// readLine reads one line, a byte at a time so nothing after it is taken
// from the input, and keeps at most its first 64 bytes.
func readLine(r io.Reader) string {
	var line []byte
	b := make([]byte, 1)
	for {
		n, err := r.Read(b)
		if n == 1 {
			if b[0] == '\n' {
				break
			}
			if len(line) < 64 {
				line = append(line, b[0])
			}
		}
		if err != nil {
			break
		}
	}
	return string(line)
}

// canAsk tells whether a busy interactive host can be put to the operator:
// on a terminal, without --yes.
func (f *fleetReboot) canAsk() bool {
	return f.terminal && !f.opts.yes
}

// stdinIsTerminal tells whether standard input is a terminal to ask on. Any
// other device can only decline, since the answer is read in a few bytes.
func stdinIsTerminal() bool {
	return isTerminal(os.Stdin)
}

// isTerminal tells whether file is a terminal: a character device other
// than the null device.
func isTerminal(file *os.File) bool {
	info, err := file.Stat()
	if err != nil || info.Mode()&os.ModeCharDevice == 0 {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err == nil && !os.SameFile(info, null)
}

// excluded says why a host is never rebooted by the fleet, or "".
func (f *fleetReboot) excluded(host string) string {
	switch {
	case host == f.self && f.opts.includeSelf:
		return ""
	case host == f.self && host == f.inv.OperatorHost:
		return "the operator host and this machine; it reboots only with --include-self"
	case host == f.self:
		return "this machine runs nixfleet; it reboots only with --include-self"
	case host == f.inv.OperatorHost:
		return "the operator host; it reboots only from itself, with --include-self"
	}
	return ""
}

// selfRefusal says why this machine cannot reboot itself, or "": its own
// reboot has no serial group around it, so a member of a gated serial group
// reboots from another machine.
func (f *fleetReboot) selfRefusal(t *rebootTarget) string {
	if serial := f.inv.group(t.host); serial != nil && serial.ReadyCommand != "" {
		return "this machine is in serial group " + f.serialName(serial) + "; reboot it from another machine, behind the ready gate"
	}
	return ""
}

// guarded reports whether the host's guard runs: an interactive host, or
// this machine when the inventory names a guard.
func (t *rebootTarget) guarded(inv *inventory) bool {
	return t.interactive || t.self && inv.RebootGuardCommand != ""
}

// plan reads the selected hosts and decides, for each host,
// its group, its place in it and its policies, or why it is skipped or its
// group fails.
func (f *fleetReboot) plan(hosts []string) *rebootPlan {
	p := &rebootPlan{}
	var targets []*rebootTarget
	var read []string
	for _, host := range hosts {
		t := &rebootTarget{host: host, interactive: f.inv.isInteractive(host), self: host == f.self}
		if reason := f.excluded(host); reason != "" {
			if f.opts.all {
				t.skip = reason
				p.notSelected = append(p.notSelected, t)
				continue
			}
			t.skip = "refused: " + reason
		} else {
			read = append(read, host)
		}
		targets = append(targets, t)
	}

	report := f.status.collect(read)
	states := map[string]hostStatus{}
	for _, h := range report.Hosts {
		states[h.Host] = h
	}
	for _, t := range targets {
		if t.skip == "" {
			f.decide(t, states[t.host])
		}
	}

	bySerial := map[*serialGroup]*rebootGroup{}
	var last *rebootGroup
	for _, t := range targets {
		if t.self && t.skip == "" && t.fail == "" {
			if reason := f.selfRefusal(t); reason != "" {
				t.skip = "refused: " + reason
			}
		}
		if t.self && t.skip == "" {
			last = &rebootGroup{name: t.host, members: []*rebootTarget{t}, last: true}
			continue
		}
		serial := f.inv.group(t.host)
		if serial == nil {
			p.groups = append(p.groups, &rebootGroup{name: t.host, members: []*rebootTarget{t}})
			continue
		}
		g, ok := bySerial[serial]
		if !ok {
			g = &rebootGroup{name: f.serialName(serial), serial: serial}
			bySerial[serial] = g
			p.groups = append(p.groups, g)
		}
		g.members = append(g.members, t)
	}
	for _, g := range p.groups {
		if g.serial != nil {
			hosts := g.serial.Hosts
			sort.SliceStable(g.members, func(i, j int) bool {
				return indexOf(hosts, g.members[i].host) < indexOf(hosts, g.members[j].host)
			})
		}
	}
	if last != nil {
		p.groups = append(p.groups, last)
	}
	for _, g := range p.groups {
		for _, t := range g.members {
			if t.guarded(f.inv) && t.skip == "" && t.fail == "" {
				t.guard = f.runGuard(t)
				// A check runs a blocked host's checks all the same.
				if len(t.guard.block) > 0 && !f.opts.checkOnly {
					t.skip = "blocked: " + strings.Join(t.guard.block, "; ")
				}
			}
		}
	}
	return p
}

// decide sets a read host's policies, or why it is skipped or its group
// fails. A clear "no" verdict skips only with --needed.
func (f *fleetReboot) decide(t *rebootTarget, h hostStatus) {
	switch {
	case !h.Reachable:
		t.fail = "unreachable: " + h.Error
		return
	case h.OS == "":
		t.fail = h.RebootReason
		return
	case h.OS != "Linux":
		t.skip = h.RebootReason
		return
	case h.BootedSystem == "" || h.CurrentSystem == "":
		// A Linux host without the booted and current system links is not
		// NixOS, or not one the policies can verify after a reboot.
		t.skip = "no NixOS booted and current system to read; reported only"
		return
	case f.opts.needed && h.RebootNeeded != nil && !*h.RebootNeeded:
		t.skip = "no reboot needed: " + h.RebootReason
		return
	}
	if h.Runners == nil {
		return
	}
	// A host whose runner report cannot be read may run runners that a
	// reboot would cut off without their jobs finishing.
	if h.Runners.Error != "" {
		t.fail = "its runner units cannot be read: " + h.Runners.Error
		return
	}
	for _, unit := range h.Runners.Units {
		if unit.State != "active" {
			continue
		}
		if !safeUnit.MatchString(unit.Unit) {
			t.fail = fmt.Sprintf("runner unit name %q cannot be passed to systemctl safely", unit.Unit)
			return
		}
		t.runners = append(t.runners, unit.Unit)
	}
}

func (f *fleetReboot) serialName(serial *serialGroup) string {
	for i, g := range f.inv.SerialGroups {
		if g == serial {
			return fmt.Sprintf("serial-%d", i+1)
		}
	}
	return "serial"
}

func indexOf(values []string, value string) int {
	for i, item := range values {
		if item == value {
			return i
		}
	}
	return len(values)
}

// policies describes what a host's reboot involves.
func (t *rebootTarget) policies(g *rebootGroup) string {
	parts := []string{"plain host"}
	if g.serial != nil && g.serial.ReadyCommand != "" {
		parts = append(parts, "ready gate")
	}
	if len(t.runners) > 0 {
		parts = append(parts, "runners "+strings.Join(t.runners, " "))
	}
	if t.guard != nil || t.interactive {
		parts = append(parts, "guard")
	}
	if t.self {
		parts = append(parts, "this machine, last")
	}
	return strings.Join(parts, ", ")
}

func (f *fleetReboot) printPlan(p *rebootPlan) {
	count, groups := p.size()
	fmt.Fprintf(f.out, "plan: %d host(s) to reboot in %d group(s); groups run concurrently, members of a group one at a time\n", count, groups)
	for _, g := range p.groups {
		header := "group " + g.name
		if g.serial != nil {
			header += " (serial: " + strings.Join(g.serial.Hosts, " ")
			if g.serial.ReadyCommand != "" {
				header += "; ready gate: " + g.serial.ReadyCommand
			}
			header += ")"
		}
		if g.last {
			header += " (after every other group, and only when none failed)"
		}
		if g.failed() {
			header += ", fails before it starts"
		}
		fmt.Fprintln(f.out, header+":")
		step := 0
		for _, t := range g.members {
			switch {
			case t.skip != "":
				fmt.Fprintf(f.out, "  -  %s: skip: %s\n", f.ui.hostName(t.host, t.host), t.skip)
			case t.fail != "":
				fmt.Fprintf(f.out, "  -  %s: fail: %s\n", f.ui.hostName(t.host, t.host), t.fail)
			case g.failed():
				fmt.Fprintf(f.out, "  -  %s: not started: %s\n", f.ui.hostName(t.host, t.host), t.policies(g))
			default:
				step++
				fmt.Fprintf(f.out, "  %d. %s: %s\n", step, f.ui.hostName(t.host, t.host), t.policies(g))
			}
			if t.guard != nil {
				for _, line := range t.guard.lines() {
					fmt.Fprintf(f.out, "       %s\n", line)
				}
			}
		}
	}
	for _, t := range p.notSelected {
		fmt.Fprintf(f.out, "not selected: %s: %s\n", f.ui.hostName(t.host, t.host), t.skip)
	}
}

// runGroup runs a group's members one at a time; a failure stops the rest.
func (f *fleetReboot) runGroup(ctx context.Context, g *rebootGroup) {
	stopped := ""
	if g.failed() {
		stopped = "group failed before it started"
	}
	for _, t := range g.members {
		switch {
		case t.skip != "":
			t.outcome, t.reason = outcomeSkipped, t.skip
		case t.fail != "":
			t.outcome, t.reason = outcomeFailed, t.fail
		case stopped != "":
			t.outcome, t.reason = outcomeNotStarted, stopped
		case ctx.Err() != nil:
			t.outcome, t.reason = outcomeNotStarted, "interrupted"
		default:
			start := time.Now()
			h := f.newHostReboot(ctx, g, t)
			t.outcome, t.reason = h.run()
			h.out.flush()
			t.duration = time.Since(start)
			if t.outcome == outcomeFailed {
				stopped = "group stopped after " + t.host + " failed"
			}
		}
	}
}

// runLast reboots this machine once every other group finished, only when
// none of their hosts failed. The summary comes first, since a reboot ends
// the run.
func (f *fleetReboot) runLast(ctx context.Context, p *rebootPlan, g *rebootGroup) int {
	t := g.members[0]
	failed := ""
	for _, other := range p.groups {
		for _, member := range other.members {
			if other != g && member.outcome == outcomeFailed && failed == "" {
				failed = member.host
			}
		}
	}
	switch {
	case t.skip != "":
		t.outcome, t.reason = outcomeSkipped, t.skip
	case t.fail != "":
		t.outcome, t.reason = outcomeFailed, t.fail
	case failed != "":
		t.outcome, t.reason = outcomeNotStarted, failed+" failed; this machine reboots only after a run without failures"
	case ctx.Err() != nil:
		t.outcome, t.reason = outcomeNotStarted, "interrupted"
	default:
		t.outcome, t.reason = outcomeNext, "reboots now, after its guard"
	}
	anyFailed := f.printSummary(p)
	if len(p.rebootingHosts()) > 0 {
		f.callHook(hookRunFinish, p.summaryHookVars())
	}
	if anyFailed {
		return 1
	}
	if t.outcome != outcomeNext {
		return 0
	}
	fmt.Fprintln(f.out)
	start := time.Now()
	h := f.newHostReboot(ctx, g, t)
	t.outcome, t.reason = h.runSelf()
	h.out.flush()
	t.duration = time.Since(start)
	line := t.host + ": " + t.outcome
	if t.reason != "" {
		line += ": " + t.reason
	}
	fmt.Fprintln(f.out, line)
	if t.outcome == outcomeFailed {
		return 1
	}
	return 0
}

// printSummary prints every host's outcome and reports whether one failed.
func (f *fleetReboot) printSummary(p *rebootPlan) bool {
	format := "%s %-12s %-12s %s\n"
	fmt.Fprintln(f.out)
	fmt.Fprintf(f.out, format, fmt.Sprintf("%-12s", "host"), "group", "outcome", "duration")
	failed := false
	var notes []string
	for _, g := range p.groups {
		for _, t := range g.members {
			duration := "-"
			if t.duration > 0 {
				duration = t.duration.Round(time.Second).String()
			}
			fmt.Fprintf(f.out, format, f.ui.hostColumn(t.host, 12), g.label(), t.outcome, duration)
			if t.reason != "" {
				notes = append(notes, f.ui.hostName(t.host, t.host)+": "+t.outcome+": "+t.reason)
			}
			if t.outcome == outcomeFailed {
				failed = true
			}
		}
	}
	for _, note := range notes {
		fmt.Fprintln(f.out, note)
	}
	return failed
}

// hostReboot is one host's reboot sequence. Its output goes through a writer
// that starts every line with the host's name.
type hostReboot struct {
	f      *fleetReboot
	ctx    context.Context
	group  *rebootGroup
	target *rebootTarget
	out    *prefixWriter
	runner *runcmd.Runner
	// bootID is the host's boot ID before the reboot.
	bootID string
	// stopped are the runner units this run stopped.
	stopped         []string
	runnerStopOwner string
}

func (f *fleetReboot) newHostReboot(ctx context.Context, g *rebootGroup, t *rebootTarget) *hostReboot {
	out := &prefixWriter{lock: &f.outputLock, dst: f.out, prefix: f.ui.host(t.host)}
	return &hostReboot{
		f:      f,
		ctx:    ctx,
		group:  g,
		target: t,
		out:    out,
		runner: &runcmd.Runner{Stdout: out, Stderr: out, Fake: f.fake},
	}
}

func (h *hostReboot) log(format string, args ...any) {
	fmt.Fprintf(h.out, "==> "+format+"\n", args...)
}

// run is the host's sequence: boot ID, ready gate of the other members,
// runner stop, reboot and the checks after it. It returns the outcome and
// its reason.
func (h *hostReboot) run() (outcome, reason string) {
	t := h.target
	h.log("%s: %s", t.host, t.policies(h.group))
	// The host's events pair up, the finish on every return.
	start := time.Now()
	h.f.callHook(hookHostStart, h.hostHookVars())
	defer func() { h.finishHook(start, outcome, reason) }()
	if t.interactive {
		if outcome, reason := h.passGuard(); outcome != "" {
			return outcome, reason
		}
	}
	h.bootID = h.readBootID(h.ctx)
	if h.bootID == "" {
		return h.failure(errors.New("cannot read the boot ID over SSH"))
	}
	if serial := h.group.serial; serial != nil && serial.ReadyCommand != "" {
		for _, other := range serial.others(t.host) {
			if err := h.waitReady(other); err != nil {
				return h.failure(fmt.Errorf("%v; %s was not rebooted", err, t.host))
			}
		}
	}
	if h.f.opts.checkOnly {
		h.log("checks passed; nothing was changed")
		return outcomeChecked, ""
	}
	if err := h.stopRunners(); err != nil {
		h.startRunners()
		return h.failure(err)
	}
	if err := h.rebootPlain(); err != nil {
		return h.failure(err)
	}
	if err := h.verify(); err != nil {
		return h.failure(err)
	}
	h.log("%s rebooted", t.host)
	return outcomeRebooted, ""
}

// passGuard runs an interactive host's guard again at its turn, since the
// plan's reading may be stale. Nothing is asked once the groups run: a
// blocked host is skipped, and so is one busy for a reason the operator did
// not confirm before the start. It returns an empty outcome when the
// reboot goes on.
func (h *hostReboot) passGuard() (string, string) {
	g := h.f.runGuard(h.target)
	for _, line := range g.lines() {
		h.log("%s", line)
	}
	return h.guardVerdict(g)
}

// guardVerdict skips the host for a block, or for busy reasons that were
// not confirmed before the start.
func (h *hostReboot) guardVerdict(g *guardResult) (string, string) {
	switch {
	case h.f.opts.checkOnly:
		return "", ""
	case len(g.block) > 0:
		return outcomeSkipped, "blocked: " + strings.Join(g.block, "; ")
	}
	if fresh := g.unconfirmed(h.target.confirmed); len(fresh) > 0 {
		return outcomeSkipped, "busy since the start: " + strings.Join(fresh, "; ")
	}
	return "", ""
}

// hostCommand runs a shell command on the host: over SSH, or locally on
// this machine.
func (h *hostReboot) hostCommand(connectTimeout, command string) []string {
	if h.target.self {
		return []string{"sh", "-c", command}
	}
	return h.sshCommand(connectTimeout, command)
}

// runSelf reboots this machine after every other group, as confirmed
// before the start: its guard again, its runner units, then the reboot.
// Nothing checks the boot from here; the host's boot check does, and
// nixfleet status shows its result.
func (h *hostReboot) runSelf() (outcome, reason string) {
	t := h.target
	h.log("%s: %s", t.host, t.policies(h.group))
	g := &guardResult{}
	if t.guarded(h.f.inv) {
		g = h.f.runGuard(t)
	}
	for _, line := range g.lines() {
		h.log("%s", line)
	}
	if h.f.opts.checkOnly {
		h.log("checks passed; nothing was changed")
		return outcomeChecked, ""
	}
	if outcome, reason := h.guardVerdict(g); outcome != "" {
		return outcome, reason
	}
	// This machine's turn ends with its reboot, after the run; a turn that
	// ends any other way finishes here. SIGTERM while the reboot command
	// runs may be the shutdown itself, so it does not finish.
	start := time.Now()
	h.f.callHook(hookHostStart, h.hostHookVars())
	mayBeRebooting := false
	defer func() {
		if outcome != outcomeRebooted && !mayBeRebooting {
			h.finishHook(start, outcome, reason)
		}
	}()
	if h.ctx.Err() != nil {
		return h.failure(errStopped)
	}
	if err := h.stopRunners(); err != nil {
		h.startRunners()
		return h.failure(err)
	}
	h.log("rebooting %s; after the boot, nixfleet status shows its boot check", t.host)
	h.out.flush()
	r := h.runner.Run(h.ctx, runcmd.Command{Argv: h.hostCommand("10", h.privileged("systemctl reboot")), Timeout: rebootCommandBound})
	switch {
	case r.Status == runcmd.StatusNotStarted:
		// Interrupted before the reboot command started: the machine
		// stays up, so its runners start again.
		h.startRunners()
		return h.failure(errStopped)
	case r.Status == 0:
		// The reboot was queued; an interrupt now does not undo it.
	case h.ctx.Err() != nil || r.Status == 124 || r.Status >= 128:
		// A started command may already have queued shutdown, even when
		// cancellation wins the race with its clean exit acknowledgement.
		mayBeRebooting = true
		h.keepRunnersStopped("reboot command did not complete")
		return h.failure(errStopped)
	default:
		h.startRunners()
		return h.failure(fmt.Errorf("the reboot command failed (status %d); this machine was not rebooted", r.Status))
	}
	return outcomeRebooted, "the boot check reports after the boot"
}

// waitBootCheck waits, with the inventory's bootCheck, for the result of
// the host's check after its new boot: ok passes, failed fails with its
// reasons. A host without the check is only warned about.
func (h *hostReboot) waitBootCheck() error {
	if !h.f.inv.BootCheck {
		return nil
	}
	host := h.target.host
	h.log("waiting for the boot check of %s", host)
	clock := waitClock{start: time.Now()}
	last := "no answer"
	for {
		r := h.runner.Run(h.ctx, runcmd.Command{
			Argv:    h.sshCommand("10", bootcheck.RemoteCommand(bootCheckScript)),
			Quiet:   true,
			Timeout: bootIDTimeout,
		})
		if h.ctx.Err() != nil {
			return errStopped
		}
		if r.Status == 0 {
			check := parseBootCheck(r.Stdout)
			switch {
			case check != nil && !strings.Contains(r.Stdout, "bootcheck.status="):
				// A result without a status was read as it was written;
				// the next poll reads it whole.
				last = "a result without a status"
			case check == nil:
				h.log("warning: %s has no boot check; its result is not waited for", host)
				return nil
			case check.Status == "ok":
				h.log("the boot check of %s passed", host)
				return nil
			case check.Status == "failed":
				return fmt.Errorf("the boot check failed: %s", strings.Join(check.Reasons, "; "))
			default:
				last = check.Status
			}
		}
		if bootCheckTimeout-clock.elapsed() <= h.f.runnerPoll {
			return fmt.Errorf("the boot check gave no result within %s (last: %s)", bootCheckTimeout, last)
		}
		if err := h.pause(&clock, h.f.runnerPoll); err != nil {
			return err
		}
	}
}

func (h *hostReboot) failure(err error) (string, string) {
	if h.ctx.Err() != nil && !errors.Is(err, errStopped) {
		err = fmt.Errorf("interrupted: %v", err)
	}
	h.log("error: %v", err)
	return outcomeFailed, err.Error()
}

// sshCommand runs remote on the host as its system user, with BatchMode.
func (h *hostReboot) sshCommand(connectTimeout, remote string) []string {
	argv := []string{"ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=" + connectTimeout}
	argv = append(argv, h.f.status.sshArgs...)
	return append(argv, h.f.inv.systemEndpoint(h.target.host), remote)
}

// privileged runs a systemctl command line through noninteractive sudo on
// hosts whose system user is not root.
func (h *hostReboot) privileged(command string) string {
	switch {
	case h.target.self:
		// The password was taken before the start and kept fresh; when
		// that failed, sudo asks on this machine's terminal.
		return "sudo " + command
	case h.f.inv.usesRemoteSudo(h.target.host):
		return "sudo -n " + command
	}
	return command
}

// probeBootID reads the boot ID once and returns it with ssh's status.
func (h *hostReboot) probeBootID(ctx context.Context, connectTimeout string) (string, int) {
	r := h.runner.Run(ctx, runcmd.Command{
		Argv:    h.sshCommand(connectTimeout, "cat /proc/sys/kernel/random/boot_id"),
		Quiet:   true,
		Timeout: bootIDTimeout,
	})
	return strings.TrimSpace(r.Stdout), r.Status
}

// readBootID returns the boot ID, or "" when it cannot be read.
func (h *hostReboot) readBootID(ctx context.Context) string {
	id, status := h.probeBootID(ctx, "10")
	if status != 0 {
		return ""
	}
	return id
}

// waitClock measures a wait as the larger of the wall-clock time and the
// pauses it asked for, as deploy's ready gate does, so its deadline also
// holds when tests make pauses instant.
type waitClock struct {
	start time.Time
	spent time.Duration
}

func (c *waitClock) elapsed() time.Duration {
	if wall := time.Since(c.start); wall > c.spent {
		c.spent = wall
	}
	return c.spent
}

// pause waits d, or fails once the run is interrupted.
func (h *hostReboot) pause(clock *waitClock, d time.Duration) error {
	if err := h.f.sleep(h.ctx, d); err != nil {
		return errStopped
	}
	clock.spent += d
	return nil
}

// waitReady runs the group's ready command for host on this machine until
// it passes or the group's timeout elapses, as deploy's ready gate does.
func (h *hostReboot) waitReady(host string) error {
	serial := h.group.serial
	timeout := time.Duration(serial.ReadyTimeout) * time.Second
	command := serial.readyCommand(host)
	h.log("ready gate for %s: %s", host, command)
	clock := waitClock{start: time.Now()}
	attempts := 0
	for {
		remaining := timeout - clock.elapsed()
		if remaining <= 0 {
			break
		}
		attempts++
		r := h.runner.Run(h.ctx, runcmd.Command{Argv: []string{"bash", "-c", command}, Timeout: remaining, Passthrough: true})
		if h.ctx.Err() != nil {
			return errStopped
		}
		if r.Status == 0 && clock.elapsed() <= timeout {
			h.log("%s passed the ready gate after %d attempt(s)", host, attempts)
			return nil
		}
		if timeout-clock.elapsed() <= h.f.readyInterval {
			break
		}
		if err := h.pause(&clock, h.f.readyInterval); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s did not pass the ready gate within %ds (%d attempt(s))", host, serial.ReadyTimeout, attempts)
}

// shellQuote quotes a string as one word for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// quoteUnits quotes unit names that safeUnit accepted.
func quoteUnits(units []string) string {
	quoted := make([]string, len(units))
	for i, unit := range units {
		quoted[i] = "'" + unit + "'"
	}
	return strings.Join(quoted, " ")
}

// stopRunners stops the active runner units; a runner admits no new jobs
// once stopped and finishes those it admitted within its own timeout.
func (h *hostReboot) stopRunners() error {
	units := h.target.runners
	if len(units) == 0 {
		// Even an all-inactive plan must not reboot behind an outstanding resume.
		script := runnerRebootLocked("[ ! -e " + runnerRebootDir + " ] || { echo 'reboot refused: outstanding runner stop record; use nixfleet runners resume' >&2; exit 1; }")
		r := h.runner.Run(h.ctx, runcmd.Command{Argv: h.hostCommand("10", h.privileged(script)), Timeout: bootIDTimeout})
		if r.Status != 0 {
			return fmt.Errorf("cannot exclude an outstanding reboot runner stop (status %d); next: %s", r.Status, runnerResumeCommand(h.target.host, h.f.opts.configFile))
		}
		return nil
	}
	h.log("stopping %s; admitted jobs finish first (waiting up to %s)", strings.Join(units, " "), runnerStopTimeout)
	info, err := controllerIdentity(h.f.inv, h.f.self)
	if err != nil {
		return fmt.Errorf("cannot record reboot controller: %v", err)
	}
	owner, err := newRunnerStopOwner()
	if err != nil {
		return err
	}
	h.runnerStopOwner = owner
	h.stopped = units
	r := h.runner.Run(h.ctx, runcmd.Command{
		Argv:    h.hostCommand("10", h.privileged(runnerStopScript(owner, info, units))),
		Timeout: runnerStopTimeout,
	})
	switch {
	case h.ctx.Err() != nil:
		return errStopped
	case r.Status == exitTimedOut:
		return fmt.Errorf("the runner units did not stop within %s", runnerStopTimeout)
	case r.Status != 0:
		return fmt.Errorf("could not stop the runner units (ssh exited with status %d)", r.Status)
	}
	return nil
}

// startRunners starts the runner units this run stopped again, when the
// host is not rebooted after all. It runs after an interrupt too.
func (h *hostReboot) startRunners() {
	if len(h.stopped) == 0 {
		return
	}
	units := h.stopped
	h.stopped = nil
	h.log("starting %s again", strings.Join(units, " "))
	r := h.runner.Run(context.WithoutCancel(h.ctx), runcmd.Command{
		Argv:    h.hostCommand("10", h.privileged(runnerStartScript(h.runnerStopOwner))),
		Timeout: runnerStartTimeout,
	})
	if r.Status != 0 {
		h.log("warning: could not start %s again (ssh exited with status %d); next: %s", strings.Join(units, " "), r.Status, runnerResumeCommand(h.target.host, h.f.opts.configFile))
	}
}

// rebootPlain reboots a host and waits for it to come back with a new boot
// ID.
func (h *hostReboot) rebootPlain() error {
	endpoint := h.f.inv.systemEndpoint(h.target.host)
	h.log("rebooting %s", endpoint)
	r := h.runner.Run(h.ctx, runcmd.Command{
		Argv:    h.sshCommand("10", h.privileged("systemctl reboot --no-block")),
		Timeout: rebootCommandBound,
	})
	if r.Status == runcmd.StatusNotStarted {
		h.startRunners()
		return errStopped
	}
	if h.ctx.Err() != nil || r.Status == 124 || (r.Status >= 128 && r.Status != 255) {
		// An old boot ID can still answer while a queued shutdown is pending.
		// Do not start runners when acknowledgement of the reboot is uncertain.
		h.keepRunnersStopped("reboot command did not complete")
		if h.ctx.Err() != nil {
			return errStopped
		}
		return fmt.Errorf("reboot outcome is unknown (ssh exited with status %d)", r.Status)
	}
	// ssh's status 255 is accepted: the connection may drop as the host goes down.
	if r.Status != 0 && r.Status != 255 {
		h.startRunners()
		return fmt.Errorf("the reboot command failed (ssh exited with status %d); the host was not rebooted", r.Status)
	}

	h.log("waiting for %s to go down", endpoint)
	down := false
	for attempt := 0; attempt < sshDownAttempts && !down; attempt++ {
		if attempt > 0 {
			if err := h.f.sleep(h.ctx, h.f.sshPoll); err != nil {
				return h.interrupted()
			}
		}
		id, status := h.probeBootID(h.ctx, "2")
		if h.ctx.Err() != nil {
			return h.interrupted()
		}
		down = status != 0 || id != "" && id != h.bootID
	}
	if !down {
		// The reboot command was accepted, or ssh's 255 lost its answer: a
		// queued reboot may still happen on the old boot.
		h.keepRunnersStopped("SSH did not drop and the boot ID did not change")
		return errors.New("SSH did not drop and the boot ID did not change; reboot outcome unknown")
	}

	h.log("waiting for %s to return", endpoint)
	limit := time.Duration(h.f.opts.sshTimeoutSeconds) * time.Second
	clock := waitClock{start: time.Now()}
	sameBoot := false
	for {
		id, status := h.probeBootID(h.ctx, "5")
		if h.ctx.Err() != nil {
			return h.interrupted()
		}
		if status == 0 && id != "" && id != h.bootID {
			h.log("%s is back with a new boot ID", endpoint)
			return nil
		}
		sameBoot = status == 0 && id == h.bootID
		if limit-clock.elapsed() <= h.f.sshPoll {
			break
		}
		if err := h.pause(&clock, h.f.sshPoll); err != nil {
			return h.interrupted()
		}
	}
	if sameBoot {
		// The host answers on its old boot, but the accepted reboot may
		// still be queued.
		h.keepRunnersStopped(endpoint + " still runs its old boot")
		return fmt.Errorf("%s still runs its old boot after %ds; reboot outcome unknown", endpoint, h.f.opts.sshTimeoutSeconds)
	}
	h.keepRunnersStopped(endpoint + " did not return with a new boot ID")
	return fmt.Errorf("%s did not return with a new boot ID within %ds", endpoint, h.f.opts.sshTimeoutSeconds)
}

// keepRunnersStopped leaves the stopped runner units stopped after a reboot
// that may be queued but was not seen, and names the command that starts
// them once the host is known not to reboot (ADR-0010, ADR-0019).
func (h *hostReboot) keepRunnersStopped(what string) {
	if len(h.stopped) == 0 {
		h.log("%s; outcome unknown, runner units remain stopped", what)
		return
	}
	h.log("%s; outcome unknown, runner units remain stopped; next: %s", what, runnerResumeCommand(h.target.host, h.f.opts.configFile))
}

// interrupted ends a reboot wait without changing runners: an old boot can
// still answer while a queued shutdown is pending.
func (h *hostReboot) interrupted() error {
	h.keepRunnersStopped("reboot wait interrupted")
	return errStopped
}

// verify checks a rebooted host: it runs the system it was meant to boot,
// the runner units that were active are again, and it passes its ready gate.
func (h *hostReboot) verify() error {
	host := h.target.host
	state := h.f.status.readHost(host)
	if !state.Reachable {
		return fmt.Errorf("cannot read the host after the reboot: %s", state.Error)
	}
	switch {
	case state.RebootNeeded == nil:
		h.log("warning: cannot tell whether %s booted the intended system: %s", host, state.RebootReason)
	case *state.RebootNeeded:
		return fmt.Errorf("did not boot the intended system: %s", state.RebootReason)
	}

	if len(h.target.runners) > 0 {
		h.log("waiting for %s to be active", strings.Join(h.target.runners, " "))
		clock := waitClock{start: time.Now()}
		for {
			inactive := inactiveUnits(h.target.runners, state)
			if len(inactive) == 0 {
				break
			}
			if runnerReturnTimeout-clock.elapsed() <= h.f.runnerPoll {
				return fmt.Errorf("runner units not active within %s after the reboot: %s", runnerReturnTimeout, strings.Join(inactive, " "))
			}
			if err := h.pause(&clock, h.f.runnerPoll); err != nil {
				return err
			}
			state = h.f.status.readHost(host)
		}
	}

	if err := h.waitBootCheck(); err != nil {
		return err
	}
	if serial := h.group.serial; serial != nil && serial.ReadyCommand != "" {
		return h.waitReady(host)
	}
	return nil
}

// inactiveUnits lists the units that a host's state does not show active.
func inactiveUnits(units []string, state hostStatus) []string {
	active := map[string]bool{}
	if state.Runners != nil {
		for _, unit := range state.Runners.Units {
			active[unit.Unit] = unit.State == "active"
		}
	}
	var inactive []string
	for _, unit := range units {
		if !active[unit] {
			inactive = append(inactive, unit)
		}
	}
	return inactive
}
