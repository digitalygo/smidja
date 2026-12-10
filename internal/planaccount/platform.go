package planaccount

import (
	"context"
	"errors"
	"os"
	"time"
)

var errPlatformUnsupported = errors.New("planaccount: platform does not support verified secure file operations")

type crossProcessLock struct {
	file *os.File
}

type platformFileBackend struct {
	openNoFollow func(path string, flag int, perm os.FileMode) (*os.File, error)
	syncDir      func(dir string) error
	acquireLock  func(ctx context.Context, path string, pollInterval time.Duration) (*crossProcessLock, Code)
	releaseLock  func(file *os.File)
}

var platformOps = platformOpsImpl

func platformSecureFileOpsAvailable() bool {
	return platformOps.openNoFollow != nil && platformOps.syncDir != nil && platformOps.acquireLock != nil
}

func openFileNoFollow(path string, flag int, perm os.FileMode) (*os.File, error) {
	if platformOps.openNoFollow == nil {
		return nil, errPlatformUnsupported
	}
	return platformOps.openNoFollow(path, flag, perm)
}

func syncDir(dir string) error {
	if platformOps.syncDir == nil {
		return errPlatformUnsupported
	}
	return platformOps.syncDir(dir)
}

func acquireCrossProcessLock(ctx context.Context, path string, pollInterval time.Duration) (*crossProcessLock, Code) {
	if ctx == nil {
		return nil, CodeInvalidArgument
	}
	if pollInterval <= 0 {
		pollInterval = 10 * time.Millisecond
	}
	if ctx.Err() != nil {
		return nil, CodeCancelled
	}
	if platformOps.acquireLock == nil {
		return nil, CodeStateInsecure
	}
	return platformOps.acquireLock(ctx, path, pollInterval)
}

func (l *crossProcessLock) release() {
	if l == nil || l.file == nil {
		return
	}
	file := l.file
	l.file = nil
	if platformOps.releaseLock != nil {
		platformOps.releaseLock(file)
		return
	}
	_ = file.Close()
}
