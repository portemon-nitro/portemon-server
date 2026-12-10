package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestServiceLockExcludesAndReleases(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, ".service.lock")

	first, err := AcquireServiceLock(dir)
	if err != nil {
		t.Fatal(err)
	}
	infoBefore, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if infoBefore.Mode().Perm() != 0o600 {
		t.Errorf("lock file perms = %v, want 0600", infoBefore.Mode().Perm())
	}

	if _, lockErr := AcquireServiceLock(dir); !errors.Is(lockErr, ErrLockHeld) {
		t.Fatalf("second lock err = %v, want ErrLockHeld", lockErr)
	}

	if closeErr := first.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	second, err := AcquireServiceLock(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	defer mustClose(t, second)

	infoAfter, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(infoBefore, infoAfter) {
		t.Fatal("lock file inode changed across release/reacquire")
	}
}
