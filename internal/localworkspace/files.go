package localworkspace

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

type Result struct {
	OK        bool   `json:"ok"`
	Data      any    `json:"data,omitempty"`
	Error     string `json:"error,omitempty"`
	Code      string `json:"code,omitempty"`
	Truncated bool   `json:"truncated,omitempty"`
}

type File struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

type Entry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	Directory bool   `json:"directory"`
	Symlink   bool   `json:"symlink"`
	Size      int64  `json:"size"`
	Mode      string `json:"mode"`
}

type Listing struct {
	Path    string  `json:"path"`
	Entries []Entry `json:"entries"`
}

type Match struct {
	Path string `json:"path"`
	Line int    `json:"line"`
	Text string `json:"text"`
}

type Arguments struct {
	Path           string
	Content        string
	ExpectedSHA256 string
	OldText        string
	NewText        string
	Pattern        string
	File           string
	Staged         bool
}

func digestBytes(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func textBytes(data []byte) bool {
	return utf8.Valid(data) && !bytes.ContainsRune(data, 0)
}

func (w *Workspace) readRegularBytes(rel string, expectedIdentity string, limit int64) ([]byte, os.FileInfo, error) {
	file, info, err := w.openRegular(rel, expectedIdentity)
	if err != nil {
		return nil, nil, err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(data)) > limit {
		return nil, info, errTooLarge
	}
	return data, info, nil
}

func (w *Workspace) readInternalBytes(rel string, limit int64) ([]byte, error) {
	data, _, err := w.readRegularBytes(rel, "", limit)
	return data, err
}

func (w *Workspace) Read(path string) Result {
	if w.isClosed() {
		return closedResult()
	}
	rel, err := w.resolveRel(path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "path could not be read")
	}
	data, _, err := w.readRegularBytes(rel, "", int64(w.maxBytes))
	if err != nil {
		return failureForError(err, "read_failed", "path could not be read")
	}
	if !textBytes(data) {
		return failure("unsupported_file", errUnsupportedFile)
	}
	return Result{OK: true, Data: File{Path: w.absPath(rel), Content: string(data), SHA256: digestBytes(data)}}
}

func (w *Workspace) List(path string) Result {
	if w.isClosed() {
		return closedResult()
	}
	rel, err := w.resolveRel(path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "path could not be listed")
	}
	entries, err := w.readDirChecked(rel, "")
	if err != nil {
		return failureForError(err, "read_failed", "path could not be listed")
	}
	listing := Listing{Path: w.absPath(rel), Entries: []Entry{}}
	truncated := false
	for _, entry := range entries {
		if isProtectedComponent(entry.Name) {
			continue
		}
		if len(listing.Entries) >= w.maxEntries {
			truncated = true
			break
		}
		childRel := joinRel(rel, entry.Name)
		listing.Entries = append(listing.Entries, Entry{
			Name:      entry.Name,
			Path:      w.absPath(childRel),
			Directory: entry.IsDir,
			Symlink:   entry.Symlink,
			Size:      entry.Info.Size(),
			Mode:      entry.Info.Mode().String(),
		})
	}
	return Result{OK: true, Data: listing, Truncated: truncated}
}

var errStopSearch = errors.New("search limit reached")

type grepState struct {
	ctx         context.Context
	regexp      *regexp.Regexp
	workspace   *Workspace
	matches     []Match
	truncated   bool
	visited     int
	outputBytes int
}

func (s *grepState) processFile(rel string, expectedIdentity string) error {
	data, _, err := s.workspace.readRegularBytes(rel, expectedIdentity, int64(s.workspace.maxBytes))
	if err != nil {
		s.truncated = true
		return nil
	}
	if !textBytes(data) {
		return nil
	}
	for index, line := range strings.Split(string(data), "\n") {
		if !s.regexp.MatchString(line) {
			continue
		}
		if len(s.matches) >= s.workspace.maxEntries || s.outputBytes+len(line) > s.workspace.maxBytes {
			s.truncated = true
			return errStopSearch
		}
		s.matches = append(s.matches, Match{Path: s.workspace.absPath(rel), Line: index + 1, Text: line})
		s.outputBytes += len(line)
	}
	return nil
}

func (s *grepState) walkDir(rel string, depth int) error {
	if depth > 100 {
		s.truncated = true
		return nil
	}
	entries, err := s.workspace.readDirChecked(rel, "")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		s.visited++
		if s.visited > s.workspace.maxEntries*10 {
			s.truncated = true
			return errStopSearch
		}
		childRel := joinRel(rel, entry.Name)
		if isProtectedRel(childRel) {
			continue
		}
		if entry.Symlink {
			continue
		}
		if entry.IsDir {
			if err := s.walkDir(childRel, depth+1); err != nil {
				return err
			}
			continue
		}
		if !entry.Regular {
			continue
		}
		if err := s.processFile(childRel, identityOf(entry.Info)); err != nil {
			return err
		}
	}
	return nil
}

