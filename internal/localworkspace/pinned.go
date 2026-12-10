package localworkspace

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
)

type pinnedFS struct {
	root      *os.Root
	rootFD    int
	hasRootFD bool
	rootInfo  os.FileInfo
	closed    bool
}

type pinnedDir struct {
	file *os.File
}

type pinnedBackend struct {
	openRootFD          func(canonical string) (int, string, error)
	closeFD             func(fd int) error
	openAt              func(p *pinnedFS, rel string, flags int, perm os.FileMode) (*os.File, error)
	renameSameDir       func(p *pinnedFS, oldRel, newRel string) error
	remove              func(p *pinnedFS, rel string) error
	openPinnedDirChain  func(p *pinnedFS, parts []string) (*pinnedDir, []string, error)
	openPinnedChildDir  func(p *pinnedFS, parent *pinnedDir, name string) (*pinnedDir, os.FileInfo, error)
	openPinnedChildFile func(p *pinnedFS, parent *pinnedDir, name string, flags int, perm os.FileMode) (*os.File, os.FileInfo, error)
	readPinnedDir       func(p *pinnedFS, parent *pinnedDir) ([]dirEntryInfo, error)
}

var platformPinnedBackend = platformPinnedBackendImpl

func openPinnedFS(canonical string) (*pinnedFS, error) {
	if filepath.Clean(canonical) == string(filepath.Separator) {
		return nil, errors.New("local workspace must not be the filesystem root")
	}
	root, err := os.OpenRoot(canonical)
	if err != nil {
		return nil, err
	}
	rootFile, err := root.Open(".")
	if err != nil {
		root.Close()
		return nil, err
	}
	rootInfo, err := rootFile.Stat()
	rootFile.Close()
	if err != nil {
		root.Close()
		return nil, err
	}
	pinned := &pinnedFS{root: root, rootInfo: rootInfo}
	if platformPinnedBackend.openRootFD != nil {
		fd, fdIdentity, err := platformPinnedBackend.openRootFD(canonical)
		if err != nil {
			root.Close()
			return nil, err
		}
		pinned.rootFD = fd
		pinned.hasRootFD = true
		if identity := identityOf(rootInfo); identity != "" && fdIdentity != "" && identity != fdIdentity {
			pinned.close()
			return nil, errors.New("local workspace changed during open")
		}
	}
	return pinned, nil
}

func (p *pinnedFS) close() error {
	if p.closed {
		return nil
	}
	p.closed = true
	var closeErr error
	if p.hasRootFD && platformPinnedBackend.closeFD != nil {
		closeErr = platformPinnedBackend.closeFD(p.rootFD)
	}
	rootErr := p.root.Close()
	if closeErr != nil {
		return closeErr
	}
	return rootErr
}

func (p *pinnedFS) lstat(rel string) (os.FileInfo, error) {
	return p.root.Lstat(rel)
}

func (p *pinnedFS) openFile(rel string, flags int, perm os.FileMode) (*os.File, error) {
	if platformPinnedBackend.openAt != nil {
		return platformPinnedBackend.openAt(p, rel, flags, perm)
	}
	if flags&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, errUnsupportedPlatform
	}
	return p.root.OpenFile(rel, flags, perm)
}

func (p *pinnedFS) readDir(rel string) ([]dirEntryInfo, os.FileInfo, error) {
	var file *os.File
	var err error
	if platformPinnedBackend.openAt != nil {
		file, err = platformPinnedBackend.openAt(p, rel, os.O_RDONLY|flagDirectory, 0)
	} else {
		file, err = p.root.Open(rel)
	}
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, nil, err
	}
	rawEntries, err := file.ReadDir(-1)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(rawEntries, func(i, j int) bool { return rawEntries[i].Name() < rawEntries[j].Name() })
	entries := make([]dirEntryInfo, 0, len(rawEntries))
	for _, raw := range rawEntries {
		entryInfo, err := p.lstat(joinRel(rel, raw.Name()))
		if err != nil {
			continue
		}
		entries = append(entries, dirEntryInfo{
			Name:    raw.Name(),
			Info:    entryInfo,
			Symlink: entryInfo.Mode()&os.ModeSymlink != 0,
			IsDir:   entryInfo.IsDir(),
			Regular: entryInfo.Mode().IsRegular(),
		})
	}
	return entries, info, nil
}

func (p *pinnedFS) renameSameDir(oldRel, newRel string) error {
	if platformPinnedBackend.renameSameDir == nil {
		return errUnsupportedPlatform
	}
	return platformPinnedBackend.renameSameDir(p, oldRel, newRel)
}

func (p *pinnedFS) remove(rel string) error {
	if platformPinnedBackend.remove == nil {
		return errUnsupportedPlatform
	}
	return platformPinnedBackend.remove(p, rel)
}

func (p *pinnedFS) readlink(rel string) (string, error) {
	return p.root.Readlink(rel)
}

func (p *pinnedFS) openPinnedDirChain(parts []string) (*pinnedDir, []string, error) {
	if platformPinnedBackend.openPinnedDirChain == nil {
		return nil, nil, errUnsupportedPlatform
	}
	return platformPinnedBackend.openPinnedDirChain(p, parts)
}

func (p *pinnedFS) openPinnedChildDir(parent *pinnedDir, name string) (*pinnedDir, os.FileInfo, error) {
	if platformPinnedBackend.openPinnedChildDir == nil {
		return nil, nil, errUnsupportedPlatform
	}
	return platformPinnedBackend.openPinnedChildDir(p, parent, name)
}

func (p *pinnedFS) openPinnedChildFile(parent *pinnedDir, name string, flags int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	if platformPinnedBackend.openPinnedChildFile == nil {
		return nil, nil, errUnsupportedPlatform
	}
	return platformPinnedBackend.openPinnedChildFile(p, parent, name, flags, perm)
}

func (p *pinnedFS) readPinnedDir(parent *pinnedDir) ([]dirEntryInfo, error) {
	if platformPinnedBackend.readPinnedDir == nil {
		return nil, errUnsupportedPlatform
	}
	return platformPinnedBackend.readPinnedDir(p, parent)
}

func (p *pinnedFS) closePinnedDir(dir *pinnedDir) {
	if dir != nil && dir.file != nil {
		dir.file.Close()
	}
}
