package config

import (
	"io"
	"os"

	"github.com/charmbracelet/colorprofile"
)

// outputWriter tees log output to the console and, when enabled, the log
// file. The file copy is stripped of styling so runner.log stays plain text.
func outputWriter(console *os.File, file io.Writer) io.Writer {
	if file == nil {
		return console
	}
	return io.MultiWriter(console, &colorprofile.Writer{Forward: file, Profile: colorprofile.NoTTY})
}

// consoleColorProfile picks log styling from the console itself: color on an
// interactive terminal, plain text on the pipes, sockets and files that
// systemd, launchd, docker run without -t and CI provide. charmlog would
// otherwise probe its writer, and the tee outputWriter builds for a log file
// is never a terminal. NO_COLOR, CLICOLOR_FORCE and TERM=dumb are honored.
func consoleColorProfile(console *os.File) colorprofile.Profile {
	return colorprofile.Detect(console, os.Environ())
}
