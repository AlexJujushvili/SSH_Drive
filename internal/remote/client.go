// Package remote connects to the SSH server and opens an SFTP session on
// top of it. It supports both authentication styles used by the original
// ssh .bat file: a private key file, and (as a fall-back, exactly like
// OpenSSH prompting after a rejected key) the account password.
package remote

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sshdrive/internal/config"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// Client is one live SSH connection plus its SFTP session.
type Client struct {
	cfg  config.Config
	ssh  *ssh.Client
	sftp *sftp.Client

	done     chan struct{}
	closeOne sync.Once
}

// Dial connects to the server from cfg and opens SFTP. onDisconnect, when
// not nil, is called once if the keepalive detects a dead connection; the
// driver uses it to unmount so that it can reconnect and remount.
func Dial(cfg config.Config, onDisconnect func()) (*Client, error) {
	auth, err := authMethods(cfg)
	if err != nil {
		return nil, err
	}

	hostKeyCallback, err := hostKeyCallback(cfg)
	if err != nil {
		return nil, err
	}

	sshConfig := &ssh.ClientConfig{
		User:            cfg.User,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         time.Duration(cfg.ConnectTimeoutSec) * time.Second,
	}

	conn, err := ssh.Dial("tcp", cfg.Address(), sshConfig)
	if err != nil {
		return nil, fmt.Errorf("ssh dial %s: %w", cfg.Address(), err)
	}

	client, err := sftp.NewClient(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("open sftp session on %s: %w", cfg.Address(), err)
	}

	c := &Client{cfg: cfg, ssh: conn, sftp: client, done: make(chan struct{})}
	if onDisconnect != nil {
		go c.keepalive(onDisconnect)
	}
	return c, nil
}

// SFTP returns the live SFTP client.
func (c *Client) SFTP() *sftp.Client { return c.sftp }

// SSH returns the underlying SSH client (used for keepalive/exec probes).
func (c *Client) SSH() *ssh.Client { return c.ssh }

// RemoteRoot resolves the configured remote path ("." means the server-side
// home directory) to an absolute POSIX path.
func (c *Client) RemoteRoot() (string, error) {
	root := c.cfg.RemotePath
	if root == "" {
		root = "."
	}
	resolved, err := c.sftp.RealPath(root)
	if err != nil {
		return "", fmt.Errorf("resolve remote path %q: %w", root, err)
	}
	return resolved, nil
}

// Ping sends an SSH keepalive request; it fails if the connection is dead.
func (c *Client) Ping() error {
	_, _, err := c.ssh.SendRequest("keepalive@openssh.com", true, nil)
	return err
}

func (c *Client) keepalive(onDisconnect func()) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.done:
			return
		case <-ticker.C:
			if err := c.Ping(); err != nil {
				onDisconnect()
				return
			}
		}
	}
}

// Close tears down the SFTP session and the SSH connection.
func (c *Client) Close() error {
	var err error
	c.closeOne.Do(func() {
		close(c.done)
		if c.sftp != nil {
			_ = c.sftp.Close()
		}
		if c.ssh != nil {
			err = c.ssh.Close()
		}
	})
	return err
}

// authMethods builds the SSH authentication methods for cfg: the private
// key first (if a key file is configured and readable), then the password
// (plain and keyboard-interactive, which many servers prefer).
func authMethods(cfg config.Config) ([]ssh.AuthMethod, error) {
	var methods []ssh.AuthMethod

	if cfg.KeyPath != "" {
		signer, err := loadPrivateKey(cfg.KeyPath, cfg.KeyPassphrase)
		switch {
		case err == nil:
			methods = append(methods, ssh.PublicKeys(signer))
		case os.IsNotExist(err):
			// A configured but missing key must not stop password login,
			// but say so loudly: the .bat file this replaces relied on
			// this exact key.
			slog.Warn("key file not found, trying password only", "keyPath", cfg.KeyPath)
		default:
			slog.Warn("could not load key, trying password only", "keyPath", cfg.KeyPath, "error", err)
		}
	}

	if cfg.Password != "" {
		password := cfg.Password
		methods = append(methods, ssh.Password(password))
		methods = append(methods, ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
			answers := make([]string, len(questions))
			for i := range questions {
				answers[i] = password
			}
			return answers, nil
		}))
	}

	if len(methods) == 0 {
		return nil, errors.New("no authentication configured: set \"password\" and/or \"keyPath\" in the config file, " +
			"or run in a console so the driver can prompt")
	}
	return methods, nil
}

