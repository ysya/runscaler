package main

import "os"

// stdoutIsDevNull reports whether stdout is discarded, as generated launchd
// agents set it.
func stdoutIsDevNull() bool {
	out, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	null, err := os.Stat(os.DevNull)
	return err == nil && os.SameFile(out, null)
}

// logConsole keeps log lines visible when stdout is discarded and no log
// file is open, by sending them to stderr instead.
func logConsole(stdoutDiscarded, fileOpen bool) *os.File {
	if stdoutDiscarded && !fileOpen {
		return os.Stderr
	}
	return os.Stdout
}
