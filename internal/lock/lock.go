// Package lock provides the machine-wide process lock shared by runner run
// and destructive maintenance commands.
package lock

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const DefaultPath = "/tmp/runner.lock"

// refreshInterval is how often a held lock rewrites its file. /tmp is swept
// for files nobody has touched in days (three on macOS, where tmp_cleaner
// runs daily), and a lock that only its holder's flock keeps alive would be
// deleted from under a long-running runner.
var refreshInterval = time.Hour

var ErrAlreadyRunning = errors.New("another runner is already running")

// sysOps are the system calls Acquire depends on, replaceable in tests.
type sysOps struct {
	open    func(path string, mode int, perm uint32) (int, error)
	fstat   func(fd int, stat *unix.Stat_t) error
	fchmod  func(fd int, mode uint32) error
	geteuid func() int
}

var sys = sysOps{open: unix.Open, fstat: unix.Fstat, fchmod: unix.Fchmod, geteuid: os.Geteuid}

// openLockFile opens an existing lock without O_CREAT and creates a missing
// one with O_EXCL. With fs.protected_regular enabled, the kernel refuses an
// O_CREAT open of a file in /tmp owned by someone else, even for root, so a
// plain O_CREAT open would lock root out of a file a user created first.
func openLockFile(path string) (int, error) {
	const flags = unix.O_RDWR | unix.O_CLOEXEC | unix.O_NOFOLLOW
	for attempt := 0; attempt < 3; attempt++ {
		fd, err := sys.open(path, flags, 0)
		if !errors.Is(err, unix.ENOENT) {
			return fd, err
		}
		fd, err = sys.open(path, flags|unix.O_CREAT|unix.O_EXCL, 0o666)
		if !errors.Is(err, unix.EEXIST) {
			return fd, err
		}
	}
	return -1, fmt.Errorf("%s was repeatedly created and removed while opening it", path)
}

// Info is diagnostic metadata stored in the lock file. The kernel flock is
// the only source of truth; this content may be stale or malformed.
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

// Acquire obtains a non-blocking exclusive flock. The file is opened with
// O_NOFOLLOW and verified as regular so a privileged service cannot be tricked
// into following a /tmp symlink. The file deliberately remains in place after
// release: unlinking a flock file can split contenders across two inodes and
// break mutual exclusion. The lock guards against accidentally starting a second runner; it is not a security boundary against local users.
func Acquire(path string, info Info) (release func(), err error) {
	fd, err := openLockFile(path)
	if err != nil {
		return nil, fmt.Errorf("open runner lock %s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if f == nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("open runner lock %s: invalid file descriptor", path)
	}
	closeOnError := true
	defer func() {
		if closeOnError {
			_ = f.Close()
		}
	}()

	var stat unix.Stat_t
	if err := sys.fstat(fd, &stat); err != nil {
		return nil, fmt.Errorf("inspect runner lock %s: %w", path, err)
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, fmt.Errorf("runner lock %s is not a regular file", path)
	}
	// A hard link would let the lock chmod and truncate another file.
	if uint64(stat.Nlink) != 1 {
		return nil, fmt.Errorf("runner lock %s has %d hard links; remove it once no runner is running", path, stat.Nlink)
	}
	// Root-run and user-run instances must be able to contend on the same file.
	// Only its owner may chmod it; everyone else can use it as it is.
	if int(stat.Uid) == sys.geteuid() {
		if err := sys.fchmod(fd, 0o666); err != nil {
			return nil, fmt.Errorf("set runner lock permissions %s: %w", path, err)
		}
	}

	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
			return nil, &AlreadyRunningError{Path: path, Info: readInfo(f)}
		}
		return nil, fmt.Errorf("acquire runner lock %s: %w", path, err)
	}

	content, err := writeInfo(f, info)
	if err != nil {
		_ = unix.Flock(fd, unix.LOCK_UN)
		return nil, fmt.Errorf("write runner lock %s: %w", path, err)
	}

	closeOnError = false
	stop := make(chan struct{})
	stopped := make(chan struct{})
	interval := refreshInterval
	go func() {
		defer close(stopped)
		keepFresh(f, content, interval, stop)
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			// Stop refreshing before unlocking: a later write would
			// replace the next holder's details with this one's.
			close(stop)
			<-stopped
			_ = unix.Flock(fd, unix.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}

// keepFresh rewrites the holder's details in place every interval until stop
// closes, which renews the file's modification time. The bytes never change,
// so a contender reading them during a write still sees them whole. A failed
// write is retried at the next interval.
func keepFresh(f *os.File, content []byte, interval time.Duration, stop <-chan struct{}) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			_, _ = f.WriteAt(content, 0)
		}
	}
}

func readInfo(f *os.File) *Info {
	if _, err := f.Seek(0, 0); err != nil {
		return nil
	}
	var info Info
	if err := json.NewDecoder(f).Decode(&info); err != nil {
		return nil
	}
	return &info
}

// writeInfo replaces the file's content with info and returns what it wrote.
func writeInfo(f *os.File, info Info) ([]byte, error) {
	content, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	content = append(content, '\n')
	if err := f.Truncate(0); err != nil {
		return nil, err
	}
	if _, err := f.WriteAt(content, 0); err != nil {
		return nil, err
	}
	return content, f.Sync()
}
