//go:build !unix

package local

import (
	"errors"
	"os"
)

var errLockHeld = errors.New("lock held by another process")

// errUnsupported mirrors the platform gap: flock is the single-instance
// mechanism and there is no portable equivalent here.
var errUnsupported = errors.New("local: single-instance locking is unsupported on this platform")

func tryLockFile(*os.File) error { return errUnsupported }

func unlockFile(*os.File) error { return nil }

// assertOwnedByUs is a no-op here: without st_uid there is nothing to compare
// os.Getuid() against. It is a var to match the unix seam.
var assertOwnedByUs = func(string) error { return nil }
