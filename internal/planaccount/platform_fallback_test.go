package planaccount

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func installUnsupportedPlatformOps(t *testing.T) {
	t.Helper()
	original := platformOps
	t.Cleanup(func() { platformOps = original })
	platformOps = platformFileBackend{}
}

func TestUnsupportedPlatformRefusesCredentialFileAccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	installUnsupportedPlatformOps(t)
	if platformSecureFileOpsAvailable() {
		t.Fatal("empty platform backend reported secure file operations as available")
	}
	if _, err := New(dir); CodeOf(err) != CodeStateInsecure {
		t.Fatalf("New on unsupported platform code=%s err=%v", CodeOf(err), err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("New on unsupported platform created state directory: %v", err)
	}
	file := filepath.Join(t.TempDir(), "account.json")
	if err := os.WriteFile(file, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if opened, err := openFileNoFollow(file, os.O_RDONLY, 0); err == nil {
		opened.Close()
		t.Fatal("secure open on unsupported platform succeeded")
	}
	if err := syncDir(filepath.Dir(file)); err == nil {
		t.Fatal("directory sync on unsupported platform succeeded")
	}
	lockPath := filepath.Join(t.TempDir(), "account.json.lock")
	if lock, code := acquireCrossProcessLock(context.Background(), lockPath, time.Millisecond); lock != nil || code != CodeStateInsecure {
		t.Fatalf("lock on unsupported platform lock=%v code=%s", lock, code)
	}
	if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
		t.Fatalf("lock on unsupported platform created a lock file: %v", err)
	}
	if _, code := acquireCrossProcessLock(nil, lockPath, time.Millisecond); code != CodeInvalidArgument {
		t.Fatalf("nil context lock code=%s", code)
	}
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, code := acquireCrossProcessLock(cancelled, lockPath, time.Millisecond); code != CodeCancelled {
		t.Fatalf("cancelled lock code=%s", code)
	}
}

func TestUnsupportedPlatformRefusesPersistedCredentialAccess(t *testing.T) {
	account, _, _, _ := newTestAccount(t)
	state := readPersisted(t, account)
	before, err := os.ReadFile(account.statePath)
	if err != nil {
		t.Fatal(err)
	}
	installUnsupportedPlatformOps(t)
	if account.SignedIn() {
		t.Fatal("signed-in status attested without secure file access")
	}
	if _, code := account.readState(false); code != CodeStateInsecure {
		t.Fatalf("read state on unsupported platform code=%s", code)
	}
	if code := account.writeState(state); code != CodeStateInsecure {
		t.Fatalf("write state on unsupported platform code=%s", code)
	}
	after, err := os.ReadFile(account.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Fatal("write state on unsupported platform modified persisted credentials")
	}
	if err := account.Login(context.Background(), func(string) error { return nil }); CodeOf(err) != CodeStateInsecure {
		t.Fatalf("login on unsupported platform code=%s err=%v", CodeOf(err), err)
	}
	var nilLock *crossProcessLock
	nilLock.release()
	emptyLock := &crossProcessLock{}
	emptyLock.release()
}

func TestLockReleaseWithoutPlatformBackendClosesFile(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "test.lock")
	lock, code := acquireCrossProcessLock(context.Background(), lockPath, time.Millisecond)
	if code != "" || lock == nil {
		t.Fatalf("acquire lock code=%s lock=%v", code, lock)
	}
	original := platformOps
	platformOps = platformFileBackend{}
	lock.release()
	platformOps = original
	second, code := acquireCrossProcessLock(context.Background(), lockPath, time.Millisecond)
	if code != "" || second == nil {
		t.Fatalf("lock after fallback release code=%s lock=%v", code, second)
	}
	second.release()
}
