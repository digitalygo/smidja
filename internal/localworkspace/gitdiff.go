package localworkspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

const maxDiffOutputBytes = 4 << 20

func splitDiffLines(data []byte) ([]string, bool) {
	if len(data) == 0 {
		return []string{}, false
	}
	text := string(data)
	withoutNewline := !strings.HasSuffix(text, "\n")
	text = strings.TrimSuffix(text, "\n")
	return strings.Split(text, "\n"), withoutNewline
}

type diffOp struct {
	kind   byte
	text   string
	oldIdx int
	newIdx int
}

func diffOps(oldLines []string, newLines []string) []diffOp {
	if len(oldLines)*len(newLines) > 2000000 {
		ops := []diffOp{}
		for index, line := range oldLines {
			ops = append(ops, diffOp{kind: '-', text: line, oldIdx: index, newIdx: -1})
		}
		for index, line := range newLines {
			ops = append(ops, diffOp{kind: '+', text: line, oldIdx: -1, newIdx: index})
		}
		return ops
	}
	oldLen := len(oldLines)
	newLen := len(newLines)
	table := make([][]int, oldLen+1)
	for i := range table {
		table[i] = make([]int, newLen+1)
	}
	for i := oldLen - 1; i >= 0; i-- {
		for j := newLen - 1; j >= 0; j-- {
			if oldLines[i] == newLines[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else if table[i+1][j] >= table[i][j+1] {
				table[i][j] = table[i+1][j]
			} else {
				table[i][j] = table[i][j+1]
			}
		}
	}
	ops := []diffOp{}
	i, j := 0, 0
	for i < oldLen && j < newLen {
		if oldLines[i] == newLines[j] {
			ops = append(ops, diffOp{kind: ' ', text: oldLines[i], oldIdx: i, newIdx: j})
			i++
			j++
		} else if table[i+1][j] >= table[i][j+1] {
			ops = append(ops, diffOp{kind: '-', text: oldLines[i], oldIdx: i, newIdx: -1})
			i++
		} else {
			ops = append(ops, diffOp{kind: '+', text: newLines[j], oldIdx: -1, newIdx: j})
			j++
		}
	}
	for ; i < oldLen; i++ {
		ops = append(ops, diffOp{kind: '-', text: oldLines[i], oldIdx: i, newIdx: -1})
	}
	for ; j < newLen; j++ {
		ops = append(ops, diffOp{kind: '+', text: newLines[j], oldIdx: -1, newIdx: j})
	}
	return ops
}

func diffRange(start int, count int) string {
	if count == 1 {
		return strconv.Itoa(start)
	}
	return fmt.Sprintf("%d,%d", start, count)
}

func unifiedDiffSection(oldData []byte, newData []byte, oldLabel string, newLabel string) string {
	oldLines, oldWithoutNewline := splitDiffLines(oldData)
	newLines, newWithoutNewline := splitDiffLines(newData)
	ops := diffOps(oldLines, newLines)
	oldCount := 0
	newCount := 0
	for _, op := range ops {
		if op.kind != '+' {
			oldCount++
		}
		if op.kind != '-' {
			newCount++
		}
	}
	oldStart := 1
	if oldCount == 0 {
		oldStart = 0
	}
	newStart := 1
	if newCount == 0 {
		newStart = 0
	}
	var builder strings.Builder
	builder.WriteString("--- ")
	builder.WriteString(oldLabel)
	builder.WriteString("\n+++ ")
	builder.WriteString(newLabel)
	builder.WriteString("\n@@ -")
	builder.WriteString(diffRange(oldStart, oldCount))
	builder.WriteString(" +")
	builder.WriteString(diffRange(newStart, newCount))
	builder.WriteString(" @@\n")
	for _, op := range ops {
		builder.WriteByte(op.kind)
		builder.WriteString(op.text)
		builder.WriteString("\n")
		needsMarker := false
		if op.kind != '+' && op.oldIdx == len(oldLines)-1 && oldWithoutNewline {
			needsMarker = true
		}
		if op.kind != '-' && op.newIdx == len(newLines)-1 && newWithoutNewline {
			needsMarker = true
		}
		if needsMarker {
			builder.WriteString("\\ No newline at end of file\n")
		}
	}
	return builder.String()
}

func isBinaryData(data []byte) bool {
	return len(data) > 0 && !textBytes(data)
}

type diffSide struct {
	Present  bool
	Mode     string
	SHA      string
	Category string
	Work     *workEntry
}

func (r *repoContext) generateDiff(ctx context.Context, path string, oldSide diffSide, newSide diffSide, staged bool) (string, error) {
	var builder strings.Builder
	builder.WriteString("diff --git a/")
	builder.WriteString(path)
	builder.WriteString(" b/")
	builder.WriteString(path)
	builder.WriteString("\n")
	if !oldSide.Present {
		builder.WriteString("new file mode ")
		builder.WriteString(newSide.Mode)
		builder.WriteString("\n")
	} else if !newSide.Present {
		builder.WriteString("deleted file mode ")
		builder.WriteString(oldSide.Mode)
		builder.WriteString("\n")
	} else if oldSide.Mode != newSide.Mode {
		builder.WriteString("old mode ")
		builder.WriteString(oldSide.Mode)
		builder.WriteString("\nnew mode ")
		builder.WriteString(newSide.Mode)
		builder.WriteString("\n")
	}
	if oldSide.Category == "gitlink" || newSide.Category == "gitlink" || newSide.Category == "other" {
		return builder.String(), nil
	}
	if !staged && newSide.Work != nil && newSide.Work.Kind == workSymlink {
		if !oldSide.Present {
			return builder.String(), nil
		}
		oldData, tooLarge, err := r.readBlob(ctx, oldSide.SHA)
		if err != nil {
			return "", err
		}
		if tooLarge || isBinaryData(oldData) {
			builder.WriteString("Binary files a/")
			builder.WriteString(path)
			builder.WriteString(" and b/")
			builder.WriteString(path)
			builder.WriteString(" differ\n")
			return builder.String(), nil
		}
		builder.WriteString(unifiedDiffSection(oldData, nil, "a/"+path, "b/"+path))
		return builder.String(), nil
	}
	if !staged && newSide.Work != nil && newSide.Work.Hardlink {
		return builder.String(), nil
	}
	var oldData []byte
	var newData []byte
	tooLarge := false
	if oldSide.Present {
		data, large, err := r.readBlob(ctx, oldSide.SHA)
		if err != nil {
			return "", err
		}
		oldData = data
		tooLarge = tooLarge || large
	}
	if newSide.Present {
		if staged {
			data, large, err := r.readBlob(ctx, newSide.SHA)
			if err != nil {
				return "", err
			}
			newData = data
			tooLarge = tooLarge || large
		} else if newSide.Work != nil && newSide.Work.Kind == workRegular {
			workspaceRel := newSide.Work.Path
			if r.rootRel != "." {
				workspaceRel = joinRel(r.rootRel, newSide.Work.Path)
			}
			data, _, err := r.workspace.readRegularBytes(workspaceRel, identityOf(newSide.Work.Info), int64(r.workspace.maxBytes))
			if err != nil {
				if errors.Is(err, errTooLarge) {
					tooLarge = true
				} else {
					return "", errRepositoryNotApproved
				}
			} else {
				newData = data
			}
		}
	}
	if tooLarge || isBinaryData(oldData) || isBinaryData(newData) {
		oldLabel := "a/" + path
		if !oldSide.Present {
			oldLabel = "/dev/null"
		}
		newLabel := "b/" + path
		if !newSide.Present {
			newLabel = "/dev/null"
		}
		builder.WriteString("Binary files ")
		builder.WriteString(oldLabel)
		builder.WriteString(" and ")
		builder.WriteString(newLabel)
		builder.WriteString(" differ\n")
		return builder.String(), nil
	}
	oldLabel := "a/" + path
	if !oldSide.Present {
		oldLabel = "/dev/null"
	}
	newLabel := "b/" + path
	if !newSide.Present {
		newLabel = "/dev/null"
	}
	builder.WriteString(unifiedDiffSection(oldData, newData, oldLabel, newLabel))
	return builder.String(), nil
}

func (w *Workspace) GitDiff(ctx context.Context, path string, file string, staged bool) Result {
	if w.isClosed() {
		return closedResult()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	rel, err := w.resolveRel(path)
	if err != nil {
		return failureForError(err, "invalid_arguments", "repository diff is unavailable")
	}
	if err := ValidateRepoFile(file); err != nil {
		return failure("invalid_arguments", errInvalidRepositoryFile)
	}
	if file != "" && isProtectedRepoPath(filepath.Clean(file)) {
		return failure("repository_file_not_approved", errRepositoryFileNotApproved)
	}
	repo, err := w.prepareRepository(rel)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	defer repo.cleanup()
	index, _, err := repo.indexEntries(ctx)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	head, err := repo.headEntries(ctx)
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	protectedBlobs := map[string]bool{}
	for candidate, headEntry := range head {
		if isProtectedRepoPath(candidate) {
			protectedBlobs[headEntry.Mode+":"+headEntry.SHA] = true
		}
	}
	for candidate, indexEntryValue := range index {
		if isProtectedRepoPath(candidate) {
			protectedBlobs[indexEntryValue.Mode+":"+indexEntryValue.SHA] = true
		}
	}
	blobIsProtected := func(mode string, sha string) bool {
		return protectedBlobs[mode+":"+sha]
	}
	work, err := repo.scanWorktree()
	if err != nil {
		return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
	}
	type pendingDiff struct {
		path string
		old  diffSide
		new  diffSide
	}
	pending := []pendingDiff{}
	changed := func(oldSide diffSide, newSide diffSide) bool {
		if oldSide.Present != newSide.Present {
			return true
		}
		if !oldSide.Present {
			return false
		}
		return oldSide.Mode != newSide.Mode || oldSide.SHA != newSide.SHA
	}
	makeWorkSide := func(path string) diffSide {
		entry, ok := work[path]
		if !ok {
			return diffSide{Present: false}
		}
		switch entry.Kind {
		case workSymlink:
			return diffSide{Present: true, Mode: "120000", Category: "symlink", Work: entry}
		case workNested, workOther:
			return diffSide{Present: true, Mode: "000000", Category: "other", Work: entry}
		default:
			mode := "100644"
			if entry.Exec {
				mode = "100755"
			}
			return diffSide{Present: true, Mode: mode, Category: "regular", Work: entry}
		}
	}
	statusFor := func(path string, indexEntryValue indexEntry) string {
		if entry, ok := work[path]; ok {
			return repo.worktreeStatusFor(path, indexEntryValue, entry, false)
		}
		return "D"
	}
	if staged {
		pathsSet := map[string]bool{}
		for path := range head {
			pathsSet[path] = true
		}
		for path := range index {
			pathsSet[path] = true
		}
		candidates := sortedKeys(pathsSet)
		if file != "" {
			candidates = []string{file}
		}
		for _, candidate := range candidates {
			if file == "" && isProtectedRepoPath(candidate) {
				continue
			}
			var oldSide diffSide
			var newSide diffSide
			if headEntry, ok := head[candidate]; ok {
				oldSide = diffSide{Present: true, Mode: headEntry.Mode, SHA: headEntry.SHA, Category: modeCategory(headEntry.Mode)}
			}
			if indexEntryValue, ok := index[candidate]; ok {
				newSide = diffSide{Present: true, Mode: indexEntryValue.Mode, SHA: indexEntryValue.SHA, Category: modeCategory(indexEntryValue.Mode)}
			}
			if changed(oldSide, newSide) {
				protectedSide := (oldSide.Present && blobIsProtected(oldSide.Mode, oldSide.SHA)) || (newSide.Present && blobIsProtected(newSide.Mode, newSide.SHA))
				if protectedSide {
					if file != "" {
						return failure("repository_file_not_approved", errRepositoryFileNotApproved)
					}
					continue
				}
				pending = append(pending, pendingDiff{path: candidate, old: oldSide, new: newSide})
			}
		}
	} else if file != "" {
		indexEntryValue, inIndex := index[file]
		if inIndex && blobIsProtected(indexEntryValue.Mode, indexEntryValue.SHA) {
			return failure("repository_file_not_approved", errRepositoryFileNotApproved)
		}
		if !inIndex {
			entry, ok := work[file]
			if !ok {
				return failure("not_found", errors.New("path does not exist"))
			}
			if entry.Kind != workRegular || entry.Hardlink {
				return failure("repository_file_not_approved", errRepositoryFileNotApproved)
			}
			pending = append(pending, pendingDiff{path: file, old: diffSide{Present: false}, new: makeWorkSide(file)})
		} else {
			oldSide := diffSide{Present: true, Mode: indexEntryValue.Mode, SHA: indexEntryValue.SHA, Category: modeCategory(indexEntryValue.Mode)}
			newSide := makeWorkSide(file)
			needs := false
			if oldSide.Present != newSide.Present {
				needs = true
			} else if statusFor(file, indexEntryValue) != " " {
				needs = true
			}
			if needs {
				pending = append(pending, pendingDiff{path: file, old: oldSide, new: newSide})
			}
		}
	} else {
		for _, candidate := range sortedKeys(index) {
			if isProtectedRepoPath(candidate) {
				continue
			}
			indexEntryValue := index[candidate]
			if blobIsProtected(indexEntryValue.Mode, indexEntryValue.SHA) {
				continue
			}
			oldSide := diffSide{Present: true, Mode: indexEntryValue.Mode, SHA: indexEntryValue.SHA, Category: modeCategory(indexEntryValue.Mode)}
			newSide := makeWorkSide(candidate)
			if oldSide.Present != newSide.Present || statusFor(candidate, indexEntryValue) != " " {
				pending = append(pending, pendingDiff{path: candidate, old: oldSide, new: newSide})
			}
		}
	}
	var builder strings.Builder
	truncated := false
	for _, item := range pending {
		text, err := repo.generateDiff(ctx, item.path, item.old, item.new, staged)
		if err != nil {
			return failureForError(err, "repository_not_approved", errRepositoryNotApproved.Error())
		}
		if builder.Len()+len(text) > maxDiffOutputBytes {
			truncated = true
			break
		}
		builder.WriteString(text)
	}
	return Result{OK: true, Data: GitResult{Root: repo.rootAbs, Output: builder.String(), Staged: staged}, Truncated: truncated}
}
