package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"golang.org/x/sys/unix"
)

// ErrLockHeld reports that another process holds the service lock.
var ErrLockHeld = errors.New("store: service lock already held")

// lockCloser owns the lock file descriptor. Closing releases the lock;
// the lock file itself is never unlinked, so its inode stays stable.
type lockCloser struct {
	file *os.File
	once sync.Once
	err  error
}

func (l *lockCloser) Close() error {
	l.once.Do(func() {
		l.err = l.file.Close()
	})
	return l.err
}

// AcquireServiceLock opens .service.lock in dataDir and takes an
// exclusive non-blocking flock. It returns ErrLockHeld when another
// process already holds the lock.
func AcquireServiceLock(dataDir string) (io.Closer, error) {
	return acquireFileLock(dataDir, ".service.lock", "service")
}

// AcquireMaintenanceLock opens .maintenance.lock in dataDir and takes
// an exclusive non-blocking flock, serializing storage maintenance
// commands (snapshot, db-check, migrate, init, restore) against each
// other without excluding the serving process, which holds only the
// service lock. It returns ErrLockHeld when contention is detected.
// Commands that need both locks acquire the service lock first.
func AcquireMaintenanceLock(dataDir string) (io.Closer, error) {
	return acquireFileLock(dataDir, ".maintenance.lock", "maintenance")
}

func acquireFileLock(dataDir, name, label string) (io.Closer, error) {
	path := filepath.Join(dataDir, name)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // #nosec G304 -- path is the operator-configured data directory
	if err != nil {
		return nil, fmt.Errorf("store: open %s lock: %w", label, err)
	}
	if err := unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		if closeErr := file.Close(); closeErr != nil {
			return nil, fmt.Errorf("store: lock %s file: %w (close: %w)", label, err, closeErr)
		}
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, ErrLockHeld
		}
		return nil, fmt.Errorf("store: lock %s file: %w", label, err)
	}
	return &lockCloser{file: file}, nil
}
