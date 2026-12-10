package localworkspace

import (
	"context"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxGitSnapshotBytes = 512 << 20

const maxGitOutputBytes = 16 << 20

type repoContext struct {
	workspace     *Workspace
	rootRel       string
	rootAbs       string
	gitRel        string
	rootIdentity  string
	gitDirIdent   string
	tempRoot      string
	gitDir        string
	workDir       string
	homeDir       string
	hooksDir      string
	headContent   string
	formatVersion string
	objectFormat  string
	shaLen        int
}

func (r *repoContext) cleanup() {
	if r.tempRoot != "" {
		os.RemoveAll(r.tempRoot)
	}
}

func (w *Workspace) findRepository(rel string) (string, string, error) {
	rootRel, gitRel, _, _, err := w.findRepositoryIdentities(rel)
	return rootRel, gitRel, err
}

func (w *Workspace) findRepositoryIdentities(rel string) (string, string, string, string, error) {
	current := rel
	for {
		candidate := joinRel(current, ".git")
		info, err := w.pinned.lstat(candidate)
		if err == nil {
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return "", "", "", "", errRepositoryNotApproved
			}
			rootInfo, rootErr := w.pinned.lstat(current)
			if rootErr != nil {
				return "", "", "", "", errRepositoryNotApproved
			}
			return current, candidate, identityOf(rootInfo), identityOf(info), nil
		}
		if !os.IsNotExist(err) {
			return "", "", "", "", errRepositoryNotApproved
		}
		if current == "." {
			break
		}
		parent := filepath.Dir(current)
		if parent == current {
			break
		}
		current = parent
	}
	return "", "", "", "", errRepositoryNotApproved
}

func (w *Workspace) validateRepositoryLayout(rootRel string, gitRel string) (gitConfigInfo, string, error) {
	var info gitConfigInfo
	for _, name := range []string{"commondir", "config.worktree", "gitdir"} {
		if _, err := w.pinned.lstat(joinRel(gitRel, name)); err == nil {
			return info, "", errRepositoryNotApproved
		} else if !os.IsNotExist(err) {
			return info, "", errRepositoryNotApproved
		}
	}
	objectsRel := joinRel(gitRel, "objects")
	objectsInfo, err := w.pinned.lstat(objectsRel)
	if err != nil || objectsInfo.Mode()&os.ModeSymlink != 0 || !objectsInfo.IsDir() {
		return info, "", errRepositoryNotApproved
	}
	if _, err := w.pinned.lstat(joinRel(objectsRel, filepath.Join("info", "alternates"))); err == nil {
		return info, "", errRepositoryNotApproved
	} else if !os.IsNotExist(err) {
		return info, "", errRepositoryNotApproved
	}
	headRel := joinRel(gitRel, "HEAD")
	headInfo, err := w.pinned.lstat(headRel)
	if err != nil || headInfo.Mode()&os.ModeSymlink != 0 || !headInfo.Mode().IsRegular() || hasHardLink(headInfo) {
		return info, "", errRepositoryNotApproved
	}
	headData, err := w.readInternalBytes(headRel, int64(w.maxBytes))
	if err != nil {
		return info, "", errRepositoryNotApproved
	}
	configRel := joinRel(gitRel, "config")
	configInfo, err := w.pinned.lstat(configRel)
	if err == nil {
		if configInfo.Mode()&os.ModeSymlink != 0 || !configInfo.Mode().IsRegular() || hasHardLink(configInfo) {
			return info, "", errRepositoryNotApproved
		}
		configData, err := w.readInternalBytes(configRel, int64(w.maxBytes))
		if err != nil {
			return info, "", errRepositoryNotApproved
		}
		parsed, err := scanGitConfigData(configData)
		if err != nil {
			return info, "", errRepositoryNotApproved
		}
		info = parsed
	} else if !os.IsNotExist(err) {
		return info, "", errRepositoryNotApproved
	}
	if info.FormatVersion != "" && info.FormatVersion != "0" && info.FormatVersion != "1" {
		return info, "", errRepositoryNotApproved
	}
	if info.ObjectFormat != "" && info.ObjectFormat != "sha1" && info.ObjectFormat != "sha256" {
		return info, "", errRepositoryNotApproved
	}
	if info.ObjectFormat != "" && info.FormatVersion == "" {
		info.FormatVersion = "1"
	}
	return info, strings.TrimSpace(string(headData)), nil
}

