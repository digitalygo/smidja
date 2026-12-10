//go:build linux

package localworkspace

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

const flagNoFollow = syscall.O_NOFOLLOW

const flagNonBlock = syscall.O_NONBLOCK

const flagDirectory = syscall.O_DIRECTORY

const platformSupportsSecureCreate = true

const platformSupportsPinnedSnapshot = true

const flagPathOnly = 010000000

var platformPinnedBackendImpl = pinnedBackend{
	openRootFD:          openPinnedRootFD,
	closeFD:             syscall.Close,
	openAt:              (*pinnedFS).openAt,
	renameSameDir:       (*pinnedFS).renameSameDirFD,
	remove:              (*pinnedFS).removeFD,
	openPinnedDirChain:  (*pinnedFS).openPinnedDirChainFD,
	openPinnedChildDir:  (*pinnedFS).openPinnedChildDirFD,
	openPinnedChildFile: (*pinnedFS).openPinnedChildFileFD,
	readPinnedDir:       (*pinnedFS).readPinnedDirFD,
}

func openPinnedRootFD(canonical string) (int, string, error) {
	fd, err := openFDByComponents(canonical)
	if err != nil {
		return 0, "", err
	}
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		syscall.Close(fd)
		return 0, "", err
	}
	return fd, fmt.Sprintf("%v:%v", stat.Dev, stat.Ino), nil
}

func openFDByComponents(canonical string) (int, error) {
	if strings.Trim(canonical, string(filepath.Separator)) == "" {
		return 0, errors.New("local workspace must not be the filesystem root")
	}
	if !filepath.IsAbs(canonical) {
		return syscall.Open(canonical, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	}
	current, err := syscall.Open(string(filepath.Separator), syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	parts := strings.Split(strings.TrimPrefix(canonical, string(filepath.Separator)), string(filepath.Separator))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		next, err := syscall.Openat(current, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			syscall.Close(current)
			return 0, err
		}
		syscall.Close(current)
		current = next
	}
	return current, nil
}

func (p *pinnedFS) openAt(rel string, flags int, perm os.FileMode) (*os.File, error) {
	parts := strings.Split(rel, string(filepath.Separator))
	current := p.rootFD
	owned := false
	closeCurrent := func() {
		if owned {
			syscall.Close(current)
		}
	}
	for index := 0; index < len(parts)-1; index++ {
		next, err := syscall.Openat(current, parts[index], syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			closeCurrent()
			return nil, err
		}
		closeCurrent()
		current = next
		owned = true
	}
	fd, err := syscall.Openat(current, parts[len(parts)-1], flags|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, uint32(perm))
	closeCurrent()
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), rel), nil
}

func (p *pinnedFS) openParentDir(parent string) (int, bool, error) {
	if parent == "." || parent == "" {
		return p.rootFD, false, nil
	}
	parts := strings.Split(parent, string(filepath.Separator))
	current := p.rootFD
	owned := false
	for _, part := range parts {
		next, err := syscall.Openat(current, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			if owned {
				syscall.Close(current)
			}
			return 0, false, err
		}
		if owned {
			syscall.Close(current)
		}
		current = next
		owned = true
	}
	return current, owned, nil
}

func (p *pinnedFS) renameSameDirFD(oldRel, newRel string) error {
	if filepath.Dir(oldRel) != filepath.Dir(newRel) {
		return errors.New("invalid rename")
	}
	parentFD, owned, err := p.openParentDir(filepath.Dir(oldRel))
	if err != nil {
		return err
	}
	if owned {
		defer syscall.Close(parentFD)
	}
	return syscall.Renameat(parentFD, filepath.Base(oldRel), parentFD, filepath.Base(newRel))
}

func (p *pinnedFS) removeFD(rel string) error {
	parentFD, owned, err := p.openParentDir(filepath.Dir(rel))
	if err != nil {
		return err
	}
	if owned {
		defer syscall.Close(parentFD)
	}
	return syscall.Unlinkat(parentFD, filepath.Base(rel))
}

func pinnedDirIdentity(fd int) string {
	var stat syscall.Stat_t
	if err := syscall.Fstat(fd, &stat); err != nil {
		return ""
	}
	return fmt.Sprintf("%v:%v", stat.Dev, stat.Ino)
}

func (p *pinnedFS) openPinnedDirChainFD(parts []string) (*pinnedDir, []string, error) {
	current := p.rootFD
	owned := false
	identities := []string{}
	closeCurrent := func() {
		if owned {
			syscall.Close(current)
		}
	}
	segments := parts
	if len(segments) == 0 {
		segments = []string{"."}
	}
	for _, part := range segments {
		next, err := syscall.Openat(current, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		if err != nil {
			closeCurrent()
			return nil, nil, err
		}
		closeCurrent()
		current = next
		owned = true
		identities = append(identities, pinnedDirIdentity(current))
	}
	return &pinnedDir{file: os.NewFile(uintptr(current), segments[len(segments)-1])}, identities, nil
}

func (p *pinnedFS) openPinnedChildDirFD(parent *pinnedDir, name string) (*pinnedDir, os.FileInfo, error) {
	fd, err := syscall.Openat(int(parent.file.Fd()), name, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return &pinnedDir{file: file}, info, nil
}

func (p *pinnedFS) openPinnedChildFileFD(parent *pinnedDir, name string, flags int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	fd, err := syscall.Openat(int(parent.file.Fd()), name, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func pinnedEntryStat(parentFD int, name string) (os.FileInfo, error) {
	fd, err := syscall.Openat(parentFD, name, flagPathOnly|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), name)
	info, err := file.Stat()
	file.Close()
	if err != nil {
		return nil, err
	}
	return info, nil
}

func (p *pinnedFS) readPinnedDirFD(parent *pinnedDir) ([]dirEntryInfo, error) {
	rawEntries, err := parent.file.ReadDir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(rawEntries, func(i, j int) bool { return rawEntries[i].Name() < rawEntries[j].Name() })
	parentFD := int(parent.file.Fd())
	entries := make([]dirEntryInfo, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entryInfo, err := pinnedEntryStat(parentFD, raw.Name())
		if err != nil {
			return nil, err
		}
		entries = append(entries, dirEntryInfo{
			Name:    raw.Name(),
			Info:    entryInfo,
			Symlink: entryInfo.Mode()&os.ModeSymlink != 0,
			IsDir:   entryInfo.IsDir(),
			Regular: entryInfo.Mode().IsRegular(),
		})
	}
	return entries, nil
}
