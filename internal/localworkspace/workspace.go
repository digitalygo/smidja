package localworkspace

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
)

const defaultMaxBytes = 1 << 20

const defaultMaxEntries = 1000

var workspaceWriteMu sync.Mutex

var errInvalidWorkspace = errors.New("local workspace must be an absolute directory")

type Workspace struct {
	root       string
	inputRoot  string
	rootInfo   os.FileInfo
	pinned     *pinnedFS
	closed     atomic.Bool
	readOnly   bool
	maxBytes   int
	maxEntries int
}

func Canonical(root string) (string, error) {
	canonical, _, err := canonicalRoot(root)
	return canonical, err
}

func canonicalRoot(root string) (string, os.FileInfo, error) {
	if root == "" || root != strings.TrimSpace(root) || !filepath.IsAbs(root) {
		return "", nil, errInvalidWorkspace
	}
	cleaned := filepath.Clean(root)
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		return "", nil, errors.New("local workspace is unavailable")
	}
	if resolved == string(filepath.Separator) {
		return "", nil, errors.New("local workspace must not be the filesystem root")
	}
	info, err := os.Lstat(resolved)
	if err != nil {
		return "", nil, errors.New("local workspace is unavailable")
	}
	if !info.IsDir() {
		return "", nil, errors.New("local workspace must be a directory")
	}
	return resolved, info, nil
}

func protectedUserDirs() []string {
	seen := map[string]bool{}
	dirs := []string{}
	add := func(path string) {
		if path == "" {
			return
		}
		path = filepath.Clean(path)
		if !filepath.IsAbs(path) {
			return
		}
		if resolved, err := filepath.EvalSymlinks(path); err == nil {
			path = resolved
		}
		if seen[path] {
			return
		}
		seen[path] = true
		dirs = append(dirs, path)
	}
	if configDir, err := os.UserConfigDir(); err == nil {
		add(configDir)
	}
	if stateHome := os.Getenv("XDG_STATE_HOME"); stateHome != "" {
		add(stateHome)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		add(filepath.Join(home, ".config"))
		add(filepath.Join(home, ".local", "state"))
		add(filepath.Join(home, ".ssh"))
		add(filepath.Join(home, ".aws"))
		add(filepath.Join(home, ".gnupg"))
	}
	return dirs
}

