package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// swayConfig: one screen, no decorations, and the number of its X display in a
// file, since only sway's own children learn it.
const swayConfig = `xwayland enable
output HEADLESS-1 mode %dx%d@60Hz position 0 0 background #204060 solid_color
default_border none
default_floating_border none
focus_follows_mouse no
focus_on_window_activation focus
exec printf %%s "$DISPLAY" > "$XDG_RUNTIME_DIR/x-display"
`

// busConfig is a session bus that starts no services. The usual one would
// start a keyring, portals and notifications on behalf of the desktop's user.
const busConfig = `<!DOCTYPE busconfig PUBLIC "-//freedesktop//DTD D-Bus Bus Configuration 1.0//EN" "http://www.freedesktop.org/standards/dbus/1.0/busconfig.dtd">
<busconfig>
  <type>session</type>
  <listen>unix:path=%s</listen>
  <policy context="default">
    <allow send_destination="*" eavesdrop="true"/>
    <allow eavesdrop="true"/>
    <allow own="*"/>
  </policy>
</busconfig>
`

// maxRecording ends a recording that nobody stops.
const maxRecording = 5 * time.Minute

type request struct {
	Op    string
	Text  string   `json:",omitempty"` // type
	Keys  []stroke `json:",omitempty"` // key
	Steps []step   `json:",omitempty"` // mouse
	Argv  []string `json:",omitempty"` // open
	Dir   string   `json:",omitempty"`
	Env   []string `json:",omitempty"`
	Wait  time.Duration
}

type response struct {
	Error         string `json:",omitempty"`
	Text          string `json:",omitempty"`
	Width, Height int
}

// server is the process that lives as long as its screen.
type server struct {
	runtime, work string
	width, height int
	idle          time.Duration
	wl            *wayland
	stop          context.CancelFunc

	inputLock sync.Mutex // one series of mouse steps or keys at a time

	openLock sync.Mutex // one program at a time, so that a new window is its own
	apps     int

	recordLock sync.Mutex // guards what follows
	recorder   *exec.Cmd
	recorded   chan error
	recording  time.Time // since when

	mu     sync.Mutex // guards what follows, and is never held for long
	used   time.Time
	active int // requests in progress
}

func serve(width, height int, idle time.Duration, work string) error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	s := &server{
		runtime: os.Getenv("XDG_RUNTIME_DIR"), work: work,
		width: width, height: height, idle: idle, stop: cancel, used: time.Now(),
	}
	if s.runtime == "" || work == "" {
		return errors.New("serve needs XDG_RUNTIME_DIR and -work")
	}
	for _, dir := range []string{s.config(), s.cache()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	ended := make(chan error, 2)
	if err := s.startBus(ctx, ended); err != nil {
		return err
	}
	if err := s.startSway(ctx, ended); err != nil {
		return err
	}

	listener, err := net.Listen("unix", s.path("control"))
	if err != nil {
		return err
	}
	defer listener.Close()
	go s.accept(listener)
	go s.watchIdle(ctx)

	select {
	case <-ctx.Done():
		return nil
	case err := <-ended:
		return err
	case <-s.wl.closed:
		return s.wl.failure()
	}
}

func (s *server) path(name string) string { return filepath.Join(s.runtime, name) }
func (s *server) config() string          { return filepath.Join(s.work, "config") }
func (s *server) cache() string           { return filepath.Join(s.work, "cache") }

func (s *server) startBus(ctx context.Context, ended chan error) error {
	config := s.path("bus.conf")
	if err := os.WriteFile(config, fmt.Appendf(nil, busConfig, s.path("bus")), 0o600); err != nil {
		return err
	}
	return s.startPart(ctx, ended, "dbus-daemon", "--nofork", "--nopidfile", "--config-file="+config)
}

