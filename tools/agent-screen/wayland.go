package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"syscall"
	"time"
)

// Linux input codes of the mouse buttons.
var buttons = map[string]uint32{"left": 0x110, "right": 0x111, "middle": 0x112}

// step is one thing the mouse does.
type step struct {
	Kind   string // move, glide, down, up or scroll
	X, Y   int
	Button string
	Amount int // notches, positive scrolls down
}

// wayland is a Wayland client that holds one virtual mouse and one virtual
// keyboard for as long as the screen lives. Apps see no mouse at all on a
// screen without one, and a button stays down only while its mouse exists.
type wayland struct {
	conn          *net.UnixConn
	width, height int
	begun         time.Time
	x, y          int

	mu      sync.Mutex // guards what follows, and writes
	nextID  uint32
	globals map[string]global
	waiting map[uint32]chan struct{}
	failed  error
	closed  chan struct{}

	pointer, keyboard uint32
}

type global struct{ name, version uint32 }

func dialWayland(path string, width, height int) (*wayland, error) {
	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	w := &wayland{
		conn: conn, width: width, height: height, begun: time.Now(),
		nextID: 2, globals: map[string]global{}, waiting: map[uint32]chan struct{}{}, closed: make(chan struct{}),
	}
	go w.read()
	if err := w.attach(); err != nil {
		conn.Close()
		return nil, err
	}
	return w, nil
}

func (w *wayland) attach() error {
	registry := w.newID()
	if err := w.send(1, 1, u32(registry)); err != nil { // wl_display.get_registry
		return err
	}
	if err := w.sync(); err != nil {
		return err
	}
	seat, err := w.bind(registry, "wl_seat")
	if err != nil {
		return err
	}
	pointers, err := w.bind(registry, "zwlr_virtual_pointer_manager_v1")
	if err != nil {
		return err
	}
	keyboards, err := w.bind(registry, "zwp_virtual_keyboard_manager_v1")
	if err != nil {
		return err
	}
	w.pointer = w.newID()
	if err := w.send(pointers, 0, u32(seat, w.pointer)); err != nil { // create_virtual_pointer
		return err
	}
	w.keyboard = w.newID()
	if err := w.send(keyboards, 0, u32(seat, w.keyboard)); err != nil { // create_virtual_keyboard
		return err
	}
	if err := w.sendKeymap(nil); err != nil {
		return err
	}
	return w.sync()
}

func (w *wayland) bind(registry uint32, name string) (uint32, error) {
	w.mu.Lock()
	g, ok := w.globals[name]
	w.mu.Unlock()
	if !ok {
		return 0, fmt.Errorf("the compositor has no %s", name)
	}
	id := w.newID()
	args := u32(g.name)
	args = append(args, text(name)...)
	args = append(args, u32(1, id)...)
	return id, w.send(registry, 0, args) // wl_registry.bind
}

// mouse carries out the steps, and returns when the compositor has them all.
func (w *wayland) mouse(steps []step) error {
	// All of them first, since stopping halfway would leave a button down.
	for _, s := range steps {
		if s.Kind != "move" && s.Kind != "glide" {
			continue
		}
		if s.X < 0 || s.Y < 0 || s.X >= w.width || s.Y >= w.height {
			return fmt.Errorf("%d,%d is outside the screen, which is %dx%d", s.X, s.Y, w.width, w.height)
		}
	}
	for _, s := range steps {
		if err := w.step(s); err != nil {
			return err
		}
	}
	return w.sync()
}

func (w *wayland) step(s step) error {
	switch s.Kind {
	case "move":
		return w.moveTo(s.X, s.Y)
	case "glide":
		// Apps tell a drag from a click by the moves in between.
		const moves = 24
		fromX, fromY := w.x, w.y
		for i := 1; i <= moves; i++ {
			if err := w.moveTo(fromX+(s.X-fromX)*i/moves, fromY+(s.Y-fromY)*i/moves); err != nil {
				return err
			}
		}
		return nil
	case "down", "up":
		button, ok := buttons[s.Button]
		if !ok {
			return fmt.Errorf("no mouse button %q", s.Button)
		}
		state := uint32(0)
		if s.Kind == "down" {
			state = 1
		}
		return w.frame(40*time.Millisecond, 2, u32(w.now(), button, state)) // button
	case "scroll":
		direction := 1
		if s.Amount < 0 {
			direction = -1
		}
		for i := 0; i != s.Amount; i += direction {
			// axis_discrete: the vertical axis, 15 units and one notch.
			if err := w.frame(25*time.Millisecond, 7, u32(w.now(), 0, uint32(int32(direction*15*256)), uint32(int32(direction)))); err != nil {
				return err
			}
		}
		return nil
	}
	return fmt.Errorf("unknown mouse step %q", s.Kind)
}

