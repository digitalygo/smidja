package localworkspace

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

func isLowerHexLength(value string, length int) bool {
	if len(value) != length {
		return false
	}
	for _, char := range value {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func validRefComponent(component string) bool {
	if component == "" || component == "." || component == ".." {
		return false
	}
	if strings.HasPrefix(component, ".") || strings.HasSuffix(component, ".lock") {
		return false
	}
	if strings.Contains(component, "..") {
		return false
	}
	for _, char := range component {
		if char < 0x20 || char == 0x7f || char == ' ' || char == '~' || char == '^' || char == ':' || char == '?' || char == '*' || char == '[' || char == '\\' {
			return false
		}
	}
	return true
}

func validRefName(ref string) bool {
	if !strings.HasPrefix(ref, "refs/") || strings.HasSuffix(ref, "/") || strings.HasSuffix(ref, ".") {
		return false
	}
	if strings.Contains(ref, "@{") || ref == "@" {
		return false
	}
	parts := strings.Split(ref, "/")
	if len(parts) < 2 {
		return false
	}
	for _, part := range parts {
		if !validRefComponent(part) {
			return false
		}
	}
	return true
}

func validateHeadContent(content string, shaLen int) bool {
	if validSHA(content, shaLen) {
		return true
	}
	if strings.HasPrefix(content, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(content, "ref:"))
		return validRefName(ref)
	}
	return false
}

func validateLooseRefContent(content string, shaLen int) bool {
	if validSHA(content, shaLen) {
		return true
	}
	if strings.HasPrefix(content, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(content, "ref:"))
		return validRefName(ref)
	}
	return false
}

func validatePackedRefsLine(line string, first bool, shaLen int) bool {
	if line == "" {
		return false
	}
	if strings.HasPrefix(line, "#") {
		return first
	}
	if strings.HasPrefix(line, "^") {
		return validSHA(strings.TrimPrefix(line, "^"), shaLen)
	}
	at := strings.IndexByte(line, ' ')
	if at <= 0 {
		return false
	}
	oid := line[:at]
	ref := line[at+1:]
	if strings.ContainsAny(ref, " \t") {
		return false
	}
	return validSHA(oid, shaLen) && validRefName(ref)
}

func validPackFileName(name string, shaLen int) bool {
	if !strings.HasPrefix(name, "pack-") {
		return false
	}
	if strings.HasSuffix(name, ".pack") {
		return isLowerHexLength(strings.TrimSuffix(strings.TrimPrefix(name, "pack-"), ".pack"), shaLen)
	}
	if strings.HasSuffix(name, ".idx") {
		return isLowerHexLength(strings.TrimSuffix(strings.TrimPrefix(name, "pack-"), ".idx"), shaLen)
	}
	return false
}

func identityMatches(expected string, info os.FileInfo) bool {
	if expected == "" {
		return true
	}
	if info == nil {
		return false
	}
	return identityOf(info) == expected
}

type snapshotBudget struct {
	total int64
}

func (b *snapshotBudget) add(size int64) error {
	b.total += size
	if b.total > maxGitSnapshotBytes {
		return errRepositoryNotApproved
	}
	return nil
}

func (b *snapshotBudget) fits(size int64) bool {
	return size >= 0 && b.total+size <= maxGitSnapshotBytes
}

func writeSnapshotFile(dst string, data []byte) error {
	file, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func (w *Workspace) snapshotOpenFile(parent *pinnedDir, entry dirEntryInfo) (*os.File, os.FileInfo, error) {
	file, info, err := w.pinned.openPinnedChildFile(parent, entry.Name, os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, errRepositoryNotApproved
	}
	if !identityMatches(identityOf(entry.Info), info) {
		file.Close()
		return nil, nil, errRepositoryNotApproved
	}
	return file, info, nil
}

func (w *Workspace) snapshotOpenDir(parent *pinnedDir, entry dirEntryInfo) (*pinnedDir, error) {
	handle, info, err := w.pinned.openPinnedChildDir(parent, entry.Name)
	if err != nil {
		return nil, errRepositoryNotApproved
	}
	if !identityMatches(identityOf(entry.Info), info) || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		w.pinned.closePinnedDir(handle)
		return nil, errRepositoryNotApproved
	}
	return handle, nil
}

func (w *Workspace) snapshotReadSmall(parent *pinnedDir, entry dirEntryInfo, limit int64) ([]byte, os.FileInfo, error) {
	file, info, err := w.snapshotOpenFile(parent, entry)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || hasHardLink(info) {
		return nil, nil, errRepositoryNotApproved
	}
	if info.Size() < 0 || info.Size() > limit {
		return nil, nil, errRepositoryNotApproved
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, nil, errRepositoryNotApproved
	}
	if int64(len(data)) != info.Size() {
		return nil, nil, errRepositoryNotApproved
	}
	return data, info, nil
}

