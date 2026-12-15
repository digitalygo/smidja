package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"

	"github.com/digitalygo/smidja/internal/agent"
	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/localworkspace"
	"github.com/digitalygo/smidja/internal/machinetools"
	"github.com/digitalygo/smidja/internal/managerstate"
)

const localFirstMaxDepth = 1

const localFirstMaxArgsBytes = 1 << 20

const localFirstMaxSignedArgsBytes = 64 << 10

const localFirstMaxReviewerToolCalls = 32

var localFirstReviewerTools = map[string]bool{
	"read":       true,
	"list":       true,
	"grep":       true,
	"git_status": true,
	"git_diff":   true,
}

type localFirstDepthContextKey struct{}

type localFirstOperationsRemote interface {
	LocalOperation(context.Context, string, envai.LocalOperationInput) (envai.LocalOperationResult, int, error)
}

func localFirstDepth(ctx context.Context) int {
	if ctx == nil {
		return 0
	}
	depth, _ := ctx.Value(localFirstDepthContextKey{}).(int)
	return depth
}

func withLocalFirstDepth(ctx context.Context, depth int) context.Context {
	return context.WithValue(ctx, localFirstDepthContextKey{}, depth)
}

type localFirstTool struct {
	name        string
	description string
	schema      json.RawMessage
	workspace   *localworkspace.Workspace
	run         func(context.Context, json.RawMessage) agent.Result
}

func (t localFirstTool) Close() {
	if t.workspace != nil {
		t.workspace.Close()
	}
}

func closeLocalFirstTools(tools []agent.Tool) {
	for _, tool := range tools {
		if closer, ok := tool.(interface{ Close() }); ok {
			closer.Close()
		}
	}
}

func (t localFirstTool) Name() string            { return t.name }
func (t localFirstTool) Description() string     { return t.description }
func (t localFirstTool) Schema() json.RawMessage { return t.schema }
func (t localFirstTool) Exec(ctx context.Context, args json.RawMessage) agent.Result {
	if t.run == nil {
		return agent.ErrorResult("local-first tool is unavailable")
	}
	return t.run(ctx, args)
}

func (s *Server) localFirstOperationsAvailable() bool {
	if _, ok := s.cfg.Remote.(localFirstOperationsRemote); !ok {
		return false
	}
	return s.cfg.WorkspaceID != "" && s.cfg.CEOTeamID != ""
}

func (s *Server) localFirstTools(ctx context.Context, session managerstate.Session, member string) ([]agent.Tool, error) {
	return s.localFirstToolsForTurn(ctx, session, member, nil)
}

