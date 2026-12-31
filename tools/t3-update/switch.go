package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// switchTo moves the profile and the running servers to a bundle. If the new
// version does not work, it stops there: a server may have taken work by then,
// so whether to go back is up to a person. Unless retry is set, it leaves out a
// bundle that did not work before.
func (h *host) switchTo(ctx context.Context, bundle string, retry bool) error {
	bundle, err := filepath.EvalSymlinks(bundle)
	if err != nil {
		return err
	}
	version, err := bundleVersion(ctx, bundle)
	if err != nil {
		return err
	}
	lock, err := h.lock()
	if err != nil {
		return err
	}
	defer lock.Close()
	note, err := h.readUnfinished()
	if err != nil {
		return err
	}
	if note != "" {
		return fmt.Errorf("an earlier update did not finish, so a person must look first; this is %s:\n%s", h.statePath(unfinishedFile), note)
	}
	previous, err := h.currentBundle()
	if err != nil {
		return err
	}
	previousVersion := "none"
	if previous != "" {
		if previousVersion, err = bundleVersion(ctx, previous); err != nil {
			return err
		}
	}
	running, err := h.running(ctx)
	if err != nil {
		return err
	}
	if previous == "" && len(running) > 0 {
		return fmt.Errorf("%s holds no version to go back to: install the running one there first", h.config.Profile)
	}
	ran, err := h.versions(ctx, running)
	if err != nil {
		return err
	}
	// Only a server that ran the profile's version on its configured database
	// can be started again without changing that database.
	var found []string
	var down, known []Instance
	for index, instance := range running {
		if ran[index] == "" {
			down = append(down, instance)
			ran[index] = "an unknown version"
			continue
		}
		found = append(found, ran[index])
		directory, err := h.runningBaseDir(ctx, instance)
		switch {
		case err != nil || directory == "":
			ran[index] += " in an unknown directory"
		case directory != instance.BaseDir:
			ran[index] += " in " + directory
		case ran[index] == previousVersion:
			known = append(known, instance)
		}
	}
	current := previous == bundle && !slices.ContainsFunc(found, func(other string) bool { return other != version })
	failedBefore := h.failedBefore(bundle)
	failed := failedBefore && !retry
	if (current || failed) && len(down) > 0 {
		// Without another version to try, starting them is up to a person.
		return fmt.Errorf("not running: %s", strings.Join(units(down), " "))
	}
	if current {
		fmt.Printf("T3 Code %s is already current.\n", version)
		return nil
	}
	if failed {
		fmt.Printf("T3 Code %s did not work here. Waiting for the next version.\n", version)
		return nil
	}
	if err := checkOrder(version, previousVersion, found); err != nil {
		return err
	}
	change := fmt.Sprintf("T3 %s -> %s", previousVersion, version)

	if err := h.checkOutside(running); err != nil {
		return err
	}
	if err := h.checkIdle(ctx, running); err != nil {
		return err
	}
	// A server that is off changes its database at its next start, so that
	// one is copied too.
	all := h.config.Instances
	var off []Instance
	for _, instance := range all {
		if !slices.Contains(running, instance) {
			off = append(off, instance)
		}
	}
	if err := h.checkSpace(all); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(h.config.Profile), 0o755); err != nil {
		return err
	}

	// From here on an interruption no longer counts: stopping halfway would
	// leave the servers off.
	ctx = context.WithoutCancel(ctx)
	saved := h.newBackup()
	details := describe(change, previous, bundle, saved, running, ran)
	for _, instance := range off {
		details += "\nserver: " + instance.Unit + " in " + instance.userdata() + " was off"
	}
	if err := h.setUnfinished(ctx, details); err != nil {
		return err
	}
	// The steps since the last look can take long on a busy disk.
	_, err = h.stamps(ctx, off)
	if err == nil && !bypassed() {
		err = h.look(ctx, running)
	}
	if err != nil {
		if left := h.setFinished(ctx); left != nil {
			// Not a busyError: the note may still be there.
			return fmt.Errorf("%v, and %w", err, left)
		}
		return err
	}
	fmt.Printf("%s: stopping %s\n", change, strings.Join(units(running), " "))
	if err := h.stop(ctx, running); err != nil {
		return errors.Join(err, h.resume(ctx, running, known))
	}
	copied, err := h.stamps(ctx, all)
	if err != nil {
		return errors.Join(notBusy(err), h.resume(ctx, running, known))
	}
	// File times can be as coarse as a second. After this, a write either came
	// before the copy or shows in the second reading.
	time.Sleep(h.tick)
	if err := h.backup(ctx, saved, all); err != nil {
		return errors.Join(fmt.Errorf("backup: %w", err), h.resume(ctx, running, known))
	}
	// It counts as failed until it works, so that an update that is cut off
	// here is not repeated either.
	undo := func(err error) error {
		return errors.Join(err, h.removeBackup(ctx, saved), h.setFailed(ctx, bundle, failedBefore), h.resume(ctx, running, known))
	}
	if err := h.setFailed(ctx, bundle, true); err != nil {
		return undo(err)
	}
	// The copy is only worth something if the databases are still what they
	// were when it began.
	now, err := h.stamps(ctx, all)
	if err != nil {
		return undo(notBusy(err))
	}
	if !slices.Equal(copied, now) {
		return undo(errors.New("a database changed during the backup"))
	}
	if err := h.setProfile(ctx, bundle); err != nil {
		if previous != "" {
			if back := h.setProfile(ctx, previous); back != nil {
				return errors.Join(err, back)
			}
		}
		// The command can fail after it changed the profile.
		if now, unread := h.currentBundle(); unread != nil || now != previous {
			return errors.Join(err, unread, fmt.Errorf("the profile now holds %q", now))
		}
		return undo(err)
	}
	if err := h.replace(ctx, version, running); err != nil {
		return fmt.Errorf("%s failed and stays as it is, with the details in %s: %w", change, h.statePath(unfinishedFile), err)
	}
	fmt.Printf("%s: running %d of %d servers.\n", change, len(running), len(all))
	if len(running) > 0 {
		h.record(running, change)
	}
	if err := h.setFailed(ctx, bundle, false); err != nil {
		return fmt.Errorf("T3 Code %s runs, but %w", version, err)
	}
	// Damage keeps the note, so that no later update removes the last good
	// backup before a person has looked.
	if err := verify(ctx, saved, all); err != nil {
		err = fmt.Errorf("T3 Code %s runs, but %w; backup in %s", version, err, saved)
		return errors.Join(err, h.setUnfinished(ctx, details+"\n"+err.Error()))
	}
	// Only a checked backup makes an older one unneeded.
	return errors.Join(h.prune(ctx, saved), h.setFinished(ctx))
}

