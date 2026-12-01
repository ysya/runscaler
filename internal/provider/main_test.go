package provider

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// TestMain gives the package's tests an empty Tart home. A provider built
// without one resolves $TART_HOME and then ~/.tart, and a test that boots a
// VM there rewrites the config.json of a real VM of the same name.
func TestMain(m *testing.M) {
	os.Exit(runWithEmptyTartHome(m))
}

func runWithEmptyTartHome(m *testing.M) int {
	home, err := os.MkdirTemp("", "runscaler-test-tart-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create test Tart home:", err)
		return 1
	}
	defer os.RemoveAll(home)
	if err := os.Setenv("TART_HOME", home); err != nil {
		fmt.Fprintln(os.Stderr, "set TART_HOME:", err)
		return 1
	}
	return m.Run()
}

func TestTartHomeOfTestsIsNotTheUsers(t *testing.T) {
	userHome, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home directory to protect: %v", err)
	}
	got, err := TartHomeDir("")
	if err != nil {
		t.Fatalf("TartHomeDir() error: %v", err)
	}
	if got == filepath.Join(userHome, ".tart") {
		t.Fatalf("tests resolve the user's Tart home %s", got)
	}
}
