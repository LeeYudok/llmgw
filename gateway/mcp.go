package gateway

import (
	"encoding/json"
	"net/http"
)

// handleMCP exercises the JSON-RPC handshake and discovery without any tool execution.
func (g *Gateway) handleMCP(w http.ResponseWriter, r *http.Request, _ string) {
	var req struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": nil}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(g.cfg.Server.MaxRequestBytes))).Decode(&req); err != nil {
		reply["error"] = map[string]any{"code": -32700, "message": "Parse error"}
		writeJSON(w, http.StatusBadRequest, reply)
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		reply["error"] = map[string]any{"code": -32600, "message": "Invalid Request"}
		writeJSON(w, http.StatusBadRequest, reply)
		return
	}
	if len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	reply["id"] = req.ID
	switch req.Method {
	case "initialize":
		reply["result"] = map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]string{"name": "llmgw-mock", "version": "0.0.0"},
		}
	case "ping":
		reply["result"] = map[string]any{}
	case "tools/list":
		reply["result"] = map[string]any{"tools": []any{}}
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "Method not found"}
	}
	writeJSON(w, http.StatusOK, reply)
}