func (w *Workspace) GitDir(value string) (string, error) {
	if w.isClosed() {
		return "", errWorkspaceClosed
	}
	if !platformSupportsPinnedSnapshot {
		return "", errUnsupportedPlatform
	}
	rel, err := w.resolveRel(value)
	if err != nil {
		return "", err
	}
	info, err := w.validateComponents(rel)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errRepositoryNotApproved
	}
	_, gitRel, err := w.findRepository(rel)
	if err != nil {
		return "", err
	}
	return w.absPath(gitRel), nil
}

func (w *Workspace) ValidateGitRepository(value string) error {
	if w.isClosed() {
		return errWorkspaceClosed
	}
	if !platformSupportsPinnedSnapshot {
		return errUnsupportedPlatform
	}
	rel, err := w.resolveRel(value)
	if err != nil {
		return err
	}
	info, err := w.validateComponents(rel)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errRepositoryNotApproved
	}
	rootRel, gitRel, err := w.findRepository(rel)
	if err != nil {
		return err
	}
	_, _, err = w.validateRepositoryLayout(rootRel, gitRel)
	return err
}

func (w *Workspace) copyGitSnapshot(repo *repoContext) (string, error) {
	if !platformSupportsPinnedSnapshot {
		return "", errUnsupportedPlatform
	}
	parts := strings.Split(repo.gitRel, string(filepath.Separator))
	gitHandle, identities, err := w.pinned.openPinnedDirChain(parts)
	if errors.Is(err, errUnsupportedPlatform) {
		return "", errUnsupportedPlatform
	}
	if err != nil {
		return "", errRepositoryNotApproved
	}
	defer w.pinned.closePinnedDir(gitHandle)
	if len(identities) != len(parts) {
		return "", errRepositoryNotApproved
	}
	if repo.gitDirIdent != "" && identities[len(identities)-1] != repo.gitDirIdent {
		return "", errRepositoryNotApproved
	}
	if repo.rootRel != "." && repo.rootIdentity != "" {
		depth := len(strings.Split(repo.rootRel, string(filepath.Separator)))
		if depth < 1 || depth > len(identities) || identities[depth-1] != repo.rootIdentity {
			return "", errRepositoryNotApproved
		}
	}
	entries, err := w.pinned.readPinnedDir(gitHandle)
	if err != nil {
		return "", errRepositoryNotApproved
	}
	byName := map[string]dirEntryInfo{}
	for _, entry := range entries {
		if entry.Symlink || (!entry.IsDir && !entry.Regular) {
			return "", errRepositoryNotApproved
		}
		byName[entry.Name] = entry
	}
	for _, banned := range []string{"commondir", "config.worktree", "gitdir"} {
		if _, ok := byName[banned]; ok {
			return "", errRepositoryNotApproved
		}
	}
	var configInfo gitConfigInfo
	if entry, ok := byName["config"]; ok {
		if !entry.Regular {
			return "", errRepositoryNotApproved
		}
		data, _, err := w.snapshotReadSmall(gitHandle, entry, int64(w.maxBytes))
		if err != nil {
			return "", err
		}
		parsed, err := scanGitConfigData(data)
		if err != nil {
			return "", errRepositoryNotApproved
		}
		configInfo = parsed
	}
	if configInfo.FormatVersion != "" && configInfo.FormatVersion != "0" && configInfo.FormatVersion != "1" {
		return "", errRepositoryNotApproved
	}
	if configInfo.ObjectFormat != "" && configInfo.ObjectFormat != "sha1" && configInfo.ObjectFormat != "sha256" {
		return "", errRepositoryNotApproved
	}
	if configInfo.ObjectFormat != "" && configInfo.FormatVersion == "" {
		configInfo.FormatVersion = "1"
	}
	repo.formatVersion = configInfo.FormatVersion
	if repo.formatVersion == "" {
		repo.formatVersion = "0"
	}
	repo.objectFormat = configInfo.ObjectFormat
	repo.shaLen = 40
	if repo.objectFormat == "sha256" {
		repo.shaLen = 64
	}
	budget := &snapshotBudget{}
	headEntry, ok := byName["HEAD"]
	if !ok || !headEntry.Regular {
		return "", errRepositoryNotApproved
	}
	headData, _, err := w.snapshotReadSmall(gitHandle, headEntry, int64(w.maxBytes))
	if err != nil {
		return "", err
	}
	headContent := strings.TrimSpace(string(headData))
	if !validateHeadContent(headContent, repo.shaLen) {
		return "", errRepositoryNotApproved
	}
	if err := budget.add(int64(len(headData))); err != nil {
		return "", err
	}
	if err := writeSnapshotFile(filepath.Join(repo.gitDir, "HEAD"), headData); err != nil {
		return "", errRepositoryNotApproved
	}
	if entry, ok := byName["index"]; ok {
		if !entry.Regular {
			return "", errRepositoryNotApproved
		}
		if err := w.snapshotCopyFile(filepath.Join(repo.gitDir, "index"), gitHandle, entry, budget); err != nil {
			return "", err
		}
	}
	if entry, ok := byName["packed-refs"]; ok {
		if !entry.Regular {
			return "", errRepositoryNotApproved
		}
		if err := w.snapshotCopyPackedRefs(filepath.Join(repo.gitDir, "packed-refs"), gitHandle, entry, budget, repo.shaLen); err != nil {
			return "", err
		}
	}
	objectsEntry, ok := byName["objects"]
	if !ok || !objectsEntry.IsDir {
		return "", errRepositoryNotApproved
	}
	if err := w.copySnapshotObjects(repo, gitHandle, objectsEntry, budget); err != nil {
		return "", err
	}
	refsEntry, ok := byName["refs"]
	if !ok || !refsEntry.IsDir {
		return "", errRepositoryNotApproved
	}
	if err := w.copySnapshotRefs(repo, gitHandle, refsEntry, budget); err != nil {
		return "", err
	}
	return headContent, nil
}

