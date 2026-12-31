package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// liveWork counts what a restart would interrupt: turns that are running or
// about to, queued turns that are not held, and agents that are active or
// still own background work such as shells, monitors and subagents. Details
// that cannot be read count as work.
const liveWork = `SELECT
  (SELECT count(*) FROM orchestration_v2_projection_runs
    WHERE status IN ('preparing', 'starting', 'running', 'waiting')
      OR (status = 'queued'
        AND (json_valid(payload_json) IS NOT 1 OR json_extract(payload_json, '$.queueHeld') IS NOT 1)))
  + (SELECT count(*) FROM orchestration_v2_projection_provider_threads
    WHERE status = 'active'
      OR json_valid(payload_json) IS NOT 1
      OR json_array_length(payload_json, '$.pendingBackgroundTasks') > 0);`

const database = "statev2.sqlite"

func (h *host) countWork(ctx context.Context, instance Instance) (int, error) {
	directory, err := h.runningBaseDir(ctx, instance)
	if err != nil {
		return 0, err
	}
	if directory == "" {
		return 0, nil
	}
	path := filepath.Join(directory, "userdata", database)
	text, err := output(ctx, "sqlite3", "-readonly", "-cmd", ".timeout 5000", path, liveWork)
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(text)
}

// runningBaseDir returns the base directory a server was started with, or ""
// while its unit has no process. The configuration can already name another
// directory that applies after a restart.
func (h *host) runningBaseDir(ctx context.Context, instance Instance) (string, error) {
	pid, err := h.property(ctx, instance.Unit, "MainPID")
	if err != nil || pid == "0" {
		return "", err
	}
	line, err := os.ReadFile(filepath.Join(h.proc, pid, "cmdline"))
	if err != nil {
		return "", err
	}
	args := bytes.Split(line, []byte{0})
	for index, arg := range args[:len(args)-1] {
		if string(arg) == "--base-dir" && len(args[index+1]) > 0 {
			return string(args[index+1]), nil
		}
	}
	return "", fmt.Errorf("process %s names no --base-dir", pid)
}

// busyError means a restart now would interrupt work. Retry later.
type busyError struct{ reason string }

func (e busyError) Error() string { return e.reason }

func bypassed() bool {
	if os.Getenv("T3CODE_ALLOW_ACTIVE_RESTART") != "1" {
		return false
	}
	fmt.Println("The check for live work is bypassed.")
	return true
}

// checkIdle returns a busyError unless the running servers among instances
// stay without live work for the settle time. Unreadable state counts as busy.
func (h *host) checkIdle(ctx context.Context, instances []Instance) error {
	if bypassed() {
		return nil
	}
	for round := range 2 {
		if round > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(h.settle):
			}
		}
		if err := h.look(ctx, instances); err != nil {
			return err
		}
	}
	return nil
}

// look returns a busyError if one of the running servers has live work now.
func (h *host) look(ctx context.Context, instances []Instance) error {
	for _, instance := range instances {
		count, err := h.countWork(ctx, instance)
		if err != nil {
			return busyError{fmt.Sprintf("cannot read the state of %s: %v", instance.Unit, err)}
		}
		if count > 0 {
			return busyError{fmt.Sprintf("%s has %d live turns or background tasks", instance.Unit, count)}
		}
	}
	return nil
}
