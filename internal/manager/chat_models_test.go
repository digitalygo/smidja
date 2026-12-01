package manager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/digitalygo/smidja/internal/envai"
	"github.com/digitalygo/smidja/internal/managerstate"
	"github.com/digitalygo/smidja/internal/planinference"
)

type chatModelUpstream struct {
	mu                sync.Mutex
	features          []string
	modelsStatus      int
	modelsBody        string
	messageStatus     int
	messageBody       string
	rawMessages       []string
	rawPaths          []string
	authHeaders       []string
	contractHeaders   []string
	extensionHeaders  []string
	creates           int
	admissions        int
	lastTurnID        string
	capabilitiesError bool
}

func (u *chatModelUpstream) handler(w http.ResponseWriter, r *http.Request) {
	u.mu.Lock()
	u.rawPaths = append(u.rawPaths, r.Method+" "+r.URL.Path)
	u.authHeaders = append(u.authHeaders, r.Header.Get("Authorization"))
	u.contractHeaders = append(u.contractHeaders, r.Header.Get("X-Envai-Contract-Version"))
	u.extensionHeaders = append(u.extensionHeaders, r.Header.Get("X-Envai-Extensions"))
	features := append([]string(nil), u.features...)
	modelsStatus := u.modelsStatus
	modelsBody := u.modelsBody
	messageStatus := u.messageStatus
	messageBody := u.messageBody
	capabilitiesError := u.capabilitiesError
	isATP := strings.Contains(r.URL.Path, "/atp/")
	u.mu.Unlock()
	if isATP {
		w.Header().Set("X-Envai-Contract-Version", "3")
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/atp/v3/capabilities":
		if capabilitiesError {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"error":{"code":"capabilities_down","message":"down"}}`)
			return
		}
		json.NewEncoder(w).Encode(envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: features})
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/models":
		if modelsStatus != 0 {
			w.WriteHeader(modelsStatus)
		}
		fmt.Fprint(w, modelsBody)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/teams":
		fmt.Fprint(w, `{"data":[]}`)
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/workspaces/workspace/chats":
		u.mu.Lock()
		u.creates++
		u.mu.Unlock()
		fmt.Fprint(w, `{"data":{"id":"chat","team_id":"ceo","workspace_id":"workspace"}}`)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && strings.HasSuffix(r.URL.Path, "/messages-with-model"):
		data, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.rawMessages = append(u.rawMessages, string(data))
		u.admissions++
		u.lastTurnID = fmt.Sprintf("turn-%d", u.admissions)
		turnID := u.lastTurnID
		u.mu.Unlock()
		if messageStatus != 0 {
			w.WriteHeader(messageStatus)
			fmt.Fprint(w, messageBody)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"status":"accepted","turn_id":"%s"}`, turnID)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && strings.HasSuffix(r.URL.Path, "/messages"):
		data, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.rawMessages = append(u.rawMessages, string(data))
		u.admissions++
		u.lastTurnID = fmt.Sprintf("turn-%d", u.admissions)
		turnID := u.lastTurnID
		u.mu.Unlock()
		if messageStatus != 0 {
			w.WriteHeader(messageStatus)
			fmt.Fprint(w, messageBody)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		fmt.Fprintf(w, `{"status":"accepted","turn_id":"%s"}`, turnID)
	case strings.HasPrefix(r.URL.Path, "/api/v1/atp/v3/chats/") && strings.HasSuffix(r.URL.Path, "/events"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/atp/v3/chats/"), "/")
		chatID := parts[0]
		u.mu.Lock()
		turnID := u.lastTurnID
		u.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		events := []string{
			fmt.Sprintf(`{"v":3,"id":"e1","seq":1,"ts":"2026-01-01T00:00:00Z","chat_id":"%s","turn_id":"%s","agent":{"instance_id":"root","role":"orchestrator"},"type":"agent.text.done","data":{"text":"done"}}`, chatID, turnID),
			fmt.Sprintf(`{"v":3,"id":"e2","seq":2,"ts":"2026-01-01T00:00:00Z","chat_id":"%s","turn_id":"%s","type":"turn.completed","data":{}}`, chatID, turnID),
		}
		for _, event := range events {
			fmt.Fprintf(w, "data: %s\n\n", event)
			if flusher, ok := w.(http.Flusher); ok {
				flusher.Flush()
			}
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"not_found","message":"missing"}}`)
	}
}

func (u *chatModelUpstream) snapshot() (admissions int, raw []string, paths []string, creates int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.admissions, append([]string(nil), u.rawMessages...), append([]string(nil), u.rawPaths...), u.creates
}

type turnModelHTTPRemote struct {
	client *envai.Client
}

func (r *turnModelHTTPRemote) Capabilities(ctx context.Context) (envai.Capabilities, error) {
	return r.client.Capabilities(ctx)
}
func (r *turnModelHTTPRemote) ListTeams(ctx context.Context) ([]envai.Team, error) {
	return r.client.ListTeams(ctx)
}
func (r *turnModelHTTPRemote) CreateChat(ctx context.Context, workspace, team string) (envai.Chat, error) {
	return r.client.CreateChat(ctx, workspace, team)
}
func (r *turnModelHTTPRemote) StartTurn(ctx context.Context, chatID, message string) (envai.Turn, error) {
	return r.client.StartTurn(ctx, chatID, message)
}
func (r *turnModelHTTPRemote) StartTurnWithModel(ctx context.Context, chatID, message, model string) (envai.Turn, error) {
	return r.client.StartTurnWithModel(ctx, chatID, message, model)
}
func (r *turnModelHTTPRemote) FollowTurn(ctx context.Context, chatID, turnID string, after int64, handler envai.EventHandler) (envai.TurnResult, error) {
	return r.client.FollowTurn(ctx, chatID, turnID, after, handler)
}
func (r *turnModelHTTPRemote) CancelTurn(ctx context.Context, chatID string) error {
	return r.client.CancelTurn(ctx, chatID)
}
func (r *turnModelHTTPRemote) ListModels(ctx context.Context) ([]envai.ChatModel, error) {
	return r.client.ListModels(ctx)
}
func (r *turnModelHTTPRemote) StartClientInference(ctx context.Context, chatID string, input envai.ClientInferenceInput, adapter *planinference.Adapter) (envai.Turn, error) {
	return r.client.StartClientInference(ctx, chatID, input, adapter)
}

func chatModelServer(t *testing.T, upstream *chatModelUpstream) *Server {
	t.Helper()
	httpServer := httptest.NewServer(http.HandlerFunc(upstream.handler))
	t.Cleanup(httpServer.Close)
	client, err := envai.New(envai.Config{BaseURL: httpServer.URL, APIKey: "test-key"})
	if err != nil {
		t.Fatal(err)
	}
	remote := &turnModelHTTPRemote{client: client}
	return testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
}

func TestChatModelsEndpoint(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, modelsBody: `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true},{"id":"vendor/beta","display_name":"Beta","type":"embedding","selectable":true},{"id":"vendor/gamma","display_name":"Gamma","type":"llm","selectable":false}]}`}
	s := chatModelServer(t, upstream)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body)
	}
	var body struct {
		Models []envai.ChatModel `json:"models"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Models) != 1 || body.Models[0].ID != "vendor/alpha" || body.Models[0].DisplayName != "Alpha" {
		t.Fatal(body, err)
	}
	if w := request(s, "GET", "/api/chat-models", "", nil); w.Code != 401 {
		t.Fatal(w.Code, w.Body)
	}
	admissions, _, paths, _ := upstream.snapshot()
	if admissions != 0 {
		t.Fatal(admissions, paths)
	}
	for _, path := range paths {
		if path == "POST /api/v1/teams" || path == "POST /api/v1/agents" {
			t.Fatal(paths)
		}
	}
}

