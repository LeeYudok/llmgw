package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/store"
	"github.com/leeyudok/llmgw/toolpolicy"
	"gorm.io/gorm"
)

// MCP 프로토콜 판본(지원 목록에 있으면 그대로, 없으면 최신 판본으로 응답).
var supportedMCPProtocolVersions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

const latestMCPProtocolVersion = "2025-06-18"

// JSON-RPC 2.0 오류 코드.
const (
	mcpErrParse          = -32700
	mcpErrInvalidRequest = -32600
	mcpErrMethodNotFound = -32601
	mcpErrInvalidParams  = -32602
	mcpErrToolNotAllowed = -32001
)

const (
	mcpKeyReloadEvery   = 5 * time.Second
	mcpMaxUpstreamBytes = 8 << 20
	mcpMaxListPages     = 16
)

// defaultMCPKeyEnv 는 api_key_env 가 비었을 때 쓰는 기본 환경변수 이름(LLMGW_MCP_<SERVER>_KEY)이다.
func defaultMCPKeyEnv(server string) string {
	upper := strings.Map(func(r rune) rune {
		if r == '-' {
			return '_'
		}
		if r >= 'a' && r <= 'z' {
			return r - ('a' - 'A')
		}
		return r
	}, server)
	return "LLMGW_MCP_" + upper + "_KEY"
}

type mcpKeys struct {
	env       map[string]string
	db        *gorm.DB
	master    *store.MasterKey
	lastCheck atomic.Int64
	mu        sync.RWMutex
	fromDB    map[string]string
	reloadMu  sync.Mutex
	stamp     dbStamp
	lastErr   string
}

func newMCPKeys(servers map[string]*config.MCPServerConfig, db *gorm.DB) (*mcpKeys, error) {
	k := &mcpKeys{
		env:    map[string]string{},
		db:     db,
		fromDB: map[string]string{},
	}
	for name, s := range servers {
		envName := s.APIKeyEnv
		if envName == "" {
			envName = defaultMCPKeyEnv(name)
		}
		if v := os.Getenv(envName); v != "" {
			k.env[name] = v
		}
	}
	if db != nil {
		m, err := store.ParseMasterKey(os.Getenv(store.MasterKeyEnv))
		switch {
		case errors.Is(err, store.ErrNoMasterKey):
		case err != nil:
			return nil, err
		default:
			k.master = m
			k.reloadNow()
		}
	}
	return k, nil
}

func (k *mcpKeys) lookup(server string) (string, string) {
	k.maybeReload()
	k.mu.RLock()
	v := k.fromDB[server]
	k.mu.RUnlock()
	if v != "" {
		return v, KeySourceDB
	}
	if v := k.env[server]; v != "" {
		return v, KeySourceEnv
	}
	return "", ""
}

func (k *mcpKeys) recheck() {
	k.lastCheck.Store(0)
}

func (k *mcpKeys) maybeReload() {
	if k.master == nil {
		return
	}
	now := time.Now().UnixNano()
	if last := k.lastCheck.Load(); now-last >= int64(mcpKeyReloadEvery) && k.lastCheck.CompareAndSwap(last, now) {
		k.reloadNow()
	}
}

func (k *mcpKeys) reloadNow() {
	if k.db == nil || k.master == nil {
		return
	}
	k.reloadMu.Lock()
	defer k.reloadMu.Unlock()
	var n int64
	if err := k.db.Model(&store.MCPServerKey{}).Count(&n).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: mcp_server_keys 확인 실패 — 이전 키 유지: %v", err))
		return
	}
	var latest []store.MCPServerKey
	if err := k.db.Select("server", "updated_at").Order("updated_at desc").Limit(1).Find(&latest).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: mcp_server_keys 확인 실패 — 이전 키 유지: %v", err))
		return
	}
	cur := dbStamp{n: n, set: true}
	if len(latest) == 1 {
		cur.max = latest[0].UpdatedAt
	}
	if k.stamp.set && k.stamp.n == cur.n && k.stamp.max.Equal(cur.max) {
		return
	}
	var rows []store.MCPServerKey
	if err := k.db.Find(&rows).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: mcp_server_keys 읽기 실패 — 이전 키 유지: %v", err))
		return
	}
	next := make(map[string]string, len(rows))
	for _, r := range rows {
		v, err := k.master.OpenMCPKey(r.Server, r.Cipher)
		if err != nil {
			log.Printf("llmgw: mcp_server_keys %s 건너뜀: %v", r.Server, err)
			continue
		}
		if v != "" {
			next[r.Server] = v
		}
	}
	k.mu.Lock()
	k.fromDB = next
	k.mu.Unlock()
	k.stamp = cur
	k.lastErr = ""
}