func pathWithin(path, dir string) bool {
	if path == dir {
		return true
	}
	relative, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func Open(root string, readOnly bool) (*Workspace, error) {
	canonical, info, err := canonicalRoot(root)
	if err != nil {
		return nil, err
	}
	for _, component := range strings.Split(canonical, string(filepath.Separator)) {
		if isProtectedComponent(component) {
			return nil, errors.New("local workspace must not be under a protected directory")
		}
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		canonicalHome := filepath.Clean(home)
		if resolved, err := filepath.EvalSymlinks(canonicalHome); err == nil {
			canonicalHome = resolved
		}
		if canonical == canonicalHome {
			return nil, errors.New("local workspace must not be the user home directory")
		}
	}
	for _, dir := range protectedUserDirs() {
		if pathWithin(canonical, dir) {
			return nil, errors.New("local workspace must not be under a user configuration, state, or credential directory")
		}
	}
	pinned, err := openPinnedFS(canonical)
	if err != nil {
		return nil, errors.New("local workspace is unavailable")
	}
	if !os.SameFile(info, pinned.rootInfo) {
		pinned.close()
		return nil, errPathChanged
	}
	return &Workspace{root: canonical, inputRoot: filepath.Clean(root), rootInfo: pinned.rootInfo, pinned: pinned, readOnly: readOnly, maxBytes: defaultMaxBytes, maxEntries: defaultMaxEntries}, nil
}

func (w *Workspace) Reopen(readOnly bool) (*Workspace, error) {
	if w.isClosed() {
		return nil, errWorkspaceClosed
	}
	opened, err := Open(w.root, readOnly)
	if err != nil {
		return nil, err
	}
	if !opened.SameRoot(w) {
		opened.Close()
		return nil, errPathChanged
	}
	return opened, nil
}

func (w *Workspace) Close() error {
	if w == nil {
		return nil
	}
	if !w.closed.CompareAndSwap(false, true) {
		return nil
	}
	if w.pinned == nil {
		return nil
	}
	return w.pinned.close()
}

func (w *Workspace) isClosed() bool {
	return w == nil || w.closed.Load() || w.pinned == nil
}

func closedResult() Result {
	return failure("workspace_closed", errWorkspaceClosed)
}

func (w *Workspace) RootPath() string {
	return w.root
}

func (w *Workspace) VerifyRootIdentity() error {
	if w.isClosed() {
		return errWorkspaceClosed
	}
	if w.rootInfo == nil {
		return errPathChanged
	}
	current, err := os.Lstat(w.root)
	if err != nil {
		return errPathChanged
	}
	if current.Mode()&os.ModeSymlink != 0 || !current.IsDir() {
		return errPathChanged
	}
	if !os.SameFile(w.rootInfo, current) {
		return errPathChanged
	}
	return nil
}

func (w *Workspace) SameRoot(other *Workspace) bool {
	if w == nil || other == nil || w.isClosed() || other.isClosed() {
		return false
	}
	if w.rootInfo == nil || other.rootInfo == nil {
		return false
	}
	return os.SameFile(w.rootInfo, other.rootInfo)
}

func (w *Workspace) ReadOnly() bool {
	return w.readOnly
}

func (w *Workspace) absPath(rel string) string {
	if rel == "." {
		return w.root
	}
	return filepath.Join(w.root, rel)
}

func (w *Workspace) validateComponents(rel string) (os.FileInfo, error) {
	if rel == "." {
		info, err := w.pinned.lstat(".")
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, errSymlinkPath
		}
		return info, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	prefix := ""
	var info os.FileInfo
	for index, part := range parts {
		prefix = joinRel(prefix, part)
		current, err := w.pinned.lstat(prefix)
		if err != nil {
			return nil, err
		}
		if current.Mode()&os.ModeSymlink != 0 {
			return nil, errSymlinkPath
		}
		if index < len(parts)-1 && !current.IsDir() {
			return nil, errNotDirectory
		}
		info = current
	}
	return info, nil
}

type dirEntryInfo struct {
	Name    string
	Info    os.FileInfo
	Symlink bool
	IsDir   bool
	Regular bool
}

func (w *Workspace) openFileChecked(rel string, flags int, perm os.FileMode, expectedIdentity string) (*os.File, os.FileInfo, error) {
	info, err := w.validateComponents(rel)
	if err != nil {
		return nil, nil, err
	}
	identity := expectedIdentity
	if identity == "" {
		identity = identityOf(info)
	}
	file, err := w.pinned.openFile(rel, flags, perm)
	if err != nil {
		return nil, nil, err
	}
	openedInfo, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	if identity != "" && identityOf(openedInfo) != identity {
		file.Close()
		return nil, nil, errPathChanged
	}
	return file, openedInfo, nil
}

func (w *Workspace) openCreate(rel string, flags int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	if !platformSupportsSecureCreate {
		return nil, nil, errUnsupportedPlatform
	}
	parentInfo, err := w.validateComponents(filepath.Dir(rel))
	if err != nil {
		return nil, nil, err
	}
	if !parentInfo.IsDir() {
		return nil, nil, errNotDirectory
	}
	if _, err := w.pinned.lstat(rel); err == nil {
		return nil, nil, errPathChanged
	} else if !os.IsNotExist(err) {
		return nil, nil, err
	}
	file, err := w.pinned.openFile(rel, flags, perm)
	if err != nil {
		return nil, nil, err
	}
	info, err := file.Stat()
	if err != nil {
		file.Close()
		return nil, nil, err
	}
	return file, info, nil
}

func (w *Workspace) openRegular(rel string, expectedIdentity string) (*os.File, os.FileInfo, error) {
	infoBefore, err := w.validateComponents(rel)
	if err != nil {
		return nil, nil, err
	}
	if !infoBefore.Mode().IsRegular() {
		return nil, nil, errNotRegular
	}
	if _, known := linkCountOf(infoBefore); !known {
		return nil, nil, errUnsupportedPlatform
	}
	if hasHardLink(infoBefore) {
		return nil, nil, errHardLinkPath
	}
	file, info, err := w.openFileChecked(rel, os.O_RDONLY|flagNonBlock|flagNoFollow, 0, expectedIdentity)
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		file.Close()
		return nil, nil, errNotRegular
	}
	if hasHardLink(info) {
		file.Close()
		return nil, nil, errHardLinkPath
	}
	return file, info, nil
}

