//go:build linux || darwin

package planaccount

import (
	"context"
	"errors"
	"os"
	"syscall"
	"time"
)

var platformOpsImpl = platformFileBackend{
	openNoFollow: openFileNoFollowPlatform,
	syncDir:      syncDirPlatform,
	acquireLock:  acquireCrossProcessLockPlatform,
	releaseLock:  releaseLockPlatform,
}

func openFileNoFollowPlatform(path string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(path, flag|syscall.O_NOFOLLOW, perm)
}

func syncDirPlatform(dir string) error {
	file, err := openFileNoFollowPlatform(dir, os.O_RDONLY, 0)
	if err != nil {
		return err
	}
	syncErr := file.Sync()
	closeErr := file.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func acquireCrossProcessLockPlatform(ctx context.Context, path string, pollInterval time.Duration) (*crossProcessLock, Code) {
	file, err := openFileNoFollowPlatform(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, CodeStateInsecure
	}
	for {
		if ctx.Err() != nil {
			file.Close()
			return nil, CodeCancelled
		}
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &crossProcessLock{file: file}, ""
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			file.Close()
			return nil, CodeStateInsecure
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			file.Close()
			return nil, CodeCancelled
		case <-timer.C:
		}
	}
}

func releaseLockPlatform(file *os.File) {
	_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	_ = file.Close()
}
