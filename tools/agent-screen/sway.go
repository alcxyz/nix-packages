package main

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"strings"
	"time"
)

// window is one window on the screen, with its place in screenshot pixels.
type window struct {
	ID                  int64
	Title, App          string
	X, Y, Width, Height int
	Focused             bool
}

func (w window) String() string {
	mark := " "
	if w.Focused {
		mark = "*"
	}
	return fmt.Sprintf("%s %q (%s) %dx%d at %d,%d", mark, w.Title, w.App, w.Width, w.Height, w.X, w.Y)
}

func describe(windows []window) string {
	if len(windows) == 0 {
		return "no windows"
	}
	lines := make([]string, len(windows))
	for i, w := range windows {
		lines[i] = w.String()
	}
	return strings.Join(lines, "\n")
}

type swayNode struct {
	ID         int64   `json:"id"`
	Shell      string  `json:"shell"` // only windows have one
	Name       string  `json:"name"`
	AppID      *string `json:"app_id"`
	Properties *struct {
		Class string `json:"class"`
	} `json:"window_properties"`
	Rect struct {
		X, Y, Width, Height int
	} `json:"rect"`
	Focused  bool       `json:"focused"`
	Nodes    []swayNode `json:"nodes"`
	Floating []swayNode `json:"floating_nodes"`
}

func parseTree(tree []byte) ([]window, error) {
	var root swayNode
	if err := json.Unmarshal(tree, &root); err != nil {
		return nil, fmt.Errorf("read sway's windows: %w", err)
	}
	return collect(root, nil), nil
}

func collect(node swayNode, found []window) []window {
	if node.Shell != "" {
		w := window{
			ID: node.ID, Title: node.Name, Focused: node.Focused,
			X: node.Rect.X, Y: node.Rect.Y, Width: node.Rect.Width, Height: node.Rect.Height,
		}
		if node.AppID != nil {
			w.App = *node.AppID
		} else if node.Properties != nil {
			w.App = node.Properties.Class
		}
		found = append(found, w)
	}
	for _, child := range node.Nodes {
		found = collect(child, found)
	}
	for _, child := range node.Floating {
		found = collect(child, found)
	}
	return found
}

// listWindows asks sway over its IPC socket, with one get_tree message.
func listWindows(socket string) ([]window, error) {
	conn, err := net.DialTimeout("unix", socket, 2*time.Second)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return nil, err
	}
	const magic, getTree = "i3-ipc", 4
	if _, err := conn.Write(append([]byte(magic), u32(0, getTree)...)); err != nil {
		return nil, err
	}
	header := make([]byte, len(magic)+8)
	if _, err := io.ReadFull(conn, header); err != nil {
		return nil, err
	}
	body := make([]byte, binary.LittleEndian.Uint32(header[len(magic):]))
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, err
	}
	return parseTree(body)
}
