package main

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// keymap is a US keyboard. What it has no key for, such as "ø", takes one of
// the spare keys F13 to F24, which %s defines.
const keymap = `xkb_keymap {
xkb_keycodes { include "evdev+aliases(qwerty)" };
xkb_types { include "complete" };
xkb_compat { include "complete" };
xkb_symbols { include "pc+us+inet(evdev)" %s };
};
`

const firstSpare, spares = 183, 12 // Linux code of F13

// stroke is a key, by its Linux code, and the modifiers held with it.
type stroke struct{ Code, Mods uint32 }

const shift = 1

// modifierKeys have XKB's mask and the key that a person holds.
var modifierKeys = []struct{ mask, code uint32 }{{shift, 42}, {4, 29}, {8, 56}, {64, 125}, {128, 100}}

var modifiers = map[string]uint32{
	"shift": shift, "ctrl": 4, "control": 4, "alt": 8, "super": 64, "meta": 64, "altgr": 128,
}

var namedKeys = map[string]uint32{
	"escape": 1, "esc": 1, "backspace": 14, "tab": 15, "return": 28, "enter": 28, "space": 57,
	"home": 102, "up": 103, "pageup": 104, "left": 105, "right": 106, "end": 107, "down": 108, "pagedown": 109,
	"insert": 110, "delete": 111, "menu": 127,
	"f1": 59, "f2": 60, "f3": 61, "f4": 62, "f5": 63, "f6": 64, "f7": 65, "f8": 66, "f9": 67, "f10": 68, "f11": 87, "f12": 88,
}

// The characters of a US keyboard, without and with shift, from a first key on.
var keyRows = []struct {
	code           uint32
	plain, shifted string
}{
	{2, "1234567890-=", "!@#$%^&*()_+"},
	{16, "qwertyuiop[]", "QWERTYUIOP{}"},
	{30, "asdfghjkl;'`", `ASDFGHJKL:"~`},
	{43, `\zxcvbnm,./`, "|ZXCVBNM<>?"},
	{57, " ", ""},
	{28, "\n", ""},
	{15, "\t", ""},
}

func strokeFor(char rune) (stroke, bool) {
	for _, row := range keyRows {
		if i := strings.IndexRune(row.plain, char); i >= 0 {
			return stroke{row.code + uint32(i), 0}, true
		}
		if i := strings.IndexRune(row.shifted, char); i >= 0 {
			return stroke{row.code + uint32(i), shift}, true
		}
	}
	return stroke{}, false
}

// parseKeys reads keys such as ctrl+shift+t.
func parseKeys(keys string) (stroke, error) {
	parts := strings.Split(keys, "+")
	if strings.HasSuffix(keys, "+") { // the plus key itself, as in ctrl++
		parts = append(parts[:max(0, len(parts)-2)], "+")
	}
	key := parts[len(parts)-1]
	result := stroke{}
	if code, ok := namedKeys[strings.ToLower(key)]; ok {
		result.Code = code
	} else if chars := []rune(key); len(chars) != 1 {
		return stroke{}, fmt.Errorf("no key %q", key)
	} else if result, ok = strokeFor(chars[0]); !ok {
		return stroke{}, fmt.Errorf("no key %q on a US keyboard, but type can write it", key)
	}
	for _, part := range parts[:len(parts)-1] {
		mask, ok := modifiers[strings.ToLower(part)]
		if !ok {
			return stroke{}, fmt.Errorf("no modifier %q in %q", part, keys)
		}
		result.Mods |= mask
	}
	return result, nil
}

// typing is a part of a text that needs at most one change of the keymap.
type typing struct {
	spare   []rune
	strokes []stroke
}

func typingFor(text string) ([]typing, error) {
	parts := []typing{{}}
	for _, char := range text {
		part := &parts[len(parts)-1]
		if s, ok := strokeFor(char); ok {
			part.strokes = append(part.strokes, s)
			continue
		}
		if char < ' ' || char == 0x7f || char == '\uFFFD' {
			return nil, fmt.Errorf("cannot type the character %U", char)
		}
		place := -1
		for i, known := range part.spare {
			if known == char {
				place = i
			}
		}
		if place < 0 {
			if len(part.spare) == spares {
				parts = append(parts, typing{})
				part = &parts[len(parts)-1]
			}
			place = len(part.spare)
			part.spare = append(part.spare, char)
		}
		part.strokes = append(part.strokes, stroke{Code: firstSpare + uint32(place)})
	}
	return parts, nil
}

func (w *wayland) typeText(text string) error {
	parts, err := typingFor(text)
	if err != nil {
		return err
	}
	for _, part := range parts {
		if len(part.spare) > 0 {
			if err := w.sendKeymap(part.spare); err != nil {
				return err
			}
			// Apps under Xwayland ask for the new keymap later than they get keys.
			time.Sleep(200 * time.Millisecond)
		}
		if err := w.press(part.strokes); err != nil {
			return err
		}
	}
	return nil
}

// press presses and releases each key, and returns when the compositor has
// them all.
func (w *wayland) press(strokes []stroke) error {
	const pause = 4 * time.Millisecond
	key := func(code, state uint32) error {
		err := w.send(w.keyboard, 1, u32(w.now(), code, state))
		time.Sleep(pause)
		return err
	}
	held := func(mods uint32) error { return w.send(w.keyboard, 2, u32(mods, 0, 0, 0)) }
	for _, s := range strokes {
		mods := uint32(0)
		for _, modifier := range modifierKeys {
			if s.Mods&modifier.mask == 0 {
				continue
			}
			mods |= modifier.mask
			if err := key(modifier.code, 1); err != nil {
				return err
			}
			if err := held(mods); err != nil {
				return err
			}
		}
		if err := key(s.Code, 1); err != nil {
			return err
		}
		if err := key(s.Code, 0); err != nil {
			return err
		}
		for _, modifier := range modifierKeys {
			if s.Mods&modifier.mask == 0 {
				continue
			}
			mods &^= modifier.mask
			if err := key(modifier.code, 0); err != nil {
				return err
			}
			if err := held(mods); err != nil {
				return err
			}
		}
	}
	return w.sync()
}

// sendKeymap sets the keyboard's keys, with these characters on the spare ones.
func (w *wayland) sendKeymap(spare []rune) error {
	var extra strings.Builder
	for i, char := range spare {
		fmt.Fprintf(&extra, "key <FK%d> { [ U%04X ] }; ", 13+i, char)
	}
	content := append(fmt.Appendf(nil, keymap, extra.String()), 0)
	file, err := os.CreateTemp("", "keymap")
	if err != nil {
		return err
	}
	defer file.Close()
	defer os.Remove(file.Name())
	if _, err := file.Write(content); err != nil {
		return err
	}
	// Format 1 is xkb_v1. The file itself goes along as a descriptor, which is
	// not part of the message's bytes.
	return w.send(w.keyboard, 0, u32(1, uint32(len(content))), int(file.Fd()))
}
