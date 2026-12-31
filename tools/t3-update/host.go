package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// host runs the commands that act on the machine.
type host struct {
	config Config
	client *http.Client
	// Overridden in tests.
	registry   string
	proc       string
	settle     time.Duration
	startLimit time.Duration
	poll       time.Duration
	// tick is longer than the coarsest step between two file times.
	tick time.Duration
}

func newHost(config Config) *host {
	return &host{
		config:     config,
		client:     &http.Client{Timeout: 5 * time.Second},
		registry:   "/etc/nix/registry.json",
		proc:       "/proc",
		settle:     time.Duration(config.SettleSeconds) * time.Second,
		startLimit: time.Duration(config.StartMinutes) * time.Minute,
		poll:       2 * time.Second,
		tick:       2 * time.Second,
	}
}

// output runs a command and returns its standard output. Its errors go to
// the journal and into the returned error.
func output(ctx context.Context, name string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, name, args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	if err := command.Run(); err != nil {
		detail := strings.TrimSpace(stderr.String())
		if len(detail) > 2000 {
			detail = "..." + detail[len(detail)-2000:]
		}
		return "", fmt.Errorf("%s: %w: %s", name, err, detail)
	}
	return strings.TrimSpace(stdout.String()), nil
}

func (h *host) systemctl(ctx context.Context, args ...string) (string, error) {
	if h.config.User {
		args = append([]string{"--user"}, args...)
	}
	return output(ctx, "systemctl", args...)
}

func (h *host) property(ctx context.Context, unit, name string) (string, error) {
	return h.systemctl(ctx, "show", unit, "--property="+name, "--value")
}

// running returns the instances whose unit is up or should be. Nobody turned
// off a failed one, so it takes part in the update.
func (h *host) running(ctx context.Context) ([]Instance, error) {
	var found []Instance
	for _, instance := range h.config.Instances {
		state, err := h.property(ctx, instance.Unit, "ActiveState")
		if err != nil {
			return nil, err
		}
		switch state {
		case "active", "activating", "reloading", "failed":
			found = append(found, instance)
		case "inactive", "deactivating":
		default:
			return nil, fmt.Errorf("%s has the unknown state %q", instance.Unit, state)
		}
	}
	return found, nil
}

func units(instances []Instance) []string {
	names := make([]string, 0, len(instances))
	for _, instance := range instances {
		names = append(names, instance.Unit)
	}
	return names
}

func (h *host) stop(ctx context.Context, instances []Instance) error {
	if len(instances) == 0 {
		return nil
	}
	_, err := h.systemctl(ctx, append([]string{"stop"}, units(instances)...)...)
	return err
}

func (h *host) start(ctx context.Context, instances []Instance) error {
	if len(instances) == 0 {
		return nil
	}
	// systemd refuses to start a unit that crashed too often just before. An
	// error here does not matter: the start tells whether it worked.
	_, _ = h.systemctl(ctx, append([]string{"reset-failed"}, units(instances)...)...)
	_, err := h.systemctl(ctx, append([]string{"start"}, units(instances)...)...)
	return err
}

// serverVersion asks a running server which version it is.
func (h *host) serverVersion(ctx context.Context, instance Instance) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, instance.URL+"/.well-known/t3/environment", nil)
	if err != nil {
		return "", err
	}
	response, err := h.client.Do(request)
	if err != nil {
		return "", fmt.Errorf("%s: %w", instance.Unit, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s answers %s", instance.Unit, response.Status)
	}
	var environment struct {
		ServerVersion string `json:"serverVersion"`
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 1<<20)).Decode(&environment); err != nil {
		return "", fmt.Errorf("%s: %w", instance.Unit, err)
	}
	if _, err := parseVersion(environment.ServerVersion); err != nil {
		return "", fmt.Errorf("%s: %w", instance.Unit, err)
	}
	return environment.ServerVersion, nil
}

// bundleVersion asks the t3 command in a package bundle for its version.
func bundleVersion(ctx context.Context, bundle string) (string, error) {
	home, err := os.MkdirTemp("", "t3-update-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	command := exec.CommandContext(ctx, filepath.Join(bundle, "bin", "t3"), "--version")
	command.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
	text, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("%s does not start: %w", bundle, err)
	}
	version := strings.TrimPrefix(strings.TrimSpace(string(text)), "t3 v")
	if _, err := parseVersion(version); err != nil {
		return "", err
	}
	return version, nil
}

func (h *host) setProfile(ctx context.Context, bundle string) error {
	_, err := output(ctx, "nix-env", "--profile", h.config.Profile, "--set", bundle)
	return err
}

// currentBundle returns the store path of the profile, or "" without one.
func (h *host) currentBundle() (string, error) {
	path, err := filepath.EvalSymlinks(h.config.Profile)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return path, err
}

// systemNixpkgs returns the nixpkgs the running system was built from, which
// NixOS records in the system flake registry.
func (h *host) systemNixpkgs() (string, error) {
	text, err := os.ReadFile(h.registry)
	if err != nil {
		return "", err
	}
	var registry struct {
		Flakes []struct {
			From struct{ ID string }
			To   struct{ Type, Path string }
		}
	}
	if err := json.Unmarshal(text, &registry); err != nil {
		return "", fmt.Errorf("%s: %w", h.registry, err)
	}
	for _, flake := range registry.Flakes {
		if flake.From.ID == "nixpkgs" && flake.To.Type == "path" && flake.To.Path != "" {
			return flake.To.Path, nil
		}
	}
	return "", fmt.Errorf("%s records no nixpkgs path", h.registry)
}

// build builds the bundle from the current revision of the followed flake,
// with the system's nixpkgs so that both load the same libraries.
func (h *host) build(ctx context.Context) (string, error) {
	nixpkgs, err := h.systemNixpkgs()
	if err != nil {
		return "", err
	}
	text, err := output(ctx, "nix", "flake", "metadata", "--refresh", "--json", h.config.Flake)
	if err != nil {
		return "", err
	}
	var metadata struct{ URL string }
	if err := json.Unmarshal([]byte(text), &metadata); err != nil || metadata.URL == "" {
		return "", fmt.Errorf("nix names no revision for %s", h.config.Flake)
	}
	fmt.Printf("Building %s from %s\n", h.config.Bundle, metadata.URL)
	return output(ctx, "nix", "build", "--no-link", "--print-out-paths", metadata.URL+"#"+h.config.Bundle,
		"--override-input", "nixpkgs", "path:"+nixpkgs,
		"--override-input", "nixpkgs-unstable", "path:"+nixpkgs)
}

// restarts returns how often systemd restarted a unit by itself.
func (h *host) restarts(ctx context.Context, unit string) (int, error) {
	text, err := h.property(ctx, unit, "NRestarts")
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(text)
}
