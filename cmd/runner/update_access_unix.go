//go:build !windows

package main

import (
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func checkUpdateAccess(path, updater string) error {
	if err := unix.Access(filepath.Dir(path), unix.W_OK|unix.X_OK); err != nil {
		return fmt.Errorf("update target %s is not writable: %w\n\n  %s", path, os.ErrPermission, updatePermissionHint(updater, path, lstatFile))
	}
	return nil
}