func (s *server) startSway(ctx context.Context, ended chan error) error {
	config := s.path("sway.conf")
	if err := os.WriteFile(config, fmt.Appendf(nil, swayConfig, s.width, s.height), 0o600); err != nil {
		return err
	}
	// sway refuses to start where NVIDIA's driver is loaded, even if it uses no
	// graphics card, as here.
	if err := s.startPart(ctx, ended, "sway", "--unsupported-gpu", "--config", config); err != nil {
		return err
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		select {
		case err := <-ended:
			return err
		default:
		}
		if s.display("x-display") != "" {
			if name := s.waylandDisplay(); name != "" {
				wl, err := dialWayland(s.path(name), s.width, s.height)
				s.wl = wl
				return err
			}
		}
		if time.Now().After(deadline) {
			return errors.New("sway did not start in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// startPart starts a program the screen cannot do without. It ends with ctx.
func (s *server) startPart(ctx context.Context, ended chan error, name string, args ...string) error {
	path, err := tool(name)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(withoutDesktop(os.Environ()),
		"XDG_RUNTIME_DIR="+s.runtime,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+s.path("bus"),
		"SWAYSOCK="+s.path("sway.sock"),
		// No output, graphics card or input device of this computer.
		"WLR_BACKENDS=headless",
		"WLR_RENDERER=pixman",
		"WLR_LIBINPUT_NO_DEVICES=1",
	)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { ended <- fmt.Errorf("%s ended: %v", name, cmd.Wait()) }()
	return nil
}

func (s *server) display(file string) string {
	content, err := os.ReadFile(s.path(file))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(content))
}

func (s *server) waylandDisplay() string {
	locks, _ := filepath.Glob(s.path("wayland-*.lock"))
	if len(locks) == 0 {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(locks[0]), ".lock")
}

// appEnv is the caller's environment, with this screen in place of the
// desktop. Settings and caches are new ones, so that a browser or an Electron
// app neither joins the one that runs on the desktop nor sees what it stored.
func (s *server) appEnv(caller []string) []string {
	return append(withoutDesktop(caller),
		"XDG_RUNTIME_DIR="+s.runtime,
		"DBUS_SESSION_BUS_ADDRESS=unix:path="+s.path("bus"),
		"XDG_CONFIG_HOME="+s.config(),
		"XDG_CACHE_HOME="+s.cache(),
		"XDG_SESSION_TYPE=wayland",
		"XDG_CURRENT_DESKTOP=sway",
		"WAYLAND_DISPLAY="+s.waylandDisplay(),
		"DISPLAY="+s.display("x-display"),
		"SWAYSOCK="+s.path("sway.sock"),
	)
}

// withoutDesktop drops the variables that lead to the desktop, or to a browser
// profile.
func withoutDesktop(env []string) []string {
	var kept []string
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		switch name {
		case "WAYLAND_DISPLAY", "WAYLAND_SOCKET", "DISPLAY", "XAUTHORITY", "SWAYSOCK", "I3SOCK",
			"DBUS_SESSION_BUS_ADDRESS", "PULSE_SERVER", "PIPEWIRE_REMOTE", "NOTIFY_SOCKET",
			"XDG_RUNTIME_DIR", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_CURRENT_DESKTOP", "XDG_SESSION_TYPE",
			"XDG_SESSION_DESKTOP", "XDG_SESSION_ID", "XDG_SEAT", "XDG_VTNR", "DESKTOP_SESSION",
			"XDG_ACTIVATION_TOKEN", "DESKTOP_STARTUP_ID",
			"CHROME_USER_DATA_DIR", "CHROME_CONFIG_HOME", "XRE_PROFILE_PATH", "XRE_PROFILE_LOCAL_PATH":
			continue
		}
		if !strings.HasPrefix(name, "HYPRLAND_") {
			kept = append(kept, entry)
		}
	}
	return kept
}

func (s *server) accept(listener net.Listener) {
	for {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		go s.answer(conn)
	}
}

func (s *server) answer(conn net.Conn) {
	defer conn.Close()
	var r request
	if err := json.NewDecoder(conn).Decode(&r); err != nil {
		return
	}
	if r.Op != "list" { // looking at all screens uses none of them
		s.use(1)
		defer s.use(-1)
	}
	text, err := s.handle(r)
	answer := response{Text: text, Width: s.width, Height: s.height}
	if err != nil {
		answer.Error = err.Error()
	}
	_ = json.NewEncoder(conn).Encode(answer)
	if r.Op == "stop" {
		s.stop()
	}
}

func (s *server) handle(r request) (string, error) {
	switch r.Op {
	case "ping", "stop":
		return s.waylandDisplay(), nil
	case "list":
		s.mu.Lock()
		defer s.mu.Unlock()
		return fmt.Sprintf("last used %s ago", time.Since(s.used).Round(time.Second)), nil
	case "mouse":
		s.inputLock.Lock()
		defer s.inputLock.Unlock()
		return "", s.wl.mouse(r.Steps)
	case "type":
		s.inputLock.Lock()
		defer s.inputLock.Unlock()
		return "", s.wl.typeText(r.Text)
	case "key":
		s.inputLock.Lock()
		defer s.inputLock.Unlock()
		return "", s.wl.press(r.Keys)
	case "windows":
		windows, err := listWindows(s.path("sway.sock"))
		return describe(windows), err
	case "open":
		return s.open(r)
	case "record":
		return "", s.startRecording()
	case "recorded":
		return s.stopRecording()
	}
	return "", fmt.Errorf("unknown request %q", r.Op)
}

// use counts a request in or out.
func (s *server) use(change int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.active += change
	s.used = time.Now()
}

func (s *server) unused() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active == 0 && time.Since(s.used) > s.idle
}

func (s *server) watchIdle(ctx context.Context) {
	ticker := time.NewTicker(min(s.idle/4, 30*time.Second))
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if s.unused() {
				fmt.Println("stopping: not used for", s.idle)
				s.stop()
				return
			}
		}
	}
}

