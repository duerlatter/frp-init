package device

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

func (r *Runner) acquireLock(ctx context.Context) (func() error, error) {
	return r.lockOperation(ctx, false)
}

// tryOperationLock returns a nil release function when another operation holds the lock.
func (r *Runner) tryOperationLock(ctx context.Context) (func() error, error) {
	return r.lockOperation(ctx, true)
}

// The lock inode is deliberately kept until reboot; unlinking a held lock permits races.
func (r *Runner) lockOperation(ctx context.Context, nonblocking bool) (func() error, error) {
	path := r.path("/run/frp-init/lock")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, fmt.Errorf("create operation lock directory: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, fmt.Errorf("open operation lock: %w", err)
	}
	for {
		if err = ctx.Err(); err != nil {
			return nil, errors.Join(err, f.Close())
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f.Close, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			return nil, errors.Join(fmt.Errorf("lock operation: %w", err), f.Close())
		}
		if nonblocking {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return nil, f.Close()
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, errors.Join(ctx.Err(), f.Close())
		case <-timer.C:
		}
	}
}
