package lock

import (
	"fmt"
	"sync"

	"golang.org/x/sys/windows"
)

const DefaultPath = `Global\Runscaler.Manager`

// Acquire holds a named kernel object across interactive sessions. We only
// need its lifetime, so no goroutine needs to own the mutex on an OS thread.
func Acquire(name string, _ Info) (func(), error) {
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, ptr)
	if err == windows.ERROR_ALREADY_EXISTS {
		_ = windows.CloseHandle(h)
		return nil, &AlreadyRunningError{Path: name}
	}
	if err != nil {
		return nil, fmt.Errorf("acquire runner lock %s: %w", name, err)
	}
	return sync.OnceFunc(func() { _ = windows.CloseHandle(h) }), nil
}
