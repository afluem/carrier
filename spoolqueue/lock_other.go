//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd)

package spoolqueue

import (
	"errors"
	"fmt"
	"os"
)

func lock(path string) (func() error, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		return nil, ErrLocked
	}
	if err != nil {
		return nil, fmt.Errorf("spoolqueue: %w", err)
	}
	return func() error {
		_ = f.Close()
		return os.Remove(path)
	}, nil
}
