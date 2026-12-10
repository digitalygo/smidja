package cli

import (
	"errors"

	"github.com/digitalygo/smidja/internal/localtask"
)

type managerLocalTaskFileConfig struct {
	Image    string                       `json:"image"`
	Commands map[string]localtask.Command `json:"commands"`
}

func validateManagerLocalTaskConfig(tasks *managerLocalTaskFileConfig) error {
	if tasks == nil {
		return nil
	}
	if !localtask.ValidImageID(tasks.Image) {
		return errors.New("local_tasks.image must be a full local Podman image ID (sha256: followed by 64 lowercase hex characters)")
	}
	return localtask.ValidateCommands(tasks.Commands)
}

func buildLocalTaskService(tasks *managerLocalTaskFileConfig) (*localtask.Service, error) {
	if tasks == nil {
		return nil, nil
	}
	if err := validateManagerLocalTaskConfig(tasks); err != nil {
		return nil, err
	}
	return localtask.New(localtask.Config{
		Commands: tasks.Commands,
		Runner:   &localtask.PodmanRunner{Image: tasks.Image},
		Approver: localtask.NewTerminalApprover(),
	})
}
