package runcmd

import (
	"bytes"
	"context"
	"testing"
	"time"
)

func TestRunnerStatuses(t *testing.T) {
	var stdout, stderr bytes.Buffer
	r := &Runner{Stdout: &stdout, Stderr: &stderr}
	ctx := context.Background()
	if result := r.Run(ctx, Command{Argv: []string{"sh", "-c", "cat; echo err >&2; exit 7"}, Stdin: "in", Quiet: true}); result.Status != 7 || result.Stdout != "in" || result.Stderr != "err\n" {
		t.Errorf("got %+v", result)
	}
	if result := r.Run(ctx, Command{Argv: []string{"sh", "-c", "echo shown"}, Passthrough: true}); result.Status != 0 || stdout.String() != "shown\n" {
		t.Errorf("got %+v, %q", result, stdout.String())
	}
	if result := r.Run(ctx, Command{Argv: []string{"nixfleet-test-missing-command"}}); result.Status != 127 {
		t.Errorf("missing command: %+v", result)
	}
	started := time.Now()
	if result := r.Run(ctx, Command{Argv: []string{"sleep", "30"}, Timeout: 200 * time.Millisecond}); result.Status != 124 {
		t.Errorf("timeout: %+v", result)
	}
	if time.Since(started) > 10*time.Second {
		t.Error("timeout did not stop the command")
	}

	// Nothing starts after an interrupt.
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if result := r.Run(canceled, Command{Argv: []string{"sh", "-c", "echo started"}, Passthrough: true}); result.Status != StatusNotStarted || stdout.String() != "shown\n" {
		t.Errorf("after interrupt: %+v", result)
	}
	fake := &Runner{Stdout: &stdout, Stderr: &stderr, Fake: func(Command) Result {
		t.Error("fake ran after an interrupt")
		return Result{}
	}}
	if result := fake.Run(canceled, Command{Argv: []string{"ssh"}}); result.Status != StatusNotStarted {
		t.Errorf("fake after interrupt: %+v", result)
	}
}
