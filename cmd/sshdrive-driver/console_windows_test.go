//go:build windows

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sshdrive/internal/config"
)

func TestPromptConfigAcceptsAllSuggestions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	// Six bare Enters: host, port, user, keyPath, remotePath, driveLetter.
	cfg, err := promptConfig(config.Config{}, path, true, strings.NewReader("\n\n\n\n\n\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "141.147.61.240" || cfg.Port != 22 || cfg.User != "ubuntu" {
		t.Fatalf("suggestions not applied: %+v", cfg)
	}
	if cfg.KeyPath != `C:\Users\Alex751\Desktop\shh\ssh-key-2026-08-21.key` {
		t.Fatalf("keyPath = %q", cfg.KeyPath)
	}
	if cfg.RemotePath != "/home/ubuntu" || cfg.DriveLetter != "S" {
		t.Fatalf("remotePath/driveLetter = %q/%q", cfg.RemotePath, cfg.DriveLetter)
	}
	// The rest is written automatically.
	if cfg.VolumeName != "SSHDrive" || cfg.HostKeyPolicy != config.HostKeyTOFU || cfg.ConnectTimeoutSec != 15 {
		t.Fatalf("auto fields wrong: %+v", cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("wizard config does not validate: %v", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var saved config.Config
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("saved file does not parse: %v\n%s", err, data)
	}
	if saved.Host != cfg.Host || saved.DriveLetter != cfg.DriveLetter {
		t.Fatalf("saved = %+v", saved)
	}
}

func TestPromptConfigOverridesAndRetries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	input := strings.Join([]string{
		"203.0.113.10", // host override
		"abc",          // port: invalid, must reprompt
		"2222",         // port override
		"alice",        // user override
		"",             // keyPath: accept suggestion
		"/srv/files",   // remotePath override
		"t",            // driveLetter override (lowercase)
	}, "\n") + "\n"
	cfg, err := promptConfig(config.Config{}, path, true, strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "203.0.113.10" || cfg.Port != 2222 || cfg.User != "alice" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
	if cfg.RemotePath != "/srv/files" || cfg.DriveLetter != "T" {
		t.Fatalf("remote/drive = %q/%q", cfg.RemotePath, cfg.DriveLetter)
	}
}
