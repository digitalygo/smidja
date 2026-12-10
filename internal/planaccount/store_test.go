package planaccount

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewRejectsSymlinkedDirectoryWithoutWritingThroughLink(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim")
	if err := os.Mkdir(victim, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linkdir")
	if err := os.Symlink(victim, link); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := New(link)
	requireCode(t, err, CodeStateInsecure)
	entries, readErr := os.ReadDir(victim)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("symlink target received entries %v", entries)
	}
}

func TestNewRejectsSymlinkedStateFileWithoutFollowingIt(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "victim.json")
	original := []byte("victim-original\n")
	if err := os.WriteFile(victim, original, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, stateFileName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := New(dir)
	requireCode(t, err, CodeStateInsecure)
	data, readErr := os.ReadFile(victim)
	if readErr != nil {
		t.Fatal(readErr)
	}
	if string(data) != string(original) {
		t.Fatalf("victim changed to %q", data)
	}
}

func TestNewRejectsSymlinkedLockFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(t.TempDir(), "lock-victim")
	if err := os.WriteFile(victim, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, lockFileName)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	_, err := New(dir)
	requireCode(t, err, CodeStateInsecure)
}

func TestNewTightensExistingDirectoryPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	account, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode=%o account=%v", info.Mode().Perm(), account)
	}
}

func TestNewRepairsLooseStateFilePermissions(t *testing.T) {
	account, _, _, _ := newTestAccount(t)
	if err := os.Chmod(account.statePath, 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := New(account.dir)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(second.statePath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("state mode=%o", info.Mode().Perm())
	}
	if !strings.HasPrefix(readPersisted(t, second).HostID, "urn:uuid:") {
		t.Fatal("repaired account lost host id")
	}
}

func TestCorruptStateIsRejectedAndPreserved(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(state map[string]any) []byte
	}{
		{"not json", func(map[string]any) []byte { return []byte("{nope") }},
		{"unknown field", func(state map[string]any) []byte {
			state["unexpected"] = true
			data, _ := json.Marshal(state)
			return data
		}},
		{"wrong version", func(state map[string]any) []byte {
			state["version"] = 2
			data, _ := json.Marshal(state)
			return data
		}},
		{"bad host", func(state map[string]any) []byte {
			state["host_id"] = "user@example.com"
			data, _ := json.Marshal(state)
			return data
		}},
		{"tokens without registration", func(state map[string]any) []byte {
			state["tokens"] = map[string]any{
				"access_token": "a", "refresh_token": "r", "id_token": "i", "token_type": "Bearer",
				"expires_at": "2030-01-01T00:00:00Z", "scopes": []string{"openid", "profile", "email", "offline_access", "resource.invoke", "chatgpt.tokens.use.direct"},
			}
			data, _ := json.Marshal(state)
			return data
		}},
		{"wrong issuer", func(state map[string]any) []byte {
			state["registration"] = map[string]any{"issuer": "https://evil.example", "client_id": "oaiapp_x", "subject": "user-1"}
			data, _ := json.Marshal(state)
			return data
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			account, _, _, _ := newTestAccount(t)
			state := readPersisted(t, account)
			data, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			var asMap map[string]any
			if err := json.Unmarshal(data, &asMap); err != nil {
				t.Fatal(err)
			}
			corrupt := tc.mutate(asMap)
			if err := os.WriteFile(account.statePath, corrupt, 0o600); err != nil {
				t.Fatal(err)
			}
			_, err = New(account.dir)
			requireCode(t, err, CodeStateCorrupt)
			if account.SignedIn() {
				t.Fatal("corrupt state reported signed in")
			}
			after, err := os.ReadFile(account.statePath)
			if err != nil {
				t.Fatal(err)
			}
			if string(after) != string(corrupt) {
				t.Fatal("corrupt state was overwritten")
			}
		})
	}
}

func TestConcurrentNewUsesOneStableHostID(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "plan-account")
	const workers = 12
	accounts := make([]*Account, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			accounts[index], errs[index] = New(dir)
		}(i)
	}
	wg.Wait()
	hostID := ""
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Fatalf("worker %d err=%v", i, errs[i])
		}
		current := readPersisted(t, accounts[i]).HostID
		if hostID == "" {
			hostID = current
		} else if current != hostID {
			t.Fatalf("host ids differ: %q vs %q", hostID, current)
		}
	}
}

func TestSignedInReflectsExternalAtomicStateWithoutNetwork(t *testing.T) {
	account, fake, _, _ := newTestAccount(t)
	mustLogin(t, account, fake)
	other := newTestAccountInDir(t, account.dir, fake, fake.clock)
	if err := other.Logout(context.Background()); err != nil {
		t.Fatal(err)
	}
	if account.SignedIn() {
		t.Fatal("first instance SignedIn must reflect second instance logout")
	}
	_, _, _, requestsBefore := fake.counts()
	_ = account.SignedIn()
	_, _, _, requestsAfter := fake.counts()
	if requestsAfter != requestsBefore {
		t.Fatal("SignedIn made network requests")
	}
}

func TestNewRejectsPlainFileAsDirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := New(file)
	requireCode(t, err, CodeStateInsecure)
}

func TestHostIDFormats(t *testing.T) {
	if !validHostID("urn:uuid:123e4567-e89b-42d3-a456-426614174000") {
		t.Fatal("uuid host id rejected")
	}
	if !validHostID("urn:ietf:params:oauth:jwk-thumbprint:abcDEF123_-") {
		t.Fatal("thumbprint host id rejected")
	}
	if validHostID("user@example.com") || validHostID("") || validHostID("urn:uuid:not-a-uuid") {
		t.Fatal("identifying or malformed host id accepted")
	}
	hostID, err := generateHostID(func(data []byte) (int, error) {
		for i := range data {
			data[i] = 0xff
		}
		return len(data), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if hostID != "urn:uuid:ffffffff-ffff-4fff-bfff-ffffffffffff" {
		t.Fatalf("generated host id=%q", hostID)
	}
}

func TestNewExistingStateDoesNotBlockOnCrossProcessLock(t *testing.T) {
	account, _, _, _ := newTestAccount(t)
	lock, code := acquireCrossProcessLock(context.Background(), account.lockPath, time.Millisecond)
	if code != "" {
		t.Fatalf("acquire lock code=%s", code)
	}
	defer lock.release()
	result := make(chan error, 1)
	go func() {
		second, err := New(account.dir)
		if err == nil && second == nil {
			err = errors.New("nil account")
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err != nil {
			t.Fatalf("New with existing state err=%v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("New blocked on lock despite existing valid state")
	}
}
