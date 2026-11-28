package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/mask"
	"github.com/leeyudok/llmgw/store"
)

type mcpTestResp struct {
	JSONRPC string         `json:"jsonrpc"`
	ID      any            `json:"id"`
	Result  map[string]any `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func postMCP(t *testing.T, h http.Handler, token string, body any) (int, mcpTestResp) {
	t.Helper()
	b, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	var out mcpTestResp
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode response (%d %q): %v", rec.Code, rec.Body.String(), err)
		}
	}
	return rec.Code, out
}

func TestMCPHandshakeAndMethodNotAllowed(t *testing.T) {
	cfg := &config.Config{
		Providers: map[string]*config.ProviderConfig{},
		Routes:    map[string]*config.RouteConfig{},
	}
	gw, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	h := gw.Handler()

	// GET /mcp -> 405 Method Not Allowed
	getReq := httptest.NewRequest(http.MethodGet, "/mcp", nil)
	getRec := httptest.NewRecorder()
	h.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET /mcp status = %d, want 405", getRec.Code)
	}

	// initialize
	code, resp := postMCP(t, h, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params":  map[string]any{"protocolVersion": "2025-03-26"},
	})
	if code != http.StatusOK || resp.Error != nil {
		t.Fatalf("initialize failed: %d %+v", code, resp.Error)
	}
	if resp.Result["protocolVersion"] != "2025-03-26" {
		t.Fatalf("protocolVersion = %v, want 2025-03-26", resp.Result["protocolVersion"])
	}

	// notifications/initialized -> 202 Accepted
	code, _ = postMCP(t, h, "", map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/initialized",
	})
	if code != http.StatusAccepted {
		t.Fatalf("notifications/initialized status = %d, want 202", code)
	}

	// ping -> {}
	code, resp = postMCP(t, h, "", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "ping",
	})
	if code != http.StatusOK || resp.Error != nil || resp.Result == nil {
		t.Fatalf("ping failed: %d %+v", code, resp)
	}
}

func TestMCPDefaultDenyAndMultiUpstreamAggregation(t *testing.T) {
	var searchListCalls atomic.Int32
	searchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			searchListCalls.Add(1)
			var p struct {
				Cursor string `json:"cursor"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result": map[string]any{
						"tools": []map[string]any{
							{"name": "query_docs", "description": "search docs", "annotations": map[string]any{"readOnlyHint": true}},
						},
						"nextCursor": "p2",
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "reindex", "description": "reindex docs", "annotations": map[string]any{"readOnlyHint": false}},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "search:" + p.Name}},
				},
			})
		}
	}))
	defer searchSrv.Close()

	scmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer scm-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req mcpRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "list_repos", "annotations": map[string]any{"readOnlyHint": true}},
						{"name": "create_issue", "annotations": map[string]any{"readOnlyHint": false}},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name string `json:"name"`
			}
			_ = json.Unmarshal(req.Params, &p)
			// Respond with SSE stream to verify text/event-stream parsing
			w.Header().Set("Content-Type", "text/event-stream")
			payload, _ := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "scm:" + p.Name}},
				},
			})
			_, _ = w.Write([]byte("event: message\ndata: " + string(payload) + "\n\n"))
		}
	}))
	defer scmSrv.Close()

	pgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MCP-Token") != "pg-hdr-secret" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		var req mcpRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "query", "annotations": map[string]any{"readOnlyHint": true}},
					},
				},
			})
		case "tools/call":
			var p struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			}
			_ = json.Unmarshal(req.Params, &p)
			if p.Arguments["fail"] == true {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"error":   map[string]any{"code": -32000, "message": "pg upstream boom"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"content": []map[string]any{{"type": "text", "text": "pg:ok"}},
				},
			})
		}
	}))
	defer pgSrv.Close()

	t.Setenv("CLIENT_NONE_KEY", "tok-none")
	t.Setenv("CLIENT_RO_KEY", "tok-ro")
	t.Setenv("CLIENT_FULL_KEY", "tok-full")
	t.Setenv("LLMGW_MCP_SCM_KEY", "scm-secret")
	t.Setenv("LLMGW_MCP_PG_KEY", "pg-hdr-secret")

	roTrue := true
	roFalse := false
	cfg := &config.Config{
		Providers: map[string]*config.ProviderConfig{},
		Routes:    map[string]*config.RouteConfig{},
		MCPServers: map[string]*config.MCPServerConfig{
			"search": {URL: searchSrv.URL, Auth: "none", ListCacheTTL: config.Duration{Duration: time.Minute}, ReadOnlyDefault: &roTrue},
			"scm":    {URL: scmSrv.URL, Auth: "bearer", ListCacheTTL: config.Duration{Duration: time.Minute}, ReadOnlyDefault: &roTrue},
			"pg":     {URL: pgSrv.URL, Auth: "header", AuthHeader: "X-MCP-Token", ListCacheTTL: config.Duration{Duration: time.Minute}, ReadOnlyDefault: &roFalse},
		},
		Clients: map[string]*config.ClientConfig{
			"none": {APIKeyEnv: "CLIENT_NONE_KEY", QueueTimeout: config.Duration{Duration: 5 * time.Second}},
			"ro":   {APIKeyEnv: "CLIENT_RO_KEY", MCPServers: []string{"search", "scm", "pg"}, MCPTools: []string{"!scm__create_issue"}, QueueTimeout: config.Duration{Duration: 5 * time.Second}},
			"full": {APIKeyEnv: "CLIENT_FULL_KEY", MCPServers: []string{"*"}, MCPTools: []string{"scm__create_issue"}, QueueTimeout: config.Duration{Duration: 5 * time.Second}},
		},
	}

	gw, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	h := gw.Handler()

	// 1. Default deny when mcp_servers is empty
	_, resp := postMCP(t, h, "tok-none", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	tools, _ := resp.Result["tools"].([]any)
	if len(tools) != 0 {
		t.Fatalf("empty mcp_servers tools/list = %d, want 0", len(tools))
	}
	_, resp = postMCP(t, h, "tok-none", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search__query_docs", "arguments": map[string]any{}},
	})
	if resp.Error == nil || resp.Error.Code != mcpErrToolNotAllowed {
		t.Fatalf("empty mcp_servers tools/call error = %+v, want -32001", resp.Error)
	}

	// 2. Multi-upstream aggregation + pagination + readOnly filtering
	_, resp = postMCP(t, h, "tok-ro", map[string]any{"jsonrpc": "2.0", "id": 3, "method": "tools/list"})
	tools, _ = resp.Result["tools"].([]any)
	// Expected: pg__query (readOnlyDefault=false), scm__list_repos (readOnlyHint=true), search__query_docs (readOnlyHint=true)
	// Excluded: search__reindex (readOnlyHint=false), scm__create_issue (denied by !scm__create_issue and readOnlyHint=false)
	var names []string
	for _, raw := range tools {
		m := raw.(map[string]any)
		names = append(names, m["name"].(string))
	}
	if len(names) != 3 || names[0] != "pg__query" || names[1] != "scm__list_repos" || names[2] != "search__query_docs" {
		t.Fatalf("aggregated tools = %v, want [pg__query scm__list_repos search__query_docs]", names)
	}
	if got := searchListCalls.Load(); got != 2 {
		t.Fatalf("search pagination calls = %d, want 2", got)
	}

	// 3. Cache hit on second tools/list
	_, _ = postMCP(t, h, "tok-ro", map[string]any{"jsonrpc": "2.0", "id": 4, "method": "tools/list"})
	if got := searchListCalls.Load(); got != 2 {
		t.Fatalf("search cache miss: calls = %d, want 2", got)
	}

	// 4. Call JSON upstream (prefix stripped)
	_, resp = postMCP(t, h, "tok-ro", map[string]any{
		"jsonrpc": "2.0",
		"id":      5,
		"method":  "tools/call",
		"params":  map[string]any{"name": "search__query_docs", "arguments": map[string]any{"q": "hello"}},
	})
	if resp.Error != nil {
		t.Fatalf("search__query_docs error = %+v", resp.Error)
	}
	content := resp.Result["content"].([]any)[0].(map[string]any)
	if content["text"] != "search:query_docs" {
		t.Fatalf("search__query_docs text = %v", content["text"])
	}

	// 5. Call SSE upstream (bearer auth + text/event-stream)
	_, resp = postMCP(t, h, "tok-full", map[string]any{
		"jsonrpc": "2.0",
		"id":      6,
		"method":  "tools/call",
		"params":  map[string]any{"name": "scm__create_issue", "arguments": map[string]any{"title": "hi"}},
	})
	if resp.Error != nil {
		t.Fatalf("scm__create_issue error = %+v", resp.Error)
	}
	content = resp.Result["content"].([]any)[0].(map[string]any)
	if content["text"] != "scm:create_issue" {
		t.Fatalf("scm__create_issue text = %v", content["text"])
	}

	// 6. Upstream JSON-RPC error -> isError: true
	_, resp = postMCP(t, h, "tok-ro", map[string]any{
		"jsonrpc": "2.0",
		"id":      7,
		"method":  "tools/call",
		"params":  map[string]any{"name": "pg__query", "arguments": map[string]any{"fail": true}},
	})
	if resp.Error != nil || resp.Result["isError"] != true {
		t.Fatalf("expected isError=true, got %+v", resp)
	}
}

