//go:build linux

package localworkspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPinnedSnapshotHelpersLinux(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "sub", "file.txt"), "pinned body")
	if err := os.MkdirAll(filepath.Join(dir, "sub", "inner"), 0755); err != nil {
		t.Fatal(err)
	}
	workspace := openTestWorkspace(t, dir, false)
	if _, _, err := workspace.pinned.openPinnedDirChain([]string{"missing-dir"}); err == nil {
		t.Fatal("chain with missing directory must fail")
	}
	handle, identities, err := workspace.pinned.openPinnedDirChain([]string{"sub"})
	if err != nil {
		t.Fatal(err)
	}
	defer workspace.pinned.closePinnedDir(handle)
	if len(identities) != 1 || identities[0] == "" {
		t.Fatalf("chain identities: %v", identities)
	}
	entries, err := workspace.pinned.readPinnedDir(handle)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]dirEntryInfo{}
	for _, entry := range entries {
		byName[entry.Name] = entry
	}
	fileEntry, ok := byName["file.txt"]
	if !ok {
		t.Fatalf("entries missing file.txt: %+v", entries)
	}
	innerEntry, ok := byName["inner"]
	if !ok {
		t.Fatalf("entries missing inner: %+v", entries)
	}
	if _, _, err := workspace.pinned.openPinnedChildFile(handle, "missing.txt", os.O_RDONLY, 0); err == nil {
		t.Fatal("child file open of missing name must fail")
	}
	if _, _, err := workspace.pinned.openPinnedChildDir(handle, "file.txt"); err == nil {
		t.Fatal("child dir open of regular file must fail")
	}
	if _, _, err := workspace.pinned.openPinnedChildDir(handle, "missingdir"); err == nil {
		t.Fatal("child dir open of missing name must fail")
	}
	data, _, err := workspace.snapshotReadSmall(handle, fileEntry, 1024)
	if err != nil || string(data) != "pinned body" {
		t.Fatalf("snapshot read small: %q %v", data, err)
	}
	if _, _, err := workspace.snapshotReadSmall(handle, innerEntry, 1024); err == nil {
		t.Fatal("snapshot read small of directory must fail")
	}
	if _, err := workspace.snapshotOpenDir(handle, fileEntry); err == nil {
		t.Fatal("snapshot open dir of regular file must fail")
	}
	if dirHandle, err := workspace.snapshotOpenDir(handle, innerEntry); err != nil {
		t.Fatal(err)
	} else {
		workspace.pinned.closePinnedDir(dirHandle)
	}
	if _, err := pinnedEntryStat(int(handle.file.Fd()), "missing.txt"); err == nil {
		t.Fatal("pinned entry stat of missing name must fail")
	}
	if identity := pinnedDirIdentity(-1); identity != "" {
		t.Fatalf("pinned dir identity of bad fd = %q", identity)
	}
	workspace.pinned.closePinnedDir(nil)
}

func TestOpenPinnedFSRejectsFilesystemRootLinux(t *testing.T) {
	if _, err := openPinnedFS(string(filepath.Separator)); err == nil {
		t.Fatal("filesystem root must be rejected")
	}
}

func TestOpenPinnedFSRelativePathLinux(t *testing.T) {
	parent := t.TempDir()
	if err := os.Mkdir(filepath.Join(parent, "subdir"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	pinned, err := openPinnedFS("subdir")
	if err != nil {
		t.Fatal(err)
	}
	if err := pinned.close(); err != nil {
		t.Fatal(err)
	}
}