func (w *wayland) moveTo(x, y int) error {
	w.x, w.y = x, y
	// motion_absolute
	return w.frame(12*time.Millisecond, 1, u32(w.now(), uint32(x), uint32(y), uint32(w.width), uint32(w.height)))
}

// frame sends one pointer request, ends its frame, and gives apps time to see it.
func (w *wayland) frame(pause time.Duration, opcode uint16, args []byte) error {
	if err := w.send(w.pointer, opcode, args); err != nil {
		return err
	}
	if err := w.send(w.pointer, 4, nil); err != nil {
		return err
	}
	time.Sleep(pause)
	return nil
}

func (w *wayland) now() uint32 { return uint32(time.Since(w.begun).Milliseconds()) }

func (w *wayland) newID() uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.nextID++
	return w.nextID - 1
}

// sync waits until the compositor has handled everything sent so far.
func (w *wayland) sync() error {
	id := w.newID()
	done := make(chan struct{})
	w.mu.Lock()
	w.waiting[id] = done
	w.mu.Unlock()
	if err := w.send(1, 0, u32(id)); err != nil { // wl_display.sync
		return err
	}
	select {
	case <-done:
		return nil
	case <-w.closed:
		return w.failure()
	case <-time.After(10 * time.Second):
		return errors.New("the compositor does not answer")
	}
}

func (w *wayland) failure() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failed
}

func (w *wayland) send(object uint32, opcode uint16, args []byte, fds ...int) error {
	size := 8 + len(args)
	message := make([]byte, 8, size)
	binary.LittleEndian.PutUint32(message, object)
	binary.LittleEndian.PutUint32(message[4:], uint32(size)<<16|uint32(opcode))
	message = append(message, args...)
	var rights []byte
	if len(fds) > 0 {
		rights = syscall.UnixRights(fds...)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed != nil {
		return w.failed
	}
	_, _, err := w.conn.WriteMsgUnix(message, rights, nil)
	return err
}

func (w *wayland) read() {
	err := w.readEvents()
	w.mu.Lock()
	w.failed = fmt.Errorf("lost the compositor: %w", err)
	w.mu.Unlock()
	close(w.closed)
}

func (w *wayland) readEvents() error {
	for {
		header := make([]byte, 8)
		if _, err := io.ReadFull(w.conn, header); err != nil {
			return err
		}
		object := binary.LittleEndian.Uint32(header)
		sizeAndOpcode := binary.LittleEndian.Uint32(header[4:])
		size, opcode := sizeAndOpcode>>16, sizeAndOpcode&0xffff
		if size < 8 {
			return errors.New("broken message")
		}
		body := make([]byte, size-8)
		if _, err := io.ReadFull(w.conn, body); err != nil {
			return err
		}
		if object == 1 && opcode == 0 { // wl_display.error
			if len(body) < 8 {
				return errors.New("protocol error")
			}
			message, _ := readText(body[8:])
			return fmt.Errorf("protocol error: %s", message)
		}
		w.event(object, opcode, body)
	}
}

func (w *wayland) event(object, opcode uint32, body []byte) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if object == 2 && opcode == 0 && len(body) > 4 { // wl_registry.global
		name, rest := readText(body[4:])
		if len(rest) >= 4 {
			w.globals[name] = global{binary.LittleEndian.Uint32(body), binary.LittleEndian.Uint32(rest)}
		}
		return
	}
	if done, ok := w.waiting[object]; ok { // wl_callback.done
		delete(w.waiting, object)
		close(done)
	}
}

func u32(values ...uint32) []byte {
	out := make([]byte, 0, 4*len(values))
	for _, value := range values {
		out = binary.LittleEndian.AppendUint32(out, value)
	}
	return out
}

// text encodes a string as Wayland does: its length with the final zero byte,
// then the bytes, filled up to a multiple of four.
func text(s string) []byte {
	out := append(u32(uint32(len(s)+1)), s...)
	out = append(out, 0)
	for len(out)%4 != 0 {
		out = append(out, 0)
	}
	return out
}

func readText(body []byte) (string, []byte) {
	if len(body) < 4 {
		return "", nil
	}
	length := int(binary.LittleEndian.Uint32(body))
	end := 4 + (length+3)/4*4
	if length < 1 || end > len(body) {
		return "", nil
	}
	return string(body[4 : 4+length-1]), body[end:]
}