func TestChatModelsUnsupportedAndFailure(t *testing.T) {
	s := testServer(t, nil)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) {
		t.Fatal(w.Code, w.Body)
	}
	remote := &chatRemote{}
	s2 := testServer(t, func(c *Config) { c.Remote = remote })
	w = request(s2, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) {
		t.Fatal(w.Code, w.Body)
	}
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, modelsStatus: http.StatusNotFound, modelsBody: `{"error":{"code":"not_found","message":"missing"}}`}
	s3 := chatModelServer(t, upstream)
	w = request(s3, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) {
		t.Fatal(w.Code, w.Body)
	}
	failing := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, modelsStatus: http.StatusInternalServerError, modelsBody: `{"error":{"code":"catalog_down","message":"test-key leaked catalog_down"}}`}
	s4 := chatModelServer(t, failing)
	w = request(s4, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 502 {
		t.Fatal(w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), "test-key") || strings.Contains(w.Body.String(), "leaked") {
		t.Fatal(w.Body)
	}
	var typed struct {
		Error string `json:"error"`
		Code  string `json:"code"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &typed); err != nil || typed.Code != "chat_models_unavailable" || typed.Error == "" {
		t.Fatal(typed, err)
	}
}

func TestChatMessageModelOverrideAdmission(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"Build it","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	var posted managerstate.Session
	if err := json.Unmarshal(w.Body.Bytes(), &posted); err != nil || posted.Turn == nil || posted.Turn.Model != "vendor/model" {
		t.Fatal(posted, err)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Model != "vendor/model" {
		t.Fatal(saved.Turn)
	}
	admissions, raw, paths, creates := upstream.snapshot()
	if admissions != 1 || creates != 1 {
		t.Fatal(admissions, creates, paths)
	}
	if len(raw) != 1 || !strings.Contains(raw[0], `"model":"vendor/model"`) || !strings.Contains(raw[0], `"strict_model":true`) {
		t.Fatal(raw)
	}
	for _, path := range paths {
		if path == "POST /api/v1/teams" || path == "POST /api/v1/agents" || strings.HasPrefix(path, "PUT /api/v1/agents/") {
			t.Fatal(paths)
		}
	}
	upstream.mu.Lock()
	auths := append([]string(nil), upstream.authHeaders...)
	contracts := append([]string(nil), upstream.contractHeaders...)
	extensions := append([]string(nil), upstream.extensionHeaders...)
	upstream.mu.Unlock()
	for _, auth := range auths {
		if auth != "Bearer test-key" {
			t.Fatal(auths)
		}
	}
	foundATP := false
	for i, path := range paths {
		if strings.Contains(path, "/atp/") {
			foundATP = true
			if contracts[i] != "3" || extensions[i] != "native-tasks-v1" {
				t.Fatal(contracts, extensions, paths)
			}
		}
	}
	if !foundATP {
		t.Fatal(paths)
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"Next"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, session.ID)
	if saved.Turn.Model != "" || saved.Turn.Status != managerstate.Completed {
		t.Fatal(saved.Turn)
	}
	admissions, raw, _, _ = upstream.snapshot()
	if admissions != 2 || strings.Contains(raw[1], `"model"`) {
		t.Fatal(admissions, raw)
	}
	if raw[1] != expectedOrdinaryPayload(raw[1]) {
		t.Fatal(raw[1])
	}
}

func expectedOrdinaryPayload(raw string) string {
	var body map[string]any
	_ = json.Unmarshal([]byte(raw), &body)
	if len(body) != 2 || body["strict_model"] != true {
		return "unexpected"
	}
	return raw
}

func TestChatMessageModelEstablishedSmidr(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(session.ID, "chat", "ceo", "ceo"); err != nil {
		t.Fatal(err)
	}
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || saved.Turn.Model != "vendor/model" {
		t.Fatal(saved.Turn)
	}
	_, _, _, creates := upstream.snapshot()
	if creates != 0 {
		t.Fatal(creates)
	}
}

func TestChatMessageModelInvalidAndDelegated(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	bodies := []string{
		`{"message":"hi","model":null}`,
		`{"message":"hi","model":""}`,
		`{"message":"hi","model":" "}`,
		`{"message":"hi","model":" vendor/model"}`,
		`{"message":"hi","model":"vendor/model "}`,
		`{"message":"hi","model":"vendor/ model"}`,
		`{"message":"hi","model":123}`,
		`{"message":"hi","model":true}`,
		`{"message":"hi","model":"vendor/\u0001model"}`,
		`{"message":"hi","model":"` + strings.Repeat("x", 513) + `"}`,
	}
	for _, body := range bodies {
		w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", body, ownerHeaders())
		if w.Code != 400 {
			t.Fatal(body, w.Code, w.Body)
		}
		saved, err := s.cfg.Store.GetSession(session.ID)
		if err != nil || saved.Turn != nil || len(saved.Messages) != 0 {
			t.Fatal(saved, err)
		}
	}
	admissions, _, _, _ := upstream.snapshot()
	if admissions != 0 {
		t.Fatal(admissions)
	}
	delegated := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(delegated.ID, "delegated-chat", "reviewers", "team-x"); err != nil {
		t.Fatal(err)
	}
	w := request(s, "POST", "/api/sessions/"+delegated.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ := s.cfg.Store.GetSession(delegated.ID)
	if saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved)
	}
	mismatch := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionIdentity(mismatch.ID, "mismatch-chat", "ceo", "other-team"); err != nil {
		t.Fatal(err)
	}
	w = request(s, "POST", "/api/sessions/"+mismatch.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	admissions, _, _, _ = upstream.snapshot()
	if admissions != 0 {
		t.Fatal(admissions)
	}
	ordinary := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+ordinary.ID+"/messages", `{"message":"ordinary"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if getChat(t, s, ordinary.ID).Turn.Status != managerstate.Completed {
		t.Fatal(getChat(t, s, ordinary.ID).Turn)
	}
}

func TestChatMessageModelMissingCapability(t *testing.T) {
	for _, tc := range []struct {
		features []string
		want     string
	}{{[]string{"strict_model"}, "turn_model_override"}, {[]string{}, "turn_model_override"}, {[]string{"turn_model_override"}, "strict_model"}} {
		upstream := &chatModelUpstream{features: tc.features}
		s := chatModelServer(t, upstream)
		session := newChatSession(t, s)
		w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
		if w.Code != 409 {
			t.Fatal(tc.features, w.Code, w.Body)
		}
		if !strings.Contains(w.Body.String(), tc.want) {
			t.Fatal(w.Body)
		}
		saved, _ := s.cfg.Store.GetSession(session.ID)
		if saved.Turn != nil || len(saved.Messages) != 0 {
			t.Fatal(saved)
		}
		admissions, _, _, _ := upstream.snapshot()
		if admissions != 0 {
			t.Fatal(admissions)
		}
	}
	noOverride := &noOverrideCatalogRemote{features: []string{"strict_model", "turn_model_override"}}
	sNoOverride := testServer(t, func(c *Config) { c.Remote = noOverride; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	sessionNoOverride := newChatSession(t, sNoOverride)
	w := request(sNoOverride, "POST", "/api/sessions/"+sessionNoOverride.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 409 || !strings.Contains(w.Body.String(), "turn_model_override") {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ := sNoOverride.cfg.Store.GetSession(sessionNoOverride.ID)
	if saved.Turn != nil || len(saved.Messages) != 0 {
		t.Fatal(saved)
	}
	upstream := &chatModelUpstream{capabilitiesError: true}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	w = request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 502 {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ = s.cfg.Store.GetSession(session.ID)
	if saved.Turn != nil {
		t.Fatal(saved)
	}
}

func TestChatMessageModelIncompatibleNeverRetries(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, messageStatus: http.StatusUnprocessableEntity, messageBody: `{"error":{"type":"validation_error","code":"model_incompatible","message":"model incompatible"}}`}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "model_incompatible" || saved.Turn.Model != "vendor/model" {
		t.Fatal(saved.Turn)
	}
	admissions, raw, _, _ := upstream.snapshot()
	if admissions != 1 || len(raw) != 1 || !strings.Contains(raw[0], `"model":"vendor/model"`) {
		t.Fatal(admissions, raw)
	}
}

func TestChatMessageModelRejectedByTeamsPersistsTypedReason(t *testing.T) {
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, messageStatus: http.StatusUnprocessableEntity, messageBody: `{"error":{"type":"validation_error","code":"unknown_model","message":"model is unknown https://attacker.example/leak SENTINEL-SECRET"}}`}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/rejected"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "unknown_model" || saved.Turn.Model != "vendor/rejected" {
		t.Fatal(saved.Turn)
	}
	if strings.Contains(saved.Turn.Reason, "SENTINEL") || strings.Contains(saved.Turn.Reason, "attacker.example") {
		t.Fatal(saved.Turn.Reason)
	}
	admissions, raw, _, _ := upstream.snapshot()
	if admissions != 1 || len(raw) != 1 || !strings.Contains(raw[0], `"model":"vendor/rejected"`) {
		t.Fatal(admissions, raw)
	}
}

func TestChatMessageModelCapabilityTransportSanitized(t *testing.T) {
	remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, capabilitiesErr: errors.New("capability SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN")}
	s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 502 || strings.Contains(w.Body.String(), "SENTINEL") || strings.Contains(w.Body.String(), "attacker.example") {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ := s.cfg.Store.GetSession(session.ID)
	if saved.Turn != nil || len(saved.Messages) != 0 || remote.modelStarts != 0 {
		t.Fatal(saved, remote)
	}
}

func TestChatMessageModelExplicitSanitizesPersistedReason(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, tc := range []struct {
		name   string
		err    error
		want   string
		forbid []string
	}{{"knownCode", &envai.APIError{Status: 422, Code: "model_catalog_unavailable", Message: sentinel}, "model_catalog_unavailable", []string{"SENTINEL", "attacker.example"}}, {"knownStrictCode", &envai.APIError{Status: 422, Code: "strict_model_unavailable", Message: sentinel}, "strict_model_unavailable", []string{"SENTINEL", "attacker.example"}}, {"formerHypotheticalCode", &envai.APIError{Status: 422, Code: "turn_model_override_unavailable", Message: sentinel}, "remote turn admission failed", []string{"SENTINEL", "attacker.example"}}, {"unknownCode", &envai.APIError{Status: 500, Code: "SENTINEL-CODE", Message: sentinel}, "remote turn admission failed", []string{"SENTINEL", "attacker.example"}}, {"genericSentinel", errors.New(sentinel), "remote turn admission failed", []string{"SENTINEL", "attacker.example"}}} {
		t.Run(tc.name, func(t *testing.T) {
			remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, modelStartErr: tc.err}
			s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
			session := newChatSession(t, s)
			w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
			if w.Code != 202 {
				t.Fatal(w.Code, w.Body)
			}
			s.wg.Wait()
			saved := getChat(t, s, session.ID)
			if saved.Turn.Status != managerstate.Paused || !strings.Contains(saved.Turn.Reason, tc.want) {
				t.Fatal(saved.Turn)
			}
			for _, part := range tc.forbid {
				if strings.Contains(saved.Turn.Reason, part) {
					t.Fatal(saved.Turn.Reason)
				}
			}
			if saved.Turn.Model != "vendor/model" || remote.modelStarts != 1 {
				t.Fatal(saved.Turn, remote)
			}
		})
	}
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, messageStatus: http.StatusUnprocessableEntity, messageBody: `{"error":{"type":"validation_error","code":"invalid_model","message":"https://attacker.example/leak SENTINEL-SECRET"}}`}
	s := chatModelServer(t, upstream)
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || saved.Turn.Reason != "invalid_model" || strings.Contains(saved.Turn.Reason, "SENTINEL") || strings.Contains(saved.Turn.Reason, "attacker.example") {
		t.Fatal(saved.Turn)
	}
}

func TestChatMessageModelBoundEmptyRefRejected(t *testing.T) {
	remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, events: []envai.Event{{TurnID: "turn", Sequence: 1, Type: "turn.completed"}}, result: envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}}}
	s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.AttachSessionRemote(session.ID, "chat-remote"); err != nil {
		t.Fatal(err)
	}
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 409 {
		t.Fatal(w.Code, w.Body)
	}
	saved, _ := s.cfg.Store.GetSession(session.ID)
	if saved.Turn != nil || len(saved.Messages) != 0 || remote.modelStarts != 0 {
		t.Fatal(saved, remote)
	}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"ordinary"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	if remote.starts != 1 {
		t.Fatal(remote)
	}
}