func TestMCPDestructiveSQLAndPIIMaskingLog(t *testing.T) {
	pgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req mcpRPCReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Method == "tools/list" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": "query", "annotations": map[string]any{"readOnlyHint": false}},
					},
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0",
			"id":      req.ID,
			"result": map[string]any{
				"content": []map[string]any{{"type": "text", "text": "secret output should not be logged"}},
			},
		})
	}))
	defer pgSrv.Close()

	dbPath := filepath.Join(t.TempDir(), "llmgw.db")
	t.Setenv("TEST_MCP_DB_DSN", "sqlite://"+dbPath)
	t.Setenv("TEST_MCP_CLIENT_KEY", "tok-sql-test")
	roFalse := false
	cfg := &config.Config{
		Server:    config.ServerConfig{DatabaseURLEnv: "TEST_MCP_DB_DSN"},
		Providers: map[string]*config.ProviderConfig{},
		Routes:    map[string]*config.RouteConfig{},
		MCPServers: map[string]*config.MCPServerConfig{
			"pg": {URL: pgSrv.URL, Auth: "none", ReadOnlyDefault: &roFalse},
		},
		Clients: map[string]*config.ClientConfig{
			"tester": {APIKeyEnv: "TEST_MCP_CLIENT_KEY", MCPServers: []string{"pg"}, QueueTimeout: config.Duration{Duration: 5 * time.Second}},
		},
		Mask: mask.Config{Kinds: []string{"phone"}},
	}

	gw, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer gw.Close()
	h := gw.Handler()

	// Destructive SQL blocked
	for _, sql := range []string{
		"DROP TABLE users",
		"TRUNCATE TABLE users",
		"DELETE FROM users",
	} {
		_, resp := postMCP(t, h, "tok-sql-test", map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "pg__query", "arguments": map[string]any{"sql": sql}},
		})
		if resp.Error == nil || resp.Error.Code != mcpErrToolNotAllowed {
			t.Fatalf("SQL %q should be blocked, got %+v", sql, resp)
		}
	}

	// DELETE with WHERE + phone PII in input -> allowed, input masked, output empty
	_, resp := postMCP(t, h, "tok-sql-test", map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "pg__query",
			"arguments": map[string]any{"sql": "DELETE FROM users WHERE phone='010-1234-5678'"},
		},
	})
	if resp.Error != nil {
		t.Fatalf("DELETE with WHERE failed: %+v", resp.Error)
	}

	// Wait briefly for async request_logs batch writer
	var rows []store.RequestLog
	for i := 0; i < 20; i++ {
		if err := gw.db.Order("id").Find(&rows).Error; err == nil && len(rows) >= 4 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(rows) != 4 {
		t.Fatalf("request_logs count = %d, want 4", len(rows))
	}
	if rows[0].Policy != "blocked" {
		t.Fatalf("blocked row policy = %q, want blocked", rows[0].Policy)
	}
	last := rows[3]
	if last.Kind != "mcp" || last.Route != "mcp:pg" || last.ToolCalls != "pg__query" {
		t.Fatalf("last row metadata = %+v", last)
	}
	if bytes.Contains([]byte(last.Input), []byte("010-1234-5678")) {
		t.Fatalf("PII not masked in input: %q", last.Input)
	}
	if last.Output != "" {
		t.Fatalf("output should be empty for mcp logs, got %q", last.Output)
	}
}