// open starts a program and waits for its window, so that the caller needs no
// waiting of its own.
func (s *server) open(r request) (string, error) {
	if len(r.Argv) == 0 {
		return "", errors.New("nothing to open")
	}
	s.openLock.Lock()
	defer s.openLock.Unlock()
	before, err := listWindows(s.path("sway.sock"))
	if err != nil {
		return "", err
	}
	s.apps++
	logPath := filepath.Join(s.work, fmt.Sprintf("app-%d.log", s.apps))
	log, err := os.Create(logPath)
	if err != nil {
		return "", err
	}
	defer log.Close()
	cmd := exec.Command(r.Argv[0], r.Argv[1:]...)
	cmd.Dir, cmd.Env = r.Dir, s.appEnv(r.Env)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	deadline := time.Now().Add(r.Wait)
	for time.Now().Before(deadline) {
		select {
		case err := <-exited:
			if err != nil {
				return "", fmt.Errorf("the program ended: %v\n%s", err, tail(logPath, 20))
			}
			// It may have passed the work on, as a browser does to the one that runs.
			exited = nil
			deadline = time.Now().Add(min(r.Wait, 2*time.Second))
		case <-time.After(100 * time.Millisecond):
		}
		windows, err := listWindows(s.path("sway.sock"))
		if err != nil {
			return "", err
		}
		if hasNew(before, windows) {
			time.Sleep(500 * time.Millisecond) // its first picture, and its size
			windows, err = listWindows(s.path("sway.sock"))
			return describe(windows) + "\noutput: " + logPath, err
		}
	}
	windows, err := listWindows(s.path("sway.sock"))
	if err != nil {
		return "", err
	}
	note := "no new window after " + r.Wait.String()
	if exited == nil {
		note = "the program ended without a window of its own"
	}
	return fmt.Sprintf("%s\n%s\noutput: %s\n%s", describe(windows), note, logPath, tail(logPath, 20)), nil
}

