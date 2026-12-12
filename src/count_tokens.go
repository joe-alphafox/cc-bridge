package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"unicode/utf8"
)

// imageTokenEstimate stands in for one image or document: the bridge cannot
// see its dimensions or pages cheaply, and a few thousand is typical.
const imageTokenEstimate = 1600

// handleCountTokens answers POST /v1/messages/count_tokens with an estimate.
// The CLI has no way to count without sending the request to the model, which
// would spend quota, so the bridge estimates locally: about four ASCII
// characters a token, one token for any other character (CJK text runs close
// to that), and imageTokenEstimate per image or document. Claude Code uses the
// count to size its context; an estimate within tens of percent serves that.
func (s *server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeErrorResponse(w, http.StatusMethodNotAllowed, "invalid_request_error", "Method not allowed")
		return
	}
	var req struct {
		Model    string          `json:"model"`
		Messages json.RawMessage `json:"messages"`
		System   json.RawMessage `json:"system"`
		Tools    json.RawMessage `json:"tools"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes)).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErrorResponse(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body too large")
			return
		}
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON: "+err.Error())
		return
	}
	if req.Model == "" {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "model: field required")
		return
	}
	if primary, _ := resolveModel(req.Model, s.cfg.ModelMode); primary == "" {
		writeErrorResponse(w, http.StatusNotFound, "not_found_error", "model: "+req.Model)
		return
	}
	var messages []interface{}
	if err := json.Unmarshal(req.Messages, &messages); err != nil || len(messages) == 0 {
		writeErrorResponse(w, http.StatusBadRequest, "invalid_request_error", "messages: field required")
		return
	}
	total := 0
	for _, raw := range []json.RawMessage{req.System, req.Tools} {
		var v interface{}
		if len(raw) > 0 && json.Unmarshal(raw, &v) == nil {
			total += estimateTokens(v)
		}
	}
	total += estimateTokens(messages)
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": max(total, 1)})
}

// estimateTokens estimates the tokens of the text in a decoded JSON value:
// string values and object keys, with base64 sources counted as images.
func estimateTokens(v interface{}) int {
	ascii, other := 0, 0
	var walk func(interface{})
	walk = func(v interface{}) {
		switch x := v.(type) {
		case string:
			for _, r := range x {
				if r < utf8.RuneSelf {
					ascii++
				} else {
					other++
				}
			}
		case []interface{}:
			for _, item := range x {
				walk(item)
			}
		case map[string]interface{}:
			if x["type"] == "base64" {
				other += imageTokenEstimate
				return
			}
			for key, item := range x {
				walk(key)
				walk(item)
			}
		}
	}
	walk(v)
	return (ascii+3)/4 + other
}

// handleNotFound answers any other path as the Messages API does.
func handleNotFound(w http.ResponseWriter, r *http.Request) {
	writeErrorResponse(w, http.StatusNotFound, "not_found_error", "Not Found")
}
