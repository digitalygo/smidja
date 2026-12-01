package envai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestListModelsFiltersCatalog(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want []ChatModel
	}{
		{"data", `{"data":[{"id":"vendor/alpha","display_name":"Alpha","type":"llm","selectable":true},{"id":"vendor/beta","display_name":"Beta","type":"embedding","selectable":true},{"id":"vendor/gamma","display_name":"Gamma","type":"llm","selectable":false},{"id":"vendor/delta","type":"llm","selectable":true},{"id":"","display_name":"Empty","type":"llm","selectable":true},{"id":" vendor/padded ","display_name":"Padded","type":"llm","selectable":true}]}`, []ChatModel{{ID: "vendor/alpha", DisplayName: "Alpha"}, {ID: "vendor/delta", DisplayName: "vendor/delta"}}},
		{"emptyObject", `{}`, []ChatModel{}},
		{"dataNull", `{"data":null}`, []ChatModel{}},
		{"bareNull", `null`, []ChatModel{}},
		{"modelsShapeIgnored", `{"models":[{"id":"vendor/one","name":"One","type":"llm","selectable":true}]}`, []ChatModel{}},
		{"dataNullEntry", `{"data":[null,{"id":"vendor/ok","display_name":"Ok","type":"llm","selectable":true}]}`, []ChatModel{{ID: "vendor/ok", DisplayName: "Ok"}}},
		{"dataNameFallback", `{"data":[{"id":"vendor/one","name":"One","type":"llm","selectable":true}]}`, []ChatModel{{ID: "vendor/one", DisplayName: "One"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/api/v1/models" {
					t.Error(r.Method, r.URL.Path)
				}
				if r.Header.Get("X-Envai-Extensions") != "" || r.Header.Get("X-Envai-Contract-Version") != "" {
					t.Error("ATP headers sent outside ATP")
				}
				fmt.Fprint(w, tc.body)
			})
			got, err := client.ListModels(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != len(tc.want) {
				t.Fatal(got)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatal(got, tc.want)
				}
			}
		})
	}
}

func TestListModelsFiltersInvalidIDsLikeSendValidation(t *testing.T) {
	body := `{"data":[{"id":"vendor/ok","display_name":"Ok","type":"llm","selectable":true},{"id":"vendor/ model","display_name":"Space","type":"llm","selectable":true},{"id":" vendor/padded","display_name":"Padded","type":"llm","selectable":true},{"id":"vendor/padded ","display_name":"Padded","type":"llm","selectable":true},{"id":"vendor/\u0001model","display_name":"Control","type":"llm","selectable":true},{"id":"vendor/\u007fmodel","display_name":"Del","type":"llm","selectable":true},{"id":"vendor/\tmodel","display_name":"Tab","type":"llm","selectable":true},{"id":"vendor/\nmodel","display_name":"Newline","type":"llm","selectable":true},{"id":"` + strings.Repeat("x", 513) + `","display_name":"Long","type":"llm","selectable":true},{"id":"","display_name":"Empty","type":"llm","selectable":true}]}`
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	})
	got, err := client.ListModels(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != "vendor/ok" || got[0].DisplayName != "Ok" {
		t.Fatal(got)
	}
	for _, id := range []string{"vendor/ model", " vendor/padded", "vendor/padded ", "vendor/\x01model", "vendor/\x7fmodel", "vendor/\tmodel", "vendor/\nmodel", "", strings.Repeat("x", 513)} {
		if err := ValidateTurnModel(id); err == nil {
			t.Fatal(id)
		}
	}
	if err := ValidateTurnModel("vendor/ok"); err != nil {
		t.Fatal(err)
	}
}

func TestListModelsRejectsNonCanonicalShapes(t *testing.T) {
	for _, body := range []string{`[{"id":"vendor/two","display_name":"Two","type":"llm","selectable":true}]`, `{"data":123}`, `{"data":[123]}`, `123`, `"x"`} {
		client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		})
		if _, err := client.ListModels(context.Background()); err == nil {
			t.Fatal(body)
		}
	}
}