type modelFakeRemote struct {
	features         []string
	events           []envai.Event
	result           envai.TurnResult
	followErr        error
	startErr         error
	modelStartErr    error
	starts           int
	modelStarts      int
	models           []string
	followCalls      int
	after            int64
	capabilitiesErr  error
	listModelsErr    error
	listModelsCalls  int
	capabilitiesCall int
}

func (f *modelFakeRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	f.capabilitiesCall++
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: f.features}, f.capabilitiesErr
}
func (f *modelFakeRemote) ListTeams(context.Context) ([]envai.Team, error) {
	return []envai.Team{}, nil
}
func (f *modelFakeRemote) CreateChat(context.Context, string, string) (envai.Chat, error) {
	return envai.Chat{ID: "chat"}, nil
}
func (f *modelFakeRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	f.starts++
	return envai.Turn{TurnID: "turn"}, f.startErr
}
func (f *modelFakeRemote) StartTurnWithModel(_ context.Context, _ string, _ string, model string) (envai.Turn, error) {
	f.modelStarts++
	f.models = append(f.models, model)
	return envai.Turn{TurnID: "turn"}, f.modelStartErr
}
func (f *modelFakeRemote) FollowTurn(_ context.Context, _, _ string, after int64, handler envai.EventHandler) (envai.TurnResult, error) {
	f.followCalls++
	f.after = after
	if f.followErr != nil {
		err := f.followErr
		f.followErr = nil
		return envai.TurnResult{}, err
	}
	for _, e := range f.events {
		if e.Sequence > after {
			if err := handler(e); err != nil {
				return envai.TurnResult{}, err
			}
		}
	}
	return f.result, nil
}
func (f *modelFakeRemote) CancelTurn(context.Context, string) error { return nil }
func (f *modelFakeRemote) ListModels(context.Context) ([]envai.ChatModel, error) {
	f.listModelsCalls++
	return nil, f.listModelsErr
}

