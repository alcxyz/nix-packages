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

const (
	// This tool's backups have this prefix and a time as their name. Pruning
	// removes nothing else.
	backupPrefix = "t3-update-"
	backupTime   = "20060102T150405"
	// partialSuffix marks one whose copy is not complete.
	partialSuffix = ".partial"
	// keepBackups counts those of earlier updates.
	keepBackups = 1
)

// databaseFiles returns the database in a directory and SQLite's companion
// files, as far as they exist.
func databaseFiles(directory string) ([]string, error) {
	var files []string
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		path := filepath.Join(directory, database+suffix)
		_, err := os.Stat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		files = append(files, path)
	}
	return files, nil
}

// checkSpace makes sure that a full copy of every database fits, with the
// same amount left for the new version's changes to it.
func (h *host) checkSpace(instances []Instance) error {
	var needed uint64
	for _, instance := range instances {
		files, err := databaseFiles(instance.userdata())
		if err != nil {
			return err
		}
		for _, file := range files {
			info, err := os.Stat(file)
			if err != nil {
				return err
			}
			needed += 2 * uint64(info.Size())
		}
	}
	var stat syscall.Statfs_t
	if err := syscall.Statfs(h.config.BackupDir, &stat); err != nil {
		return err
	}
	if free := stat.Bavail * uint64(stat.Bsize); free < needed {
		return fmt.Errorf("%d MB free for backups, %d MB needed", free>>20, needed>>20)
	}
	return nil
}

func copyFiles(ctx context.Context, files []string, directory string) error {
	if len(files) == 0 {
		return nil
	}
	// cp shares the blocks where the file system can and keeps the owner.
	args := append([]string{"--reflink=auto", "--preserve=all", "--target-directory=" + directory}, files...)
	_, err := output(ctx, "cp", args...)
	return err
}

func (h *host) newBackup() string {
	return filepath.Join(h.config.BackupDir, backupPrefix+time.Now().UTC().Format(backupTime+".000"))
}

// backup copies the databases of stopped servers onto the disk. The directory
// only gets its name once it is complete.
func (h *host) backup(ctx context.Context, directory string, instances []Instance) error {
	partial := directory + partialSuffix
	if err := os.Mkdir(partial, 0o700); err != nil {
		return err
	}
	if err := h.copyDatabases(ctx, partial, instances); err != nil {
		return errors.Join(err, os.RemoveAll(partial))
	}
	// This fails if the clock went back and an earlier backup has the name.
	if err := os.Rename(partial, directory); err != nil {
		return errors.Join(err, os.RemoveAll(partial))
	}
	if err := h.flush(ctx); err != nil {
		return errors.Join(err, os.RemoveAll(directory))
	}
	return nil
}

func (h *host) copyDatabases(ctx context.Context, directory string, instances []Instance) error {
	for _, instance := range instances {
		target := filepath.Join(directory, instance.Unit)
		if err := os.Mkdir(target, 0o700); err != nil {
			return err
		}
		files, err := databaseFiles(instance.userdata())
		if err != nil {
			return err
		}
		if err := copyFiles(ctx, files, target); err != nil {
			return err
		}
	}
	return h.flush(ctx)
}

// removeBackup takes the name of a complete backup away before its contents.
func (h *host) removeBackup(ctx context.Context, directory string) error {
	partial := directory + partialSuffix
	if err := os.Rename(directory, partial); err != nil {
		return err
	}
	if err := h.flush(ctx); err != nil {
		return err
	}
	return os.RemoveAll(partial)
}

// verify checks the saved databases, which are what the servers ran on. T3
// Code keeps working with damaged pages, so nothing else would notice them.
func verify(ctx context.Context, directory string, instances []Instance) error {
	for _, instance := range instances {
		path := filepath.Join(directory, instance.Unit, database)
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		text, err := output(ctx, "nice", "sqlite3", path, "PRAGMA quick_check(1);")
		if err != nil {
			return fmt.Errorf("the database of %s cannot be checked: %w", instance.Unit, err)
		}
		if text != "ok" {
			return fmt.Errorf("the database of %s is damaged: %s", instance.Unit, text)
		}
	}
	return nil
}

// prune removes incomplete backups and all complete ones but the newest and
// this update's own, which has an earlier name if the clock went back.
func (h *host) prune(ctx context.Context, own string) error {
	entries, err := os.ReadDir(h.config.BackupDir)
	if err != nil {
		return err
	}
	var names []string
	for _, entry := range entries {
		stamp, ours := strings.CutPrefix(entry.Name(), backupPrefix)
		stamp, partial := strings.CutSuffix(stamp, partialSuffix)
		if _, err := time.Parse(backupTime, stamp); !ours || err != nil || !entry.IsDir() {
			continue
		}
		if entry.Name() == filepath.Base(own) {
			continue
		}
		if !partial {
			names = append(names, entry.Name())
		} else if err := os.RemoveAll(filepath.Join(h.config.BackupDir, entry.Name())); err != nil {
			return err
		}
	}
	slices.Sort(names)
	for len(names) > keepBackups {
		if err := h.removeBackup(ctx, filepath.Join(h.config.BackupDir, names[0])); err != nil {
			return err
		}
		names = names[1:]
	}
	return nil
}
