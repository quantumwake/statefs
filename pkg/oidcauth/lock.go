package oidcauth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// lockPoll is how often a waiter retries the refresh lock.
const lockPoll = 20 * time.Millisecond

// errLockBusy is another holder of the refresh lock (tryLock's answer).
var errLockBusy = errors.New("oidcauth: refresh lock is held")

// lockExclusive takes the refresh lock, waiting for another process or
// goroutine to release it until ctx ends. The kernel drops the lock when
// its holder exits, so a crashed refresh never leaves it held.
func lockExclusive(ctx context.Context, path string) (*os.File, error) {
	for {
		f, err := tryLock(path)
		if err == nil {
			return f, nil
		}

		if !errors.Is(err, errLockBusy) {
			return nil, fmt.Errorf("oidcauth: refresh lock: %v", err)
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("oidcauth: waiting for the refresh lock: %w", ctx.Err())
		case <-time.After(lockPoll):
		}
	}
}