func (k *mcpKeys) logOnce(msg string) {
	if msg != k.lastErr {
		log.Print(msg)
		k.lastErr = msg
	}
}

type mcpUpstreamTool struct {
	origName     string
	fullName     string
	description  string
	readOnlyHint bool
	raw          map[string]any
}

type mcpCachedTools struct {
	tools     []mcpUpstreamTool
	fetchedAt time.Time
}

// MCPToolSummary 는 /admin/state 에 내보내는 MCP 도구 요약이다.
type MCPToolSummary struct {
	Name        string `json:"name"`
	OrigName    string `json:"orig_name"`
	Description string `json:"description,omitempty"`
	ReadOnly    bool   `json:"read_only"`
}

// MCPServerStatus 는 /admin/state 에 내보내는 MCP 서버 런타임 상태다.
type MCPServerStatus struct {
	URL             string           `json:"url"`
	Auth            string           `json:"auth"`
	ReadOnlyDefault bool             `json:"read_only_default"`
	KeySource       string           `json:"key_source"`
	LastOKAt        string           `json:"last_ok_at,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
	ToolCount       int              `json:"tool_count"`
	Tools           []MCPToolSummary `json:"tools"`
	ListCalls       int64            `json:"list_calls"`
	Calls           int64            `json:"calls"`
	OK              int64            `json:"ok"`
	Fail            int64            `json:"fail"`
}

type mcpServerRuntime struct {
	name      string
	cfg       *config.MCPServerConfig
	sem       chan struct{}
	fetchMu   sync.Mutex
	cacheMu   sync.RWMutex
	cache     *mcpCachedTools
	obsMu     sync.Mutex
	lastOKAt  string
	lastError string
	toolsObs  []MCPToolSummary
	listCalls atomic.Int64
	calls     atomic.Int64
	ok        atomic.Int64
	fail      atomic.Int64
}

func (rt *mcpServerRuntime) timeout() time.Duration {
	if rt.cfg.Timeout.Duration > 0 {
		return rt.cfg.Timeout.Duration
	}
	return 30 * time.Second
}

func (rt *mcpServerRuntime) acquire(ctx context.Context) (func(), error) {
	select {
	case rt.sem <- struct{}{}:
		return func() { <-rt.sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (rt *mcpServerRuntime) setErr(msg string) {
	rt.obsMu.Lock()
	rt.lastError = msg
	rt.obsMu.Unlock()
}

func (rt *mcpServerRuntime) setToolsObs(tools []mcpUpstreamTool) {
	summaries := make([]MCPToolSummary, 0, len(tools))
	for _, t := range tools {
		summaries = append(summaries, MCPToolSummary{
			Name:        t.fullName,
			OrigName:    t.origName,
			Description: t.description,
			ReadOnly:    t.readOnlyHint,
		})
	}
	rt.obsMu.Lock()
	rt.lastOKAt = time.Now().In(kstLoc).Format(logTSLayout)
	rt.lastError = ""
	rt.toolsObs = summaries
	rt.obsMu.Unlock()
}

type mcpState struct {
	keys      *mcpKeys
	servers   map[string]*mcpServerRuntime
	names     []string
	listCalls atomic.Int64
}

func newMCPState(cfg *config.Config, db *gorm.DB) (*mcpState, error) {
	keys, err := newMCPKeys(cfg.MCPServers, db)
	if err != nil {
		return nil, err
	}
	servers := make(map[string]*mcpServerRuntime, len(cfg.MCPServers))
	names := make([]string, 0, len(cfg.MCPServers))
	for name, sc := range cfg.MCPServers {
		limit := sc.MaxConcurrency
		if limit < 1 {
			limit = 1
		}
		servers[name] = &mcpServerRuntime{
			name: name,
			cfg:  sc,
			sem:  make(chan struct{}, limit),
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return &mcpState{keys: keys, servers: servers, names: names}, nil
}

func (s *mcpState) statusMap() map[string]MCPServerStatus {
	out := make(map[string]MCPServerStatus, len(s.servers))
	if s == nil {
		return out
	}
	for _, name := range s.names {
		rt := s.servers[name]
		_, keySource := s.keys.lookup(name)
		rt.obsMu.Lock()
		toolsCopy := make([]MCPToolSummary, len(rt.toolsObs))
		copy(toolsCopy, rt.toolsObs)
		lastOK := rt.lastOKAt
		lastErr := rt.lastError
		rt.obsMu.Unlock()
		auth := rt.cfg.Auth
		if auth == "" {
			auth = "bearer"
		}
		out[name] = MCPServerStatus{
			URL:             rt.cfg.URL,
			Auth:            auth,
			ReadOnlyDefault: rt.cfg.IsReadOnlyDefault(),
			KeySource:       keySource,
			LastOKAt:        lastOK,
			LastError:       lastErr,
			ToolCount:       len(toolsCopy),
			Tools:           toolsCopy,
			ListCalls:       rt.listCalls.Load(),
			Calls:           rt.calls.Load(),
			OK:              rt.ok.Load(),
			Fail:            rt.fail.Load(),
		}
	}
	return out
}

func mcpServerAllowed(allowed []string, server string) bool {
	if len(allowed) == 0 {
		return false
	}
	for _, s := range allowed {
		if s == "*" || s == server {
			return true
		}
	}
	return false
}

// mcpToolAllowed 는 권한 판정 순서대로 도구 노출/호출 허용 여부를 판단한다:
//  1. 서버가 mcp_servers 에 없으면 거부
//  2. mcp_tools 의 '!' 패턴에 걸리면 거부
//  3. mcp_tools 의 허용 패턴에 걸리면 허용
//  4. 패턴이 없거나 걸리지 않으면, read_only_default == false 이거나 readOnlyHint == true 일 때만 허용
func mcpToolAllowed(allowedServers, toolPatterns []string, server, fullName string, readOnlyDefault, readOnlyHint bool) bool {
	if !mcpServerAllowed(allowedServers, server) {
		return false
	}
	for _, pat := range toolPatterns {
		if neg, ok := strings.CutPrefix(pat, "!"); ok {
			neg = strings.TrimSpace(neg)
			if neg != "" && config.MatchModel(neg, fullName) {
				return false
			}
		}
	}
	for _, pat := range toolPatterns {
		if !strings.HasPrefix(pat, "!") {
			pos := strings.TrimSpace(pat)
			if pos != "" && config.MatchModel(pos, fullName) {
				return true
			}
		}
	}
	if !readOnlyDefault {
		return true
	}
	return readOnlyHint
}

type mcpRPCReq struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func writeJSONRPCOK(w http.ResponseWriter, id json.RawMessage, result any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	})
}

func writeJSONRPCErr(w http.ResponseWriter, id json.RawMessage, code int, msg string) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]any{
			"code":    code,
			"message": msg,
		},
	})
}

// handleMCP 는 POST /mcp JSON-RPC 2.0 엔드포인트다.
func (g *Gateway) handleMCP(w http.ResponseWriter, r *http.Request, client string) {
	maxBytes := int64(g.cfg.Server.MaxRequestBytes)
	if maxBytes <= 0 {
		maxBytes = 16 << 20
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	if err != nil {
		writeJSONRPCErr(w, nil, mcpErrInvalidRequest, "request body too large")
		return
	}
	var req mcpRPCReq
	if err := json.Unmarshal(body, &req); err != nil {
		writeJSONRPCErr(w, nil, mcpErrParse, "Parse error")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		writeJSONRPCErr(w, req.ID, mcpErrInvalidRequest, "Invalid Request")
		return
	}
	if req.Method == "notifications/initialized" || strings.HasPrefix(req.Method, "notifications/") || len(req.ID) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	switch req.Method {
	case "initialize":
		g.handleMCPInitialize(w, req.ID, req.Params)
	case "ping":
		writeJSONRPCOK(w, req.ID, map[string]any{})
	case "tools/list":
		g.handleMCPToolsList(w, r, client, req.ID)
	case "tools/call":
		g.handleMCPToolsCall(w, r, client, req.ID, req.Params)
	default:
		writeJSONRPCErr(w, req.ID, mcpErrMethodNotFound, "Method not found")
	}
}

func (g *Gateway) handleMCPInitialize(w http.ResponseWriter, id, rawParams json.RawMessage) {
	var params struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(rawParams, &params)
	version := latestMCPProtocolVersion
	if slices.Contains(supportedMCPProtocolVersions, params.ProtocolVersion) {
		version = params.ProtocolVersion
	}
	writeJSONRPCOK(w, id, map[string]any{
		"protocolVersion": version,
		"capabilities":    map[string]any{"tools": map[string]any{}},
		"serverInfo":      map[string]string{"name": "llmgw", "version": "go"},
	})
}

func (g *Gateway) clientMCPPermissions(client string) (servers, tools []string, entry *clientEntry) {
	if client == "" {
		// 인증 없는 로컬 모드: 설정된 모든 서버·도구 허용
		return []string{"*"}, nil, nil
	}
	entry = g.clients.get(client)
	if entry == nil || entry.cfg == nil {
		return nil, nil, nil
	}
	return entry.cfg.MCPServers, entry.cfg.MCPTools, entry
}

func (g *Gateway) handleMCPToolsList(w http.ResponseWriter, r *http.Request, client string, id json.RawMessage) {
	g.mcp.listCalls.Add(1)
	allowedServers, toolPatterns, _ := g.clientMCPPermissions(client)
	if len(allowedServers) == 0 {
		writeJSONRPCOK(w, id, map[string]any{"tools": []any{}})
		return
	}

	var targets []*mcpServerRuntime
	for _, name := range g.mcp.names {
		if mcpServerAllowed(allowedServers, name) {
			rt := g.mcp.servers[name]
			rt.listCalls.Add(1)
			targets = append(targets, rt)
		}
	}
	if len(targets) == 0 {
		writeJSONRPCOK(w, id, map[string]any{"tools": []any{}})
		return
	}

	results := make([][]mcpUpstreamTool, len(targets))
	errs := make([]error, len(targets))
	var wg sync.WaitGroup
	for i, rt := range targets {
		wg.Add(1)
		go func(idx int, srv *mcpServerRuntime) {
			defer wg.Done()
			results[idx], errs[idx] = g.fetchMCPServerTools(r.Context(), srv, false)
		}(i, rt)
	}
	wg.Wait()

	outTools := make([]map[string]any, 0)
	for i, rt := range targets {
		if errs[i] != nil {
			log.Printf("llmgw: MCP tools/list 업스트림 %s 실패: %v", rt.name, errs[i])
			continue
		}
		roDefault := rt.cfg.IsReadOnlyDefault()
		for _, t := range results[i] {
			if mcpToolAllowed(allowedServers, toolPatterns, rt.name, t.fullName, roDefault, t.readOnlyHint) {
				outTools = append(outTools, t.raw)
			}
		}
	}
	writeJSONRPCOK(w, id, map[string]any{"tools": outTools})
}

func (g *Gateway) handleMCPToolsCall(w http.ResponseWriter, r *http.Request, client string, id, rawParams json.RawMessage) {
	t0 := time.Now()
	var params struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(rawParams, &params); err != nil || params.Name == "" {
		writeJSONRPCErr(w, id, mcpErrInvalidParams, "Invalid params: missing tool name")
		return
	}
	if len(params.Arguments) == 0 {
		params.Arguments = json.RawMessage("{}")
	}
	argsRaw := string(params.Arguments)
	masked, _ := g.masker.Mask(argsRaw)
	maskedInput := truncateBody(masked)

	allowedServers, toolPatterns, entry := g.clientMCPPermissions(client)
	fullName := params.Name
	serverName, origTool, ok := strings.Cut(fullName, "__")
	if !ok || serverName == "" || origTool == "" {
		g.writeMCPLog(r, entry, client, "", fullName, fullName, maskedInput, false, time.Since(t0), 0, "forbidden", "tool not allowed", "", "")
		writeJSONRPCErr(w, id, mcpErrToolNotAllowed, "tool not allowed")
		return
	}

	rt := g.mcp.servers[serverName]
	if rt == nil || !mcpServerAllowed(allowedServers, serverName) {
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), 0, "forbidden", "tool not allowed", "", "")
		writeJSONRPCErr(w, id, mcpErrToolNotAllowed, "tool not allowed")
		return
	}

	readOnlyHint := g.lookupMCPReadOnlyHint(r.Context(), rt, origTool)
	if !mcpToolAllowed(allowedServers, toolPatterns, serverName, fullName, rt.cfg.IsReadOnlyDefault(), readOnlyHint) {
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), 0, "forbidden", "tool not allowed", "", "")
		writeJSONRPCErr(w, id, mcpErrToolNotAllowed, "tool not allowed")
		return
	}

	tc := []toolCall{
		{Name: fullName, Args: argsRaw},
		{Name: origTool, Args: argsRaw},
	}
	cmds := joinNames(callsCommands(tc), commandsMax)
	polMode, polSnap := toolpolicy.Observe, (*policySnapshot)(nil)
	if g.policies != nil {
		polMode, polSnap = g.policies.forClient(client)
	}
	if why := checkMCPBlocked(polMode, polSnap, tc, origTool, params.Arguments); why != "" {
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), 0, "forbidden", why, "blocked", cmds)
		writeJSONRPCErr(w, id, mcpErrToolNotAllowed, why)
		return
	}
	polLabel := ""
	if polMode == toolpolicy.Guide || polMode == toolpolicy.Block {
		polLabel = polMode
	}

	waitStart := time.Now()
	if entry != nil {
		rel, err := entry.gate.Acquire(r.Context())
		if err != nil {
			msg := fmt.Sprintf("client %s 한도 초과: %v", client, err)
			g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), time.Since(waitStart), "client_limit", msg, polLabel, cmds)
			writeJSONRPCErr(w, id, mcpErrToolNotAllowed, msg)
			return
		}
		defer rel()
	}
	srvCtx, cancel := context.WithTimeout(r.Context(), rt.timeout())
	defer cancel()
	srvRel, err := rt.acquire(srvCtx)
	if err != nil {
		msg := fmt.Sprintf("MCP 업스트림 %s 동시 요청 대기 시간 초과", rt.name)
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), time.Since(waitStart), "timeout", msg, polLabel, cmds)
		writeJSONRPCErr(w, id, mcpErrToolNotAllowed, msg)
		return
	}
	defer srvRel()
	waitDur := time.Since(waitStart)

	rt.calls.Add(1)
	callPayload := map[string]any{
		"jsonrpc": "2.0",
		"id":      json.RawMessage(id),
		"method":  "tools/call",
		"params": map[string]any{
			"name":      origTool,
			"arguments": json.RawMessage(params.Arguments),
		},
	}
	rpcResp, reason, errMsg := g.callMCPUpstream(srvCtx, rt, callPayload)
	if reason != "" {
		rt.fail.Add(1)
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), waitDur, reason, errMsg, polLabel, cmds)
		writeJSONRPCOK(w, id, map[string]any{
			"isError": true,
			"content": []map[string]any{{"type": "text", "text": errMsg}},
		})
		return
	}

	if errObj, hasErr := rpcResp["error"].(map[string]any); hasErr && errObj != nil {
		rt.fail.Add(1)
		msg, _ := errObj["message"].(string)
		if msg == "" {
			msg = "upstream error"
		}
		g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, false, time.Since(t0), waitDur, "other", msg, polLabel, cmds)
		writeJSONRPCOK(w, id, map[string]any{
			"isError": true,
			"content": []map[string]any{{"type": "text", "text": msg}},
		})
		return
	}

	result, _ := rpcResp["result"].(map[string]any)
	if result == nil {
		result = map[string]any{}
	}
	isErr, _ := result["isError"].(bool)
	if isErr {
		rt.fail.Add(1)
	} else {
		rt.ok.Add(1)
	}
	if polMode == toolpolicy.Guide && polSnap != nil && polSnap.guide != "" {
		prependGuideToMCPResult(result, polSnap.guide)
	}
	errText := ""
	failReason := ""
	if isErr {
		errText = "MCP tool returned isError"
		failReason = "other"
	}
	g.writeMCPLog(r, entry, client, serverName, origTool, fullName, maskedInput, !isErr, time.Since(t0), waitDur, failReason, errText, polLabel, cmds)
	writeJSONRPCOK(w, id, result)
}

func prependGuideToMCPResult(result map[string]any, guide string) {
	arr, ok := result["content"].([]any)
	if !ok {
		result["content"] = []any{map[string]any{"type": "text", "text": guide}}
		return
	}
	result["content"] = append([]any{map[string]any{"type": "text", "text": guide}}, arr...)
}

func checkMCPBlocked(mode string, snap *policySnapshot, tc []toolCall, origTool string, rawArgs json.RawMessage) string {
	var parsedArgs any
	_ = json.Unmarshal(rawArgs, &parsedArgs)
	if sqlReason := detectDestructiveSQL(origTool, parsedArgs); sqlReason != "" {
		return "[llmgw 도구 정책] 위험한 SQL 쿼리가 포함되어 실행을 차단했습니다: " + sqlReason
	}
	if mode == toolpolicy.Block && snap != nil {
		invs := callsInvocations(tc)
		argTokens := collectMCPArgTokens(parsedArgs)
		invs = append(invs, toolpolicy.Invocation{Name: origTool, Args: argTokens})
		if len(tc) > 0 {
			invs = append(invs, toolpolicy.Invocation{Name: tc[0].Name, Args: argTokens})
		}
		if blocked := snap.ix.Blocks(invs); len(blocked) > 0 {
			return toolpolicy.Notice(blocked)
		}
	}
	return ""
}

func collectMCPArgTokens(v any) []string {
	var out []string
	switch x := v.(type) {
	case string:
		out = append(out, strings.Fields(x)...)
	case map[string]any:
		for _, val := range x {
			out = append(out, collectMCPArgTokens(val)...)
		}
	case []any:
		for _, val := range x {
			out = append(out, collectMCPArgTokens(val)...)
		}
	}
	return out
}

func detectDestructiveSQL(origTool string, args any) string {
	var texts []string
	switch x := args.(type) {
	case map[string]any:
		isSQLTool := strings.EqualFold(origTool, "query") || strings.EqualFold(origTool, "execute") || strings.EqualFold(origTool, "sql")
		for k, v := range x {
			kl := strings.ToLower(k)
			if kl == "sql" || kl == "query" || kl == "statement" || isSQLTool {
				if s, ok := v.(string); ok {
					texts = append(texts, s)
				}
			}
		}
	case string:
		texts = append(texts, x)
	}
	for _, raw := range texts {
		for _, stmt := range strings.Split(raw, ";") {
			var tokens []string
			for _, tok := range strings.Fields(stmt) {
				tok = strings.Trim(tok, "()\"'`")
				if tok != "" {
					tokens = append(tokens, strings.ToUpper(tok))
				}
			}
			if len(tokens) == 0 {
				continue
			}
			switch tokens[0] {
			case "DROP":
				return "DROP 문은 허용되지 않습니다"
			case "TRUNCATE":
				return "TRUNCATE 문은 허용되지 않습니다"
			case "DELETE":
				if !slices.Contains(tokens, "WHERE") {
					return "WHERE 절이 없는 DELETE 문은 허용되지 않습니다"
				}
			}
		}
	}
	return ""
}

