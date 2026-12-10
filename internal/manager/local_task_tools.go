package manager

import (
	"context"
	"encoding/json"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/localtask"
	"github.com/digitalygo/smidja/internal/localworkspace"
)

func (s *Server) localTasksEnabled() bool {
	return s.cfg.LocalTasks != nil && s.cfg.LocalTasks.HasCommands()
}

func withoutLocalFirstBashTools(tools []string) []string {
	filtered := []string{}
	for _, tool := range tools {
		if tool != "bash" {
			filtered = append(filtered, tool)
		}
	}
	return filtered
}

func (s *Server) localFirstBashTool(workspace *localworkspace.Workspace, approved []string) []agent.Tool {
	if !s.localTasksEnabled() || !localFirstPolicyAllows(approved, localtask.ToolName) {
		return nil
	}
	encoded, _ := json.Marshal(s.cfg.LocalTasks.Names())
	schema := `{"type":"object","required":["name"],"additionalProperties":false,"properties":{"name":{"type":"string","enum":` + string(encoded) + `,"description":"Exact preconfigured local task command name. No additional arguments are accepted."}}}`
	return []agent.Tool{localFirstTool{
		name:        localtask.ToolName,
		description: "Request one preconfigured local task by exact name. It runs offline in a rootless sandbox with only explicitly approved source files. Each invocation requires approval on the local manager terminal. No other arguments are accepted.",
		schema:      json.RawMessage(schema),
		workspace:   workspace,
		run: func(ctx context.Context, args json.RawMessage) agent.Result {
			return s.execLocalFirstBash(ctx, workspace, args)
		},
	}}
}

func (s *Server) execLocalFirstBash(ctx context.Context, workspace *localworkspace.Workspace, raw json.RawMessage) agent.Result {
	fail := func(message string) agent.Result { return agent.ErrorResult(message) }
	if !s.localTasksEnabled() {
		return fail("local task bash is not configured")
	}
	if len(raw) > 4096 {
		return fail("bash arguments are too large")
	}
	var args map[string]string
	if err := decodeLocalFirstArgs(&args, raw); err != nil || len(args) != 1 || !localtask.ValidCommandName(args["name"]) {
		return fail("invalid bash arguments")
	}
	result := s.cfg.LocalTasks.RunWorkspace(ctx, workspace, args["name"])
	data, _ := json.Marshal(result)
	if !result.OK {
		return agent.Result{Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: string(data)}}, IsError: true}
	}
	return agent.TextResult(string(data))
}
