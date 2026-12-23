package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The model list comes from the CLI itself: the SDK "initialize" control
// request returns the models the logged-in account can pick from. No model
// API call is made, so listing models costs no quota.

// ModelInfo is a Models API object. description, aliases and
// supported_effort_levels are CC-Bridge extensions; SDKs ignore them.
type ModelInfo struct {
	Type                  string   `json:"type"`
	ID                    string   `json:"id"`
	DisplayName           string   `json:"display_name"`
	CreatedAt             string   `json:"created_at"`
	Description           string   `json:"description,omitempty"`
	Aliases               []string `json:"aliases,omitempty"`
	SupportedEffortLevels []string `json:"supported_effort_levels,omitempty"`
}

// cliModel is one entry of the CLI's initialize response.
type cliModel struct {
	Value                 string   `json:"value"`
	ResolvedModel         string   `json:"resolvedModel"`
	DisplayName           string   `json:"displayName"`
	Description           string   `json:"description"`
	SupportedEffortLevels []string `json:"supportedEffortLevels"`
}

// modelCatalog caches the CLI's model list.
type modelCatalog struct {
	mu      sync.Mutex
	models  []ModelInfo
	fetched time.Time
}

const initializeRequest = `{"type":"control_request","request_id":"ccbridge_models","request":{"subtype":"initialize"}}` + "\n"

