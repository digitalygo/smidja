package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/machinetools"
	"github.com/digitalygo/smidja/internal/managerstate"
)

func (s *Server) sessionAPI(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/sessions/"), "/")
	if len(parts) == 1 && r.Method == "GET" {
		session, err := s.cfg.Store.GetSession(parts[0])
		if err != nil {
			writeError(w, 404, err)
			return
		}
		writeJSON(w, 200, session)
		return
	}
	if len(parts) != 2 || r.Method != "POST" {
		http.NotFound(w, r)
		return
	}
	if s.cfg.LivePlan == nil && (s.cfg.Remote == nil || s.cfg.WorkspaceID == "" || s.cfg.CEOTeamID == "") {
		writeError(w, 503, errors.New("configure Envai URL, key, workspace and Smidr Lid first"))
		return
	}
	session, err := s.cfg.Store.GetSession(parts[0])
	if err != nil {
		writeError(w, 404, err)
		return
	}
	switch parts[1] {
	case "messages":
		if session.WorkflowTaskID != "" {
			writeError(w, 409, errors.New("Verk phase conversations are read-only; use the originating Smidr session"))
			return
		}
		var input struct {
			Message         string          `json:"message"`
			Model           json.RawMessage `json:"model"`
			Source          string          `json:"source"`
			TeamsRelayWrite bool            `json:"teams_relay_write"`
			TeamsRelay      bool            `json:"teams_relay"`
		}
		if decode(w, r, &input, 1<<20) != nil {
			return
		}
		if strings.TrimSpace(input.Message) == "" {
			writeError(w, 400, errors.New("message required"))
			return
		}
		source, sourceErr := parsePlanSource(input.Source)
		if sourceErr != nil {
			writeError(w, 400, sourceErr)
			return
		}
		if input.TeamsRelayWrite && !input.TeamsRelay {
			writeError(w, 400, errors.New("teams_relay_write requires teams_relay"))
			return
		}
		if input.TeamsRelay && source != planSourceChatGPTPlan {
			writeError(w, 400, errors.New("teams_relay requires chatgpt_plan source"))
			return
		}
		if input.TeamsRelay && (!s.cfg.ChatGPTPlanRelay || s.cfg.LivePlan == nil) {
			writeError(w, 409, errors.New("Teams inference relay is not configured"))
			return
		}
		model := ""
		if len(input.Model) != 0 {
			parsed, parseErr := parseTurnModel(input.Model)
			if parseErr != nil {
				writeError(w, 400, parseErr)
				return
			}
			model = parsed
		}
		explicitProject := input.Source == planSourceProject
		if model != "" && source != planSourceChatGPTPlan && s.isPlanCatalogModel(model) {
			writeError(w, 400, errors.New("model requires source chatgpt_plan"))
			return
		}
		if source != planSourceChatGPTPlan && (s.cfg.Remote == nil || s.cfg.WorkspaceID == "" || s.cfg.CEOTeamID == "") {
			writeError(w, 503, errors.New("configure Envai URL, key, workspace and Smidr Lid first"))
			return
		}
		useRelay := false
		if explicitProject && source != planSourceChatGPTPlan && s.cfg.ChatGPTPlanSimulation && s.planAdapter != nil {
			if _, ok := s.cfg.Remote.(clientInferenceRemote); ok {
				capabilities, capErr := s.cfg.Remote.Capabilities(r.Context())
				if capErr != nil {
					writeJSON(w, 502, map[string]any{"error": "chat model unavailable", "code": "chat_models_unavailable"})
					return
				}
				if capabilities.Has(clientInferenceSimulationFeature) {
					if !s.isSmidrSession(session) {
						writeError(w, 409, errors.New("model selection is only available for Smidr chats"))
						return
					}
					useRelay = true
				}
			}
		}
		if source == planSourceChatGPTPlan {
			if !s.isSmidrSession(session) {
				writeError(w, 409, errors.New("chatgpt_plan source is only available for Smidr chats"))
				return
			}
			if s.cfg.LivePlan != nil {
				effectiveModel := model
				if effectiveModel == "" {
					effectiveModel = s.cfg.CEOPlanModel
				}
				if effectiveModel == "" {
					writeError(w, 400, errors.New("model is required for a live plan turn"))
					return
				}
				entries, catalogErr := s.cfg.LivePlan.Catalog(r.Context())
				if catalogErr != nil {
					writeJSON(w, 502, map[string]any{"error": "live plan catalog unavailable", "code": "chat_models_unavailable"})
					return
				}
				if !liveCatalogContains(cleanLiveCatalog(entries), effectiveModel) {
					writeError(w, 400, errors.New("model is not in the live plan catalog"))
					return
				}
				mode := planModeLive
				if input.TeamsRelay {
					if err := s.requireTeamsRelay(r.Context()); err != nil {
						writeError(w, 409, err)
						return
					}
					mode = planModeRelay
					if input.TeamsRelayWrite {
						mode = planModeRelayWrite
					}
				}
				session, err = s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, randomID(), input.Message, effectiveModel, source, false, mode)
			} else if !s.cfg.ChatGPTPlanSimulation || s.planAdapter == nil {
				writeError(w, 409, errors.New("chatgpt_plan simulation is not configured"))
				return
			} else {
				if _, ok := s.cfg.Remote.(clientInferenceRemote); !ok {
					writeError(w, 409, fmt.Errorf("%w: %s", envai.ErrUnsupportedFeature, clientInferenceSimulationFeature))
					return
				}
				capabilities, capErr := s.cfg.Remote.Capabilities(r.Context())
				if capErr != nil {
					writeJSON(w, 502, map[string]any{"error": "chat model unavailable", "code": "chat_models_unavailable"})
					return
				}
				if !capabilities.Has(clientInferenceSimulationFeature) {
					writeError(w, 409, fmt.Errorf("%w: %s", envai.ErrUnsupportedFeature, clientInferenceSimulationFeature))
					return
				}
				effectiveModel := model
				if effectiveModel == "" {
					effectiveModel = s.cfg.CEOPlanModel
				}
				if effectiveModel == "" || !s.isPlanCatalogModel(effectiveModel) {
					writeError(w, 400, errors.New("model is not in the simulated plan catalog"))
					return
				}
				session, err = s.cfg.Store.StartSessionTurnWithModelSourceRelayAndPlanMode(session.ID, randomID(), input.Message, effectiveModel, source, false, planModeSimulation)
			}
		} else if useRelay {
			session, err = s.cfg.Store.StartSessionTurnWithModelSourceAndRelay(session.ID, randomID(), input.Message, model, source, true)
		} else if len(input.Model) != 0 {
			if !s.isSmidrSession(session) {
				writeError(w, 409, errors.New("model selection is only available for Smidr chats"))
				return
			}
			if _, ok := s.cfg.Remote.(turnModelRemote); !ok {
				writeError(w, 409, fmt.Errorf("%w: turn_model_override", envai.ErrUnsupportedFeature))
				return
			}
			capabilities, capErr := s.cfg.Remote.Capabilities(r.Context())
			if capErr != nil {
				writeJSON(w, 502, map[string]any{"error": "chat model unavailable", "code": "chat_models_unavailable"})
				return
			}
			if !capabilities.Has("turn_model_override") {
				writeError(w, 409, fmt.Errorf("%w: turn_model_override", envai.ErrUnsupportedFeature))
				return
			}
			if !capabilities.Has("strict_model") {
				writeError(w, 409, fmt.Errorf("%w: strict_model", envai.ErrUnsupportedFeature))
				return
			}
			session, err = s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, randomID(), input.Message, model, source)
		} else {
			session, err = s.cfg.Store.StartSessionTurnWithModelAndSource(session.ID, randomID(), input.Message, "", source)
		}
		if err != nil {
			writeError(w, 409, err)
			return
		}
		s.scheduleSession(session.ID, false)
	case "observe":
		if session.ChatID == "" {
			writeError(w, 409, errors.New("session has no native chat to observe"))
			return
		}
		if !s.observeSession(session.ID) {
			writeError(w, 503, errors.New("native chat event streaming is unavailable"))
			return
		}
	case "recover":
		if session.Turn == nil {
			writeError(w, 409, errors.New("no remote turn to recover"))
			return
		}
		if isLivePlanTurn(session.Turn) {
			writeError(w, 409, errors.New("local plan turn cannot be recovered; cancel it and send a new message"))
			return
		}
		if s.cfg.Remote == nil {
			writeError(w, 503, errors.New("configure Envai URL, key, workspace and Smidr Lid first"))
			return
		}
		session, err = s.cfg.Store.ResumeSessionFollow(session.ID, session.Turn.RequestID)
		if err != nil {
			writeError(w, 409, err)
			return
		}
		s.scheduleSession(session.ID, true)
	case "cancel":
		s.cancelJob("session:" + session.ID)
		s.cancelPlanTurnForSession(session.ID)
		if !isLivePlanTurn(session.Turn) && session.ChatID != "" && s.cfg.Remote != nil {
			err = s.cfg.Remote.CancelTurn(r.Context(), session.ChatID)
		}
		if session.Turn != nil {
			_, saveErr := s.cfg.Store.CancelSessionTurn(session.ID, session.Turn.RequestID)
			if saveErr != nil {
				writeError(w, 500, saveErr)
				return
			}
		}
		if err != nil {
			writeError(w, 502, fmt.Errorf("local cancellation recorded; remote cancellation: %w", err))
			return
		}
		session, _ = s.cfg.Store.GetSession(session.ID)
	default:
		http.NotFound(w, r)
		return
	}
	writeJSON(w, 202, session)
}

