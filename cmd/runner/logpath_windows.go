package main

import (
	"io"
	"log/slog"

	"github.com/ysya/runscaler/internal/config"
	"github.com/ysya/runscaler/internal/diagnostics"
)

// The Windows preview uses foreground console logging only.
func openManagerLog(config.Config) (io.WriteCloser, string)                  { return nil, "" }
func openDiagnostics(config.Config, string, *slog.Logger) *diagnostics.Store { return nil }
