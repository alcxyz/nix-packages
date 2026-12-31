// Command t3-update keeps a host's T3 Code servers on the current package.
//
// It builds the package bundle, waits for a moment without live work, saves
// the databases, switches the Nix profile the servers run from and checks that
// they answer with the new version. If not, it leaves the choice to a person.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

const usage = `usage: t3-update --config FILE COMMAND

  run           build the current package and switch to it
  switch PATH   switch to a bundle that is already built
  idle [UNIT]   exit 0 only while the servers, or one of them, have no live work

Exit 75 means that T3 Code has live work: try again later.
T3CODE_ALLOW_ACTIVE_RESTART=1 skips that check and T3CODE_ALLOW_DOWNGRADE=1
allows an older version.
`

// exitBusy is sysexits.h's EX_TEMPFAIL.
const exitBusy = 75

var errUsage = errors.New("unknown command or arguments")

func run(ctx context.Context, h *host, args []string) error {
	switch {
	case len(args) == 1 && args[0] == "run":
		bundle, err := h.build(ctx)
		if err != nil {
			return err
		}
		return h.switchTo(ctx, bundle, false)
	case len(args) == 2 && args[0] == "switch":
		return h.switchTo(ctx, args[1], true)
	case (len(args) == 1 || len(args) == 2) && args[0] == "idle":
		return h.idle(ctx, args[1:])
	}
	return errUsage
}

// idle looks once at all running servers or the one named, for callers that
// cannot wait for the settle time, such as a reboot guard.
func (h *host) idle(ctx context.Context, names []string) error {
	if bypassed() {
		return nil
	}
	running, err := h.running(ctx)
	if err != nil {
		return busyError{err.Error()}
	}
	if len(names) == 0 {
		return h.look(ctx, running)
	}
	known := false
	for _, instance := range h.config.Instances {
		known = known || instance.Unit == names[0]
	}
	if !known {
		return busyError{names[0] + " is not one of the configured servers"}
	}
	for _, instance := range running {
		if instance.Unit == names[0] {
			return h.look(ctx, []Instance{instance})
		}
	}
	return nil
}

func main() {
	path := flag.String("config", "", "configuration file")
	flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	flag.Parse()
	if *path == "" {
		flag.Usage()
		os.Exit(2)
	}
	config, err := loadConfig(*path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err = run(ctx, newHost(config), flag.Args())
	stop()
	var busy busyError
	switch {
	case err == nil:
	case errors.Is(err, errUsage):
		flag.Usage()
		os.Exit(2)
	case errors.As(err, &busy):
		fmt.Fprintf(os.Stderr, "Not now: %v.\n", err)
		os.Exit(exitBusy)
	default:
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
