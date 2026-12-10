package localworkspace

import (
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"sort"
	"strings"
)

type GitFile struct {
	Path           string `json:"path"`
	OriginalPath   string `json:"original_path,omitempty"`
	IndexStatus    string `json:"index_status"`
	WorktreeStatus string `json:"worktree_status"`
}

type GitResult struct {
	Root     string    `json:"root"`
	Output   string    `json:"output"`
	Staged   bool      `json:"staged,omitempty"`
	Branch   string    `json:"branch,omitempty"`
	Detached bool      `json:"detached,omitempty"`
	Files    []GitFile `json:"files,omitempty"`
}

const maxWorktreeEntries = 100000

const (
	workRegular = iota
	workSymlink
	workNested
	workOther
)

type workEntry struct {
	Path     string
	Kind     int
	Exec     bool
	Hardlink bool
	Size     int64
	Info     os.FileInfo
}

type workScanner struct {
	workspace *Workspace
	repo      *repoContext
	entries   map[string]*workEntry
	visited   int
}

func (s *workScanner) scanDir(workspaceRel string, depth int) error {
	if depth > 100 {
		return errTooLarge
	}
	entries, err := s.workspace.readDirChecked(workspaceRel, "")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		s.visited++
		if s.visited > maxWorktreeEntries {
			return errTooLarge
		}
		childWorkspaceRel := joinRel(workspaceRel, entry.Name)
		repoPath := relWithinRepo(s.repo.rootRel, childWorkspaceRel)
		if repoPath == "." || repoPath == "" {
			continue
		}
		if isProtectedRel(repoPath) {
			continue
		}
		if entry.Symlink {
			s.entries[repoPath] = &workEntry{Path: repoPath, Kind: workSymlink, Size: entry.Info.Size(), Info: entry.Info}
			continue
		}
		if entry.IsDir {
			if _, err := s.workspace.pinned.lstat(joinRel(childWorkspaceRel, ".git")); err == nil {
				s.entries[repoPath] = &workEntry{Path: repoPath, Kind: workNested, Info: entry.Info}
				continue
			} else if !os.IsNotExist(err) {
				return err
			}
			if err := s.scanDir(childWorkspaceRel, depth+1); err != nil {
				return err
			}
			continue
		}
		if entry.Regular {
			s.entries[repoPath] = &workEntry{
				Path:     repoPath,
				Kind:     workRegular,
				Exec:     entry.Info.Mode().Perm()&0111 != 0,
				Hardlink: hasHardLink(entry.Info),
				Size:     entry.Info.Size(),
				Info:     entry.Info,
			}
			continue
		}
		s.entries[repoPath] = &workEntry{Path: repoPath, Kind: workOther, Info: entry.Info}
	}
	return nil
}

func (r *repoContext) scanWorktree() (map[string]*workEntry, error) {
	scanner := &workScanner{workspace: r.workspace, repo: r, entries: map[string]*workEntry{}}
	if err := scanner.scanDir(r.rootRel, 0); err != nil {
		return nil, err
	}
	return scanner.entries, nil
}

func modeCategory(mode string) string {
	switch mode {
	case "120000":
		return "symlink"
	case "160000":
		return "gitlink"
	default:
		return "regular"
	}
}

func (r *repoContext) objectHash(data []byte) string {
	var hasher hash.Hash
	if r.shaLen == 64 {
		hasher = sha256.New()
	} else {
		hasher = sha1.New()
	}
	fmt.Fprintf(hasher, "blob %d\x00", len(data))
	hasher.Write(data)
	return hex.EncodeToString(hasher.Sum(nil))
}

func (r *repoContext) worktreeHash(entry *workEntry) (string, error) {
	workspaceRel := entry.Path
	if r.rootRel != "." {
		workspaceRel = joinRel(r.rootRel, entry.Path)
	}
	if entry.Kind == workSymlink {
		target, err := r.workspace.pinned.readlink(workspaceRel)
		if err != nil {
			return "", err
		}
		return r.objectHash([]byte(target)), nil
	}
	if entry.Kind != workRegular {
		return "", errors.New("unsupported worktree entry")
	}
	if entry.Hardlink {
		return "", errHardLinkPath
	}
	file, info, err := r.workspace.openRegular(workspaceRel, identityOf(entry.Info))
	if err != nil {
		return "", err
	}
	defer file.Close()
	var hasher hash.Hash
	if r.shaLen == 64 {
		hasher = sha256.New()
	} else {
		hasher = sha1.New()
	}
	fmt.Fprintf(hasher, "blob %d\x00", info.Size())
	copied, err := io.Copy(hasher, file)
	if err != nil {
		return "", err
	}
	if copied != info.Size() {
		return "", errPathChanged
	}
	return hex.EncodeToString(hasher.Sum(nil)), nil
}