func hasNew(before, now []window) bool {
	known := map[int64]bool{}
	for _, w := range before {
		known[w.ID] = true
	}
	for _, w := range now {
		if !known[w.ID] && w.Width > 0 {
			return true
		}
	}
	return false
}

func tail(path string, lines int) string {
	content, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	all := strings.Split(strings.TrimSpace(string(content)), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}

// startRecording records without loss. Its colours are only right this way:
// wf-recorder's usual video has white as grey, and no note of what it holds.
func (s *server) startRecording() error {
	s.recordLock.Lock()
	defer s.recordLock.Unlock()
	if s.recorder != nil {
		return errors.New("already recording")
	}
	path, err := tool("wf-recorder")
	if err != nil {
		return err
	}
	if err := os.Remove(s.rawRecording()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	log, err := os.Create(filepath.Join(s.work, "recorder.log"))
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.Command(path, "--overwrite", "--no-damage", "--framerate", "30",
		"--codec", "libx264rgb", "--pixel-format", "bgr24", "--codec-param", "crf=0", "--codec-param", "preset=ultrafast",
		"--file", s.rawRecording())
	cmd.Env = s.appEnv(os.Environ())
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	s.recorder, s.recorded = cmd, done
	time.AfterFunc(maxRecording, func() { _ = cmd.Process.Signal(syscall.SIGINT) })

	// The file is there from the first picture on, and empty for a while longer.
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if _, err := os.Stat(s.rawRecording()); err == nil {
			s.recording = time.Now()
			return nil
		}
	}
	_ = cmd.Process.Kill()
	s.recorder = nil
	return fmt.Errorf("the recorder did not start\n%s", tail(log.Name(), 20))
}

func (s *server) rawRecording() string { return filepath.Join(s.work, "recording.mkv") }

// stopRecording answers with the file of the finished video. It is made here
// and not by the caller, since only the screen has limits on its use of the
// processor.
func (s *server) stopRecording() (string, error) {
	s.recordLock.Lock()
	defer s.recordLock.Unlock()
	if s.recorder == nil {
		return "", errors.New("not recording")
	}
	recorder := s.recorder
	s.recorder = nil
	// The recorder holds its first pictures back, and ends with an empty file
	// if it is stopped before that.
	time.Sleep(time.Until(s.recording.Add(500 * time.Millisecond)))
	_ = recorder.Process.Signal(syscall.SIGINT)
	select {
	case err := <-s.recorded:
		if err != nil {
			return "", fmt.Errorf("the recorder failed: %v\n%s", err, tail(filepath.Join(s.work, "recorder.log"), 20))
		}
	case <-time.After(30 * time.Second):
		_ = recorder.Process.Kill()
		return "", errors.New("the recorder did not finish")
	}
	// A file of its own, since the caller may still copy it when the next
	// recording ends. It goes with the screen.
	video, err := os.CreateTemp(s.work, "recording-*.mp4")
	if err != nil {
		return "", err
	}
	defer video.Close()
	return video.Name(), convert(s.rawRecording(), video.Name())
}

// convert makes the video that browsers and forges play, in the colours of the
// screen.
func convert(from, to string) error {
	path, err := tool("ffmpeg")
	if err != nil {
		return err
	}
	output, err := exec.Command(path, "-nostdin", "-v", "error", "-y", "-i", from,
		// H.264 in this form needs an even width and height.
		"-vf", "crop=trunc(iw/2)*2:trunc(ih/2)*2,scale=out_color_matrix=bt709:out_range=tv,format=yuv420p",
		"-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-color_range", "tv",
		"-c:v", "libx264", "-crf", "18", "-movflags", "+faststart", to).CombinedOutput()
	if err != nil {
		return fmt.Errorf("convert the recording: %w\n%s", err, output)
	}
	return nil
}
