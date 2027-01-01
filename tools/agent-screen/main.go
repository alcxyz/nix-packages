// Command agent-screen gives an agent a screen of its own, apart from the
// desktop of the person at the computer.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

var version = "dev"

const usage = `agent-screen gives you a screen of your own. It shows nothing on the desktop.

  agent-screen open URL             open a page in a browser without any sign-ins
  agent-screen open PROGRAM [ARG..] start a program, and wait for its window
  agent-screen windows              list the windows
  agent-screen shot FILE.png        take a picture of the screen
  agent-screen click X Y [right|middle]
  agent-screen double-click X Y
  agent-screen move X Y
  agent-screen drag X Y X2 Y2 [X3 Y3 ..]
  agent-screen down X Y, agent-screen up X Y   a drag in parts
  agent-screen scroll X Y NOTCHES   positive scrolls down
  agent-screen type TEXT
  agent-screen key KEYS ..          such as ctrl+l, Return or shift+Tab
  agent-screen record start
  agent-screen record stop FILE.mp4 H.264 that plays everywhere, 5 minutes at most
  agent-screen stop                 close the screen and its programs
  agent-screen list                 list all screens

X and Y are pixels in the picture that shot takes. "open" starts the screen if
there is none. It belongs to this thread and stops after 30 minutes without use.
Give a helper agent its own with -name. Programs come from your PATH, so a
nix-shell works. There is no sound and no graphics card. TEXT shows in the list
of processes, so never type a secret.

DISPLAY in your shell may be the desktop of the person at the computer. Do not
use it instead, also not when no screen starts because of a game or a stream.
Go on with other work, and say what you could not check.

Options, before the command:
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "agent-screen:", err)
		os.Exit(1)
	}
}

// options come before the command.
type options struct {
	name, size, work string
	idle, wait       time.Duration
	webgl            bool
}

func run(args []string) error {
	flags := flag.NewFlagSet("agent-screen", flag.ContinueOnError)
	var o options
	flags.StringVar(&o.name, "name", "", "use this screen in place of the thread's own")
	flags.StringVar(&o.size, "size", "1280x800", "size of a new screen")
	flags.DurationVar(&o.wait, "wait", 20*time.Second, "how long open waits for a window")
	flags.DurationVar(&o.idle, "idle", 30*time.Minute, "how long a new screen stays without use")
	flags.BoolVar(&o.webgl, "webgl", false, "start the browser with WebGL, only for pages you trust")
	flags.StringVar(&o.work, "work", "", "for serve, which start runs: the screen's own files")
	showVersion := flags.Bool("version", false, "print the version")
	flags.Usage = func() { fmt.Fprint(flags.Output(), usage); flags.PrintDefaults() }
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *showVersion {
		fmt.Println("agent-screen", version)
		return nil
	}
	if flags.NArg() == 0 {
		flags.Usage()
		return errors.New("no command")
	}
	width, height, err := parseSize(o.size)
	if err != nil {
		return err
	}
	if o.idle < time.Second {
		return errors.New("-idle must be at least a second")
	}
	command, rest := flags.Arg(0), flags.Args()[1:]
	switch command {
	case "serve":
		return serve(width, height, o.idle, o.work)
	case "list":
		return list()
	}
	s, err := findScreen(o.name)
	if err != nil {
		return err
	}
	return s.command(o, command, rest)
}

func parseSize(size string) (int, int, error) {
	w, h, _ := strings.Cut(size, "x")
	width, errW := strconv.Atoi(w)
	height, errH := strconv.Atoi(h)
	if errW != nil || errH != nil || width < 320 || height < 240 || width > 3840 || height > 2160 {
		return 0, 0, fmt.Errorf("size %q is not between 320x240 and 3840x2160", size)
	}
	return width, height, nil
}

// screen is one screen as its users see it.
type screen struct{ id, runtime string }

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,19}$`)

func screensDir() (string, error) {
	runtime := os.Getenv("XDG_RUNTIME_DIR")
	if runtime == "" {
		return "", errors.New("XDG_RUNTIME_DIR is not set")
	}
	return filepath.Join(runtime, "agent-screen"), nil
}

// findScreen picks the screen of this thread, or the named one.
func findScreen(name string) (screen, error) {
	dir, err := screensDir()
	if err != nil {
		return screen{}, err
	}
	if name != "" && !validName.MatchString(name) {
		return screen{}, fmt.Errorf("name %q may have 20 of a-z, 0-9 and -", name)
	}
	if name == "" {
		name = "default"
		for _, variable := range []string{"T3CODE_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID"} {
			if value := os.Getenv(variable); value != "" {
				name = fmt.Sprintf("%x", sha256.Sum256([]byte(value)))[:10]
				break
			}
		}
	}
	return screen{id: name, runtime: filepath.Join(dir, name)}, nil
}

func (s screen) command(o options, command string, args []string) error {
	switch command {
	case "start", "open":
		if command == "open" && len(args) == 0 {
			return errors.New("open needs a URL or a program")
		}
		if _, err := s.ask(request{Op: "ping"}); err != nil {
			if err := s.start(o); err != nil {
				return err
			}
		}
		if command == "open" {
			return s.open(o, args)
		}
		return nil
	case "windows":
		return s.print(request{Op: "windows"})
	case "stop":
		there, err := s.exists()
		if err != nil {
			return err
		}
		if !there {
			return errNoScreen
		}
		return s.stop()
	case "shot":
		return s.shot(args)
	case "type":
		if len(args) != 1 {
			return errors.New("type needs its text as one argument")
		}
		_, err := s.ask(request{Op: "type", Text: args[0]})
		return err
	case "key":
		if len(args) == 0 {
			return errors.New("key needs keys, such as ctrl+l")
		}
		strokes := make([]stroke, len(args))
		for i, keys := range args {
			var err error
			if strokes[i], err = parseKeys(keys); err != nil {
				return err
			}
		}
		_, err := s.ask(request{Op: "key", Keys: strokes})
		return err
	case "record":
		return s.record(args)
	}
	steps, err := mouseSteps(command, args)
	if err != nil {
		return err
	}
	_, err = s.ask(request{Op: "mouse", Steps: steps})
	return err
}