// versions returns what each server runs, and "" for one without a process. One that does not answer is an error: without its version nothing
// here is safe, and restarting it is up to a person.
func (h *host) versions(ctx context.Context, instances []Instance) ([]string, error) {
	ran := make([]string, len(instances))
	for index, instance := range instances {
		pid, err := h.property(ctx, instance.Unit, "MainPID")
		if err != nil {
			return nil, err
		}
		if pid == "0" {
			continue
		}
		if ran[index], err = h.serverVersion(ctx, instance); err != nil {
			return nil, err
		}
	}
	return ran, nil
}

// checkOrder refuses to go back in time: a database changed by a newer
// version does not work with an older one. That holds for the new version,
// and for the profile's, which is the way back after a failed update.
func checkOrder(version, profile string, running []string) error {
	if profile == "none" || os.Getenv("T3CODE_ALLOW_DOWNGRADE") == "1" {
		return nil
	}
	older, err := isOlder(version, profile)
	if err != nil {
		return err
	}
	if older {
		return fmt.Errorf("refusing to go back from T3 Code %s to %s without T3CODE_ALLOW_DOWNGRADE=1", profile, version)
	}
	for _, found := range running {
		older, err := isOlder(profile, found)
		if err != nil {
			return err
		}
		if older {
			return fmt.Errorf("refusing to continue without T3CODE_ALLOW_DOWNGRADE=1: a server runs T3 Code %s, but the profile holds the older %s", found, profile)
		}
	}
	return nil
}

// describe is what a person needs to know after an update that did not finish.
func describe(change, previous, bundle, saved string, instances []Instance, ran []string) string {
	lines := []string{change, "old bundle: " + previous, "new bundle: " + bundle, "backup: " + saved}
	for index, instance := range instances {
		lines = append(lines, "server: "+instance.Unit+" in "+instance.userdata()+" ran "+ran[index])
	}
	return strings.Join(lines, "\n")
}

// resume starts servers again after an update that did not get to change
// anything: those known to have run what the profile holds, on the same
// database. The others stay off, because there is no backup of theirs.
func (h *host) resume(ctx context.Context, stopped, known []Instance) error {
	ctx, cancel := context.WithTimeout(ctx, h.startLimit)
	defer cancel()
	if err := h.start(ctx, known); err != nil {
		return err
	}
	if len(known) < len(stopped) {
		return fmt.Errorf("not every server was started again, because the profile's version may be new to its database: only %q", units(known))
	}
	return h.setFinished(ctx)
}

