// Package lock guards against concurrent operations on the same host.
package lock

import (
	"errors"
	"fmt"
	"time"
)

var ErrAlreadyRunning = errors.New("another runner is already running")

// Info is best-effort diagnostic metadata stored in the Unix lock file.
// Only the operating system lock is authoritative.
type Info struct {
	PID        int       `json:"pid"`
	StartedAt  time.Time `json:"started_at"`
	ConfigPath string    `json:"config_path,omitempty"`
}

// AlreadyRunningError includes best-effort information about the process that
// currently holds the lock.
type AlreadyRunningError struct {
	Path string
	Info *Info
}

func (e *AlreadyRunningError) Error() string {
	if e.Info == nil {
		return fmt.Sprintf("%s (%s)", ErrAlreadyRunning, e.Detail())
	}
	return fmt.Sprintf("%s on this host (%s)", ErrAlreadyRunning, e.Detail())
}

// Detail names the lock's holder: its PID, start time and config when the
// lock file records them, else the held lock's path.
func (e *AlreadyRunningError) Detail() string {
	if e.Info == nil {
		return fmt.Sprintf("lock %s is held", e.Path)
	}
	detail := fmt.Sprintf("PID %d, started %s", e.Info.PID, e.Info.StartedAt.Format(time.DateTime))
	if e.Info.ConfigPath != "" {
		detail += ", config " + e.Info.ConfigPath
	}
	return detail
}

func (e *AlreadyRunningError) Unwrap() error { return ErrAlreadyRunning }
