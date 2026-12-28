//go:build !windows

package lock

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func withSys(t *testing.T, replace func(*sysOps)) {
	t.Helper()
	saved := sys
	replace(&sys)
	t.Cleanup(func() { sys = saved })
}

func TestAcquireRejectsHardLinkedLockFile(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "precious")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner.lock")
	if err := os.Link(target, path); err != nil {
		t.Fatal(err)
	}

	if _, err := Acquire(path, Info{PID: 1}); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("Acquire() on hard link = %v, want hard link error", err)
	}
	info, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" || info.Mode().Perm() != 0o600 {
		t.Fatalf("hard link target changed: %q mode %o", data, info.Mode().Perm())
	}
}

func TestAcquireLeavesForeignOwnedLockModeAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	if err := os.WriteFile(path, nil, 0o666); err != nil {
		t.Fatal(err)
	}
	chmods := 0
	withSys(t, func(s *sysOps) {
		realFstat := s.fstat
		s.fstat = func(fd int, st *unix.Stat_t) error {
			err := realFstat(fd, st)
			st.Uid = uint32(os.Geteuid() + 1)
			return err
		}
		s.fchmod = func(int, uint32) error {
			chmods++
			return nil
		}
	})

	release, err := Acquire(path, Info{PID: 1})
	if err != nil {
		t.Fatalf("Acquire() on a lock owned by someone else = %v", err)
	}
	release()
	if chmods != 0 {
		t.Fatalf("fchmod called %d times on a lock this process does not own", chmods)
	}
}

func TestAcquireCreatesMissingLockExclusively(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	var modes []int
	withSys(t, func(s *sysOps) {
		realOpen := s.open
		s.open = func(p string, mode int, perm uint32) (int, error) {
			modes = append(modes, mode)
			return realOpen(p, mode, perm)
		}
	})

	release, err := Acquire(path, Info{PID: 1})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(modes) != 2 || modes[0]&unix.O_CREAT != 0 || modes[1]&(unix.O_CREAT|unix.O_EXCL) != unix.O_CREAT|unix.O_EXCL {
		t.Fatalf("open modes = %#v, want plain open then O_CREAT|O_EXCL", modes)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o666 {
		t.Fatalf("created lock mode = %o, want 666", info.Mode().Perm())
	}
}

func TestAcquireRetriesWhenAnotherProcessCreatesTheLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	var modes []int
	withSys(t, func(s *sysOps) {
		realOpen := s.open
		s.open = func(p string, mode int, perm uint32) (int, error) {
			modes = append(modes, mode)
			switch len(modes) {
			case 1:
				return -1, unix.ENOENT
			case 2:
				// Another runner wins the create race.
				if err := os.WriteFile(p, nil, 0o666); err != nil {
					return -1, err
				}
				return -1, unix.EEXIST
			}
			return realOpen(p, mode, perm)
		}
	})

	release, err := Acquire(path, Info{PID: 1})
	if err != nil {
		t.Fatal(err)
	}
	release()
	if len(modes) != 3 || modes[2]&unix.O_CREAT != 0 {
		t.Fatalf("open modes = %#v, want a plain reopen after EEXIST", modes)
	}
}

func TestAcquireExclusiveAndReusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	info := Info{PID: 123, StartedAt: time.Date(2026, 8, 12, 1, 2, 3, 0, time.UTC), ConfigPath: "/tmp/config.toml"}

	release, err := Acquire(path, info)
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}

	_, err = Acquire(path, Info{PID: 456})
	if !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("second Acquire() error = %v, want ErrAlreadyRunning", err)
	}
	var held *AlreadyRunningError
	if !errors.As(err, &held) || held.Info == nil || held.Info.PID != 123 {
		t.Fatalf("second Acquire() details = %#v, want PID 123", held)
	}

	release()
	release() // idempotent

	releaseAgain, err := Acquire(path, Info{PID: 789})
	if err != nil {
		t.Fatalf("Acquire() after release error = %v", err)
	}
	releaseAgain()

	if _, err := os.Stat(path); err != nil {
		t.Fatalf("lock file should remain in place: %v", err)
	}
}

func TestAcquireRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "runner.lock")
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}

	if _, err := Acquire(path, Info{PID: 1}); err == nil {
		t.Fatal("Acquire() on symlink succeeded, want error")
	}
	data, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "keep" {
		t.Fatalf("symlink target changed to %q", data)
	}
}

func TestAcquireIgnoresCorruptDiagnosticContent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	if err := os.WriteFile(path, []byte("not-json"), 0o666); err != nil {
		t.Fatal(err)
	}

	release, err := Acquire(path, Info{PID: 42})
	if err != nil {
		t.Fatalf("Acquire() error = %v", err)
	}
	release()
}

func TestAlreadyRunningErrorDetailNamesTheHolder(t *testing.T) {
	started := time.Date(2026, 11, 9, 10, 30, 0, 0, time.Local)
	for _, tc := range []struct {
		name string
		err  *AlreadyRunningError
		want string
	}{
		{"recorded holder", &AlreadyRunningError{Path: "/tmp/runner.lock", Info: &Info{PID: 4242, StartedAt: started, ConfigPath: "/etc/runner/config.toml"}}, "PID 4242, started 2026-11-09 10:30:00, config /etc/runner/config.toml"},
		{"holder without config", &AlreadyRunningError{Path: "/tmp/runner.lock", Info: &Info{PID: 7, StartedAt: started}}, "PID 7, started 2026-11-09 10:30:00"},
		{"unrecorded holder", &AlreadyRunningError{Path: "/tmp/runner.lock"}, "lock /tmp/runner.lock is held"},
	} {
		if got := tc.err.Detail(); got != tc.want {
			t.Errorf("%s: Detail() = %q, want %q", tc.name, got, tc.want)
		}
		if !strings.Contains(tc.err.Error(), "("+tc.want+")") {
			t.Errorf("%s: Error() = %q, want it to carry the detail", tc.name, tc.err.Error())
		}
	}
}

func withRefreshInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	saved := refreshInterval
	refreshInterval = interval
	t.Cleanup(func() { refreshInterval = saved })
}

// agedLock backdates path the way a lock left untouched for days looks to a
// temporary-file cleaner, and returns the timestamp it set.
func agedLock(t *testing.T, path string) time.Time {
	t.Helper()
	stale := time.Now().Add(-96 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(path, stale, stale); err != nil {
		t.Fatal(err)
	}
	return stale
}

func lockModTime(t *testing.T, path string) time.Time {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.ModTime()
}

// macOS deletes /tmp files untouched for three days, and a deleted lock lets
// a second runner or doctor --fix acquire a fresh one while the first still
// runs. A held lock must therefore keep looking recently used.
func TestHeldLockKeepsItsFileRecentlyModified(t *testing.T) {
	withRefreshInterval(t, 10*time.Millisecond)
	path := filepath.Join(t.TempDir(), "runner.lock")
	release, err := Acquire(path, Info{PID: 123, StartedAt: time.Date(2026, 8, 12, 1, 2, 3, 0, time.UTC), ConfigPath: "/etc/runner/config.toml"})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	stale := agedLock(t, path)

	deadline := time.Now().Add(5 * time.Second)
	for !lockModTime(t, path).After(stale.Add(time.Hour)) {
		if time.Now().After(deadline) {
			t.Fatalf("held lock still looks last modified at %s; a temporary-file cleaner would delete it", lockModTime(t, path))
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Refreshing must not disturb what a contender reads about the holder.
	_, err = Acquire(path, Info{PID: 456})
	var held *AlreadyRunningError
	if !errors.As(err, &held) || held.Info == nil || held.Info.PID != 123 || held.Info.ConfigPath != "/etc/runner/config.toml" {
		t.Fatalf("contender saw %#v (%v), want the holder's PID 123 and config", held, err)
	}
}

// Probes and the Tart inspection lock acquire and release many times in one
// process, so a release that left its refresher behind would pile them up.
func TestReleaseStopsRefreshing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.lock")
	before := runtime.NumGoroutine()
	for range 20 {
		release, err := Acquire(path, Info{PID: 123})
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("%d goroutines outlived 20 released locks", after-before)
	}
}
