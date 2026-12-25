package store

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// ErrLocked is Flock giving up on a lock another holder kept past the wait.
var ErrLocked = errors.New("locked by another process")

// flockPoll is the interval between attempts on a held lock.
const flockPoll = 50 * time.Millisecond

// Flock takes the exclusive flock on an existing file or directory, waiting up
// to wait for another holder, and returns the handle whose Close releases it.
// The lock leaves nothing in the tree and dies with its process. Two opens
// exclude each other within one process as they do across two.
func Flock(path string, wait time.Duration) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(wait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, fmt.Errorf("lock %s: %w", ShortenPath(path), err)
		}
		if !time.Now().Before(deadline) {
			f.Close()
			return nil, ErrLocked
		}
		time.Sleep(flockPoll)
	}
}