func TestListModelsUnsupportedAndFailure(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusMethodNotAllowed} {
		client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			fmt.Fprint(w, `{"error":{"code":"not_found","message":"missing"}}`)
		})
		got, err := client.ListModels(context.Background())
		if err != nil || len(got) != 0 {
			t.Fatal(got, err)
		}
	}
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		fmt.Fprint(w, `{"error":{"code":"catalog_down","message":"down"}}`)
	})
	if _, err := client.ListModels(context.Background()); err == nil {
		t.Fatal("expected catalog failure")
	} else {
		var api *APIError
		if !errors.As(err, &api) || api.Status != 500 || api.Code != "catalog_down" {
			t.Fatal(err)
		}
	}
	bad := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `not-json`)
	})
	if _, err := bad.ListModels(context.Background()); err == nil {
		t.Fatal("expected invalid catalog JSON")
	}
	badArray := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[123]`)
	})
	if _, err := badArray.ListModels(context.Background()); err == nil {
		t.Fatal("expected invalid catalog entry")
	}
	if _, err := decodeModelCatalog(json.RawMessage("   ")); err == nil {
		t.Fatal("expected empty catalog error")
	}
	if _, err := decodeModelCatalog(json.RawMessage(`{"data":123}`)); err == nil {
		t.Fatal("expected invalid wrapper")
	}
}

func TestStartTurnWithModelAdmission(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features []string
		model    string
		admit    bool
	}{
		{"supported", []string{"strict_model", "turn_model_override"}, "vendor/model", true},
		{"missingOverride", []string{"strict_model"}, "vendor/model", false},
		{"missingStrict", []string{"turn_model_override"}, "vendor/model", false},
		{"missingBoth", []string{}, "vendor/model", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			admissions := 0
			var rawBody string
			client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/capabilities") {
					json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: tc.features})
					return
				}
				admissions++
				data, _ := io.ReadAll(r.Body)
				rawBody = string(data)
				var body map[string]any
				if err := json.Unmarshal(data, &body); err != nil {
					t.Fatal(err)
				}
				if body["message"] != "hello" || body["strict_model"] != true || body["model"] != tc.model {
					t.Fatal(body)
				}
				fmt.Fprint(w, `{"status":"accepted","turn_id":"turn"}`)
			})
			turn, err := client.StartTurnWithModel(context.Background(), "chat", "hello", tc.model)
			if tc.admit {
				if err != nil || turn.TurnID != "turn" || admissions != 1 {
					t.Fatal(turn, err, admissions)
				}
				if rawBody != `{"message":"hello","strict_model":true,"model":"vendor/model"}` {
					t.Fatal(rawBody)
				}
			} else if !errors.Is(err, ErrUnsupportedFeature) || admissions != 0 {
				t.Fatal(err, admissions)
			}
		})
	}
}

func TestStartTurnByteEquivalentAndInvalidModel(t *testing.T) {
	var rawBody string
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model", "turn_model_override"}})
			return
		}
		data, _ := io.ReadAll(r.Body)
		rawBody = string(data)
		fmt.Fprint(w, `{"status":"accepted","turn_id":"turn"}`)
	})
	if turn, err := client.StartTurn(context.Background(), "chat", "hello"); err != nil || turn.TurnID != "turn" {
		t.Fatal(turn, err)
	}
	if rawBody != `{"message":"hello","strict_model":true}` {
		t.Fatal(rawBody)
	}
	calls := 0
	guarded := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		t.Error("unexpected HTTP for invalid model")
	})
	for _, model := range []string{" vendor/model", "vendor/model ", "vendor/ model", "vendor/\tmodel", "vendor/\x01model", "", strings.Repeat("x", 513)} {
		if _, err := guarded.StartTurnWithModel(context.Background(), "chat", "hello", model); err == nil {
			t.Fatal(model)
		}
	}
	if calls != 0 {
		t.Fatal(calls)
	}
	empty := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model", "turn_model_override"}})
			return
		}
		fmt.Fprint(w, `{"status":"accepted"}`)
	})
	if _, err := empty.StartTurnWithModel(context.Background(), "chat", "hello", "vendor/model"); err == nil {
		t.Fatal("expected missing turn ID error")
	}
}

func TestStartTurnWithModelExplicitRoutePreflightAndNoFallback(t *testing.T) {
	var paths []string
	client := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model", "turn_model_override"}})
			return
		}
		paths = append(paths, r.URL.Path)
		fmt.Fprint(w, `{"status":"accepted","turn_id":"turn"}`)
	})
	if turn, err := client.StartTurnWithModel(context.Background(), "chat", "hello", "vendor/model"); err != nil || turn.TurnID != "turn" {
		t.Fatal(turn, err)
	}
	if len(paths) != 1 || paths[0] != "/api/v1/atp/v3/chats/chat/messages-with-model" {
		t.Fatal(paths)
	}
	paths = nil
	if turn, err := client.StartTurn(context.Background(), "chat", "hello"); err != nil || turn.TurnID != "turn" {
		t.Fatal(turn, err)
	}
	if len(paths) != 1 || paths[0] != "/api/v1/atp/v3/chats/chat/messages" {
		t.Fatal(paths)
	}
	fallbackCalls := 0
	failing := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model", "turn_model_override"}})
			return
		}
		fallbackCalls++
		if r.URL.Path == "/api/v1/atp/v3/chats/chat/messages" {
			t.Error("paid fallback route used after explicit model route failure")
		}
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"error":{"code":"missing","message":"missing"}}`)
	})
	if _, err := failing.StartTurnWithModel(context.Background(), "chat", "hello", "vendor/model"); err == nil {
		t.Fatal("expected explicit model route failure")
	}
	if fallbackCalls != 1 {
		t.Fatal(fallbackCalls)
	}
	denyCalls := 0
	denied := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/capabilities") {
			json.NewEncoder(w).Encode(Capabilities{ProtocolVersion: 3, ContractVersion: 3, Features: []string{"strict_model"}})
			return
		}
		denyCalls++
		fmt.Fprint(w, `{"status":"accepted","turn_id":"turn"}`)
	})
	if _, err := denied.StartTurnWithModel(context.Background(), "chat", "hello", "vendor/model"); !errors.Is(err, ErrUnsupportedFeature) || denyCalls != 0 {
		t.Fatal(err, denyCalls)
	}
}