func (s *Server) localFirstToolsForTurn(ctx context.Context, session managerstate.Session, member string, bound *localworkspace.Workspace) ([]agent.Tool, error) {
	if !s.localFirstConfigured() {
		return nil, nil
	}
	if s.cfg.LocalFirstTeam == "" || s.cfg.LocalWorkspace == "" {
		return nil, errors.New("local-first tools require both a trusted roster and a local workspace")
	}
	turnWorkspace, err := s.openLocalFirstWorkspace(false)
	if err != nil {
		return nil, errors.New("local workspace is unavailable")
	}
	if bound != nil && !turnWorkspace.SameRoot(bound) {
		turnWorkspace.Close()
		return nil, errors.New("local workspace changed during turn")
	}
	roster, err := s.localFirstRosterAt(ctx, turnWorkspace.RootPath())
	if err != nil {
		turnWorkspace.Close()
		return nil, err
	}
	if member != "" {
		record, ok := roster.member(member)
		if !ok {
			turnWorkspace.Close()
			return nil, errors.New("local-first member is not in the trusted roster")
		}
		tools := s.localFirstSandboxTools(turnWorkspace, record.Tools)
		if s.localFirstOperationsAvailable() && validLocalFirstDefinitionName(record.WireName) && !localFirstWireNameAmbiguous(roster, record) {
			for _, definition := range localFirstNativeToolDefinitions {
				definition := definition
				tools = append(tools, localFirstTool{
					name:        definition.Name,
					description: definition.Description,
					schema:      json.RawMessage(definition.Schema),
					workspace:   turnWorkspace,
					run: func(ctx context.Context, args json.RawMessage) agent.Result {
						return s.execLocalFirstNative(ctx, definition.Name, args, record.WireName, record.WireName, record.Name, record.Tools, turnWorkspace)
					},
				})
			}
		}
		if len(tools) == 0 {
			turnWorkspace.Close()
		}
		return tools, nil
	}
	if !s.localFirstOperationsAvailable() {
		turnWorkspace.Close()
		return nil, errors.New("local-first Teams operations are unavailable")
	}
	tools := []agent.Tool{}
	candidates := []localFirstMemberRecord{}
	for _, candidate := range roster.Members {
		if !validLocalFirstDefinitionName(candidate.WireName) || localFirstWireNameAmbiguous(roster, candidate) {
			continue
		}
		if _, _, ok := localFirstDelegateRoute(candidate.Source); !ok {
			continue
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) > 0 {
		tools = append(tools, localFirstTool{
			name:        "delegate_task",
			description: "Delegate one explicit foreground task to a Smidja member with its trusted model. The member works only in the configured local workspace and its result returns directly here. subagent_type must be the exact local member name.",
			schema:      localFirstDelegateSchema(candidates),
			workspace:   turnWorkspace,
			run: func(ctx context.Context, args json.RawMessage) agent.Result {
				return s.execLocalFirstDelegate(ctx, session, args, turnWorkspace)
			},
		})
	}
	for _, definition := range localFirstNativeToolDefinitions {
		definition := definition
		tools = append(tools, localFirstTool{
			name:        definition.Name,
			description: definition.Description,
			schema:      json.RawMessage(definition.Schema),
			workspace:   turnWorkspace,
			run: func(ctx context.Context, args json.RawMessage) agent.Result {
				return s.execLocalFirstNative(ctx, definition.Name, args, "", roster.RootWireName, "", roster.RootTools, turnWorkspace)
			},
		})
	}
	tools = append(tools, s.localFirstSandboxTools(turnWorkspace, roster.RootTools)...)
	if len(tools) == 0 {
		turnWorkspace.Close()
	}
	return tools, nil
}

func localFirstDelegateSchema(members []localFirstMemberRecord) json.RawMessage {
	names := make([]string, 0, len(members))
	for _, member := range members {
		names = append(names, member.Name)
	}
	encoded, _ := json.Marshal(names)
	schema := `{"type":"object","required":["description","prompt","subagent_type"],"additionalProperties":false,"properties":{"description":{"type":"string","description":"Short title, 3-5 words"},"prompt":{"type":"string","description":"Self-contained local task for the member, including goal, context, expected output and constraints."},"subagent_type":{"type":"string","enum":` + string(encoded) + `,"description":"Exact local member name"},"background":{"type":"boolean","const":false,"description":"Local delegation is foreground only"}}}`
	return json.RawMessage(schema)
}

type localFirstNativeDefinition struct {
	Name        string
	Description string
	Schema      string
}

var localFirstNativeToolDefinitions = []localFirstNativeDefinition{
	{
		Name:        "wiki_read",
		Description: "Reads the content of the page /wiki/{page}. Use as page the exact name returned by wiki_ls.",
		Schema:      `{"type":"object","required":["page"],"additionalProperties":false,"properties":{"page":{"type":"string","description":"Name of the wiki page to read"}}}`,
	},
	{
		Name:        "wiki_ls",
		Description: "Lists the NAMES of the wiki pages in /wiki, one per line (like ls). Each name is the page identifier to use with wiki_read and may contain spaces or colons.",
		Schema:      `{"type":"object","additionalProperties":false,"properties":{}}`,
	},
	{
		Name:        "exa_search",
		Description: "Searches for current or external information on the web via the Exa search API (paid). Query only; no other arguments are accepted. Default: 10 results with relevance highlights.",
		Schema:      `{"type":"object","required":["query"],"additionalProperties":false,"properties":{"query":{"type":"string","description":"Web search query."}}}`,
	},
	{
		Name:        "calculator",
		Description: "Reliably evaluates math expressions: arithmetic (+ - * / % ^), parentheses, unary signs, the constants pi and e, and the functions abs, sqrt, cbrt, exp, ln, log10, log, sin, cos, tan, asin, acos, atan, floor, ceil, round, min, max, pow. Results use IEEE 754 double precision and may show floating-point rounding: do not use it for exact financial calculations.",
		Schema:      `{"type":"object","required":["expression"],"additionalProperties":false,"properties":{"expression":{"type":"string","description":"Mathematical expression to evaluate, e.g. \"2 + 3 * 4\" or \"sqrt(2)^2\""}}}`,
	},
}

func validateLocalFirstSingleObject(raw json.RawMessage) error {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return errors.New("arguments must contain one JSON object")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	token, err := decoder.Token()
	if err != nil {
		return errors.New("arguments must contain one JSON object")
	}
	if delim, ok := token.(json.Delim); !ok || delim != '{' {
		return errors.New("arguments must contain one JSON object")
	}
	seen := map[string]bool{}
	for decoder.More() {
		keyToken, err := decoder.Token()
		if err != nil {
			return errors.New("arguments must contain one JSON object")
		}
		key, ok := keyToken.(string)
		if !ok {
			return errors.New("arguments must contain one JSON object")
		}
		if seen[key] {
			return errors.New("arguments contain a duplicate field")
		}
		seen[key] = true
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return errors.New("arguments must contain one JSON object")
		}
	}
	if _, err := decoder.Token(); err != nil {
		return errors.New("arguments must contain one JSON object")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("arguments must contain one JSON object")
	}
	return nil
}