func (g *Gateway) lookupMCPReadOnlyHint(ctx context.Context, rt *mcpServerRuntime, origTool string) bool {
	tools, err := g.fetchMCPServerTools(ctx, rt, false)
	if err != nil {
		return false
	}
	for _, t := range tools {
		if t.origName == origTool {
			return t.readOnlyHint
		}
	}
	return false
}

func (g *Gateway) fetchMCPServerTools(ctx context.Context, rt *mcpServerRuntime, force bool) ([]mcpUpstreamTool, error) {
	ttl := rt.cfg.ListCacheTTL.Duration
	if !force && ttl > 0 {
		rt.cacheMu.RLock()
		c := rt.cache
		rt.cacheMu.RUnlock()
		if c != nil && time.Since(c.fetchedAt) < ttl {
			return c.tools, nil
		}
	}

	rt.fetchMu.Lock()
	defer rt.fetchMu.Unlock()

	if !force && ttl > 0 {
		rt.cacheMu.RLock()
		c := rt.cache
		rt.cacheMu.RUnlock()
		if c != nil && time.Since(c.fetchedAt) < ttl {
			return c.tools, nil
		}
	}

	srvCtx, cancel := context.WithTimeout(ctx, rt.timeout())
	defer cancel()
	rel, err := rt.acquire(srvCtx)
	if err != nil {
		msg := fmt.Sprintf("MCP 업스트림 %s 동시 요청 대기 시간 초과", rt.name)
		rt.setErr(msg)
		return nil, errors.New(msg)
	}
	defer rel()

	var allTools []mcpUpstreamTool
	cursor := ""
	for page := 0; page < mcpMaxListPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		reqBody := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/list",
			"params":  params,
		}
		rpcResp, reason, errMsg := g.callMCPUpstream(srvCtx, rt, reqBody)
		if reason != "" {
			rt.setErr(errMsg)
			return nil, errors.New(errMsg)
		}
		if errObj, ok := rpcResp["error"].(map[string]any); ok && errObj != nil {
			msg, _ := errObj["message"].(string)
			if msg == "" {
				msg = "upstream error"
			}
			rt.setErr(msg)
			return nil, errors.New(msg)
		}
		result, _ := rpcResp["result"].(map[string]any)
		if arr, ok := result["tools"].([]any); ok {
			for _, item := range arr {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				origName, _ := m["name"].(string)
				if origName == "" {
					continue
				}
				fullName := rt.name + "__" + origName
				desc, _ := m["description"].(string)
				roHint := false
				if ann, ok := m["annotations"].(map[string]any); ok {
					roHint, _ = ann["readOnlyHint"].(bool)
				}
				rewritten := make(map[string]any, len(m))
				for k, v := range m {
					rewritten[k] = v
				}
				rewritten["name"] = fullName
				allTools = append(allTools, mcpUpstreamTool{
					origName:     origName,
					fullName:     fullName,
					description:  desc,
					readOnlyHint: roHint,
					raw:          rewritten,
				})
			}
		}
		nextCursor, _ := result["nextCursor"].(string)
		if nextCursor == "" {
			break
		}
		cursor = nextCursor
	}

	rt.setToolsObs(allTools)
	if ttl > 0 {
		rt.cacheMu.Lock()
		rt.cache = &mcpCachedTools{tools: allTools, fetchedAt: time.Now()}
		rt.cacheMu.Unlock()
	} else {
		rt.cacheMu.Lock()
		rt.cache = nil
		rt.cacheMu.Unlock()
	}
	return allTools, nil
}

