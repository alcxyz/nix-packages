package main

import (
	"fmt"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestLive runs a real screen, without the sandbox and the service around it.
// The package's build has the programs for it.
func TestLive(t *testing.T) {
	for _, name := range []string{"sway", "dbus-daemon", "grim", "wf-recorder", "ffmpeg", "wev"} {
		if _, err := tool(name); err != nil {
			t.Skip(err)
		}
	}
	// Short, since the path of a socket has little room.
	dir, err := os.MkdirTemp("", "as")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	runtime, work := filepath.Join(dir, "run"), filepath.Join(dir, "work")
	for _, path := range []string{runtime, work} {
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	s := screen{id: "test", runtime: runtime}
	ended := make(chan error, 1)
	go func() { ended <- serve(800, 600, 20*time.Second, work) }()
	eventually(t, "the screen starts", func() error { _, err := s.ask(request{Op: "ping"}); return err })

	// An empty screen has the background's colour, in the picture and the video.
	shot := filepath.Join(dir, "a.png")
	must(t, s.command(options{}, "shot", []string{shot}))
	file, err := os.Open(shot)
	must(t, err)
	defer file.Close()
	picture, err := png.Decode(file)
	must(t, err)
	r, g, b, _ := picture.At(400, 300).RGBA()
	if size := picture.Bounds().Size(); size.X != 800 || size.Y != 600 || r>>8 != 0x20 || g>>8 != 0x40 || b>>8 != 0x60 {
		t.Errorf("picture is %v with the colour %x %x %x", size, r>>8, g>>8, b>>8)
	}
	video := filepath.Join(dir, "a.mp4")
	must(t, s.command(options{}, "record", []string{"start"}))
	if err := s.command(options{}, "record", []string{"start"}); err == nil {
		t.Error("recorded twice at once")
	}
	time.Sleep(700 * time.Millisecond)
	if err := s.command(options{}, "record", []string{"stop", filepath.Join(dir, "missing", "a.mp4")}); err == nil {
		t.Error("recorded to a folder that is not there")
	}
	must(t, s.command(options{}, "record", []string{"stop", video}))
	if err := s.command(options{}, "record", []string{"stop", video}); err == nil {
		t.Error("stopped a recording twice")
	}
	info, err := os.Stat(video)
	must(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Errorf("others can read the video: %v", info.Mode())
	}
	must(t, s.command(options{}, "record", []string{"start"}))
	must(t, s.command(options{}, "record", []string{"stop", filepath.Join(dir, "b.mp4")}))
	if made, _ := filepath.Glob(filepath.Join(work, "recording-*.mp4")); len(made) != 2 {
		t.Errorf("two recordings share a file: %v", made)
	}
	ffmpeg, _ := tool("ffmpeg")
	pixel, err := exec.Command(ffmpeg, "-v", "error", "-i", video, "-frames:v", "1", "-vf", "format=rgb24,crop=1:1:400:300:exact=1", "-f", "rawvideo", "-").Output()
	must(t, err)
	for i, want := range []int{0x20, 0x40, 0x60} {
		if len(pixel) != 3 || max(int(pixel[i])-want, want-int(pixel[i])) > 3 {
			t.Fatalf("video has the colour %x", pixel)
		}
	}

	// wev prints the events it gets, and stdbuf has it do so at once.
	wev, _ := tool("wev")
	stdbuf, err := exec.LookPath("stdbuf")
	must(t, err)
	answer, err := s.ask(request{Op: "open", Argv: []string{stdbuf, "-oL", wev}, Dir: dir, Env: os.Environ(), Wait: 10 * time.Second})
	must(t, err)
	if !strings.Contains(answer.Text, "800x600 at 0,0") {
		t.Errorf("open answered %q", answer.Text)
	}
	if err := s.command(options{}, "drag", []string{"100", "100", "800", "300"}); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Error("dragged out of the screen:", err)
	}
	if log, _ := os.ReadFile(filepath.Join(work, "app-1.log")); strings.Contains(string(log), "(pressed)") {
		t.Error("the refused drag left the button down")
	}
	must(t, s.command(options{}, "drag", []string{"100", "100", "300", "200"}))
	must(t, s.command(options{}, "scroll", []string{"300", "200", "2"}))
	must(t, s.command(options{}, "type", []string{"øQ€"}))
	must(t, s.command(options{}, "key", []string{"ctrl+k"}))
	var events string
	for _, want := range []string{"state: 1 (pressed)", "x, y: 300.000000, 200.000000", "state: 0 (released)", "axis: 0 (vertical), value: 15.000000", "utf8: 'ø'", "utf8: '€'", "utf8: 'Q'", "sym: k"} {
		eventually(t, want, func() error {
			content, err := os.ReadFile(filepath.Join(work, "app-1.log"))
			events = string(content)
			if err == nil && !strings.Contains(events, want) {
				err = fmt.Errorf("wev did not see %q", want)
			}
			return err
		})
	}
	_, held, _ := strings.Cut(events, "state: 1 (pressed)")
	held, _, _ = strings.Cut(held, "state: 0 (released)")
	if moves := strings.Count(held, "motion"); moves < 20 {
		t.Errorf("%d moves while the button was down", moves)
	}

	// Two at once: each waits for its own window, also the slow one.
	opened := make(chan string, 2)
	for _, script := range []string{"sleep 1; exec wev", "exec wev"} {
		go func() {
			answer, err := s.ask(request{Op: "open", Argv: []string{"/bin/sh", "-c", script}, Dir: dir, Env: os.Environ(), Wait: 10 * time.Second})
			opened <- fmt.Sprint(strings.Count(answer.Text, "(wev)"), err)
		}()
	}
	if first, second := <-opened, <-opened; first != "2 <nil>" || second != "3 <nil>" {
		t.Errorf("windows after two programs at once: %s, %s", first, second)
	}

	t.Setenv("XDG_CACHE_HOME", "/desktop")
	answer, err = s.ask(request{Op: "open", Argv: []string{"/bin/sh", "-c", "echo $XDG_CONFIG_HOME $XDG_CACHE_HOME"}, Dir: dir, Env: os.Environ(), Wait: time.Second})
	must(t, err)
	if !strings.Contains(answer.Text, work+"/config "+work+"/cache") {
		t.Errorf("a program has the desktop's folders: %s", answer.Text)
	}
	if _, err := s.ask(request{Op: "open", Argv: []string{"/bin/sh", "-c", "echo broken; exit 3"}, Dir: dir, Wait: time.Second}); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Error("a program that fails does not say why:", err)
	}
	_, err = s.ask(request{Op: "stop"})
	must(t, err)
	select {
	case err := <-ended:
		must(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("the screen did not stop")
	}
	if err := s.command(options{}, "windows", nil); err != errNoScreen {
		t.Error(err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, what string, try func() error) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if err = try(); err == nil {
			return
		}
	}
	t.Fatalf("%s: %v", what, err)
}