func (w *Workspace) prepareRepository(rel string) (*repoContext, error) {
	if w.isClosed() {
		return nil, errWorkspaceClosed
	}
	if !platformSupportsPinnedSnapshot {
		return nil, errUnsupportedPlatform
	}
	info, err := w.validateComponents(rel)
	if err != nil {
		return nil, errRepositoryNotApproved
	}
	if !info.IsDir() {
		return nil, errRepositoryNotApproved
	}
	rootRel, gitRel, rootIdentity, gitDirIdent, err := w.findRepositoryIdentities(rel)
	if err != nil {
		return nil, err
	}
	tempRoot, err := os.MkdirTemp("", "smidja-local-workspace-git-*")
	if err != nil {
		return nil, errRepositoryNotApproved
	}
	repo := &repoContext{
		workspace:    w,
		rootRel:      rootRel,
		rootAbs:      w.absPath(rootRel),
		gitRel:       gitRel,
		rootIdentity: rootIdentity,
		gitDirIdent:  gitDirIdent,
		tempRoot:     tempRoot,
		gitDir:       filepath.Join(tempRoot, ".git"),
		workDir:      filepath.Join(tempRoot, "worktree"),
		homeDir:      filepath.Join(tempRoot, "home"),
		hooksDir:     filepath.Join(tempRoot, "hooks"),
		shaLen:       40,
	}
	fail := func(err error) (*repoContext, error) {
		repo.cleanup()
		return nil, err
	}
	for _, dir := range []string{repo.gitDir, repo.workDir, repo.homeDir, repo.hooksDir} {
		if err := os.Mkdir(dir, 0700); err != nil {
			return fail(errRepositoryNotApproved)
		}
	}
	headContent, err := w.copyGitSnapshot(repo)
	if err != nil {
		if errors.Is(err, errUnsupportedPlatform) {
			return fail(err)
		}
		return fail(errRepositoryNotApproved)
	}
	repo.headContent = headContent
	if err := writeSnapshotFile(filepath.Join(repo.gitDir, "config"), []byte(synthesizedGitConfig(repo))); err != nil {
		return fail(errRepositoryNotApproved)
	}
	if err := w.validateCompletedSnapshot(repo); err != nil {
		return fail(errRepositoryNotApproved)
	}
	return repo, nil
}

type boundedBuffer struct {
	limit     int
	data      []byte
	truncated bool
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - len(b.data)
	if len(p) > remaining {
		if remaining > 0 {
			b.data = append(b.data, p[:remaining]...)
		}
		b.truncated = true
		return len(p), nil
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

func (r *repoContext) runGit(ctx context.Context, limit int, args ...string) ([]byte, int, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	gitPath, err := exec.LookPath("git")
	if err != nil {
		return nil, -1, false, errors.New("git is unavailable")
	}
	runCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	fullArgs := []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "core.pager=cat", "-c", "core.hooksPath=" + r.hooksDir, "--git-dir", r.gitDir, "--work-tree", r.workDir}
	fullArgs = append(fullArgs, args...)
	cmd := exec.CommandContext(runCtx, gitPath, fullArgs...)
	cmd.Dir = r.workDir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + r.homeDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_COUNT=0",
		"GIT_OPTIONAL_LOCKS=0",
		"GIT_LITERAL_PATHSPECS=1",
		"LC_ALL=C",
	}
	output := &boundedBuffer{limit: limit}
	stderr := &boundedBuffer{limit: 4096}
	cmd.Stdout = output
	cmd.Stderr = stderr
	err = cmd.Run()
	exitCode := 0
	if err != nil {
		exitCode = -1
		if cmd.ProcessState != nil {
			exitCode = cmd.ProcessState.ExitCode()
		}
	}
	if ctx.Err() != nil {
		return output.data, exitCode, output.truncated, ctx.Err()
	}
	return output.data, exitCode, output.truncated, nil
}

