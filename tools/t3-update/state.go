package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// What this tool remembers between runs, next to the backups.
const (
	// lockFile keeps two switches apart.
	lockFile = "lock"
	// unfinishedFile exists from the moment the servers stop until they run
	// again, on either version, and their backup is checked. It tells a
	// person what the update was doing.
	unfinishedFile = "unfinished"
	// failedFile lists the bundles that did not work.
	failedFile = "failed"
)

func (h *host) statePath(name string) string { return filepath.Join(h.config.BackupDir, name) }

// lock keeps other switches out until the returned file is closed.
func (h *host) lock() (*os.File, error) {
	if err := os.MkdirAll(h.config.BackupDir, 0o700); err != nil {
		return nil, err
	}
	file, err := os.OpenFile(h.statePath(lockFile), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return file, nil
	}
	file.Close()
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil, busyError{"another update is running"}
	}
	return nil, err
}

// readUnfinished returns the note of an earlier switch that did not come to its
// end, or "".
func (h *host) readUnfinished() (string, error) {
	text, err := os.ReadFile(h.statePath(unfinishedFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err == nil && len(text) == 0 {
		return "no details", nil
	}
	return strings.TrimSpace(string(text)), err
}

// setUnfinished puts the note on the disk before anything else changes, so
// that it survives a power loss.
func (h *host) setUnfinished(ctx context.Context, note string) error {
	return h.replaceFile(ctx, unfinishedFile, note+"\n")
}

// replaceFile leaves either the old or the new text, also after a power loss.
func (h *host) replaceFile(ctx context.Context, name, text string) error {
	next := h.statePath(name + ".new")
	if err := os.WriteFile(next, []byte(text), 0o600); err != nil {
		return err
	}
	if err := h.flush(ctx); err != nil {
		return err
	}
	if err := os.Rename(next, h.statePath(name)); err != nil {
		return err
	}
	return h.flush(ctx)
}

// setFinished removes the note once everything the switch did is on the disk.
func (h *host) setFinished(ctx context.Context) error {
	if err := h.flush(ctx); err != nil {
		return err
	}
	if err := os.Remove(h.statePath(unfinishedFile)); err != nil {
		return err
	}
	return h.flush(ctx)
}

// flush writes the file systems that a switch changes through to the disk.
// Flushing them whole leaves no file or directory entry to forget.
func (h *host) flush(ctx context.Context) error {
	args := []string{"--file-system", h.config.BackupDir, filepath.Dir(h.config.Profile)}
	bundle, err := h.currentBundle()
	if err != nil {
		return err
	}
	if bundle != "" {
		args = append(args, bundle)
	}
	for _, instance := range h.config.Instances {
		if _, err := os.Stat(instance.userdata()); err == nil {
			args = append(args, instance.userdata())
		}
	}
	_, err = output(ctx, "sync", args...)
	return err
}

// failedBefore reports whether this bundle did not work earlier. Trying it
// again would only stop the servers once more.
func (h *host) failedBefore(bundle string) bool {
	text, err := os.ReadFile(h.statePath(failedFile))
	return err == nil && slices.Contains(strings.Fields(string(text)), bundle)
}

// setFailed adds a bundle to those that did not work or removes it, and leaves
// the others.
func (h *host) setFailed(ctx context.Context, bundle string, failed bool) error {
	text, err := os.ReadFile(h.statePath(failedFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	bundles := slices.DeleteFunc(strings.Fields(string(text)), func(other string) bool { return other == bundle })
	if failed {
		bundles = append(bundles, bundle)
	}
	return h.replaceFile(ctx, failedFile, strings.Join(bundles, "\n")+"\n")
}
