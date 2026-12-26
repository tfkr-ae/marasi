package filelock

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// pollDelay is the wait between attempts at a lock another holder has.
const pollDelay = 10 * time.Millisecond

// Acquire polls for an exclusive lock on path until ctx is done.
// name says what the lock guards in the errors.
func Acquire(ctx context.Context, path, name string) (*os.File, error) {
	lock, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		return nil, fmt.Errorf("opening %s lock %s: %w", name, path, err)
	}
	ticker := time.NewTicker(pollDelay)
	defer ticker.Stop()
	for {
		if err := ctx.Err(); err != nil {
			return nil, errors.Join(err, lock.Close())
		}
		if err := TryLock(lock); err == nil {
			return lock, nil
		} else if !IsUnavailable(err) {
			return nil, errors.Join(fmt.Errorf("locking %s %s: %w", name, path, err), lock.Close())
		}
		select {
		case <-ctx.Done():
			return nil, errors.Join(ctx.Err(), lock.Close())
		case <-ticker.C:
		}
	}
}