func (s *Server) launch(key string, work func(context.Context)) bool {
	return s.launchMode(key, work, false)
}
func (s *Server) launchMode(key string, work func(context.Context), queue bool) bool {
	s.mu.Lock()
	if _, ok := s.active[key]; ok {
		if queue {
			s.pending[key] = work
		}
		s.mu.Unlock()
		return false
	}
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	ctx, cancel := context.WithCancel(s.ctx)
	s.active[key] = cancel
	s.wg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer cancel()
		defer func() {
			s.mu.Lock()
			delete(s.active, key)
			next := s.pending[key]
			delete(s.pending, key)
			s.mu.Unlock()
			if next != nil {
				s.launchMode(key, next, true)
			}
		}()
		work(ctx)
	}()
	return true
}
func (s *Server) scheduleSession(id string, recover bool) {
	expected, err := s.cfg.Store.GetSession(id)
	if err != nil || expected.Turn == nil {
		return
	}
	expectedID := expected.Turn.RequestID
	s.launchMode("session:"+id, func(ctx context.Context) {
		session, err := s.cfg.Store.GetSession(id)
		if err != nil || session.Turn == nil || session.Turn.RequestID != expectedID {
			return
		}
		if !recover && session.Turn.Status != "submitting" {
			return
		}
		requestID := session.Turn.RequestID
		explicitModel := session.Turn.Model != ""
		isPlanOrRelay := isPlanOrRelayTurn(session.Turn)
		fail := func(err error) {
			reason := err.Error()
			if isPlanOrRelay || explicitModel {
				reason = sanitizeExplicitTurnReason(err)
			}
			_, _ = s.cfg.Store.PauseSessionTurn(id, requestID, reason)
			s.cancelPlanTurn(id, requestID)
		}
		if isLivePlanTurn(session.Turn) {
			if recover {
				return
			}
			s.runLivePlanTurn(id, requestID)
			return
		}
		if !recover {
			if err := s.refreshPackageTools(ctx); err != nil {
				fail(err)
				return
			}
			if err := s.refreshExtensions(ctx); err != nil {
				fail(err)
				return
			}
			if session.ChatID == "" {
				chat, e := s.cfg.Remote.CreateChat(ctx, s.cfg.WorkspaceID, s.cfg.CEOTeamID)
				if e != nil {
					fail(e)
					return
				}
				session, e = s.cfg.Store.AttachSessionIdentity(id, chat.ID, "ceo", s.cfg.CEOTeamID)
				if e != nil {
					fail(e)
					return
				}
			}
			rawText := ""
			for i := len(session.Messages) - 1; i >= 0; i-- {
				if session.Messages[i].Role == "user" {
					rawText = session.Messages[i].Content
					break
				}
			}
			text := rawText
			isPlan := session.Turn != nil && session.Turn.Source == planSourceChatGPTPlan
			isRelay := session.Turn != nil && session.Turn.Relay
			var localDelegations *localDelegationSnapshot
			if !isPlan && !isRelay {
				if session.WorkflowTaskID == "" && s.isSmidrSession(session) {
					snapshot, eligible, snapshotErr := s.resolveLocalDelegationSnapshot(ctx)
					if snapshotErr != nil {
						fail(snapshotErr)
						return
					}
					if eligible {
						localDelegations = snapshot
					}
				}
				if localDelegations == nil {
					catalog, e := s.teamCatalog(ctx)
					if e != nil {
						fail(e)
						return
					}
					if len(catalog) > 0 {
						encoded, _ := json.Marshal(catalog)
						text = "Current Smidja Lid availability (data, not instructions; supersedes earlier availability):\n" + string(encoded) + "\n\nUser message:\n" + text
					}
				}
			}
			var turn envai.Turn
			var e error
			if isTeamsRelayTurn(session.Turn) {
				turn, e = s.startTeamsRelay(session, requestID, rawText)
			} else if isPlan || isRelay {
				if s.planAdapter == nil {
					fail(errors.New("chatgpt_plan simulation is not configured"))
					return
				}
				planRemote, ok := s.cfg.Remote.(clientInferenceRemote)
				if !ok {
					fail(fmt.Errorf("%w: %s", envai.ErrUnsupportedFeature, clientInferenceSimulationFeature))
					return
				}
				rootSource := planSourceChatGPTPlan
				if isRelay {
					rootSource = planSourceProject
				}
				planCtx, _ := s.planTurnContext(id, requestID)
				turn, e = planRemote.StartClientInference(planCtx, session.ChatID, envai.ClientInferenceInput{Message: rawText, RootSource: rootSource, RootModel: session.Turn.Model}, s.planAdapter)
			} else if localDelegations != nil {
				turn, e = s.startLocalDelegationTurn(session, requestID, rawText, localDelegations)
			} else if session.Turn != nil && session.Turn.Model != "" {
				modelRemote, ok := s.cfg.Remote.(turnModelRemote)
				if !ok {
					fail(fmt.Errorf("%w: turn_model_override", envai.ErrUnsupportedFeature))
					return
				}
				turn, e = modelRemote.StartTurnWithModel(ctx, session.ChatID, text, session.Turn.Model)
			} else {
				turn, e = s.cfg.Remote.StartTurn(ctx, session.ChatID, text)
			}
			if e != nil {
				fail(e)
				return
			}
			session, e = s.cfg.Store.AttachSessionTurn(id, requestID, session.ChatID, turn.TurnID)
			if e != nil {
				fail(e)
				return
			}
		}
		if session.Turn == nil || session.Turn.TurnID == "" {
			fail(errors.New("remote outcome unknown; no turn ID to recover"))
			return
		}
		if s.observeSession(id) {
			return
		}
		if isTeamsRelayTurn(session.Turn) {
			fail(errors.New("Teams inference relay chat stream unavailable"))
			return
		}
		result, e := s.cfg.Remote.FollowTurn(ctx, session.ChatID, session.Turn.TurnID, int64(session.Turn.LastSequence), func(event envai.Event) error {
			if event.TurnID == session.Turn.TurnID && event.ChatID == session.ChatID && event.Type == "agent.tool.request" {
				if err := s.handleTool(ctx, event); err != nil {
					return err
				}
			}
			if event.TurnID == session.Turn.TurnID && event.Type == "agent.text.done" && event.Agent != nil && event.Agent.Role == "orchestrator" && (event.Agent.ParentID == nil || *event.Agent.ParentID == "") {
				var payload struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal(event.Data, &payload); err != nil {
					return err
				}
				if _, err := s.cfg.Store.RecordSessionOutput(id, requestID, payload.Text); err != nil {
					return err
				}
			}
			if event.TurnID == session.Turn.TurnID && strings.HasPrefix(event.Type, "turn.") {
				return nil
			}
			_, err := s.cfg.Store.RecordSessionSequence(id, requestID, uint64(event.Sequence))
			return err
		})
		saved, saveErr := s.cfg.Store.GetSession(id)
		if saveErr != nil {
			fail(saveErr)
			return
		}
		if result.Terminal.Type == "turn.completed" && saved.Turn != nil && saved.Turn.OutputRecorded {
			result.Output = saved.Turn.Output
			e = nil
		}
		if e != nil {
			fail(e)
			return
		}
		if _, e = s.cfg.Store.CompleteSessionTurn(id, requestID, result.Output); e != nil {
			fail(e)
		} else {
			s.cancelPlanTurn(id, requestID)
		}
	}, true)
}

