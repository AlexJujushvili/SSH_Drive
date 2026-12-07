//go:build windows

package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

	"sshdrive/internal/config"
	"sshdrive/internal/remote"
	"sshdrive/internal/winfs"

	"github.com/winfsp/cgofuse/fuse"
)

const (
	reconnectDelay = 5 * time.Second
	mountTimeout   = 15 * time.Second
)

// mountPoints lists fallback letters (after the preferred one), in the
// same order of preference as the sibling ADB driver.
var mountPoints = []string{
	"S:", "Q:", "R:", "T:", "U:", "V:", "W:", "X:", "Y:", "Z:",
	"D:", "E:", "F:", "G:", "H:", "J:", "K:", "L:", "M:", "N:", "O:", "P:",
}

// Run connects to the configured SSH server, mounts it, and - if the
// connection drops - unmounts, waits, reconnects and remounts, until ctx
// is cancelled.
func Run(ctx context.Context, cfg config.Config) error {
	for {
		if err := ctx.Err(); err != nil {
			return nil
		}

		if err := runOnce(ctx, cfg); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			slog.Error("session ended; will reconnect", "target", cfg.String(), "error", err)
		}

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(reconnectDelay):
		}
	}
}

func runOnce(ctx context.Context, cfg config.Config) error {
	// The keepalive goroutine in remote.Dial needs to unmount this session
	// when the connection dies; the host only exists after dialing, so
	// hand the callback a way to reach it once it is created.
	hostRef := &hostRef{}
	client, err := remote.Dial(cfg, hostRef.unmount)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()

	root, err := client.RemoteRoot()
	if err != nil {
		return err
	}
	// Probe the root before mounting: WinFsp fails the mount if the first
	// stat/statfs request errors out.
	if _, err := client.SFTP().Stat(root); err != nil {
		return fmt.Errorf("stat remote root %s: %w", root, err)
	}

	mountPoint, err := findMountPoint(cfg.DriveLetter)
	if err != nil {
		return err
	}

	volumeName := cfg.VolumeName
	if volumeName == "" {
		volumeName = cfg.User + "@" + cfg.Host
	}
	fsys := winfs.New(client, root, volumeName)
	host := fuse.NewFileSystemHost(fsys)
	host.SetCapReaddirPlus(true)
	hostRef.set(host)

	defer hostRef.set(nil)

	// Stop the mount when the context is cancelled (Ctrl+C in console mode).
	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			host.Unmount()
		case <-stopWatch:
		}
	}()

	slog.Info("mounting", "target", cfg.String(), "remoteRoot", root, "drive", mountPoint)
	mountErr := make(chan error, 1)
	mountDone := make(chan struct{})
	go func() {
		defer close(mountDone)
		defer func() {
			if recovered := recover(); recovered != nil {
				select {
				case mountErr <- fmt.Errorf("WinFsp mount panicked: %v", recovered):
				default:
				}
			}
		}()
		if ok := host.Mount(mountPoint, winfs.MountOptions(volumeName)); !ok {
			select {
			case mountErr <- errors.New("WinFsp mount failed"):
			default:
			}
		}
	}()

	if err := waitForMountPoint(ctx, mountPoint, mountErr); err != nil {
		host.Unmount()
		return err
	}
	slog.Info("mounted", "drive", mountPoint, "target", cfg.String())

	// Periodic status line (transferred bytes + content-cache counters)
	// so a long-lived console session visibly stays alive and the hidden
	// log file shows steady progress.
	stopStatus := make(chan struct{})
	defer close(stopStatus)
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-stopStatus:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				up, down, entries, cacheBytes, hits, misses := fsys.Stats()
				slog.Info("status",
					"drive", mountPoint,
					"up", winfs.FormatBytes(up),
					"down", winfs.FormatBytes(down),
					"cache", fmt.Sprintf("%d files / %s", entries, winfs.FormatBytes(cacheBytes)),
					"hits", hits, "misses", misses)
			}
		}
	}()

	select {
	case <-ctx.Done():
		host.Unmount()
		return ctx.Err()
	case <-mountDone:
		select {
		case err := <-mountErr:
			return err
		default:
			return errors.New("unmounted (connection lost)")
		}
	}
}

// hostRef bridges the disconnect callback (known at dial time) to the
// FileSystemHost (created afterwards).
type hostRef struct {
	mu   sync.Mutex
	host *fuse.FileSystemHost
}

func (r *hostRef) set(h *fuse.FileSystemHost) {
	r.mu.Lock()
	r.host = h
	r.mu.Unlock()
}

func (r *hostRef) unmount() {
	r.mu.Lock()
	h := r.host
	r.mu.Unlock()
	if h != nil {
		slog.Warn("ssh connection lost; unmounting so the driver can reconnect")
		h.Unmount()
	}
}

func findMountPoint(preferred string) (string, error) {
	preferred = strings.ToUpper(strings.TrimSpace(preferred))
	preferred = strings.TrimSuffix(preferred, ":")
	candidates := []string{}
	if len(preferred) == 1 {
		candidates = append(candidates, preferred+":")
	}
	for _, mp := range mountPoints {
		if len(candidates) == 0 || mp != candidates[0] {
			candidates = append(candidates, mp)
		}
	}
	for _, mountPoint := range candidates {
		if _, err := os.Stat(mountPoint + "\\"); errors.Is(err, os.ErrNotExist) {
			return mountPoint, nil
		}
	}
	return "", errors.New("no free drive letter")
}

func waitForMountPoint(ctx context.Context, mountPoint string, mountErr <-chan error) error {
	deadline := time.Now().Add(mountTimeout)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(mountPoint + "\\"); err == nil {
			return nil
		}
		select {
		case err := <-mountErr:
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for %s to be mounted", mountPoint)
}