func (w *Workspace) Grep(ctx context.Context, path string, pattern string) Result {
	if w.isClosed() {
		return closedResult()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rel, err := w.resolveRel(path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "path could not be searched")
	}
	compiled, err := regexp.Compile(pattern)
	if err != nil {
		return failure("invalid_arguments", errors.New("invalid pattern"))
	}
	info, err := w.validateComponents(rel)
	if err != nil {
		return failureForError(err, "search_failed", "path could not be searched")
	}
	state := &grepState{ctx: ctx, regexp: compiled, workspace: w, matches: []Match{}}
	var walkErr error
	if info.IsDir() {
		walkErr = state.walkDir(rel, 0)
	} else if info.Mode().IsRegular() {
		state.visited++
		walkErr = state.processFile(rel, identityOf(info))
	} else {
		return failure("invalid_arguments", errNotRegular)
	}
	if walkErr != nil && !errors.Is(walkErr, errStopSearch) {
		return failureForError(walkErr, "search_failed", "path could not be searched")
	}
	return Result{OK: true, Data: state.matches, Truncated: state.truncated}
}

func stagingName() string {
	var random [12]byte
	if _, err := rand.Read(random[:]); err != nil {
		return ".smidja-staging-000000000000"
	}
	return ".smidja-staging-" + hex.EncodeToString(random[:])
}

func (w *Workspace) writeExisting(rel string, content []byte, expectedSHA256 string) Result {
	info, err := w.pinned.lstat(rel)
	if err != nil {
		return failureForError(err, "write_failed", "path could not be written")
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return failure("symlink_path", errSymlinkPath)
	}
	if !info.Mode().IsRegular() {
		return failure("invalid_arguments", errNotRegular)
	}
	if hasHardLink(info) {
		return failure("hard_link_path", errHardLinkPath)
	}
	current, _, err := w.readRegularBytes(rel, identityOf(info), int64(w.maxBytes))
	if err != nil {
		return failureForError(err, "read_failed", "path could not be read")
	}
	if !textBytes(current) {
		return failure("unsupported_file", errUnsupportedFile)
	}
	if expectedSHA256 == "" || digestBytes(current) != expectedSHA256 {
		return failure("conflict", errors.New("file changed or expected_sha256 is missing"))
	}
	mode := info.Mode().Perm()
	if mode == 0 {
		mode = 0600
	}
	parent := filepath.Dir(rel)
	tempRel := joinRel(parent, stagingName())
	tempFile, _, err := w.openCreate(tempRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|flagNoFollow, 0600)
	if err != nil {
		return failureForError(err, "write_failed", "file could not be created")
	}
	cleanupTemp := func() {
		tempFile.Close()
		_ = w.pinned.remove(tempRel)
	}
	if err := tempFile.Chmod(mode); err != nil {
		cleanupTemp()
		return failure("write_failed", errors.New("file could not be written"))
	}
	if _, err := tempFile.Write(content); err != nil {
		cleanupTemp()
		return failure("write_failed", errors.New("file could not be written"))
	}
	if err := tempFile.Sync(); err != nil {
		cleanupTemp()
		return failure("write_failed", errors.New("file could not be written"))
	}
	if err := tempFile.Close(); err != nil {
		_ = w.pinned.remove(tempRel)
		return failure("write_failed", errors.New("file could not be written"))
	}
	currentInfo, err := w.pinned.lstat(rel)
	if err != nil {
		_ = w.pinned.remove(tempRel)
		return failureForError(err, "write_failed", "path could not be written")
	}
	if identityOf(currentInfo) == "" || identityOf(currentInfo) != identityOf(info) {
		_ = w.pinned.remove(tempRel)
		return failure("path_changed", errPathChanged)
	}
	currentAgain, _, err := w.readRegularBytes(rel, identityOf(currentInfo), int64(w.maxBytes))
	if err != nil {
		_ = w.pinned.remove(tempRel)
		return failureForError(err, "read_failed", "path could not be read")
	}
	if digestBytes(currentAgain) != expectedSHA256 {
		_ = w.pinned.remove(tempRel)
		return failure("conflict", errors.New("file changed before save"))
	}
	if err := w.pinned.renameSameDir(tempRel, rel); err != nil {
		_ = w.pinned.remove(tempRel)
		return failure("write_failed", errors.New("file could not be written"))
	}
	return Result{OK: true, Data: File{Path: w.absPath(rel), Content: string(content), SHA256: digestBytes(content)}}
}