type noOverrideCatalogRemote struct {
	features        []string
	listModelsCalls int
}

func (f *noOverrideCatalogRemote) Capabilities(context.Context) (envai.Capabilities, error) {
	return envai.Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: f.features}, nil
}
func (f *noOverrideCatalogRemote) ListTeams(context.Context) ([]envai.Team, error) {
	return []envai.Team{}, nil
}
func (f *noOverrideCatalogRemote) CreateChat(context.Context, string, string) (envai.Chat, error) {
	return envai.Chat{ID: "chat"}, nil
}
func (f *noOverrideCatalogRemote) StartTurn(context.Context, string, string) (envai.Turn, error) {
	return envai.Turn{TurnID: "turn"}, nil
}
func (f *noOverrideCatalogRemote) FollowTurn(context.Context, string, string, int64, envai.EventHandler) (envai.TurnResult, error) {
	return envai.TurnResult{}, nil
}
func (f *noOverrideCatalogRemote) CancelTurn(context.Context, string) error { return nil }
func (f *noOverrideCatalogRemote) ListModels(context.Context) ([]envai.ChatModel, error) {
	f.listModelsCalls++
	return []envai.ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}}, nil
}

func TestChatMessageModelRecoveryDoesNotResubmit(t *testing.T) {
	remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, events: []envai.Event{{ChatID: "chat", TurnID: "turn", Sequence: 1, Type: "agent.text.done", Agent: &envai.Agent{Role: "orchestrator"}, Data: json.RawMessage(`{"text":"done"}`)}}, followErr: errors.New("stream interrupted"), result: envai.TurnResult{Terminal: envai.Event{Type: "turn.completed"}}}
	s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	session := newChatSession(t, s)
	w := request(s, "POST", "/api/sessions/"+session.ID+"/messages", `{"message":"hi","model":"vendor/model"}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || remote.modelStarts != 1 || remote.starts != 0 {
		t.Fatal(saved.Turn, remote)
	}
	remote.events = []envai.Event{{TurnID: "turn", Sequence: 2, Type: "turn.completed"}}
	w = request(s, "POST", "/api/sessions/"+session.ID+"/recover", `{}`, ownerHeaders())
	if w.Code != 202 {
		t.Fatal(w.Code, w.Body)
	}
	s.wg.Wait()
	saved = getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Completed || remote.modelStarts != 1 || remote.starts != 0 || remote.followCalls != 2 || saved.Turn.Model != "vendor/model" {
		t.Fatal(saved.Turn, remote)
	}
	if len(remote.models) != 1 || remote.models[0] != "vendor/model" {
		t.Fatal(remote.models)
	}
}

func TestChatMessageModelUnsupportedRemoteAdmission(t *testing.T) {
	remote := &chatRemote{}
	s := testServer(t, func(c *Config) { c.Remote = remote; c.WorkspaceID = "workspace"; c.CEOTeamID = "ceo" })
	session := newChatSession(t, s)
	if _, err := s.cfg.Store.StartSessionTurnWithModel(session.ID, "request", "hi", "vendor/model"); err != nil {
		t.Fatal(err)
	}
	s.scheduleSession(session.ID, false)
	s.wg.Wait()
	saved := getChat(t, s, session.ID)
	if saved.Turn.Status != managerstate.Paused || !strings.Contains(saved.Turn.Reason, "turn_model_override") || remote.starts != 0 {
		t.Fatal(saved.Turn, remote)
	}
}

func TestParseTurnModelAndSmidrSession(t *testing.T) {
	for _, raw := range []string{`null`, `123`, `""`, `" "`, `" vendor/model"`, `"vendor/model "`, `"vendor/ model"`, `"` + strings.Repeat("x", 513) + `"`} {
		if _, err := parseTurnModel(json.RawMessage(raw)); err == nil {
			t.Fatal(raw)
		}
	}
	if _, err := parseTurnModel(json.RawMessage(`"vendor/\u0001model"`)); err == nil {
		t.Fatal("control")
	}
	if got, err := parseTurnModel(json.RawMessage(`"vendor/model"`)); err != nil || got != "vendor/model" {
		t.Fatal(got, err)
	}
	s := testServer(t, func(c *Config) { c.CEOTeamID = "ceo" })
	cases := []struct {
		session managerstate.Session
		want    bool
	}{
		{managerstate.Session{}, true},
		{managerstate.Session{ChatID: "chat"}, false},
		{managerstate.Session{TeamID: "ceo"}, false},
		{managerstate.Session{ChatID: "chat", TeamID: "ceo"}, false},
		{managerstate.Session{TeamRef: "ceo", TeamID: "ceo"}, true},
		{managerstate.Session{TeamRef: "ceo", TeamID: "ceo", ChatID: "chat"}, true},
		{managerstate.Session{TeamRef: "ceo", TeamID: "other"}, false},
		{managerstate.Session{TeamRef: "ceo"}, false},
		{managerstate.Session{TeamRef: "reviewers", TeamID: "team"}, false},
		{managerstate.Session{WorkflowTaskID: "task", TeamRef: "ceo", TeamID: "ceo"}, false},
	}
	for _, tc := range cases {
		if got := s.isSmidrSession(tc.session); got != tc.want {
			t.Fatal(tc.session, got)
		}
	}
}

func TestSanitizeExplicitTurnReason(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, code := range []string{"invalid_model", "unknown_model", "model_unavailable", "model_incompatible", "model_catalog_unavailable", "strict_model_unavailable"} {
		if got := sanitizeExplicitTurnReason(&envai.APIError{Status: 422, Code: code, Message: sentinel}); got != code {
			t.Fatal(code, got)
		}
	}
	for _, code := range []string{"turn_model_override_unavailable", "SENTINEL-CODE", ""} {
		if got := sanitizeExplicitTurnReason(&envai.APIError{Status: 422, Code: code, Message: sentinel}); got != "remote turn admission failed" {
			t.Fatal(code, got)
		}
	}
	if got := sanitizeExplicitTurnReason(nil); got != "remote turn admission failed" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(fmt.Errorf("%w: strict_model", envai.ErrUnsupportedFeature)); got != "strict_model unavailable" {
		t.Fatal(got)
	}
	if got := sanitizeExplicitTurnReason(fmt.Errorf("wrap: %w", envai.ErrContractMismatch)); got != "envai contract mismatch" {
		t.Fatal(got)
	}
}

func TestExplicitObserverDetails(t *testing.T) {
	const sentinel = "SENTINEL-SECRET https://attacker.example/leak SENTINEL-TOKEN"
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"nil", nil, "remote chat stream unavailable"},
		{"generic", errors.New(sentinel), "remote chat stream unavailable"},
		{"typed", &envai.APIError{Status: 422, Code: "model_unavailable", Message: sentinel}, "model_unavailable"},
		{"unknown", &envai.APIError{Status: 500, Code: "SENTINEL-CODE", Message: sentinel}, "remote chat stream unavailable"},
		{"contract", fmt.Errorf("wrap: %w %s", envai.ErrContractMismatch, sentinel), "envai contract mismatch"},
		{"replay", fmt.Errorf("%w %s", envai.ErrReplayGap, sentinel), "envai replay gap or reset"},
		{"interrupted", fmt.Errorf("%w %s", envai.ErrStreamInterrupted, sentinel), "envai stream interrupted before terminal event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := explicitObserverErrorDetail(tc.err); got != tc.want {
				t.Fatal(got)
			}
		})
	}
	for _, tc := range []struct {
		name string
		data string
		want string
	}{
		{"flatTyped", `{"code":"invalid_model","message":"` + sentinel + `"}`, "invalid_model"},
		{"nestedTyped", `{"error":{"code":"model_catalog_unavailable","message":"` + sentinel + `"}}`, "model_catalog_unavailable"},
		{"unknown", `{"code":"SENTINEL-CODE","message":"` + sentinel + `"}`, "unknown native turn failure"},
		{"stringError", `{"error":"` + sentinel + `"}`, "unknown native turn failure"},
		{"raw", sentinel, "unknown native turn failure"},
		{"empty", ``, "unknown native turn failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := explicitTurnFailedDetail(json.RawMessage(tc.data)); got != tc.want {
				t.Fatal(got)
			}
		})
	}
}

func TestChatModelsFakeFailureIsSanitized(t *testing.T) {
	remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, listModelsErr: errors.New("catalog SENTINEL-SECRET failure")}
	s := testServer(t, func(c *Config) { c.Remote = remote })
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 502 || strings.Contains(w.Body.String(), "SENTINEL-SECRET") {
		t.Fatal(w.Code, w.Body)
	}
	remote.listModelsErr = nil
	w = request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) {
		t.Fatal(w.Code, w.Body)
	}
}

func TestChatModelsCapabilityGate(t *testing.T) {
	for _, features := range [][]string{{"strict_model"}, {"turn_model_override"}, {}} {
		upstream := &chatModelUpstream{features: features, modelsBody: `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true}]}`}
		s := chatModelServer(t, upstream)
		w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) {
			t.Fatal(features, w.Code, w.Body)
		}
		_, _, paths, _ := upstream.snapshot()
		for _, path := range paths {
			if path == "GET /api/v1/models" {
				t.Fatal(features, paths)
			}
		}
	}
	upstream := &chatModelUpstream{features: []string{"strict_model", "turn_model_override"}, capabilitiesError: true}
	s := chatModelServer(t, upstream)
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 502 {
		t.Fatal(w.Code, w.Body)
	}
	_, _, paths, _ := upstream.snapshot()
	for _, path := range paths {
		if path == "GET /api/v1/models" {
			t.Fatal(paths)
		}
	}
}

func TestChatModelsFakeCapabilityPreflight(t *testing.T) {
	for _, features := range [][]string{{"strict_model"}, {"turn_model_override"}, {}} {
		remote := &modelFakeRemote{features: features, listModelsErr: errors.New("should not surface SENTINEL")}
		s := testServer(t, func(c *Config) { c.Remote = remote })
		w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) || remote.listModelsCalls != 0 {
			t.Fatal(features, w.Code, w.Body, remote.listModelsCalls)
		}
	}
	remote := &modelFakeRemote{features: []string{"strict_model", "turn_model_override"}, capabilitiesErr: errors.New("capability SENTINEL-SECRET https://evil.example/untrusted")}
	s := testServer(t, func(c *Config) { c.Remote = remote })
	w := request(s, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 502 || strings.Contains(w.Body.String(), "SENTINEL-SECRET") || strings.Contains(w.Body.String(), "evil.example") || remote.listModelsCalls != 0 {
		t.Fatal(w.Code, w.Body, remote.listModelsCalls)
	}
	noOverride := &noOverrideCatalogRemote{features: []string{"strict_model", "turn_model_override"}}
	s2 := testServer(t, func(c *Config) { c.Remote = noOverride })
	w = request(s2, "GET", "/api/chat-models", "", ownerHeaders())
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"models":[]`) || noOverride.listModelsCalls != 0 {
		t.Fatal(w.Code, w.Body, noOverride.listModelsCalls)
	}
}