func (r *repoContext) headBranch() (string, bool) {
	content := strings.TrimSpace(r.headContent)
	if strings.HasPrefix(content, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(content, "ref:"))
		branch := strings.TrimPrefix(ref, "refs/heads/")
		if branch != ref {
			return branch, false
		}
		return "", false
	}
	if validSHA(content, r.shaLen) {
		return "", true
	}
	return "", false
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func (w *Workspace) GitStatus(ctx context.Context, path string) Result {
	if w.isClosed() {
		return closedResult()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rel, err := w.resolveRel(path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "repository status is unavailable")
	}
	repo, err := w.prepareRepository(rel)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	defer repo.cleanup()
	index, conflicts, err := repo.indexEntries(ctx)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	head, err := repo.headEntries(ctx)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	work, err := repo.scanWorktree()
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	rules := newIgnoreRules(w, repo, ctx)
	if rules.overflow {
		return failureForError(errIgnoreBudgetExhausted, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	renames := map[string]string{}
	deletedBySHA := map[string][]string{}
	for _, path := range sortedKeys(head) {
		if isProtectedRepoPath(path) {
			continue
		}
		if _, ok := index[path]; !ok && !conflicts[path] {
			headEntry := head[path]
			key := headEntry.Mode + ":" + headEntry.SHA
			deletedBySHA[key] = append(deletedBySHA[key], path)
		}
	}
	for _, path := range sortedKeys(index) {
		if isProtectedRepoPath(path) {
			continue
		}
		if _, ok := head[path]; ok || conflicts[path] {
			continue
		}
		indexEntryValue := index[path]
		key := indexEntryValue.Mode + ":" + indexEntryValue.SHA
		candidates := deletedBySHA[key]
		if len(candidates) == 0 {
			continue
		}
		original := candidates[0]
		deletedBySHA[key] = candidates[1:]
		renames[path] = original
	}
	files := []GitFile{}
	seen := map[string]bool{}
	pathsSet := map[string]bool{}
	for path := range head {
		pathsSet[path] = true
	}
	for path := range index {
		pathsSet[path] = true
	}
	for _, path := range sortedKeys(pathsSet) {
		if isProtectedRepoPath(path) {
			continue
		}
		if original, isRename := renames[path]; isRename {
			if isProtectedRepoPath(original) {
				continue
			}
			seen[original] = true
			workStatus := " "
			if entry, ok := work[path]; ok {
				workStatus = repo.worktreeStatusFor(path, index[path], entry, conflicts[path])
			} else {
				workStatus = "D"
			}
			if workStatus == "" {
				workStatus = " "
			}
			files = append(files, GitFile{Path: path, OriginalPath: original, IndexStatus: "R", WorktreeStatus: workStatus})
			continue
		}
		if _, wasRenamedFrom := indexByOriginal(renames, path); wasRenamedFrom {
			continue
		}
		headEntry, inHead := head[path]
		indexEntryValue, inIndex := index[path]
		indexStatus := " "
		switch {
		case conflicts[path]:
			indexStatus = "U"
		case !inHead && inIndex:
			indexStatus = "A"
		case inHead && !inIndex:
			indexStatus = "D"
		case inHead && inIndex:
			if headEntry.SHA != indexEntryValue.SHA || headEntry.Mode != indexEntryValue.Mode {
				if modeCategory(headEntry.Mode) != modeCategory(indexEntryValue.Mode) {
					indexStatus = "T"
				} else {
					indexStatus = "M"
				}
			}
		}
		workStatus := " "
		if conflicts[path] {
			workStatus = "U"
		} else if inIndex {
			if entry, ok := work[path]; ok {
				workStatus = repo.worktreeStatusFor(path, indexEntryValue, entry, false)
			} else {
				workStatus = "D"
			}
		}
		if indexStatus == " " && workStatus == " " {
			continue
		}
		files = append(files, GitFile{Path: path, IndexStatus: indexStatus, WorktreeStatus: workStatus})
	}
	for _, path := range sortedKeys(work) {
		if _, ok := index[path]; ok {
			continue
		}
		if seen[path] {
			continue
		}
		entry := work[path]
		if err := ctx.Err(); err != nil {
			return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
		}
		if entry.Kind == workNested {
			ignored, err := rules.isIgnored(path, true)
			if err != nil {
				return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
			}
			if ignored {
				continue
			}
			files = append(files, GitFile{Path: path + "/", IndexStatus: "?", WorktreeStatus: "?"})
			continue
		}
		ignored, err := rules.isIgnored(path, false)
		if err != nil {
			return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
		}
		if ignored {
			continue
		}
		files = append(files, GitFile{Path: path, IndexStatus: "?", WorktreeStatus: "?"})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	var outputBuilder strings.Builder
	for _, file := range files {
		outputBuilder.WriteString(file.IndexStatus)
		outputBuilder.WriteString(file.WorktreeStatus)
		outputBuilder.WriteString(" ")
		outputBuilder.WriteString(file.Path)
		outputBuilder.WriteString("\x00")
		if file.OriginalPath != "" {
			outputBuilder.WriteString(file.OriginalPath)
			outputBuilder.WriteString("\x00")
		}
	}
	branch, detached := repo.headBranch()
	return Result{OK: true, Data: GitResult{Root: repo.rootAbs, Output: outputBuilder.String(), Branch: branch, Detached: detached, Files: files}}
}

func indexByOriginal(renames map[string]string, original string) (string, bool) {
	for renamed, source := range renames {
		if source == original {
			return renamed, true
		}
	}
	return "", false
}

func (r *repoContext) worktreeStatusFor(path string, indexEntryValue indexEntry, entry *workEntry, conflict bool) string {
	if conflict {
		return "U"
	}
	indexCategory := modeCategory(indexEntryValue.Mode)
	if indexCategory == "gitlink" {
		if entry.Kind == workNested {
			return " "
		}
		return "T"
	}
	if entry.Kind == workNested || entry.Kind == workOther {
		return "T"
	}
	workCategory := "regular"
	if entry.Kind == workSymlink {
		workCategory = "symlink"
	}
	if workCategory != indexCategory {
		return "T"
	}
	if entry.Kind == workRegular {
		expectedMode := "100644"
		if entry.Exec {
			expectedMode = "100755"
		}
		if entry.Hardlink {
			return "M"
		}
		hash, err := r.worktreeHash(entry)
		if err != nil {
			return "M"
		}
		if hash != indexEntryValue.SHA || expectedMode != indexEntryValue.Mode {
			return "M"
		}
		return " "
	}
	if entry.Kind == workSymlink {
		hash, err := r.worktreeHash(entry)
		if err != nil || hash != indexEntryValue.SHA {
			return "M"
		}
		return " "
	}
	return " "
}
