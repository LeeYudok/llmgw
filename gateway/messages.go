package gateway

import (
	"encoding/json"
	"net/http"
)

// handleMessages returns a local fixture until the Anthropic provider path is wired.
func (g *Gateway) handleMessages(w http.ResponseWriter, r *http.Request, _ string) {
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(g.cfg.Server.MaxRequestBytes))).Decode(&req); err != nil || req.Model == "" {
		writeAnthropicMockError(w, http.StatusBadRequest, "invalid_request_error", "Expected a JSON request with a model.")
		return
	}
	if req.Stream {
		writeAnthropicMockError(w, http.StatusNotImplemented, "api_error", "Streaming is unavailable in the mock.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "msg_mock", "type": "message", "role": "assistant", "model": req.Model,
		"content":     []map[string]string{{"type": "text", "text": "Mock response"}},
		"stop_reason": "end_turn", "stop_sequence": nil,
		"usage": map[string]int{"input_tokens": 1, "output_tokens": 2},
	})
}

// handleCountTokens returns a fixed token count for local callers.
func (g *Gateway) handleCountTokens(w http.ResponseWriter, _ *http.Request, _ string) {
	writeJSON(w, http.StatusOK, map[string]int{"input_tokens": 1})
}

func writeAnthropicMockError(w http.ResponseWriter, status int, kind, message string) {
	writeJSON(w, status, map[string]any{
		"type":  "error",
		"error": map[string]string{"type": kind, "message": message},
	})
}
