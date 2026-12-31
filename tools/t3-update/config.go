package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Instance is one T3 Code server on this host.
type Instance struct {
	Unit    string `json:"unit"`
	BaseDir string `json:"baseDir"`
	// URL answers on this host, for example http://127.0.0.1:3773.
	URL string `json:"url"`
}

func (i Instance) userdata() string { return filepath.Join(i.BaseDir, "userdata") }

// Config describes a host's servers and where their package comes from.
type Config struct {
	// User selects the operator's systemd units instead of the system's.
	User bool `json:"user"`
	// Flake and Bundle name the package set to follow and its attribute.
	Flake  string `json:"flake"`
	Bundle string `json:"bundle"`
	// Profile is the Nix profile the units run T3 Code from.
	Profile   string     `json:"profile"`
	Instances []Instance `json:"instances"`
	BackupDir string     `json:"backupDir"`
	// RestartLog, if set, records every restart for agents that lost work.
	RestartLog string `json:"restartLog"`
	// SettleSeconds is how long T3 Code must stay idle before a restart.
	SettleSeconds int `json:"settleSeconds"`
	// StartMinutes limits how long a new version may take to answer,
	// including the changes it makes to its database.
	StartMinutes int `json:"startMinutes"`
}

func loadConfig(path string) (Config, error) {
	config := Config{SettleSeconds: 10, StartMinutes: 30}
	file, err := os.Open(path)
	if err != nil {
		return config, err
	}
	defer file.Close()
	decoder := json.NewDecoder(file)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&config); err != nil {
		return config, fmt.Errorf("read %s: %w", path, err)
	}
	return config, config.validate()
}

func (c Config) validate() error {
	if c.Flake == "" || strings.Contains(c.Flake, "#") || c.Bundle == "" {
		return errors.New("config needs a flake without a fragment, and a bundle")
	}
	if !filepath.IsAbs(c.Profile) || !filepath.IsAbs(c.BackupDir) {
		return errors.New("config needs absolute profile and backupDir paths")
	}
	if len(c.Instances) == 0 {
		return errors.New("config names no instances")
	}
	if c.SettleSeconds < 1 || c.StartMinutes < 1 {
		return errors.New("settleSeconds and startMinutes must be positive")
	}
	for _, instance := range c.Instances {
		if !strings.HasSuffix(instance.Unit, ".service") || strings.Contains(instance.Unit, "/") {
			return fmt.Errorf("%q is not a service unit", instance.Unit)
		}
		if !filepath.IsAbs(instance.BaseDir) || !strings.HasPrefix(instance.URL, "http://") {
			return fmt.Errorf("%s needs an absolute baseDir and an http url", instance.Unit)
		}
	}
	return nil
}
