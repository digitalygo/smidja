package localtask

import (
	"context"
	"errors"
	"os"
	"path/filepath"

	"github.com/digitalygo/smidja/internal/localworkspace"
)

var errSnapshot = errors.New("local task snapshot could not be built")

type snapshot struct {
	root    string
	workDir string
}

func (s *Service) buildSnapshot(ctx context.Context, workspace *localworkspace.Workspace, command Command) (snapshot, error) {
	if len(command.Paths) > s.cfg.MaxFiles {
		return snapshot{}, errSnapshot
	}
	if workspace == nil {
		return snapshot{}, errSnapshot
	}
	if err := workspace.VerifyRootIdentity(); err != nil {
		return snapshot{}, errSnapshot
	}
	root, err := os.MkdirTemp(s.cfg.TempDir, "smidja-localtask-*")
	if err != nil {
		return snapshot{}, errSnapshot
	}
	workDir := filepath.Join(root, "work")
	if err := os.Mkdir(workDir, 0o755); err != nil {
		_ = os.RemoveAll(root)
		return snapshot{}, errSnapshot
	}
	if err := copyApprovedFiles(ctx, workspace, workDir, command.Paths, s.cfg.MaxTotalBytes); err != nil {
		_ = os.RemoveAll(root)
		return snapshot{}, errSnapshot
	}
	return snapshot{root: root, workDir: workDir}, nil
}

func copyApprovedFiles(ctx context.Context, workspace *localworkspace.Workspace, target string, paths []string, remaining int64) error {
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		result := workspace.Read(path)
		file, ok := result.Data.(localworkspace.File)
		if !result.OK || !ok || int64(len(file.Content)) > remaining {
			return errSnapshot
		}
		remaining -= int64(len(file.Content))
		destination := filepath.Join(target, path)
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(destination, []byte(file.Content), 0o644); err != nil {
			return err
		}
	}
	return nil
}