func (g *Gateway) callMCPUpstream(ctx context.Context, rt *mcpServerRuntime, payload any) (map[string]any, string, string) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, "validation", err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rt.cfg.URL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, "network", fmt.Sprintf("MCP 업스트림 %s 요청 생성 실패", rt.name)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	auth := rt.cfg.Auth
	if auth == "" {
		auth = "bearer"
	}
	switch auth {
	case "none":
	case "bearer":
		tok, _ := g.mcp.keys.lookup(rt.name)
		if tok == "" {
			return nil, "no_key", fmt.Sprintf("MCP 서버 %s 토큰 없음", rt.name)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	case "header":
		tok, _ := g.mcp.keys.lookup(rt.name)
		if tok == "" {
			return nil, "no_key", fmt.Sprintf("MCP 서버 %s 토큰 없음", rt.name)
		}
		req.Header.Set(strings.TrimSpace(rt.cfg.AuthHeader), tok)
	}

	resp, err := g.hc.Do(req)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return nil, "timeout", fmt.Sprintf("MCP 업스트림 %s 타임아웃", rt.name)
		}
		return nil, "network", fmt.Sprintf("MCP 업스트림 %s 연결 실패", rt.name)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, mcpMaxUpstreamBytes+1))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err) {
			return nil, "timeout", fmt.Sprintf("MCP 업스트림 %s 응답 읽기 타임아웃", rt.name)
		}
		return nil, "network", fmt.Sprintf("MCP 업스트림 %s 응답 읽기 실패", rt.name)
	}
	if len(respBytes) > mcpMaxUpstreamBytes {
		return nil, "validation", fmt.Sprintf("MCP 업스트림 %s 응답 크기 초과 (%d > %d)", rt.name, len(respBytes), mcpMaxUpstreamBytes)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		reason := "upstream_4xx"
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			reason = "rate_limited"
		case resp.StatusCode == http.StatusRequestTimeout:
			reason = "timeout"
		case resp.StatusCode >= 500:
			reason = "upstream_5xx"
		}
		return nil, reason, fmt.Sprintf("MCP 업스트림 %s HTTP %d", rt.name, resp.StatusCode)
	}

	ctype := strings.ToLower(resp.Header.Get("Content-Type"))
	var parsed map[string]any
	if strings.Contains(ctype, "text/event-stream") {
		parsed = parseMCPSSEJSONRPC(respBytes)
		if parsed == nil {
			return nil, "validation", fmt.Sprintf("MCP 업스트림 %s 스트림 JSON-RPC 응답 없음", rt.name)
		}
	} else {
		if err := json.Unmarshal(respBytes, &parsed); err != nil || parsed == nil {
			return nil, "validation", fmt.Sprintf("MCP 업스트림 %s JSON 응답 오류", rt.name)
		}
	}
	return parsed, "", ""
}

