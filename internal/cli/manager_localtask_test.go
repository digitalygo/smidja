package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/digitalygo/smidja/internal/localtask"
	"github.com/digitalygo/smidja/internal/privateconfig"
)

const managerTaskTestImage = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func validLocalTaskFileConfig() *managerLocalTaskFileConfig {
	return &managerLocalTaskFileConfig{
		Image: managerTaskTestImage,
		Commands: map[string]localtask.Command{
			"go-test": {Argv: []string{"go", "test", "./..."}},
		},
	}
}

func TestValidateManagerLocalTaskConfig(t *testing.T) {
	if err := validateManagerLocalTaskConfig(nil); err != nil {
		t.Fatalf("nil config rejected: %v", err)
	}
	if err := validateManagerLocalTaskConfig(validLocalTaskFileConfig()); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
	cases := []*managerLocalTaskFileConfig{
		{Image: "", Commands: map[string]localtask.Command{"hello": {Script: "true"}}},
		{Image: "-evil", Commands: map[string]localtask.Command{"hello": {Script: "true"}}},
		{Image: "bad image", Commands: map[string]localtask.Command{"hello": {Script: "true"}}},
		{Image: "example.local/task-image:1", Commands: map[string]localtask.Command{"hello": {Script: "true"}}},
		{Image: managerTaskTestImage},
		{Image: managerTaskTestImage, Commands: map[string]localtask.Command{"hello": {Argv: []string{"true"}, Script: "true"}}},
		{Image: managerTaskTestImage, Commands: map[string]localtask.Command{"Bad Name": {Script: "true"}}},
		{Image: managerTaskTestImage, Commands: map[string]localtask.Command{"hello": {Script: "true", Paths: []string{".env"}}}},
	}
	for index, tasks := range cases {
		if err := validateManagerLocalTaskConfig(tasks); err == nil {
			t.Fatalf("case %d accepted: %+v", index, tasks)
		}
		if _, err := buildLocalTaskService(tasks); err == nil {
			t.Fatalf("case %d built a service", index)
		}
	}
	absent, err := buildLocalTaskService(nil)
	if err != nil || absent != nil {
		t.Fatalf("nil tasks service = %v err=%v", absent, err)
	}
	service, err := buildLocalTaskService(validLocalTaskFileConfig())
	if err != nil {
		t.Fatal(err)
	}
	if !service.HasCommands() || strings.Join(service.Names(), ",") != "go-test" {
		t.Fatalf("service names = %v", service.Names())
	}
}

func TestManagerLocalTasksRequirePlanConfig(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	deps := &Deps{Context: context.Background(), Home: func() string { return home }}
	disabled := managerFileConfig{StateDir: t.TempDir(), LocalTasks: validLocalTaskFileConfig()}
	if _, err := validateManagerPlanConfig(&disabled, deps); err == nil || !strings.Contains(err.Error(), "local_tasks") {
		t.Fatalf("disabled plan accepted local_tasks: %v", err)
	}
	enabled := managerFileConfig{
		StateDir:           t.TempDir(),
		ChatGPTPlanEnabled: true,
		LocalWorkspace:     workspace,
		LocalFirstTeam:     "local-team",
		ManagedTeams:       map[string]privateconfig.Team{"local-team": {Name: "Local", Agents: []privateconfig.Agent{{Name: "smidr", Instructions: "Coordinate."}}}},
		LocalTasks:         validLocalTaskFileConfig(),
	}
	what, err := validateManagerPlanConfig(&enabled, deps)
	if err != nil || what == "" {
		t.Fatalf("valid plan config rejected: what=%q err=%v", what, err)
	}
	enabled.LocalTasks.Image = ""
	if _, err := validateManagerPlanConfig(&enabled, deps); err == nil {
		t.Fatal("invalid local_tasks accepted with plan enabled")
	}
}

func TestManagerConfigParsesLocalTasks(t *testing.T) {
	d := serviceDeps()
	cfg := validManagerConfig(t)
	cfg.ChatGPTPlanEnabled = true
	cfg.LocalTasks = validLocalTaskFileConfig()
	path := configPath(t, cfg)
	var loaded managerFileConfig
	if err := readServiceConfig([]string{"--config", path}, "manager", d, &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded.LocalTasks == nil || loaded.LocalTasks.Image != managerTaskTestImage {
		t.Fatalf("local_tasks = %+v", loaded.LocalTasks)
	}
	command, ok := loaded.LocalTasks.Commands["go-test"]
	if !ok || len(command.Argv) != 3 || command.Argv[0] != "go" {
		t.Fatalf("command = %+v", command)
	}
}
