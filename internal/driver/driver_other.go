//go:build !windows

package driver

import (
	"context"
	"errors"

	"sshdrive/internal/config"
)

// Run is only implemented on Windows, where WinFsp provides the mount.
func Run(_ context.Context, _ config.Config) error {
	return errors.New("sshdrive-driver only runs on Windows (WinFsp is required)")
}
