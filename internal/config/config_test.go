package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOrCreateCreatesEmptyWhenMissing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "config.json")
	cfg, created, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if !created {
		t.Fatal("created = false, want true for a missing file")
	}
	if cfg.Host != "" || cfg.User != "" || cfg.DriveLetter != "" {
		t.Fatalf("fresh config not empty: %+v", cfg)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != EmptySkeleton {
		t.Fatalf("created file = %q, want the empty skeleton", data)
	}

	// Second load reads the (still empty) file back without recreating.
	cfg, created, err = LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("created = true on second load")
	}
	if cfg.Host != "" {
		t.Fatalf("host = %q", cfg.Host)
	}
}

func TestLoadOrCreateReadsExisting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	body := `{"host":"203.0.113.10","user":"alice","driveLetter":"x","remotePath":"/srv/files"}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, created, err := LoadOrCreate(path)
	if err != nil {
		t.Fatal(err)
	}
	if created {
		t.Fatal("existing file reported as created")
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Host != "203.0.113.10" || cfg.User != "alice" || cfg.DriveLetter != "X" || cfg.RemotePath != "/srv/files" {
		t.Fatalf("unexpected config: %+v", cfg)
	}
	if cfg.Port != 22 {
		t.Fatalf("port = %d, want protocol default 22", cfg.Port)
	}
}

func TestLoadOrCreateRejectsUnknownField(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"hos":"typo.example"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreate(path); err == nil {
		t.Fatal("expected error for unknown field \"hos\"")
	}
}

func TestValidateRequiresHostUserDrive(t *testing.T) {
	cfg := Config{}
	err := cfg.Validate()
	if err == nil {
		t.Fatal("empty config validated")
	}
	for _, field := range []string{"host", "user", "driveLetter"} {
		if !strings.Contains(err.Error(), field) {
			t.Fatalf("error %q does not mention %q", err, field)
		}
	}

	cfg = Config{Host: "h.example", User: "u", DriveLetter: "Z9"}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "driveLetter") {
		t.Fatalf("bad drive letter error = %v", err)
	}
}

func TestValidateFillsGenericDefaultsOnly(t *testing.T) {
	cfg := Config{Host: "h.example", User: "u", DriveLetter: "s:"}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	if cfg.Port != 22 || cfg.RemotePath != "." || cfg.HostKeyPolicy != HostKeyTOFU || cfg.ConnectTimeoutSec != 15 {
		t.Fatalf("generic defaults not applied: %+v", cfg)
	}
	if cfg.DriveLetter != "S" {
		t.Fatalf("drive letter = %q, want S", cfg.DriveLetter)
	}
	if cfg.VolumeName != "" {
		t.Fatalf("volume name must stay empty for the driver to derive, got %q", cfg.VolumeName)
	}
}

func TestStringDoesNotLeakPassword(t *testing.T) {
	cfg := Config{Host: "h.example", User: "u", DriveLetter: "S", Password: "secret-from-file", KeyPassphrase: "key-secret"}
	if strings.Contains(cfg.String(), "secret") {
		t.Fatalf("String() must never leak secrets: %q", cfg.String())
	}
}
