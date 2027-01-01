package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestMouseSteps(t *testing.T) {
	down, up := step{Kind: "down", Button: "left"}, step{Kind: "up", Button: "left"}
	good := map[string][]step{
		"move 1 2":         {{Kind: "move", X: 1, Y: 2}},
		"click 1 2":        {{Kind: "move", X: 1, Y: 2}, down, up},
		"click 1 2 right":  {{Kind: "move", X: 1, Y: 2}, {Kind: "down", Button: "right"}, {Kind: "up", Button: "right"}},
		"double-click 1 2": {{Kind: "move", X: 1, Y: 2}, down, up, down, up},
		"drag 1 2 3 4":     {{Kind: "move", X: 1, Y: 2}, down, {Kind: "glide", X: 3, Y: 4}, up},
		"drag 1 2 3 4 5 6": {{Kind: "move", X: 1, Y: 2}, down, {Kind: "glide", X: 3, Y: 4}, {Kind: "glide", X: 5, Y: 6}, up},
		"down 1 2":         {{Kind: "move", X: 1, Y: 2}, down},
		"up 3 4":           {{Kind: "glide", X: 3, Y: 4}, up},
		"scroll 1 2 -3":    {{Kind: "move", X: 1, Y: 2}, {Kind: "scroll", Amount: -3}},
	}
	for line, want := range good {
		words := strings.Fields(line)
		got, err := mouseSteps(words[0], words[1:])
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v", line, got, err)
		}
	}
	for _, line := range []string{"move", "move 1", "click 1 x", "click 1 2 side", "drag 1 2", "drag 1 2 3", "scroll 1 2", "scroll 1 2 101", "dance 1 2"} {
		words := strings.Fields(line)
		if got, err := mouseSteps(words[0], words[1:]); err == nil {
			t.Errorf("%s: no error, but %+v", line, got)
		}
	}
}

func TestParseKeys(t *testing.T) {
	good := map[string]stroke{
		"Return": {28, 0}, "enter": {28, 0}, "a": {30, 0}, "A": {30, shift}, "F5": {63, 0}, "?": {53, shift},
		"ctrl+l": {38, 4}, "Ctrl+Shift+t": {20, 4 | shift}, "shift+Tab": {15, shift}, "+": {13, shift}, "ctrl++": {13, 4 | shift}, "ctrl+-": {12, 4},
	}
	for keys, want := range good {
		if got, err := parseKeys(keys); err != nil || got != want {
			t.Errorf("%s: %v, %v", keys, got, err)
		}
	}
	for _, keys := range []string{"", "hyper+a", "ctrl+", "nokey", "ø"} {
		if got, err := parseKeys(keys); err == nil && keys != "ctrl+" {
			t.Errorf("%q: no error, but %v", keys, got)
		}
	}
}

func TestTypingFor(t *testing.T) {
	parts, err := typingFor("aøaøæ")
	if want := []typing{{[]rune("øæ"), []stroke{{30, 0}, {183, 0}, {30, 0}, {183, 0}, {184, 0}}}}; err != nil || !reflect.DeepEqual(parts, want) {
		t.Error(parts, err)
	}
	parts, err = typingFor("абвгдежзийклмн") // 14, with 12 spare keys
	if err != nil || len(parts) != 2 || string(parts[1].spare) != "мн" || len(parts[0].strokes) != 12 {
		t.Error(parts, err)
	}
	if _, err := typingFor("a\x1b"); err == nil {
		t.Error("typed an escape character")
	}
}

func TestParseSize(t *testing.T) {
	if w, h, err := parseSize("1280x800"); w != 1280 || h != 800 || err != nil {
		t.Error(w, h, err)
	}
	for _, size := range []string{"", "1280", "x", "1280x", "100x100", "9999x800", "1280x800x2", "-1280x800"} {
		if _, _, err := parseSize(size); err == nil {
			t.Errorf("%q: no error", size)
		}
	}
}