func decodeLocalFirstArgs(target any, raw json.RawMessage) error {
	if err := validateLocalFirstSingleObject(raw); err != nil {
		return err
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return errors.New("arguments must contain one JSON value")
	}
	return nil
}

type localFirstDelegateArgs struct {
	Description  string `json:"description"`
	Prompt       string `json:"prompt"`
	SubagentType string `json:"subagent_type"`
	Background   *bool  `json:"background,omitempty"`
}

func (s *Server) execLocalFirstDelegate(ctx context.Context, session managerstate.Session, raw json.RawMessage, turnWorkspace *localworkspace.Workspace) agent.Result {
	fail := func(message string) agent.Result { return agent.ErrorResult(message) }
	if localFirstDepth(ctx) >= localFirstMaxDepth {
		return fail("local delegation nesting limit reached")
	}
	if len(raw) > localFirstMaxArgsBytes {
		return fail("delegate_task arguments are too large")
	}
	var args localFirstDelegateArgs
	if err := decodeLocalFirstArgs(&args, raw); err != nil {
		return fail("invalid delegate_task arguments")
	}
	if strings.TrimSpace(args.Description) == "" || len(args.Description) > 512 || strings.TrimSpace(args.Prompt) == "" || len(args.Prompt) > 60000 || args.SubagentType == "" {
		return fail("delegate_task requires description, prompt and an exact subagent_type")
	}
	if args.Background != nil && *args.Background {
		return fail("local delegation is foreground only")
	}
	pinnedWorkspace, err := turnWorkspace.Reopen(true)
	if err != nil {
		return fail("local workspace is unavailable")
	}
	workspaceTransferred := false
	defer func() {
		if !workspaceTransferred {
			pinnedWorkspace.Close()
		}
	}()
	roster, err := s.localFirstRosterAt(ctx, pinnedWorkspace.RootPath())
	if err != nil {
		return fail("local roster unavailable")
	}
	member, ok := roster.member(args.SubagentType)
	if !ok {
		return fail("unknown local member")
	}
	if !validLocalFirstDefinitionName(member.WireName) || localFirstWireNameAmbiguous(roster, member) {
		return fail("local delegation member is not persisted on Teams")
	}
	expectedSource, localRoute, routeOK := localFirstDelegateRoute(member.Source)
	if !routeOK {
		return fail("local delegation member source is not supported")
	}
	if !s.localFirstOperationsAvailable() {
		return fail("local-first Teams operations are unavailable")
	}
	remote := s.cfg.Remote.(localFirstOperationsRemote)
	chat, err := s.cfg.Remote.CreateChat(ctx, s.cfg.WorkspaceID, s.cfg.CEOTeamID)
	if err != nil {
		return fail("local delegation chat creation failed")
	}
	arguments, err := json.Marshal(map[string]string{
		"description":   args.Description,
		"prompt":        args.Prompt,
		"subagent_type": member.WireName,
	})
	if err != nil {
		return fail("invalid delegate_task arguments")
	}
	proof, proofErr := newLiveBoundProof()
	if proofErr != nil {
		return fail("local delegation was not assigned")
	}
	assignment, status, err := remote.LocalOperation(envai.WithTurnProof(ctx, proof), chat.ID, envai.LocalOperationInput{Tool: "delegate_task", Arguments: arguments, ExpectedSource: expectedSource, ExpectedModel: member.Model})
	if err != nil {
		return fail("local delegation was not assigned")
	}
	if localRoute {
		if status != 200 || assignment.Status != "client_assignment" || assignment.Agent != member.WireName || assignment.Model != member.Model || assignment.TurnID != "" || (assignment.Source != "" && assignment.Source != localFirstWireSourceClient && assignment.Source != planSourceChatGPTPlan) {
			return fail("local delegation was not assigned")
		}
		pinned := localDelegationMemberSnapshot{logicalName: member.Name, wireName: member.WireName, agentID: member.AgentID, source: member.Source, model: member.Model, instructions: member.Instructions, tools: append([]string(nil), member.Tools...)}
		output, err := s.runLocalFirstChildPinnedWorkspace(withLocalFirstDepth(ctx, localFirstDepth(ctx)+1), session, pinned, args.Prompt, pinnedWorkspace)
		if err != nil {
			return agent.ErrorResult(err.Error())
		}
		if strings.TrimSpace(output) == "" {
			return fail("local member returned no output")
		}
		requestID := ""
		if session.Turn != nil {
			requestID = session.Turn.RequestID
		}
		if err := s.recordLocalChildResult(session, requestID, pinned, output); err != nil {
			return agent.ErrorResult("local child result could not be retained")
		}
		return agent.TextResult(output)
	}
	if status != 202 || assignment.TurnID == "" || (assignment.Status != "" && assignment.Status != "accepted") || (assignment.Agent != "" && assignment.Agent != member.WireName) || (assignment.Model != "" && assignment.Model != member.Model) || (assignment.Source != "" && assignment.Source != planSourceProject) {
		return fail("local delegation was not assigned")
	}
	operation := newLocalFirstBoundToolOperationWithWorkspace(s, chat.ID, assignment.TurnID, pinnedWorkspace, member.Tools, member.Name)
	workspaceTransferred = true
	if !operation.bindTurnProof(proof) {
		operation.revokeTurnProof()
		return fail("local delegation was not assigned")
	}
	defer operation.revokeTurnProof()
	result, err := s.cfg.Remote.FollowTurn(ctx, chat.ID, assignment.TurnID, 0, func(event envai.Event) error {
		if event.ChatID != chat.ID || event.TurnID != assignment.TurnID {
			return nil
		}
		if event.Type == "agent.tool.request" {
			return operation.handle(ctx, event)
		}
		return nil
	})
	if err != nil {
		return fail("local delegation did not complete")
	}
	if strings.TrimSpace(result.Output) == "" {
		return fail("local delegation returned no output")
	}
	return agent.TextResult(result.Output)
}