func (s screen) open(o options, args []string) error {
	if strings.Contains(args[0], "://") {
		browser, err := tool("chromium")
		if err != nil {
			return err
		}
		command := []string{browser, "--no-first-run", "--no-default-browser-check", "--password-store=basic", "--ozone-platform=wayland"}
		if o.webgl {
			// On the processor. Chromium warns against it for pages one does not trust.
			command = append(command, "--enable-unsafe-swiftshader")
		}
		args = append(command, args...)
	}
	// Looked up here, since the caller's PATH counts.
	path, err := exec.LookPath(args[0])
	if err != nil {
		return err
	}
	if args[0], err = filepath.Abs(path); err != nil {
		return err
	}
	dir, err := os.Getwd()
	if err != nil {
		return err
	}
	return s.print(request{Op: "open", Argv: args, Dir: dir, Env: os.Environ(), Wait: o.wait})
}

func (s screen) shot(args []string) error {
	if len(args) != 1 || filepath.Ext(args[0]) != ".png" {
		return errors.New("shot needs one file name that ends in .png")
	}
	answer, err := s.ask(request{Op: "ping"})
	if err != nil {
		return err
	}
	path, err := tool("grim")
	if err != nil {
		return err
	}
	cmd := exec.Command(path, args[0])
	cmd.Env = append(withoutDesktop(os.Environ()), "XDG_RUNTIME_DIR="+s.runtime, "WAYLAND_DISPLAY="+answer.Text)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}

func (s screen) record(args []string) error {
	switch {
	case len(args) == 1 && args[0] == "start":
		_, err := s.ask(request{Op: "record"})
		return err
	case len(args) == 2 && args[0] == "stop" && filepath.Ext(args[1]) == ".mp4":
		return s.stopRecording(args[1])
	}
	return errors.New(`record needs "start", or "stop" and a file name that ends in .mp4`)
}

func (s screen) stopRecording(path string) error {
	// The file comes first, since the recording cannot be fetched twice. It
	// takes its name last, so that a failure leaves an older video alone.
	to, err := os.CreateTemp(filepath.Dir(path), ".agent-screen-*.mp4")
	if err != nil {
		return err
	}
	defer os.Remove(to.Name())
	defer to.Close()
	answer, err := s.ask(request{Op: "recorded"})
	if err != nil {
		return err
	}
	from, err := os.Open(answer.Text)
	if err != nil {
		return err
	}
	defer from.Close()
	if _, err := io.Copy(to, from); err != nil {
		return err
	}
	if err := to.Close(); err != nil {
		return err
	}
	return os.Rename(to.Name(), path)
}

func (s screen) print(r request) error {
	answer, err := s.ask(r)
	if err != nil {
		return err
	}
	fmt.Println(answer.Text)
	return nil
}

var errNoScreen = errors.New(`no screen, "agent-screen open" starts one`)

func (s screen) ask(r request) (response, error) {
	conn, err := net.Dial("unix", filepath.Join(s.runtime, "control"))
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
		return response{}, errNoScreen
	}
	if err != nil {
		return response{}, err
	}
	defer conn.Close()
	if r.Op == "ping" || r.Op == "list" { // a screen that hangs must not hold up the others
		if err := conn.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
			return response{}, err
		}
	}
	if err := json.NewEncoder(conn).Encode(r); err != nil {
		return response{}, err
	}
	var answer response
	if err := json.NewDecoder(conn).Decode(&answer); err != nil {
		return response{}, fmt.Errorf("the screen gave no answer: %w", err)
	}
	if answer.Error != "" {
		return answer, errors.New(answer.Error)
	}
	return answer, nil
}

func list() error {
	dir, err := screensDir()
	if err != nil {
		return err
	}
	running := 0
	for _, s := range screensIn(dir) {
		there, err := s.exists()
		if err != nil {
			return err
		}
		if !there {
			continue
		}
		running++
		answer, err := s.ask(request{Op: "list"})
		if err != nil {
			fmt.Printf("%s  %v\n", s.id, err)
			continue
		}
		fmt.Printf("%s  %dx%d  %s\n", s.id, answer.Width, answer.Height, answer.Text)
	}
	if running == 0 {
		fmt.Println("no screens")
	}
	return nil
}

func screensIn(dir string) []screen {
	entries, _ := os.ReadDir(dir)
	var found []screen
	for _, entry := range entries {
		if entry.IsDir() {
			found = append(found, screen{id: entry.Name(), runtime: filepath.Join(dir, entry.Name())})
		}
	}
	return found
}

// tool finds a program the screen itself uses. The package names their
// directories, so they do not end up in the PATH of what runs on the screen.
func tool(name string) (string, error) {
	for _, dir := range filepath.SplitList(os.Getenv("AGENT_SCREEN_TOOLS")) {
		path := filepath.Join(dir, name)
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	return exec.LookPath(name)
}