func TestFindScreen(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/7")
	for _, variable := range []string{"T3CODE_THREAD_ID", "CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID"} {
		t.Setenv(variable, "")
	}
	id := func(name string) string {
		t.Helper()
		s, err := findScreen(name)
		if err != nil {
			t.Fatal(err)
		}
		return s.id
	}
	if got := id(""); got != "default" {
		t.Error(got)
	}
	t.Setenv("T3CODE_THREAD_ID", "one")
	one := id("")
	t.Setenv("T3CODE_THREAD_ID", "two")
	if two := id(""); one == two || len(two) != 10 {
		t.Error("threads share a screen, or its name is odd:", one, two)
	}
	if got := id("mine"); got != "mine" {
		t.Error(got)
	}
	for _, name := range []string{"../up", "a/b", "A", "-a", "a b", strings.Repeat("a", 21)} {
		if _, err := findScreen(name); err == nil {
			t.Errorf("%q: no error", name)
		}
	}
}

func TestWithoutDesktop(t *testing.T) {
	got := withoutDesktop([]string{
		"PATH=/bin", "DISPLAY=:0", "WAYLAND_DISPLAY=wayland-1", "HYPRLAND_INSTANCE_SIGNATURE=x",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1/bus", "XDG_RUNTIME_DIR=/run/user/1", "XDG_CACHE_HOME=/c",
		"CHROME_USER_DATA_DIR=/p", "CHROME_CONFIG_HOME=/p", "HOME=/home/a", "EMPTY=",
	})
	if want := []string{"PATH=/bin", "HOME=/home/a", "EMPTY="}; !reflect.DeepEqual(got, want) {
		t.Error(got)
	}
}

func TestUnused(t *testing.T) {
	s := &server{idle: time.Minute, used: time.Now()}
	check := func(when string, want bool) {
		t.Helper()
		if got := s.unused(); got != want {
			t.Errorf("%s: unused is %v", when, got)
		}
	}
	check("new", false)
	s.used = time.Now().Add(-2 * time.Minute)
	check("after two minutes", true)
	s.use(1)
	s.used = time.Now().Add(-2 * time.Minute)
	check("during a long request", false)
	s.use(-1)
	check("right after it", false)
}

func TestCheckBusy(t *testing.T) {
	file := filepath.Join(t.TempDir(), "active")
	if err := (settings{}).checkBusy(); err != nil {
		t.Error(err)
	}
	if err := (settings{BusyFile: file}).checkBusy(); err != nil {
		t.Error(err)
	}
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{file, filepath.Join(file, "not-a-folder")} {
		if err := (settings{BusyFile: path}).checkBusy(); err == nil {
			t.Errorf("%s: not busy", path)
		}
	}
}

func TestParseTree(t *testing.T) {
	windows, err := parseTree([]byte(`{"id":1,"name":"root","nodes":[{"id":2,"name":"HEADLESS-1","nodes":[{"id":3,"name":"1",
		"nodes":[{"id":4,"name":"left","nodes":[{"id":5,"name":"Page","shell":"xdg_shell","app_id":"browser","focused":true,"rect":{"x":0,"y":0,"width":640,"height":800}}]}],
		"floating_nodes":[{"id":6,"name":"Save","shell":"xwayland","app_id":null,"window_properties":{"class":"Dialog"},"rect":{"x":10,"y":20,"width":30,"height":40}},
		{"id":7,"name":"Bare","shell":"xdg_shell","app_id":null,"rect":{"x":1,"y":2,"width":3,"height":4}}]}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := "* \"Page\" (browser) 640x800 at 0,0\n  \"Save\" (Dialog) 30x40 at 10,20\n  \"Bare\" () 3x4 at 1,2"
	if got := describe(windows); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if !hasNew(windows[:1], windows) || hasNew(windows, windows[:1]) {
		t.Error("hasNew is wrong")
	}
}
