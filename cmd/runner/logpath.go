//go:build !windows

package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/diagnostics"
	"github.com/ysya/runscaler/internal/layout"
)

// logWriter keeps a nil *LogFileWriter from becoming a non-nil io.Writer,
// which made every log line panic when file logging was off.
func logWriter(f *config.LogFileWriter) io.WriteCloser {
	if f == nil {
		return nil
	}
	return f
}

// logFileDecision is where runner run writes its own log.
type logFileDecision struct {
	Path     string // file to open
	Fallback string // opened when Path cannot be; "" when none
	Enabled  bool
	Warning  string // why a configured path was overridden or logging is off
}

// resolveLogFile decides the log file without touching the filesystem. Root
// accepts an explicit path only under the same /var/log rule the system unit
// uses, and keeps the default as a fallback for when opening it fails.
func resolveLogFile(cfg config.Config, id layout.Identity) logFileDecision {
	if cfg.LogFile != nil && *cfg.LogFile == "" {
		return logFileDecision{}
	}
	lay, layoutErr := layout.For(id)
	if cfg.LogFile == nil {
		if layoutErr != nil {
			return logFileDecision{Warning: fmt.Sprintf("file logging disabled: no default log location: %v", layoutErr)}
		}
		return logFileDecision{Path: lay.LogFile, Enabled: true}
	}
	path := *cfg.LogFile
	if !id.System() {
		return logFileDecision{Path: path, Enabled: true}
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if _, ok := layout.SystemLogsDirectory(path); !ok {
		return logFileDecision{
			Path:    lay.LogFile,
			Enabled: true,
			Warning: fmt.Sprintf("log-file %s ignored: root logs must be in a directory under %s named with letters, digits, '.', '_' or '-'; writing to %s", path, layout.SystemLogRoot, lay.LogFile),
		}
	}
	return logFileDecision{Path: path, Fallback: lay.LogFile, Enabled: true}
}

// logFileToRead picks the file `runner logs` shows: the decided log, or the
// fallback runner run writes to when it cannot open that one, if the decided
// log does not exist and the fallback does.
func logFileToRead(d logFileDecision, missing func(string) bool) (path string, fellBack bool) {
	if d.Fallback != "" && d.Fallback != d.Path && missing(d.Path) && !missing(d.Fallback) {
		return d.Fallback, true
	}
	return d.Path, false
}

// pathMissing reports whether path definitely does not exist; an
// unreadable parent counts as present so the read surfaces the real error.
func pathMissing(path string) bool {
	_, err := os.Lstat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// openLogFileFor opens a log for id: root walks from / without following
// symlinks and vets every directory below /var/log.
var openLogFileFor = func(id layout.Identity, path string) (*config.LogFileWriter, error) {
	if id.Root {
		return config.OpenRootLogFile(path, layout.SystemLogRoot, id.DirPerm())
	}
	return config.OpenLogFile(path, id.DirPerm())
}

// openRunLog opens the decided log, trying the fallback once, and returns the
// path it opened with the warnings to print before the logger exists.
func openRunLog(id layout.Identity, d logFileDecision) (*config.LogFileWriter, string, []string) {
	var warnings []string
	if d.Warning != "" {
		warnings = append(warnings, d.Warning)
	}
	if !d.Enabled {
		return nil, "", warnings
	}
	w, err := openLogFileFor(id, d.Path)
	if err == nil {
		return w, d.Path, warnings
	}
	warnings = append(warnings, fmt.Sprintf("cannot open log file %s: %v", d.Path, err))
	if d.Fallback == "" || d.Fallback == d.Path {
		return nil, "", warnings
	}
	if w, err = openLogFileFor(id, d.Fallback); err != nil {
		warnings = append(warnings, fmt.Sprintf("cannot open log file %s either: %v; continuing without a log file", d.Fallback, err))
		return nil, "", warnings
	}
	warnings = append(warnings, "writing to "+d.Fallback+" instead")
	return w, d.Fallback, warnings
}

func diagnosticDirectory(id layout.Identity, openedLog string) (string, error) {
	if openedLog == "" {
		lay, err := layout.For(id)
		if err != nil {
			return "", err
		}
		openedLog = lay.LogFile
	}
	// Use the directory actually opened (including fallback), resolving OS
	// aliases such as macOS /var before the report store's no-symlink walk.
	parent := filepath.Dir(openedLog)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(parent)
		if err == nil {
			parent = resolved
			break
		}
		if !os.IsNotExist(err) {
			return "", err
		}
		next := filepath.Dir(parent)
		if next == parent {
			return "", err
		}
		missing = append(missing, filepath.Base(parent))
		parent = next
	}
	for i := len(missing) - 1; i >= 0; i-- {
		parent = filepath.Join(parent, missing[i])
	}
	return filepath.Join(parent, "diagnostics"), nil
}

func openManagerLog(cfg config.Config) (io.WriteCloser, string) {
	id := layout.CurrentIdentity()
	logFile, openedLog, logWarnings := openRunLog(id, resolveLogFile(cfg, id))
	for _, w := range logWarnings {
		fmt.Fprintln(os.Stderr, "Warning: "+w)
	}
	return logWriter(logFile), openedLog
}

func openDiagnostics(cfg config.Config, openedLog string, logger *slog.Logger) *diagnostics.Store {
	if !cfg.Diagnostics.IsEnabled() {
		return nil
	}
	dir, err := diagnosticDirectory(layout.CurrentIdentity(), openedLog)
	if err != nil {
		logger.Warn("Failure diagnostics unavailable: cannot resolve log directory")
		return nil
	}
	return diagnostics.NewStore(dir, cfg.Diagnostics.CaptureLogs)
}