func validateLocalFirstNativeArgs(name string, raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) > localFirstMaxArgsBytes {
		return nil, errors.New("arguments are too large")
	}
	if err := validateLocalFirstSingleObject(raw); err != nil {
		if strings.TrimSpace(string(raw)) != "" && strings.TrimSpace(string(raw)) != "null" {
			return nil, err
		}
	}
	switch name {
	case "wiki_ls":
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" || trimmed == "null" {
			return json.RawMessage(`{}`), nil
		}
		var probe struct{}
		if err := decodeLocalFirstArgs(&probe, raw); err != nil {
			return nil, err
		}
		return json.RawMessage(`{}`), nil
	case "wiki_read":
		var args struct {
			Page string `json:"page"`
		}
		if err := decodeLocalFirstArgs(&args, raw); err != nil || strings.TrimSpace(args.Page) == "" || len(args.Page) > 1024 {
			return nil, errors.New("wiki_read requires a page")
		}
	case "calculator":
		var args struct {
			Expression string `json:"expression"`
		}
		if err := decodeLocalFirstArgs(&args, raw); err != nil || strings.TrimSpace(args.Expression) == "" || len(args.Expression) > 512 {
			return nil, errors.New("calculator requires an expression")
		}
	case "exa_search":
		var args struct {
			Query string `json:"query"`
		}
		if err := decodeLocalFirstArgs(&args, raw); err != nil || strings.TrimSpace(args.Query) == "" || len(args.Query) > 1024 {
			return nil, errors.New("exa_search requires a query")
		}
	default:
		return nil, errors.New("unsupported local operation")
	}
	return raw, nil
}

