package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// settings are the host's, in agent-screen/config.json of its configuration
// directories.
type settings struct {
	// BusyFile exists while the computer should be left alone, such as during
	// a game. No new screen starts then.
	BusyFile  string `json:"busyFile"`
	Screens   int    `json:"screens"`
	MemoryMax string `json:"memoryMax"`
	CPUQuota  string `json:"cpuQuota"`
}

func readSettings() (settings, error) {
	s := settings{Screens: 3, MemoryMax: "4G", CPUQuota: "400%"}
	dir, err := os.UserConfigDir()
	if err != nil {
		return s, err
	}
	content, err := os.ReadFile(filepath.Join(dir, "agent-screen", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return s, err
	}
	if err := json.Unmarshal(content, &s); err != nil {
		return s, fmt.Errorf("agent-screen/config.json: %w", err)
	}
	return s, nil
}

// start runs the screen as a service of its own, apart from the agent's
// process, and waits until it answers.
func (s screen) start(o options) error {
	settings, err := readSettings()
	if err != nil {
		return err
	}
	dir := filepath.Dir(s.runtime)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Two starts at once would each count the other as not there yet.
	lock, err := os.OpenFile(filepath.Join(dir, ".lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	running := 0
	for _, other := range screensIn(dir) {
		if other.id == s.id {
			if _, err := s.ask(request{Op: "ping"}); err == nil {
				return nil // another start was faster
			}
			continue
		}
		there, err := other.exists()
		if err != nil {
			return err
		}
		if there {
			running++
		}
	}
	if running >= settings.Screens {
		return fmt.Errorf("%d screens are in use, which is the limit. Try again later, or look at \"agent-screen list\"", running)
	}

	// Not in TMPDIR, which nix-shell deletes when it ends. The screen goes on.
	if err := s.awaitEnd(); err != nil {
		return err
	}
	// Last, since all of the above can take time.
	if err := settings.checkBusy(); err != nil {
		return err
	}

	work, err := os.MkdirTemp("/tmp", "agent-screen-")
	if err != nil {
		return err
	}
	args, err := s.unitArgs(o, settings, work)
	if err != nil {
		return errors.Join(err, os.RemoveAll(work))
	}
	if output, err := exec.Command("systemd-run", args...).CombinedOutput(); err != nil {
		return errors.Join(fmt.Errorf("start the screen: %w\n%s", err, output), os.RemoveAll(work))
	}
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := s.ask(request{Op: "ping"}); err == nil {
			return nil
		}
		if exec.Command("systemctl", "--user", "--quiet", "is-active", s.unit()).Run() != nil {
			break
		}
	}
	_ = s.stop()
	return fmt.Errorf("the screen did not start, see journalctl --user --unit %s", s.unit())
}

func (s screen) unit() string { return "agent-screen-" + s.id + ".service" }

// state is systemd's word for the screen, which also counts if the screen does
// not answer: inactive or failed if there is none, and deactivating while it
// closes its programs.
func (s screen) state() (string, error) {
	output, err := exec.Command("systemctl", "--user", "show", "--property", "ActiveState", "--value", s.unit()).Output()
	if err != nil {
		return "", fmt.Errorf("ask systemd for the screen: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (s screen) exists() (bool, error) {
	state, err := s.state()
	return state != "inactive" && state != "failed", err
}

// awaitEnd waits for a screen that is closing, since its name is taken until
// then. It leaves a running one alone, which may hold unsaved work.
func (s screen) awaitEnd() error {
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		state, err := s.state()
		if err != nil {
			return err
		}
		switch state {
		case "inactive", "failed":
			return nil
		case "deactivating":
		default:
			return errors.New(`the screen runs but does not answer. Try again, or end it and its programs with "agent-screen stop"`)
		}
	}
	return errors.New("the last screen does not finish closing")
}

// stop waits until the screen's programs have ended and its files are gone.
func (s screen) stop() error {
	output, err := exec.Command("systemctl", "--user", "stop", s.unit()).CombinedOutput()
	if err != nil {
		return fmt.Errorf("stop the screen: %w\n%s", err, output)
	}
	return nil
}

func (s settings) checkBusy() error {
	if s.BusyFile == "" {
		return nil
	}
	_, err := os.Stat(s.BusyFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("cannot tell if the computer is in use: %w", err)
	}
	return errors.New("the computer is in use for a game or a stream, so no new screen starts. Try again later, or do the rest first")
}

func (s screen) unitArgs(o options, settings settings, work string) ([]string, error) {
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	rm, err := exec.LookPath("rm")
	if err != nil {
		return nil, err
	}
	sandbox, err := s.sandboxArgs()
	if err != nil {
		return nil, err
	}
	args := []string{
		"--user", "--quiet", "--collect", "--unit", s.unit(), "--description", "Private screen of an agent",
		"--property", "Type=exec",
		"--property", "RuntimeDirectory=agent-screen/" + s.id,
		"--property", "RuntimeDirectoryMode=0700",
		"--property", "ExecStopPost=" + rm + " -rf -- " + work,
		"--property", "MemoryMax=" + settings.MemoryMax,
		"--property", "CPUQuota=" + settings.CPUQuota,
		"--property", "CPUWeight=20",
		"--property", "Nice=10",
		"--property", "TasksMax=2048",
		"--property", "TimeoutStopSec=10",
		"--setenv", "AGENT_SCREEN_TOOLS=" + os.Getenv("AGENT_SCREEN_TOOLS"),
		"--",
	}
	args = append(args, sandbox...)
	return append(args, self, "-size", o.size, "-idle", o.idle.String(), "-work", work, "serve"), nil
}

// sandboxArgs hides what leads to the desktop: its sockets, sound, graphics
// cards, input devices, and the profiles of its browsers. This keeps mistakes
// apart from the desktop. It is no defence against a program that means harm.
func (s screen) sandboxArgs() ([]string, error) {
	bwrap, err := tool("bwrap")
	if err != nil {
		return nil, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	args := []string{
		bwrap, "--die-with-parent", "--dev-bind", "/", "/", "--dev", "/dev",
		"--bind", s.runtime, filepath.Dir(filepath.Dir(s.runtime)),
	}
	hidden := []string{"/tmp/.X11-unix", "/run/dbus"}
	for _, profile := range []string{
		".mozilla", ".zen", ".thunderbird", ".config/mozilla", ".config/zen", ".config/BraveSoftware", ".config/chromium", ".config/google-chrome",
	} {
		hidden = append(hidden, filepath.Join(home, profile))
	}
	for _, path := range hidden {
		// Only what is there, since bwrap would create the rest outside too.
		if path, err := filepath.EvalSymlinks(path); err == nil {
			args = append(args, "--tmpfs", path)
		}
	}
	return append(args, "--"), nil
}
