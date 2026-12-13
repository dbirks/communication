//go:build unix

package local

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

// errLockHeld is the internal sentinel for "the flock is already held by
// somebody else"; Lock maps it to ErrAlreadyRunning.
var errLockHeld = errors.New("lock held by another process")

// tryLockFile takes LOCK_EX without blocking.
func tryLockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		// EWOULDBLOCK and EAGAIN are the same errno on Linux and darwin;
		// EACCES is what some BSDs report for a contended non-blocking lock.
		if errors.Is(err, syscall.EWOULDBLOCK) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return errLockHeld
		}
		return err
	}
	return nil
}

// unlockFile releases a lock taken by tryLockFile. A descriptor that is
// already closed (EBADF) counts as released.
func unlockFile(f *os.File) error {
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_UN); err != nil && !errors.Is(err, syscall.EBADF) {
		return fmt.Errorf("local: cannot unlock %s: %w", f.Name(), err)
	}
	return nil
}

// assertOwnedByUs refuses a pre-existing root that another user owns: writing
// our database and secrets into it would either fail or leak. A var so the
// behaviour is assertable from tests: a non-root test cannot fabricate a real
// foreign-uid directory.
var assertOwnedByUs = func(path string) error {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("local: cannot inspect %s: %w", path, err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("local: data dir %s is owned by uid %d, this process is uid %d", path, st.Uid, os.Getuid())
	}
	return nil
}