func (w *Workspace) snapshotCopyStream(dst string, src *os.File, srcInfo os.FileInfo, budget *snapshotBudget) error {
	if !budget.fits(srcInfo.Size()) {
		return errRepositoryNotApproved
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errRepositoryNotApproved
	}
	written, copyErr := io.Copy(out, src)
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil {
		return errRepositoryNotApproved
	}
	if written != srcInfo.Size() {
		return errRepositoryNotApproved
	}
	return budget.add(written)
}

func (w *Workspace) snapshotCopyFile(dst string, parent *pinnedDir, entry dirEntryInfo, budget *snapshotBudget) error {
	file, info, err := w.snapshotOpenFile(parent, entry)
	if err != nil {
		return err
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || hasHardLink(info) {
		return errRepositoryNotApproved
	}
	return w.snapshotCopyStream(dst, file, info, budget)
}

func (w *Workspace) snapshotCopyPackedRefs(dst string, parent *pinnedDir, entry dirEntryInfo, budget *snapshotBudget, shaLen int) error {
	file, info, err := w.snapshotOpenFile(parent, entry)
	if err != nil {
		return err
	}
	defer file.Close()
	if !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 || hasHardLink(info) || !budget.fits(info.Size()) {
		return errRepositoryNotApproved
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errRepositoryNotApproved
	}
	reader := bufio.NewReader(file)
	var readTotal int64
	first := true
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			textLine := strings.TrimSuffix(string(line), "\n")
			if !validatePackedRefsLine(textLine, first, shaLen) {
				out.Close()
				return errRepositoryNotApproved
			}
			first = false
			if _, writeErr := out.Write(line); writeErr != nil {
				out.Close()
				return errRepositoryNotApproved
			}
			readTotal += int64(len(line))
			if readTotal > info.Size() {
				out.Close()
				return errRepositoryNotApproved
			}
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			out.Close()
			return errRepositoryNotApproved
		}
	}
	if err := out.Close(); err != nil {
		return errRepositoryNotApproved
	}
	if readTotal != info.Size() {
		return errRepositoryNotApproved
	}
	return budget.add(readTotal)
}

func (w *Workspace) copySnapshotPackDir(repo *repoContext, src *pinnedDir, dstDir string, budget *snapshotBudget) error {
	entries, err := w.pinned.readPinnedDir(src)
	if err != nil {
		return errRepositoryNotApproved
	}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return errRepositoryNotApproved
		}
		if entry.IsDir {
			return errRepositoryNotApproved
		}
		if strings.HasSuffix(entry.Name, ".lock") {
			continue
		}
		if !validPackFileName(entry.Name, repo.shaLen) {
			continue
		}
		if err := w.snapshotCopyFile(filepath.Join(dstDir, entry.Name), src, entry, budget); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) copySnapshotLooseDir(repo *repoContext, src *pinnedDir, dstDir string, budget *snapshotBudget) error {
	entries, err := w.pinned.readPinnedDir(src)
	if err != nil {
		return errRepositoryNotApproved
	}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return errRepositoryNotApproved
		}
		if entry.IsDir {
			return errRepositoryNotApproved
		}
		if strings.HasSuffix(entry.Name, ".lock") {
			continue
		}
		if !isLowerHexLength(entry.Name, repo.shaLen-2) {
			continue
		}
		if err := w.snapshotCopyFile(filepath.Join(dstDir, entry.Name), src, entry, budget); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) copySnapshotObjects(repo *repoContext, gitHandle *pinnedDir, objectsEntry dirEntryInfo, budget *snapshotBudget) error {
	objectsHandle, err := w.snapshotOpenDir(gitHandle, objectsEntry)
	if err != nil {
		return err
	}
	defer w.pinned.closePinnedDir(objectsHandle)
	entries, err := w.pinned.readPinnedDir(objectsHandle)
	if err != nil {
		return errRepositoryNotApproved
	}
	dstRoot := filepath.Join(repo.gitDir, "objects")
	if err := os.Mkdir(dstRoot, 0700); err != nil {
		return errRepositoryNotApproved
	}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return errRepositoryNotApproved
		}
		if entry.Regular {
			continue
		}
		switch {
		case entry.Name == "pack":
			child, err := w.snapshotOpenDir(objectsHandle, entry)
			if err != nil {
				return err
			}
			dstDir := filepath.Join(dstRoot, "pack")
			if err := os.Mkdir(dstDir, 0700); err != nil {
				w.pinned.closePinnedDir(child)
				return errRepositoryNotApproved
			}
			err = w.copySnapshotPackDir(repo, child, dstDir, budget)
			w.pinned.closePinnedDir(child)
			if err != nil {
				return err
			}
		case entry.Name == "info":
			child, err := w.snapshotOpenDir(objectsHandle, entry)
			if err != nil {
				return err
			}
			infoEntries, err := w.pinned.readPinnedDir(child)
			w.pinned.closePinnedDir(child)
			if err != nil {
				return errRepositoryNotApproved
			}
			for _, infoEntry := range infoEntries {
				if infoEntry.Name == "alternates" {
					return errRepositoryNotApproved
				}
			}
		case isLowerHexLength(entry.Name, 2):
			child, err := w.snapshotOpenDir(objectsHandle, entry)
			if err != nil {
				return err
			}
			dstDir := filepath.Join(dstRoot, entry.Name)
			if err := os.Mkdir(dstDir, 0700); err != nil {
				w.pinned.closePinnedDir(child)
				return errRepositoryNotApproved
			}
			err = w.copySnapshotLooseDir(repo, child, dstDir, budget)
			w.pinned.closePinnedDir(child)
			if err != nil {
				return err
			}
		default:
			continue
		}
	}
	return nil
}