func (s *Server) execLocalFirstNative(ctx context.Context, name string, raw json.RawMessage, memberWire, expectedAgent, member string, policy []string, turnWorkspace *localworkspace.Workspace) agent.Result {
	fail := func(message string) agent.Result { return agent.ErrorResult(message) }
	arguments, err := validateLocalFirstNativeArgs(name, raw)
	if err != nil {
		return fail("invalid " + name + " arguments")
	}
	if !s.localFirstOperationsAvailable() {
		return fail("local-first Teams operations are unavailable")
	}
	remote := s.cfg.Remote.(localFirstOperationsRemote)
	pinnedWorkspace, err := turnWorkspace.Reopen(true)
	if err != nil {
		return fail("local workspace is unavailable")
	}
	workspaceTransferred := false
	defer func() {
		if !workspaceTransferred {
			pinnedWorkspace.Close()
		}
	}()
	chat, err := s.cfg.Remote.CreateChat(ctx, s.cfg.WorkspaceID, s.cfg.CEOTeamID)
	if err != nil {
		return fail("local operation chat creation failed")
	}
	proof, proofErr := newLiveBoundProof()
	if proofErr != nil {
		return fail("local operation was not accepted")
	}
	accepted, status, err := remote.LocalOperation(envai.WithTurnProof(ctx, proof), chat.ID, envai.LocalOperationInput{Tool: name, Arguments: arguments, Member: memberWire})
	if err != nil || status != 202 || accepted.TurnID == "" || (accepted.Status != "" && accepted.Status != "accepted") || (accepted.Agent != "" && expectedAgent != "" && accepted.Agent != expectedAgent) {
		return fail("local operation was not accepted")
	}
	operation := newLocalFirstBoundToolOperationWithWorkspace(s, chat.ID, accepted.TurnID, pinnedWorkspace, policy, member)
	workspaceTransferred = true
	if !operation.bindTurnProof(proof) {
		operation.revokeTurnProof()
		return fail("local operation was not accepted")
	}
	defer operation.revokeTurnProof()
	result, err := s.cfg.Remote.FollowTurn(ctx, chat.ID, accepted.TurnID, 0, func(event envai.Event) error {
		if event.ChatID != chat.ID || event.TurnID != accepted.TurnID {
			return nil
		}
		if event.Type == "agent.tool.request" {
			return operation.handle(ctx, event)
		}
		return nil
	})
	if err != nil {
		return fail("local operation did not complete")
	}
	if strings.TrimSpace(result.Output) == "" {
		return fail("local operation returned no output")
	}
	return agent.TextResult(result.Output)
}

type localFirstBoundToolOperation struct {
	teamsRelay      bool
	allowRelayWrite bool
	server          *Server
	chatID          string
	turnID          string
	workspacePath   string
	workspace       *localworkspace.Workspace
	policy          []string
	member          string
	usedCallIDs     map[string]bool
	calls           int
	proof           string
	revoked         bool
	closed          bool
	mu              sync.RWMutex
}

func newLocalFirstBoundToolOperation(server *Server, chatID, turnID, workspace string, policy []string, member string) *localFirstBoundToolOperation {
	handle, err := localworkspace.Open(workspace, true)
	if err != nil {
		return &localFirstBoundToolOperation{server: server, chatID: chatID, turnID: turnID, workspacePath: workspace, policy: append([]string(nil), policy...), member: member, usedCallIDs: map[string]bool{}, closed: true}
	}
	return newLocalFirstBoundToolOperationWithWorkspace(server, chatID, turnID, handle, policy, member)
}