func parseMCPSSEJSONRPC(b []byte) map[string]any {
	var last map[string]any
	scanner := bufio.NewScanner(bytes.NewReader(b))
	scanner.Buffer(make([]byte, 0, 64*1024), mcpMaxUpstreamBytes)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			data = strings.TrimSpace(data)
			var obj map[string]any
			if json.Unmarshal([]byte(data), &obj) == nil {
				if _, hasRes := obj["result"]; hasRes {
					last = obj
				} else if _, hasErr := obj["error"]; hasErr {
					last = obj
				}
			}
		}
	}
	return last
}

func (g *Gateway) writeMCPLog(
	r *http.Request,
	entry *clientEntry,
	client, server, origTool, fullName, maskedInput string,
	ok bool,
	latency, wait time.Duration,
	reason, errMsg, policy, cmds string,
) {
	if entry != nil && entry.stats != nil {
		entry.stats.Calls.Add(1)
		switch {
		case ok:
			entry.stats.OK.Add(1)
		case reason == "forbidden" || reason == "client_limit":
			entry.stats.Rejected.Add(1)
		default:
			entry.stats.Fail.Add(1)
		}
	}
	if g.log == nil {
		return
	}
	route := "mcp"
	if server != "" {
		route = "mcp:" + server
	}
	steps := 0
	if server != "" {
		steps = 1
	}
	who := callerFrom(r.Context())
	g.log.write(logLine{
		RequestID: requestID(r.Context()),
		TS:        time.Now().In(kstLoc).Format(logTSLayout),
		Client:    client,
		Route:     route,
		Kind:      "mcp",
		Provider:  server,
		Model:     origTool,
		OK:        ok,
		LatencyMS: latency.Milliseconds(),
		WaitMS:    wait.Milliseconds(),
		Steps:     steps,
		Error:     errMsg,
		IP:        who.IP,
		UserAgent: who.UserAgent,
		Session:   who.Session,
		ToolCalls: fullName,
		Commands:  cmds,
		Policy:    policy,
		Reason:    reason,
		Input:     maskedInput,
		Output:    "", // 출력 본문은 저장하지 않는다
	})
}

func (g *Gateway) refreshMCPAll(ctx context.Context, target string) map[string]MCPServerStatus {
	g.mcp.keys.recheck()
	var targets []*mcpServerRuntime
	for _, name := range g.mcp.names {
		if target == "" || target == name {
			rt := g.mcp.servers[name]
			rt.listCalls.Add(1)
			targets = append(targets, rt)
		}
	}
	var wg sync.WaitGroup
	for _, rt := range targets {
		wg.Add(1)
		go func(srv *mcpServerRuntime) {
			defer wg.Done()
			_, _ = g.fetchMCPServerTools(ctx, srv, true)
		}(rt)
	}
	wg.Wait()
	return g.mcp.statusMap()
}

func (g *Gateway) adminMCPRefresh(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		target := strings.TrimSpace(r.URL.Query().Get("server"))
		writeJSON(w, http.StatusOK, map[string]any{"mcp_servers": g.refreshMCPAll(r.Context(), target)})
	}
}
