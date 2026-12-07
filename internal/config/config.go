// Package config defines where to connect and how to mount the remote
// server. There are deliberately no built-in defaults and no other
// configuration sources (no environment variables, no connection flags):
// the settings come from one JSON file only. If that file does not exist
// yet, an empty one is created next to the executable so the user can
// fill it in.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// HostKey policies accepted in the config file.
const (
	// HostKeyTOFU accepts a previously unseen server key and records it in
	// known_hosts (like OpenSSH "accept-new"); a changed key is rejected.
	HostKeyTOFU = "tofu"
	// HostKeyStrict only accepts keys already present in known_hosts.
	HostKeyStrict = "strict"
	// HostKeyInsecure accepts any server key without recording it.
	HostKeyInsecure = "insecure"
)

// Config describes one SSH server mount. Every value comes from the
// config file; nothing is filled in from the binary.
type Config struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	User     string `json:"user"`
	Password string `json:"password,omitempty"`
	KeyPath  string `json:"keyPath,omitempty"`

	// KeyPassphrase is the passphrase of an encrypted private key. This is
	// different from Password: the login password authenticates to the
	// server, the key passphrase only unlocks the local key file.
	KeyPassphrase string `json:"keyPassphrase,omitempty"`

	// RemotePath is the directory on the server that becomes the drive
	// root. Empty means the user's home directory on the server.
	RemotePath string `json:"remotePath,omitempty"`

	// DriveLetter is the preferred Windows drive letter, e.g. "S".
	DriveLetter string `json:"driveLetter,omitempty"`

	// VolumeName is the Windows volume label shown for the drive.
	VolumeName string `json:"volumeName,omitempty"`

	KnownHosts    string `json:"knownHosts,omitempty"`
	HostKeyPolicy string `json:"hostKeyPolicy,omitempty"`

	ConnectTimeoutSec int `json:"connectTimeoutSec,omitempty"`
}

// EmptySkeleton is the content written to a freshly created config file:
// every field present, every value empty, so the file itself documents
// what can be set.
const EmptySkeleton = `{
  "host": "",
  "port": 0,
  "user": "",
  "password": "",
  "keyPath": "",
  "keyPassphrase": "",
  "remotePath": "",
  "driveLetter": "",
  "volumeName": "",
  "knownHosts": "",
  "hostKeyPolicy": "",
  "connectTimeoutSec": 0
}
`

// DefaultPath returns the config file location used when -config is not
// given: "config.json" in the same directory as the executable.
func DefaultPath() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Join(filepath.Dir(exe), "config.json")
	}
	return "config.json"
}

// LoadOrCreate reads the JSON config at path. If the file does not exist,
// a new empty one (EmptySkeleton) is created at path - including its
// directory - and created reports true so the caller can tell the user to
// fill it in before continuing.
func LoadOrCreate(path string) (cfg Config, created bool, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if !os.IsNotExist(err) {
			return Config{}, false, fmt.Errorf("read config %s: %w", path, err)
		}
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return Config{}, false, fmt.Errorf("create config directory %s: %w", dir, err)
			}
		}
		if err := os.WriteFile(path, []byte(EmptySkeleton), 0o600); err != nil {
			return Config{}, false, fmt.Errorf("create empty config %s: %w", path, err)
		}
		return Config{}, true, nil
	}

	dec := json.NewDecoder(strings.NewReader(string(data)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Config{}, false, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, false, nil
}

// Validate fills in generic protocol defaults for optional fields (port
// 22, home directory, "tofu" host-key policy, 15s timeout) and rejects a
// config that does not name a server to connect to: host, user and
// driveLetter must come from the file.
func (c *Config) Validate() error {
	var missing []string
	if strings.TrimSpace(c.Host) == "" {
		missing = append(missing, "host")
	}
	if strings.TrimSpace(c.User) == "" {
		missing = append(missing, "user")
	}
	if strings.TrimSpace(c.DriveLetter) == "" {
		missing = append(missing, "driveLetter")
	}

	if c.Port == 0 {
		c.Port = 22
	}
	if c.Port < 1 || c.Port > 65535 {
		return fmt.Errorf("invalid port %d", c.Port)
	}
	if c.RemotePath == "" {
		c.RemotePath = "."
	}
	c.DriveLetter = strings.ToUpper(strings.TrimSpace(strings.TrimSuffix(c.DriveLetter, ":")))
	if c.DriveLetter != "" && (len(c.DriveLetter) != 1 || c.DriveLetter[0] < 'A' || c.DriveLetter[0] > 'Z') {
		return fmt.Errorf("invalid driveLetter %q (expected a single letter such as S)", c.DriveLetter)
	}
	if c.HostKeyPolicy == "" {
		c.HostKeyPolicy = HostKeyTOFU
	}
	switch c.HostKeyPolicy {
	case HostKeyTOFU, HostKeyStrict, HostKeyInsecure:
	default:
		return fmt.Errorf("invalid hostKeyPolicy %q (expected %s, %s or %s)",
			c.HostKeyPolicy, HostKeyTOFU, HostKeyStrict, HostKeyInsecure)
	}
	if c.ConnectTimeoutSec <= 0 {
		c.ConnectTimeoutSec = 15
	}

	if len(missing) > 0 {
		return fmt.Errorf("config is missing required field(s): %s", strings.Join(missing, ", "))
	}
	return nil
}

// Address returns "host:port" for dialing.
func (c Config) Address() string {
	return fmt.Sprintf("%s:%d", c.Host, c.Port)
}

// String returns a log-safe description of the target. It never includes
// the password or the key passphrase.
func (c Config) String() string {
	return fmt.Sprintf("%s@%s remote=%s drive=%s:", c.User, c.Address(), c.RemotePath, c.DriveLetter)
}
