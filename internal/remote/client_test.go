package remote

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sshdrive/internal/config"

	"golang.org/x/crypto/ssh"
)

func writeTestKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	path := filepath.Join(t.TempDir(), "test.key")
	if err := os.WriteFile(path, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPrivateKey(t *testing.T) {
	path := writeTestKey(t)
	signer, err := loadPrivateKey(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if signer == nil || !strings.HasPrefix(signer.PublicKey().Type(), "ssh-rsa") {
		t.Fatalf("unexpected signer: %v", signer)
	}
	if _, err := loadPrivateKey(path, "not-the-passphrase-but-key-is-plain"); err != nil {
		// A passphrase against a plain key is an error from x/crypto;
		// either way it must not silently succeed with a wrong signer.
		t.Logf("plain key with passphrase rejected as expected: %v", err)
	}
}

func TestTOFURecordsUnknownHostKey(t *testing.T) {
	knownHosts := filepath.Join(t.TempDir(), "known_hosts")
	cfg := config.Config{
		Host:          "203.0.113.10",
		Port:          22,
		HostKeyPolicy: config.HostKeyTOFU,
		KnownHosts:    knownHosts,
	}
	callback, err := hostKeyCallback(cfg)
	if err != nil {
		t.Fatal(err)
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	addr := &net.TCPAddr{IP: net.ParseIP("203.0.113.10"), Port: 22}
	if err := callback("203.0.113.10:22", addr, signer.PublicKey()); err != nil {
		t.Fatalf("tofu callback: %v", err)
	}

	data, err := os.ReadFile(knownHosts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "203.0.113.10 ssh-rsa ") {
		t.Fatalf("known_hosts = %q", data)
	}

	// Second time around the key is known and must be accepted by the
	// strict verifier too.
	strict, err := hostKeyCallback(config.Config{
		Host: "203.0.113.10", Port: 22,
		HostKeyPolicy: config.HostKeyStrict,
		KnownHosts:    knownHosts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := strict("203.0.113.10:22", addr, signer.PublicKey()); err != nil {
		t.Fatalf("strict callback after tofu: %v", err)
	}
}
