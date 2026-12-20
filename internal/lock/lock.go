// Package lock provides exclusive locks between processes, backed by the
// operating system's file locks. The OS releases them when the holder exits,
// however it exits, so a crashed command never leaves a lock behind and
// nothing has to guess whether a lock is stale.
package lock

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// ErrBusy means the lock was still held when the wait ran out.
var ErrBusy = errors.New("lock is held by another process")

// Acquire takes the lock at path, retrying for up to wait. A zero wait tries
// once. The returned function releases it.
//
// The lock file is created if missing and never removed: deleting a file
// that another process has locked would let a third take a "new" lock on the
// same path.
func Acquire(ctx context.Context, path string, wait time.Duration) (release func(), err error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		locked, err := tryLock(f)
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if locked {
			return func() {
				unlock(f)
				_ = f.Close()
			}, nil
		}
		if !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, ErrBusy
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}