type indexEntry struct {
	Path     string
	Mode     string
	SHA      string
	Stage    int
	Conflict bool
}

type blobEntry struct {
	Path string
	Mode string
	SHA  string
	Type string
}

func (r *repoContext) indexEntries(ctx context.Context) (map[string]indexEntry, map[string]bool, error) {
	output, exitCode, truncated, err := r.runGit(ctx, maxGitOutputBytes, "ls-files", "--stage", "-z")
	if err != nil || truncated {
		return nil, nil, errRepositoryNotApproved
	}
	if exitCode != 0 {
		return nil, nil, errRepositoryNotApproved
	}
	entries := map[string]indexEntry{}
	conflicts := map[string]bool{}
	for _, record := range strings.Split(string(output), "\x00") {
		if record == "" {
			continue
		}
		tab := strings.Index(record, "\t")
		if tab < 0 {
			return nil, nil, errRepositoryNotApproved
		}
		fields := strings.Fields(record[:tab])
		if len(fields) != 3 {
			return nil, nil, errRepositoryNotApproved
		}
		stage, err := strconv.Atoi(fields[2])
		if err != nil {
			return nil, nil, errRepositoryNotApproved
		}
		path := record[tab+1:]
		if stage != 0 {
			conflicts[path] = true
		}
		if existing, ok := entries[path]; ok && existing.Stage == 0 {
			continue
		}
		if stage != 0 {
			if _, ok := entries[path]; ok {
				continue
			}
		} else {
			delete(conflicts, path)
		}
		entries[path] = indexEntry{Path: path, Mode: fields[0], SHA: fields[1], Stage: stage, Conflict: stage != 0}
	}
	for path := range conflicts {
		if entry, ok := entries[path]; ok && entry.Stage == 0 {
			conflicts[path] = false
			delete(conflicts, path)
		}
	}
	return entries, conflicts, nil
}

func (r *repoContext) headEntries(ctx context.Context) (map[string]blobEntry, error) {
	_, exitCode, _, err := r.runGit(ctx, 4096, "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return nil, errRepositoryNotApproved
	}
	if exitCode != 0 {
		return map[string]blobEntry{}, nil
	}
	output, exitCode, truncated, err := r.runGit(ctx, maxGitOutputBytes, "ls-tree", "-r", "-z", "HEAD")
	if err != nil || truncated || exitCode != 0 {
		return nil, errRepositoryNotApproved
	}
	entries := map[string]blobEntry{}
	for _, record := range strings.Split(string(output), "\x00") {
		if record == "" {
			continue
		}
		tab := strings.Index(record, "\t")
		if tab < 0 {
			return nil, errRepositoryNotApproved
		}
		fields := strings.Fields(record[:tab])
		if len(fields) != 3 {
			return nil, errRepositoryNotApproved
		}
		path := record[tab+1:]
		entries[path] = blobEntry{Path: path, Mode: fields[0], Type: fields[1], SHA: fields[2]}
	}
	return entries, nil
}

func validSHA(sha string, length int) bool {
	if len(sha) != length {
		return false
	}
	_, err := hex.DecodeString(sha)
	return err == nil
}

func (r *repoContext) readBlob(ctx context.Context, sha string) ([]byte, bool, error) {
	if !validSHA(sha, r.shaLen) {
		return nil, false, errRepositoryNotApproved
	}
	limit := r.workspace.maxBytes + 1
	output, exitCode, truncated, err := r.runGit(ctx, limit, "cat-file", "blob", sha)
	if err != nil {
		return nil, false, err
	}
	if exitCode != 0 {
		return nil, false, errRepositoryNotApproved
	}
	if truncated || len(output) > r.workspace.maxBytes {
		return nil, true, nil
	}
	return output, false, nil
}