// notBusy keeps the text of an error that no longer means "try again later",
// because the servers were stopped already.
func notBusy(err error) error { return errors.New(err.Error()) }

// stamps returns what the kernel knows of each database file. It returns a
// busyError unless the servers are all off; one that is still stopping is not.
// Two equal answers mean that nothing was written in between, whoever ran,
// except within the tick after the first one: every write sets a file's times.
func (h *host) stamps(ctx context.Context, instances []Instance) ([]string, error) {
	var stamps []string
	for _, instance := range instances {
		state, err := h.property(ctx, instance.Unit, "ActiveState")
		if err != nil {
			return nil, err
		}
		if state != "inactive" && state != "failed" {
			return nil, busyError{fmt.Sprintf("%s is %s although it was off", instance.Unit, state)}
		}
		files, err := databaseFiles(instance.userdata())
		if err != nil {
			return nil, err
		}
		for _, file := range files {
			var stat syscall.Stat_t
			if err := syscall.Stat(file, &stat); err != nil {
				return nil, fmt.Errorf("%s: %w", file, err)
			}
			stamps = append(stamps, fmt.Sprint(file, stat.Ino, stat.Size, stat.Mtim, stat.Ctim))
		}
	}
	return stamps, nil
}

// checkOutside refuses to run inside one of the servers' units, where stopping
// the server would end this command halfway.
func (h *host) checkOutside(instances []Instance) error {
	text, err := os.ReadFile(filepath.Join(h.proc, "self/cgroup"))
	if err != nil {
		return err
	}
	for _, part := range strings.FieldsFunc(string(text), func(r rune) bool { return r == '/' || r == '\n' }) {
		for _, instance := range instances {
			if part == instance.Unit {
				return fmt.Errorf("this command runs inside %s; run it as a unit of its own", instance.Unit)
			}
		}
	}
	return nil
}

// replace starts the servers and waits for the version, both within the limit.
func (h *host) replace(ctx context.Context, version string, instances []Instance) error {
	if len(instances) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, h.startLimit)
	defer cancel()
	if err := h.start(ctx, instances); err != nil {
		return err
	}
	return h.waitFor(ctx, version, instances)
}

// waitFor waits until every server answers with the version and still runs a
// little later. A server that keeps crashing or was turned off ends the wait
// early, so that a shutdown of the host does not have to wait for this.
func (h *host) waitFor(ctx context.Context, version string, instances []Instance) error {
	confirm := false
	for {
		last := error(nil)
		for _, instance := range instances {
			restarts, err := h.restarts(ctx, instance.Unit)
			if err != nil {
				return err
			}
			state, err := h.property(ctx, instance.Unit, "ActiveState")
			if err != nil {
				return err
			}
			if restarts >= 3 {
				return fmt.Errorf("%s keeps stopping", instance.Unit)
			}
			if state != "active" && state != "activating" {
				return fmt.Errorf("%s is %s", instance.Unit, state)
			}
			found, err := h.serverVersion(ctx, instance)
			if err == nil && found != version {
				err = fmt.Errorf("%s runs %s instead of %s", instance.Unit, found, version)
			}
			if err == nil && state != "active" {
				// It answers, but its start can still fail.
				err = fmt.Errorf("%s is still %s", instance.Unit, state)
			}
			last = errors.Join(last, err)
		}
		if last == nil && confirm {
			return nil
		}
		confirm = last == nil
		pause := h.poll
		if confirm {
			pause = h.settle
		}
		select {
		case <-ctx.Done():
			return errors.Join(fmt.Errorf("no answer from T3 Code %s in time", version), last)
		case <-time.After(pause):
		}
	}
}

// record appends the restart to the log that agents read after losing
// background work. A failure here never fails the update.
func (h *host) record(instances []Instance, change string) {
	if h.config.RestartLog == "" {
		return
	}
	err := os.MkdirAll(filepath.Dir(h.config.RestartLog), 0o755)
	if err == nil {
		var file *os.File
		file, err = os.OpenFile(h.config.RestartLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			_, err = fmt.Fprintf(file, "%s\tt3-update\t%s\t%s\n",
				time.Now().UTC().Format("2006-01-02T15:04:05.000000Z"), strings.Join(units(instances), " "), change)
			err = errors.Join(err, file.Close())
		}
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Could not record the restart: %v\n", err)
	}
}