func newLocalFirstBoundToolOperationWithWorkspace(server *Server, chatID, turnID string, workspace *localworkspace.Workspace, policy []string, member string) *localFirstBoundToolOperation {
	operation := &localFirstBoundToolOperation{server: server, chatID: chatID, turnID: turnID, workspace: workspace, policy: append([]string(nil), policy...), member: member, usedCallIDs: map[string]bool{}}
	if workspace == nil {
		operation.closed = true
	} else {
		operation.workspacePath = workspace.RootPath()
	}
	return operation
}

func (op *localFirstBoundToolOperation) pinnedWorkspace() *localworkspace.Workspace {
	if op == nil {
		return nil
	}
	op.mu.RLock()
	defer op.mu.RUnlock()
	if op.closed {
		return nil
	}
	return op.workspace
}

func (op *localFirstBoundToolOperation) bindTurnProof(proof string) bool {
	if op == nil {
		return false
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	if op.closed || op.workspace == nil || op.revoked || op.proof != "" || proof == "" || op.chatID == "" || op.turnID == "" {
		return false
	}
	op.proof = proof
	return true
}

func (op *localFirstBoundToolOperation) revokeTurnProof() {
	if op == nil {
		return
	}
	op.mu.Lock()
	defer op.mu.Unlock()
	op.proof = ""
	op.revoked = true
	op.closeWorkspaceLocked()
}

func (op *localFirstBoundToolOperation) closeWorkspaceLocked() {
	if op.closed {
		return
	}
	op.closed = true
	if op.workspace != nil {
		op.workspace.Close()
		op.workspace = nil
	}
}

func (op *localFirstBoundToolOperation) turnProofBound() bool {
	if op == nil {
		return false
	}
	op.mu.RLock()
	defer op.mu.RUnlock()
	return !op.closed && !op.revoked && op.proof != "" && op.workspace != nil
}

func (op *localFirstBoundToolOperation) boundProof() (string, bool) {
	if op == nil {
		return "", false
	}
	op.mu.RLock()
	defer op.mu.RUnlock()
	if op.closed || op.revoked || op.proof == "" {
		return "", false
	}
	return op.proof, true
}

func (op *localFirstBoundToolOperation) currentPolicy(ctx context.Context) ([]string, bool) {
	if op != nil && op.teamsRelay {
		policy, err := op.server.teamsRelayRootPolicy(ctx, op.workspacePath)
		return policy, err == nil
	}

	roster, err := op.server.localFirstRosterAt(ctx, op.workspacePath)
	if err != nil {
		return nil, false
	}
	if op.member == "" {
		return roster.RootTools, true
	}
	member, ok := roster.member(op.member)
	if !ok {
		return nil, false
	}
	return member.Tools, true
}

func intersectLocalFirstPolicies(pinned, current []string) []string {
	allowed := make(map[string]bool, len(current))
	for _, name := range current {
		allowed[name] = true
	}
	result := []string{}
	for _, name := range pinned {
		if allowed[name] {
			result = append(result, name)
		}
	}
	return result
}

func localFirstPolicyAllows(policy []string, name string) bool {
	for _, candidate := range policy {
		if candidate == name {
			return true
		}
	}
	return false
}

func (op *localFirstBoundToolOperation) submit(ctx context.Context, callID, output string, isError bool) error {
	proof, bound := op.boundProof()
	if !bound {
		return errors.New("local operation turn proof is unavailable")
	}
	remote, ok := op.server.cfg.Remote.(toolRemote)
	if !ok {
		return errors.New("tool output submission is unavailable")
	}
	err := remote.SubmitToolOutput(envai.WithTurnProof(ctx, proof), op.chatID, callID, output, isError)
	if err != nil {
		var apiErr *envai.APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && apiErr.Code == "tool_already_resolved" {
			return nil
		}
		return err
	}
	return nil
}

func (op *localFirstBoundToolOperation) submitError(ctx context.Context, callID, message string) error {
	encoded, err := json.Marshal(machinetools.Result{Error: message})
	if err != nil {
		return errors.New("tool error could not be encoded")
	}
	return op.submit(ctx, callID, string(encoded), true)
}

func (op *localFirstBoundToolOperation) handle(ctx context.Context, event envai.Event) error {
	if ctx == nil {
		return errors.New("local operation context is unavailable")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if event.ChatID != op.chatID || event.TurnID != op.turnID || event.Type != "agent.tool.request" {
		return errors.New("signed tool request is not bound to this local operation")
	}
	if !op.turnProofBound() {
		return errors.New("local operation turn proof is unavailable")
	}
	remote, ok := op.server.cfg.Remote.(toolRemote)
	if !ok {
		return errors.New("client tool signature verification unavailable")
	}
	request, err := remote.VerifyToolRequest(ctx, event)
	if err != nil {
		return err
	}
	if request.Kind != "" && request.Kind != "client" {
		return errors.New("signed tool request kind is not client")
	}
	if request.CallID == "" || len(request.CallID) > 64 {
		return errors.New("signed tool request call identity is invalid")
	}
	if op.usedCallIDs[request.CallID] {
		return errors.New("duplicate tool call in local operation")
	}
	op.usedCallIDs[request.CallID] = true
	op.calls++
	if op.calls > localFirstMaxReviewerToolCalls {
		return op.submitError(ctx, request.CallID, "local operation tool budget exceeded")
	}
	output, isError := op.execute(ctx, request)
	return op.submit(ctx, request.CallID, output, isError)
}

func (op *localFirstBoundToolOperation) execute(ctx context.Context, request envai.ToolRequest) (string, bool) {
	fail := func(message string) (string, bool) {
		encoded, _ := json.Marshal(machinetools.Result{Error: message})
		return string(encoded), true
	}
	canonical, ok := op.server.localFirstSandboxToolName(request.ToolName)
	currentPolicy, policyOK := op.currentPolicy(ctx)
	policy := intersectLocalFirstPolicies(op.policy, currentPolicy)
	if !policyOK {
		policy = nil
	}
	if !ok || !teamsRelayAllowsLocalTool(canonical, op.allowRelayWrite) || !localFirstPolicyAllows(policy, canonical) {
		return fail("tool is not approved for this local operation")
	}
	if len(request.Args) > localFirstMaxSignedArgsBytes {
		return fail("tool arguments are too large")
	}
	op.mu.RLock()
	defer op.mu.RUnlock()
	if op.closed || op.workspace == nil {
		return fail("local workspace is unavailable")
	}
	args, err := decodeLocalFirstReviewerArgs(canonical, request.Args)
	if op.allowRelayWrite && (canonical == "write" || canonical == "edit") {
		err = decodeLocalFirstArgs(&args, request.Args)
		if args.Command != "" {
			return fail("process execution is not approved for relay tools")
		}
	}
	if err != nil {
		return fail("invalid tool arguments")
	}
	result := op.workspace.Execute(ctx, canonical, localworkspace.Arguments{Path: args.Path, Content: args.Content, ExpectedSHA256: args.ExpectedSHA256, OldText: args.OldText, NewText: args.NewText, Pattern: args.Pattern, File: args.File, Staged: args.Staged})
	data, err := json.Marshal(result)
	if err != nil {
		return fail("tool result could not be encoded")
	}
	if len(data) > 128<<10 {
		data = []byte(`{"ok":false,"error":"tool output exceeds transport limit"}`)
		return string(data), true
	}
	return string(data), !result.OK
}

func decodeLocalFirstReviewerArgs(canonical string, raw json.RawMessage) (localFirstSandboxArgs, error) {
	var args localFirstSandboxArgs
	switch canonical {
	case "read", "list", "git_status":
		var decoded struct {
			Path string `json:"path"`
		}
		if err := decodeLocalFirstArgs(&decoded, raw); err != nil || strings.TrimSpace(decoded.Path) == "" {
			return args, errors.New("invalid tool arguments")
		}
		args.Path = decoded.Path
	case "grep":
		var decoded struct {
			Path    string `json:"path"`
			Pattern string `json:"pattern"`
		}
		if err := decodeLocalFirstArgs(&decoded, raw); err != nil || strings.TrimSpace(decoded.Path) == "" || strings.TrimSpace(decoded.Pattern) == "" {
			return args, errors.New("invalid tool arguments")
		}
		args.Path = decoded.Path
		args.Pattern = decoded.Pattern
	case "git_diff":
		var decoded struct {
			Path   string `json:"path"`
			Staged bool   `json:"staged,omitempty"`
			File   string `json:"file,omitempty"`
		}
		if err := decodeLocalFirstArgs(&decoded, raw); err != nil || strings.TrimSpace(decoded.Path) == "" {
			return args, errors.New("invalid tool arguments")
		}
		args.Path = decoded.Path
		args.Staged = decoded.Staged
		args.File = decoded.File
	default:
		return args, errors.New("tool is not approved for this local operation")
	}
	return args, nil
}

func localFirstWorkspaceGitDir(workspace, path string) (string, error) {
	pinned, err := localworkspace.Open(workspace, false)
	if err != nil {
		return "", err
	}
	defer pinned.Close()
	return pinned.GitDir(path)
}

func localFirstGitConfigSafe(workspace, path string) error {
	pinned, err := localworkspace.Open(workspace, false)
	if err != nil {
		return err
	}
	defer pinned.Close()
	return pinned.ValidateGitRepository(path)
}

func scanLocalFirstGitConfig(data []byte) error {
	return localworkspace.ScanGitConfig(data)
}

func confineLocalFirstPath(workspace, value string) (string, error) {
	pinned, err := localworkspace.Open(workspace, false)
	if err != nil {
		return "", err
	}
	defer pinned.Close()
	return pinned.Confine(value)
}

func validateLocalFirstRepoFile(value string) error {
	return localworkspace.ValidateRepoFile(value)
}

type localFirstSandboxArgs struct {
	Path           string `json:"path"`
	Content        string `json:"content,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	OldText        string `json:"old_text,omitempty"`
	NewText        string `json:"new_text,omitempty"`
	Command        string `json:"command,omitempty"`
	Pattern        string `json:"pattern,omitempty"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty"`
	File           string `json:"file,omitempty"`
	Staged         bool   `json:"staged,omitempty"`
}

func (s *Server) localFirstSandboxTools(workspace *localworkspace.Workspace, approved []string) []agent.Tool {
	tools := []agent.Tool{}
	if len(approved) == 0 {
		return tools
	}
	allowed := map[string]bool{}
	for _, name := range approved {
		allowed[name] = true
	}
	for _, definition := range machinetools.Definitions() {
		if !allowed[definition.Name] || definition.Name == "bash" {
			continue
		}
		definition := definition
		tools = append(tools, localFirstTool{
			name:        definition.Name,
			description: definition.Description,
			schema:      definition.Parameters,
			workspace:   workspace,
			run: func(ctx context.Context, args json.RawMessage) agent.Result {
				return s.execLocalFirstSandbox(ctx, workspace, definition.Name, args)
			},
		})
	}
	tools = append(tools, s.localFirstBashTool(workspace, approved)...)
	return tools
}

func (s *Server) execLocalFirstSandbox(ctx context.Context, workspace *localworkspace.Workspace, name string, raw json.RawMessage) agent.Result {
	fail := func(message string) agent.Result { return agent.ErrorResult(message) }
	if name == "bash" || !localFirstSafeSandboxTools[name] {
		return fail("tool is not approved for local-first execution")
	}
	if len(raw) > localFirstMaxArgsBytes {
		return fail("arguments are too large")
	}
	var args localFirstSandboxArgs
	if err := decodeLocalFirstArgs(&args, raw); err != nil {
		return fail("invalid arguments")
	}
	if args.Command != "" {
		return fail("process execution is not approved for local-first tools")
	}
	if workspace == nil {
		return fail("local workspace is unavailable")
	}
	result := workspace.Execute(ctx, name, localworkspace.Arguments{Path: args.Path, Content: args.Content, ExpectedSHA256: args.ExpectedSHA256, OldText: args.OldText, NewText: args.NewText, Pattern: args.Pattern, File: args.File, Staged: args.Staged})
	data, err := json.Marshal(result)
	if err != nil {
		return fail("tool result could not be encoded")
	}
	if !result.OK {
		return agent.Result{Content: []agent.ContentBlock{{Type: agent.BlockTypeText, Text: string(data)}}, IsError: true}
	}
	return agent.TextResult(string(data))
}

var _ agent.Tool = localFirstTool{}