// fetchCLIModels asks the CLI for its model picker entries.
func fetchCLIModels(ctx context.Context, cfg Config) ([]cliModel, error) {
	var p *cliProcess
	var err error
	if cfg.SDK != nil {
		p, err = cfg.SDK.initialize(ctx, cfg)
	} else {
		p, err = startProcess(ctx, cfg, append([]string{"-p"}, baseCLIArgs()...), nil, []byte(initializeRequest), false)
	}
	if err != nil {
		return nil, err
	}
	defer p.stop()

	for {
		line, err := p.next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if line.Type != "control_response" {
			continue
		}
		var resp struct {
			Subtype  string `json:"subtype"`
			Error    string `json:"error"`
			Response struct {
				Models []cliModel `json:"models"`
			} `json:"response"`
		}
		if err := json.Unmarshal(line.Response, &resp); err != nil {
			return nil, newAPIError(502, "api_error", "unexpected Claude CLI initialize response: "+err.Error())
		}
		if resp.Subtype != "success" {
			return nil, newAPIError(502, "api_error", "Claude CLI initialize failed: "+resp.Error)
		}
		if len(resp.Response.Models) == 0 {
			return nil, newAPIError(502, "api_error", "Claude CLI returned no models")
		}
		return resp.Response.Models, nil
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, p.exitError()
}

var dateSuffix = regexp.MustCompile(`-(\d{4})(\d{2})(\d{2})$`)

// modelCreatedAt derives created_at from a dated model ID. The CLI does not
// report release dates, so undated IDs get the Unix epoch.
func modelCreatedAt(id string) string {
	if m := dateSuffix.FindStringSubmatch(id); m != nil {
		return m[1] + "-" + m[2] + "-" + m[3] + "T00:00:00Z"
	}
	return "1970-01-01T00:00:00Z"
}

// buildModelList turns picker entries into one ModelInfo per concrete model
// ID, in the CLI's order, with aliases ("opus", "default", ...) attached.
func buildModelList(entries []cliModel) []ModelInfo {
	var list []ModelInfo
	pos := map[string]int{}
	for _, e := range entries {
		id := e.ResolvedModel
		if id == "" {
			id = e.Value
		}
		if id == "" {
			continue
		}
		i, ok := pos[id]
		if !ok {
			i = len(list)
			pos[id] = i
			list = append(list, ModelInfo{Type: "model", ID: id, CreatedAt: modelCreatedAt(id)})
		}
		m := &list[i]
		if e.Value != "" && e.Value != id {
			m.Aliases = append(m.Aliases, e.Value)
		}
		// Prefer the model's own name over picker labels like "Default (recommended)".
		if !strings.EqualFold(e.Value, "default") || m.DisplayName == "" {
			m.DisplayName = firstNonEmpty(e.DisplayName, m.DisplayName, id)
			m.Description = firstNonEmpty(e.Description, m.Description)
		}
		if len(e.SupportedEffortLevels) > 0 {
			m.SupportedEffortLevels = e.SupportedEffortLevels
		}
	}
	return list
}

// models returns the cached model list, refreshing it when stale.
func (s *server) models(ctx context.Context) ([]ModelInfo, error) {
	c := &s.catalog
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.models != nil && time.Since(c.fetched) < s.cfg.ModelsTTL {
		return c.models, nil
	}
	if err := s.acquire(ctx); err != nil {
		return nil, err
	}
	entries, err := fetchCLIModels(ctx, s.cfg)
	s.release()
	if err != nil {
		if c.models != nil {
			debugLog("Model list refresh failed, serving cached list: %v", err)
			return c.models, nil
		}
		return nil, err
	}
	c.models = buildModelList(entries)
	c.fetched = time.Now()
	return c.models, nil
}

// refreshModels fetches the model list now, without the cache, the stale
// fallback or the concurrency limit (the self-check must work, and report
// failures, even when the bridge is busy).
func (s *server) refreshModels(ctx context.Context) ([]ModelInfo, error) {
	entries, err := fetchCLIModels(ctx, s.cfg)
	if err != nil {
		return nil, err
	}
	list := buildModelList(entries)
	if len(list) == 0 {
		return nil, errors.New("the CLI returned no models")
	}
	c := &s.catalog
	c.mu.Lock()
	c.models, c.fetched = list, time.Now()
	c.mu.Unlock()
	return list, nil
}

// findModel matches a model ID or alias, case-insensitively.
func findModel(models []ModelInfo, id string) (ModelInfo, bool) {
	for _, m := range models {
		if strings.EqualFold(m.ID, id) {
			return m, true
		}
	}
	for _, m := range models {
		for _, a := range m.Aliases {
			if strings.EqualFold(a, id) {
				return m, true
			}
		}
	}
	return ModelInfo{}, false
}

// handleModels serves GET /v1/models and GET /v1/models/{model_id}.
func (s *server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	models, err := s.models(r.Context())
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		ae := asAPIError(err)
		writeErrorResponse(w, ae.Status, ae.Type, ae.Message)
		return
	}

	path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/v1"), "/models")
	if id := strings.Trim(path, "/"); id != "" {
		m, ok := findModel(models, id)
		if !ok {
			writeErrorResponse(w, http.StatusNotFound, "not_found_error", "model: "+id)
			return
		}
		writeJSON(w, m)
		return
	}

	page, hasMore, err := paginateModels(models, r.URL.Query().Get("limit"), r.URL.Query().Get("after_id"), r.URL.Query().Get("before_id"))
	if err != nil {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	resp := map[string]interface{}{"data": page, "has_more": hasMore, "first_id": nil, "last_id": nil}
	if len(page) > 0 {
		resp["first_id"] = page[0].ID
		resp["last_id"] = page[len(page)-1].ID
	}
	writeJSON(w, resp)
}

// paginateModels implements the Models API's limit / after_id / before_id.
func paginateModels(models []ModelInfo, limitStr, afterID, beforeID string) ([]ModelInfo, bool, error) {
	limit := 20
	if limitStr != "" {
		n, err := strconv.Atoi(limitStr)
		if err != nil || n < 1 || n > 1000 {
			return nil, false, errors.New("limit: must be an integer between 1 and 1000")
		}
		limit = n
	}
	index := func(id string) (int, error) {
		for i, m := range models {
			if m.ID == id {
				return i, nil
			}
		}
		return 0, errors.New("unknown model id: " + id)
	}

	switch {
	case afterID != "" && beforeID != "":
		return nil, false, errors.New("after_id and before_id cannot be used together")
	case beforeID != "":
		end, err := index(beforeID)
		if err != nil {
			return nil, false, err
		}
		start := end - limit
		if start < 0 {
			start = 0
		}
		return models[start:end], start > 0, nil
	default:
		start := 0
		if afterID != "" {
			i, err := index(afterID)
			if err != nil {
				return nil, false, err
			}
			start = i + 1
		}
		end := start + limit
		if end > len(models) {
			end = len(models)
		}
		return models[start:end], end < len(models), nil
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}