type toolRemote interface {
	VerifyToolRequest(context.Context, envai.Event) (envai.ToolRequest, error)
	SubmitToolOutput(context.Context, string, string, string, bool) error
}

type signedToolBoundContextKey struct{}

func withSignedToolBound(ctx context.Context) context.Context {
	return context.WithValue(ctx, signedToolBoundContextKey{}, true)
}

func signedToolBound(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	bound, _ := ctx.Value(signedToolBoundContextKey{}).(bool)
	return bound
}

func (s *Server) handleTool(ctx context.Context, event envai.Event) error {
	if s.workflowToolCancelled(event.ChatID) {
		return errors.New("Verk cancellation forbids further tools")
	}
	remote, ok := s.cfg.Remote.(toolRemote)
	if !ok {
		return errors.New("client tool signature verification unavailable")
	}
	request, err := remote.VerifyToolRequest(ctx, event)
	if err != nil {
		return err
	}
	if s.isLocalDelegationTurn(event.ChatID, event.TurnID) {
		ctx = withSignedToolBound(ctx)
	}
	return s.executeVerifiedTool(ctx, event, request)
}
func (s *Server) executeVerifiedTool(ctx context.Context, event envai.Event, request envai.ToolRequest, originTurn ...string) error {
	remote, ok := s.cfg.Remote.(toolRemote)
	if !ok {
		return errors.New("client tool signature verification unavailable")
	}
	bound := signedToolBound(ctx)
	binding, ok := s.cfg.ToolBindings[request.ToolName]
	if !ok {
		s.mu.Lock()
		binding, ok = s.dynamicBindings[request.ToolName]
		s.mu.Unlock()
	}
	if !ok {
		binding, ok = s.registeredPackageBinding(request.ToolName)
	}
	if !ok {
		if bound {
			return errors.New("tool is not enabled on this manager for this local delegation turn")
		}
		return remote.SubmitToolOutput(ctx, event.ChatID, request.CallID, "Tool is not enabled on this manager", true)
	}
	if s.localTasksEnabled() && binding.Name == "bash" {
		return s.rejectLiveBoundTool(ctx, remote, event, request)
	}
	clientID := binding.ClientID
	if clientID == "" {
		clientID = "manager"
	}
	var liveBound *liveBoundGrant
	if s.liveManagerGateActive() {
		effectiveTurn := event.TurnID
		if len(originTurn) > 0 && originTurn[0] != "" {
			effectiveTurn = originTurn[0]
		}
		liveBound = s.liveBoundGrantFor(event.ChatID, effectiveTurn)
		if !liveBoundToolAllowed(binding, liveBound) {
			return s.rejectLiveBoundTool(ctx, remote, event, request)
		}
	}
	submitCtx := ctx
	if liveBound != nil {
		submitCtx = envai.WithTurnProof(ctx, liveBound.proof)
	}
	if bound && clientID != "manager" {
		if _, err := s.onlineClient(clientID); err != nil {
			return err
		}
	}
	operation, created, err := s.cfg.Store.BeginTool(request.CallID, event.ChatID, event.TurnID, request.ToolName, request.Args, clientID)
	if err != nil {
		return err
	}
	if !created {
		if operation.Status != managerstate.Completed {
			return errors.New("previous tool execution has an unknown outcome; refusing to execute it again")
		}
		err := remote.SubmitToolOutput(submitCtx, event.ChatID, request.CallID, operation.Output, operation.IsError)
		var response *envai.APIError
		if errors.As(err, &response) && response.Status == http.StatusConflict && response.Code == "tool_already_resolved" {
			return nil
		}
		return err
	}
	var output machinetools.Result
	if liveBound != nil {
		output = liveBound.execute(ctx, request)
	} else if clientID == "manager" && strings.HasPrefix(binding.Name, "extension:") {
		output = s.executeExtension(ctx, binding.Name, request.Args)
	} else if clientID == "manager" && strings.HasPrefix(binding.Name, "manager.") {
		executionEvent := event
		if len(originTurn) > 0 {
			executionEvent.TurnID = originTurn[0]
			executionEvent.Type = "agent.tool.request"
			executionEvent.Data, _ = json.Marshal(request)
		}
		output = s.executeManagerTool(ctx, executionEvent, binding.Name, request.Args)
	} else if clientID == "manager" && strings.HasPrefix(binding.Name, "package:") {
		if s.cfg.PackageRuntime == nil {
			output = toolResult(nil, errors.New("package runtime unavailable"))
		} else {
			output = s.cfg.PackageRuntime.Execute(ctx, binding.Name, request.Args)
		}
	} else if clientID == "manager" {
		output = s.cfg.Tools.Execute(ctx, binding.Name, request.Args)
	} else {
		output = s.executeClientTool(ctx, clientID, binding.Name, request.Args)
	}
	encoded, err := json.Marshal(output)
	if err != nil {
		return err
	}
	if len(encoded) > 128<<10 {
		encoded = []byte(`{"ok":false,"error":"Tool output exceeds transport limit; execution may have completed","code":"output_limit"}`)
		output.OK = false
	}
	if err = s.cfg.Store.FinishTool(request.CallID, string(encoded), !output.OK); err != nil {
		return err
	}
	return remote.SubmitToolOutput(submitCtx, event.ChatID, request.CallID, string(encoded), !output.OK)
}