func loadPrivateKey(path, passphrase string) (ssh.Signer, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(data, []byte(passphrase))
	}
	signer, err := ssh.ParsePrivateKey(data)
	if err != nil {
		var missing *ssh.PassphraseMissingError
		if errors.As(err, &missing) {
			return nil, errors.New("private key is encrypted; set \"keyPassphrase\" in the config file")
		}
		return nil, err
	}
	return signer, nil
}

// hostKeyCallback implements the configured host key policy.
func hostKeyCallback(cfg config.Config) (ssh.HostKeyCallback, error) {
	switch cfg.HostKeyPolicy {
	case config.HostKeyInsecure:
		return ssh.InsecureIgnoreHostKey(), nil
	case config.HostKeyStrict, config.HostKeyTOFU, "":
		knownHostsPath := cfg.KnownHosts
		if knownHostsPath == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, fmt.Errorf("locate home directory for known_hosts: %w", err)
			}
			knownHostsPath = filepath.Join(home, ".ssh", "known_hosts")
		}
		// knownhosts.New requires the file to exist.
		if err := ensureFile(knownHostsPath); err != nil {
			return nil, err
		}
		callback, err := knownhosts.New(knownHostsPath)
		if err != nil {
			return nil, fmt.Errorf("load known_hosts %s: %w", knownHostsPath, err)
		}
		if cfg.HostKeyPolicy == config.HostKeyStrict {
			return callback, nil
		}
		return tofuCallback(cfg, knownHostsPath, callback), nil
	default:
		return nil, fmt.Errorf("unknown host key policy %q", cfg.HostKeyPolicy)
	}
}

func ensureFile(path string) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create known_hosts directory %s: %w", dir, err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("open known_hosts %s: %w", path, err)
	}
	return f.Close()
}

// tofuCallback accepts an unknown host key and appends it to known_hosts
// (OpenSSH "accept-new" behaviour), but rejects a key that does not match
// the recorded one for this host.
func tofuCallback(cfg config.Config, knownHostsPath string, verify ssh.HostKeyCallback) ssh.HostKeyCallback {
	return func(hostname string, remoteAddr net.Addr, key ssh.PublicKey) error {
		err := verify(hostname, remoteAddr, key)
		if err == nil {
			return nil
		}
		var keyErr *knownhosts.KeyError
		if errors.As(err, &keyErr) && len(keyErr.Want) > 0 {
			return fmt.Errorf("host key for %s does not match known_hosts (possible man-in-the-middle); "+
				"if the server was rebuilt, remove its line from %s or set hostKeyPolicy to %q once",
				hostname, knownHostsPath, config.HostKeyInsecure)
		}
		// Unknown host: record "host keytype base64" and accept.
		line := fmt.Sprintf("%s %s", hostPortForKnownHosts(cfg, hostname), strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))))
		if dir := filepath.Dir(knownHostsPath); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o700)
		}
		f, openErr := os.OpenFile(knownHostsPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if openErr != nil {
			return fmt.Errorf("record new host key in %s: %w", knownHostsPath, openErr)
		}
		_, _ = fmt.Fprintln(f, line)
		_ = f.Close()
		return nil
	}
}

func hostPortForKnownHosts(cfg config.Config, hostname string) string {
	// hostname arrives as "host:port" from the handshake normalisation in
	// x/crypto/ssh; known_hosts stores plain hostnames for port 22 and
	// "[host]:port" otherwise.
	host := hostname
	if h, p, err := net.SplitHostPort(hostname); err == nil {
		host = h
		_ = p
		if cfg.Port != 0 && cfg.Port != 22 {
			return "[" + h + "]:" + p
		}
		return h
	}
	return host
}