func (w *Workspace) copySnapshotRefDir(repo *repoContext, src *pinnedDir, dstDir string, depth int, budget *snapshotBudget) error {
	if depth > 32 {
		return errRepositoryNotApproved
	}
	entries, err := w.pinned.readPinnedDir(src)
	if err != nil {
		return errRepositoryNotApproved
	}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return errRepositoryNotApproved
		}
		if entry.Regular && strings.HasSuffix(entry.Name, ".lock") {
			continue
		}
		if !validRefComponent(entry.Name) {
			return errRepositoryNotApproved
		}
		dstChild := filepath.Join(dstDir, entry.Name)
		if entry.IsDir {
			child, err := w.snapshotOpenDir(src, entry)
			if err != nil {
				return err
			}
			if err := os.Mkdir(dstChild, 0700); err != nil {
				w.pinned.closePinnedDir(child)
				return errRepositoryNotApproved
			}
			err = w.copySnapshotRefDir(repo, child, dstChild, depth+1, budget)
			w.pinned.closePinnedDir(child)
			if err != nil {
				return err
			}
			continue
		}
		data, _, err := w.snapshotReadSmall(src, entry, int64(w.maxBytes))
		if err != nil {
			return err
		}
		if !validateLooseRefContent(strings.TrimSpace(string(data)), repo.shaLen) {
			return errRepositoryNotApproved
		}
		if err := budget.add(int64(len(data))); err != nil {
			return err
		}
		if err := writeSnapshotFile(dstChild, data); err != nil {
			return errRepositoryNotApproved
		}
	}
	return nil
}

func (w *Workspace) copySnapshotRefs(repo *repoContext, gitHandle *pinnedDir, refsEntry dirEntryInfo, budget *snapshotBudget) error {
	refsHandle, err := w.snapshotOpenDir(gitHandle, refsEntry)
	if err != nil {
		return err
	}
	defer w.pinned.closePinnedDir(refsHandle)
	entries, err := w.pinned.readPinnedDir(refsHandle)
	if err != nil {
		return errRepositoryNotApproved
	}
	if err := os.Mkdir(filepath.Join(repo.gitDir, "refs"), 0700); err != nil {
		return errRepositoryNotApproved
	}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return errRepositoryNotApproved
		}
		if entry.Regular {
			continue
		}
		if entry.Name != "heads" && entry.Name != "tags" && entry.Name != "remotes" {
			continue
		}
		child, err := w.snapshotOpenDir(refsHandle, entry)
		if err != nil {
			return err
		}
		dstDir := filepath.Join(repo.gitDir, "refs", entry.Name)
		if err := os.Mkdir(dstDir, 0700); err != nil {
			w.pinned.closePinnedDir(child)
			return errRepositoryNotApproved
		}
		err = w.copySnapshotRefDir(repo, child, dstDir, 0, budget)
		w.pinned.closePinnedDir(child)
		if err != nil {
			return err
		}
	}
	return nil
}

func synthesizedGitConfig(repo *repoContext) string {
	var configBuilder strings.Builder
	configBuilder.WriteString("[core]\n\trepositoryformatversion = ")
	configBuilder.WriteString(repo.formatVersion)
	configBuilder.WriteString("\n\tbare = false\n")
	if repo.objectFormat != "" {
		configBuilder.WriteString("[extensions]\n\tobjectformat = ")
		configBuilder.WriteString(repo.objectFormat)
		configBuilder.WriteString("\n")
	}
	return configBuilder.String()
}

func readSnapshotRegularFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() < 0 || info.Size() > limit {
		return nil, errRepositoryNotApproved
	}
	data, err := os.ReadFile(path)
	if err != nil || int64(len(data)) != info.Size() {
		return nil, errRepositoryNotApproved
	}
	return data, nil
}

func validatePackedRefsFile(path string, shaLen int) error {
	file, err := os.Open(path)
	if err != nil {
		return errRepositoryNotApproved
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errRepositoryNotApproved
	}
	reader := bufio.NewReader(file)
	first := true
	for {
		line, readErr := reader.ReadBytes('\n')
		if len(line) > 0 {
			if !validatePackedRefsLine(strings.TrimSuffix(string(line), "\n"), first, shaLen) {
				return errRepositoryNotApproved
			}
			first = false
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return errRepositoryNotApproved
		}
	}
	return nil
}

func (w *Workspace) validateCompletedSnapshot(repo *repoContext) error {
	topEntries, err := os.ReadDir(repo.gitDir)
	if err != nil {
		return errRepositoryNotApproved
	}
	seen := map[string]bool{}
	for _, entry := range topEntries {
		info, err := os.Lstat(filepath.Join(repo.gitDir, entry.Name()))
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return errRepositoryNotApproved
		}
		seen[entry.Name()] = true
		switch entry.Name() {
		case "HEAD", "config", "packed-refs", "index":
			if !info.Mode().IsRegular() {
				return errRepositoryNotApproved
			}
		case "objects", "refs":
			if !info.IsDir() {
				return errRepositoryNotApproved
			}
		default:
			return errRepositoryNotApproved
		}
	}
	if !seen["HEAD"] || !seen["config"] || !seen["objects"] || !seen["refs"] {
		return errRepositoryNotApproved
	}
	headData, err := readSnapshotRegularFile(filepath.Join(repo.gitDir, "HEAD"), int64(w.maxBytes))
	if err != nil {
		return err
	}
	if !validateHeadContent(strings.TrimSpace(string(headData)), repo.shaLen) {
		return errRepositoryNotApproved
	}
	configData, err := readSnapshotRegularFile(filepath.Join(repo.gitDir, "config"), int64(w.maxBytes))
	if err != nil {
		return err
	}
	if string(configData) != synthesizedGitConfig(repo) {
		return errRepositoryNotApproved
	}
	if _, err := scanGitConfigData(configData); err != nil {
		return errRepositoryNotApproved
	}
	if seen["packed-refs"] {
		if err := validatePackedRefsFile(filepath.Join(repo.gitDir, "packed-refs"), repo.shaLen); err != nil {
			return err
		}
	}
	err = filepath.WalkDir(filepath.Join(repo.gitDir, "objects"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errRepositoryNotApproved
		}
		rel, relErr := filepath.Rel(repo.gitDir, path)
		if relErr != nil {
			return errRepositoryNotApproved
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if entry.Type()&os.ModeSymlink != 0 {
			return errRepositoryNotApproved
		}
		if len(parts) == 1 {
			return nil
		}
		if len(parts) == 2 {
			if !entry.IsDir() {
				return errRepositoryNotApproved
			}
			if parts[1] != "pack" && !isLowerHexLength(parts[1], 2) {
				return errRepositoryNotApproved
			}
			return nil
		}
		if len(parts) != 3 || !entry.Type().IsRegular() {
			return errRepositoryNotApproved
		}
		if parts[1] == "pack" {
			if !validPackFileName(parts[2], repo.shaLen) {
				return errRepositoryNotApproved
			}
			return nil
		}
		if !isLowerHexLength(parts[2], repo.shaLen-2) {
			return errRepositoryNotApproved
		}
		return nil
	})
	if err != nil {
		return errRepositoryNotApproved
	}
	return filepath.WalkDir(filepath.Join(repo.gitDir, "refs"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return errRepositoryNotApproved
		}
		rel, relErr := filepath.Rel(repo.gitDir, path)
		if relErr != nil {
			return errRepositoryNotApproved
		}
		parts := strings.Split(rel, string(filepath.Separator))
		if entry.Type()&os.ModeSymlink != 0 {
			return errRepositoryNotApproved
		}
		if len(parts) == 1 {
			return nil
		}
		if len(parts) == 2 {
			if !entry.IsDir() || (parts[1] != "heads" && parts[1] != "tags" && parts[1] != "remotes") {
				return errRepositoryNotApproved
			}
			return nil
		}
		if !validRefComponent(parts[len(parts)-1]) {
			return errRepositoryNotApproved
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return errRepositoryNotApproved
		}
		data, err := readSnapshotRegularFile(path, int64(w.maxBytes))
		if err != nil {
			return err
		}
		if !validateLooseRefContent(strings.TrimSpace(string(data)), repo.shaLen) {
			return errRepositoryNotApproved
		}
		return nil
	})
}
