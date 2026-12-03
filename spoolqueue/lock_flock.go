//go:build darwin || dragonfly || freebsd || linux || netbsd || openbsd

package spoolqueue

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func lock(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("spoolqueue: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("spoolqueue: lock: %w", err)
	}
	return f.Close, nil
}
