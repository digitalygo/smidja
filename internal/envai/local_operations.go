package envai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

const LocalFirstOperationsFeature = "local_first_operations"

type TeamMemberDetail struct {
	AgentDefinitionID string `json:"agent_definition_id"`
	Name              string `json:"name,omitempty"`
	Role              string `json:"role,omitempty"`
	Position          int    `json:"position,omitempty"`
}

type TeamDetail struct {
	ID             string             `json:"id"`
	Name           string             `json:"name"`
	Description    string             `json:"description,omitempty"`
	OrchestratorID string             `json:"orchestrator_id"`
	Members        []TeamMemberDetail `json:"members,omitempty"`
}

func (c *Client) GetTeam(ctx context.Context, teamID string) (TeamDetail, error) {
	var result struct {
		Data TeamDetail `json:"data"`
	}
	team, err := identifier(teamID)
	if err != nil {
		return result.Data, err
	}
	err = c.json(ctx, http.MethodGet, "/api/v1/teams/"+team, nil, &result, false)
	if err == nil && result.Data.ID != teamID {
		err = errors.New("envai team response identity mismatch")
	}
	return result.Data, err
}

func (c *Client) GetAgent(ctx context.Context, agentID string) (AgentDefinition, error) {
	var result struct {
		Data AgentDefinition `json:"data"`
	}
	agent, err := identifier(agentID)
	if err != nil {
		return result.Data, err
	}
	err = c.json(ctx, http.MethodGet, "/api/v1/agents/"+agent, nil, &result, false)
	if err == nil && result.Data.ID != agentID {
		err = errors.New("envai agent response identity mismatch")
	}
	return result.Data, err
}

const maxLocalOperationArgumentsBytes = 64 << 10

var localOperationMemberTools = map[string]bool{
	"wiki_read":  true,
	"wiki_ls":    true,
	"calculator": true,
	"exa_search": true,
}

type LocalOperationInput struct {
	Tool           string          `json:"tool"`
	Arguments      json.RawMessage `json:"arguments"`
	ExpectedSource string          `json:"expected_source,omitempty"`
	ExpectedModel  string          `json:"expected_model,omitempty"`
	Member         string          `json:"member,omitempty"`
}

type LocalOperationResult struct {
	Status string `json:"status,omitempty"`
	Agent  string `json:"agent,omitempty"`
	Model  string `json:"model,omitempty"`
	Source string `json:"source,omitempty"`
	TurnID string `json:"turn_id,omitempty"`
}

func validateLocalOperationInput(input LocalOperationInput) error {
	if !toolNamePattern.MatchString(input.Tool) {
		return errors.New("invalid local operation tool name")
	}
	if err := validateLocalOperationArguments(input.Arguments); err != nil {
		return err
	}
	switch input.ExpectedSource {
	case "", "client", "project":
	default:
		return errors.New("invalid local operation expected_source")
	}
	if input.ExpectedModel != "" {
		if err := ValidateTurnModel(input.ExpectedModel); err != nil {
			return errors.New("invalid local operation expected_model")
		}
	}
	if input.Tool == "delegate_task" {
		if input.ExpectedSource == "" || input.ExpectedModel == "" {
			return errors.New("delegate_task requires expected_source and expected_model")
		}
		if input.Member != "" {
			return errors.New("delegate_task must not carry member")
		}
		return nil
	}
	if input.ExpectedSource != "" || input.ExpectedModel != "" {
		return errors.New("expected_source and expected_model are delegate-only")
	}
	if input.Member != "" {
		if !localOperationMemberTools[input.Tool] {
			return errors.New("member is not supported for this local operation")
		}
		if !validLocalOperationMember(input.Member) {
			return errors.New("invalid local operation member")
		}
	}
	return nil
}

func validLocalOperationMember(name string) bool {
	if name == "" || len(name) > 128 || name != strings.TrimSpace(name) {
		return false
	}
	for _, r := range name {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' {
			return false
		}
	}
	return true
}

func validateLocalOperationArguments(raw json.RawMessage) error {
	if len(raw) > maxLocalOperationArgumentsBytes || !json.Valid(raw) {
		return errors.New("local operation arguments must be one bounded JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return errors.New("local operation arguments must be one bounded JSON object")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errors.New("local operation arguments must be one bounded JSON object")
	}
	seen := map[string]bool{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return errors.New("local operation arguments must be one bounded JSON object")
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("local operation arguments must be one bounded JSON object")
		}
		if seen[key] {
			return errors.New("local operation arguments contain a duplicate field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return errors.New("local operation arguments must be one bounded JSON object")
		}
	}
	if _, err := decoder.Token(); err != nil {
		return errors.New("local operation arguments must be one bounded JSON object")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("local operation arguments must be a single JSON object")
	}
	return nil
}

func (c *Client) LocalOperation(ctx context.Context, chatID string, input LocalOperationInput) (LocalOperationResult, int, error) {
	var result LocalOperationResult
	if proof := TurnProofFromContext(ctx); proof != "" && !validTurnProof(proof) {
		return result, 0, errors.New("invalid turn proof")
	}
	if err := validateLocalOperationInput(input); err != nil {
		return result, 0, err
	}
	path, err := c.nativePath(ctx, chatID, LocalFirstOperationsFeature)
	if err != nil {
		return result, 0, err
	}
	bounded, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	resp, err := c.request(bounded, http.MethodPost, path+"/local-operations", input, true)
	if err != nil {
		var apiErr *APIError
		status := 0
		if errors.As(err, &apiErr) {
			status = apiErr.Status
		}
		return result, status, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maximumResponseBytes+1))
	if err != nil {
		return result, resp.StatusCode, err
	}
	if len(data) > maximumResponseBytes {
		return result, resp.StatusCode, errors.New("envai response exceeds supported size")
	}
	if err = json.Unmarshal(data, &result); err != nil {
		return result, resp.StatusCode, errors.New("invalid envai local operation response; outcome uncertain")
	}
	return result, resp.StatusCode, nil
}