func (w *Workspace) readDirChecked(rel string, expectedIdentity string) ([]dirEntryInfo, error) {
	info, err := w.validateComponents(rel)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, errNotDirectory
	}
	identity := expectedIdentity
	if identity == "" {
		identity = identityOf(info)
	}
	entries, dirInfo, err := w.pinned.readDir(rel)
	if err != nil {
		return nil, err
	}
	if !dirInfo.IsDir() {
		return nil, errNotDirectory
	}
	if identity != "" && identityOf(dirInfo) != identity {
		return nil, errPathChanged
	}
	return entries, nil
}

func failure(code string, err error) Result {
	return Result{Error: err.Error(), Code: code}
}

func failureForError(err error, fallbackCode, fallbackMessage string) Result {
	switch {
	case errors.Is(err, errOutsideWorkspace):
		return failure("outside_workspace", errOutsideWorkspace)
	case errors.Is(err, errProtectedPath):
		return failure("protected_path", errProtectedPath)
	case errors.Is(err, errSymlinkPath):
		return failure("symlink_path", errSymlinkPath)
	case errors.Is(err, errHardLinkPath):
		return failure("hard_link_path", errHardLinkPath)
	case errors.Is(err, errPathChanged):
		return failure("path_changed", errPathChanged)
	case errors.Is(err, errInvalidPath):
		return failure("invalid_arguments", errInvalidPath)
	case errors.Is(err, errTooLarge):
		return failure("too_large", errTooLarge)
	case errors.Is(err, errUnsupportedFile):
		return failure("unsupported_file", errUnsupportedFile)
	case errors.Is(err, errUnsupportedPlatform):
		return failure("unsupported_platform", errUnsupportedPlatform)
	case errors.Is(err, errWorkspaceClosed):
		return failure("workspace_closed", errWorkspaceClosed)
	case errors.Is(err, errRepositoryNotApproved):
		return failure("repository_not_approved", errRepositoryNotApproved)
	case errors.Is(err, errRepositoryFileNotApproved):
		return failure("repository_file_not_approved", errRepositoryFileNotApproved)
	case errors.Is(err, errInvalidRepositoryFile):
		return failure("invalid_arguments", errInvalidRepositoryFile)
	case errors.Is(err, fs.ErrNotExist):
		return failure("not_found", errors.New("path does not exist"))
	case errors.Is(err, errNotDirectory):
		return failure("invalid_arguments", errNotDirectory)
	case errors.Is(err, errNotRegular):
		return failure("invalid_arguments", errNotRegular)
	default:
		return Result{Error: fallbackMessage, Code: fallbackCode}
	}
}

func joinRel(parent, name string) string {
	if parent == "" || parent == "." {
		return name
	}
	return filepath.Join(parent, name)
}

func relWithinRepo(repoRel, childRel string) string {
	if repoRel == "." {
		return childRel
	}
	if childRel == repoRel {
		return "."
	}
	prefix := repoRel + string(filepath.Separator)
	if strings.HasPrefix(childRel, prefix) {
		return childRel[len(prefix):]
	}
	return childRel
}
