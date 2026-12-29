package lock

import (
	"errors"
	"fmt"
	"os"
	"testing"
)

func TestWindowsManagerLock(t *testing.T) {
	name := fmt.Sprintf(`Global\Runscaler.Test.%d`, os.Getpid())
	release, err := Acquire(name, Info{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := Acquire(name, Info{}); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second manager error = %v", err)
	}
	release()
	again, err := Acquire(name, Info{})
	if err != nil {
		t.Fatal(err)
	}
	again()
}