func (w *Workspace) Write(args Arguments) Result {
	if w.isClosed() {
		return closedResult()
	}
	if !platformSupportsSecureCreate {
		return failure("unsupported_platform", errUnsupportedPlatform)
	}
	if w.readOnly {
		return failure("read_only", errors.New("workspace is read-only"))
	}
	workspaceWriteMu.Lock()
	defer workspaceWriteMu.Unlock()
	if err := w.VerifyRootIdentity(); err != nil {
		return failureForError(err, "write_failed", "path could not be written")
	}
	rel, err := w.resolveRel(args.Path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "path could not be written")
	}
	if rel == "." {
		return failure("invalid_arguments", errInvalidPath)
	}
	content := []byte(args.Content)
	if len(content) > w.maxBytes {
		return failure("too_large", errTooLarge)
	}
	if !textBytes(content) {
		return failure("unsupported_file", errUnsupportedFile)
	}
	parent := filepath.Dir(rel)
	parentInfo, err := w.validateComponents(parent)
	if err != nil {
		return failureForError(err, "write_failed", "path could not be written")
	}
	if !parentInfo.IsDir() {
		return failure("invalid_arguments", errNotDirectory)
	}
	if _, err := w.pinned.lstat(rel); err == nil {
		return w.writeExisting(rel, content, args.ExpectedSHA256)
	} else if !os.IsNotExist(err) {
		return failureForError(err, "write_failed", "path could not be written")
	}
	if args.ExpectedSHA256 != "" {
		return failure("conflict", errors.New("file no longer exists"))
	}
	file, _, err := w.openCreate(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL|flagNoFollow, 0600)
	if err != nil {
		return failureForError(err, "write_failed", "file could not be created")
	}
	if _, err := file.Write(content); err != nil {
		file.Close()
		_ = w.pinned.remove(rel)
		return failure("write_failed", errors.New("file could not be written"))
	}
	if err := file.Sync(); err != nil {
		file.Close()
		_ = w.pinned.remove(rel)
		return failure("write_failed", errors.New("file could not be written"))
	}
	if err := file.Close(); err != nil {
		_ = w.pinned.remove(rel)
		return failure("write_failed", errors.New("file could not be written"))
	}
	return Result{OK: true, Data: File{Path: w.absPath(rel), Content: string(content), SHA256: digestBytes(content)}}
}

func (w *Workspace) Edit(args Arguments) Result {
	if w.isClosed() {
		return closedResult()
	}
	if !platformSupportsSecureCreate {
		return failure("unsupported_platform", errUnsupportedPlatform)
	}
	if w.readOnly {
		return failure("read_only", errors.New("workspace is read-only"))
	}
	workspaceWriteMu.Lock()
	defer workspaceWriteMu.Unlock()
	if err := w.VerifyRootIdentity(); err != nil {
		return failureForError(err, "edit_failed", "path could not be edited")
	}
	rel, err := w.resolveRel(args.Path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "path could not be edited")
	}
	if rel == "." {
		return failure("invalid_arguments", errInvalidPath)
	}
	current, _, err := w.readRegularBytes(rel, "", int64(w.maxBytes))
	if err != nil {
		return failureForError(err, "read_failed", "path could not be read")
	}
	if !textBytes(current) {
		return failure("unsupported_file", errUnsupportedFile)
	}
	if args.ExpectedSHA256 == "" || digestBytes(current) != args.ExpectedSHA256 {
		return failure("conflict", errors.New("file changed or expected_sha256 is missing"))
	}
	if args.OldText == "" || strings.Count(string(current), args.OldText) != 1 {
		return failure("ambiguous_edit", errors.New("old_text must identify exactly one occurrence"))
	}
	updated := []byte(strings.Replace(string(current), args.OldText, args.NewText, 1))
	if len(updated) > w.maxBytes {
		return failure("too_large", errTooLarge)
	}
	if !textBytes(updated) {
		return failure("unsupported_file", errUnsupportedFile)
	}
	return w.writeExisting(rel, updated, args.ExpectedSHA256)
}

func (w *Workspace) Execute(ctx context.Context, name string, args Arguments) Result {
	if w.isClosed() {
		return closedResult()
	}
	switch name {
	case "read":
		return w.Read(args.Path)
	case "list":
		return w.List(args.Path)
	case "grep":
		return w.Grep(ctx, args.Path, args.Pattern)
	case "write":
		return w.Write(args)
	case "edit":
		return w.Edit(args)
	case "git_status":
		return w.GitStatus(ctx, args.Path)
	case "git_diff":
		return w.GitDiff(ctx, args.Path, args.File, args.Staged)
	default:
		return failure("unknown_tool", errors.New("tool is not approved for local workspace execution"))
	}
}
