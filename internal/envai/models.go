package envai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

type ChatModel struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
}

type modelCatalogEntry struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Name        string `json:"name"`
	Type        string `json:"type"`
	Selectable  bool   `json:"selectable"`
}

func (c *Client) ListModels(ctx context.Context) ([]ChatModel, error) {
	var raw json.RawMessage
	err := c.json(ctx, http.MethodGet, "/api/v1/models", nil, &raw, false)
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && (api.Status == http.StatusNotFound || api.Status == http.StatusMethodNotAllowed) {
			return []ChatModel{}, nil
		}
		return nil, err
	}
	entries, err := decodeModelCatalog(raw)
	if err != nil {
		return nil, err
	}
	result := []ChatModel{}
	for _, entry := range entries {
		if entry.Type != "llm" || !entry.Selectable {
			continue
		}
		if ValidateTurnModel(entry.ID) != nil {
			continue
		}
		name := entry.DisplayName
		if name == "" {
			name = entry.Name
		}
		if name == "" {
			name = entry.ID
		}
		result = append(result, ChatModel{ID: entry.ID, DisplayName: name})
	}
	return result, nil
}

func decodeModelCatalog(raw json.RawMessage) ([]modelCatalogEntry, error) {
	if strings.TrimSpace(string(raw)) == "" {
		return nil, errors.New("invalid envai model catalog: empty response")
	}
	var wrapper struct {
		Data []modelCatalogEntry `json:"data"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return nil, err
	}
	if wrapper.Data == nil {
		return []modelCatalogEntry{}, nil
	}
	return wrapper.Data, nil
}
