package gateway

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/leeyudok/llmgw/toolpolicy"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gate"
)

// Handler 는 OpenAI 호환 HTTP 핸들러다. 요청의 model 에 라우트 이름을 넣으면 그 체인으로 호출한다.
// model 에 <provider> 또는 <provider>/<model> 을 넣으면 라우트 대신 그 provider 를 직접 부른다(resolveDirect).
//
//	POST /v1/chat/completions              {"model":"<route>|<provider>[/<model>]","messages":[...]}  kind = chat 라우트
//	POST /v1/responses                     {"model":"<route>|<provider>[/<model>]",...}  OpenAI Responses API 중계(라우트 체인 또는 provider 직접)
//	POST /v1/embeddings                    {"model":"<route>","input":...}           kind = embeddings 라우트
//	GET  /v1/models                        호출자가 쓸 수 있는 라우트(kind 포함) + 직접 부를 수 있는 provider 목록
//	ANY  /passthrough/{provider}/{path...} provider API 그대로 중계(키·한도·대기열은 게이트웨이가 적용)
//	GET  /stats                            provider·client 별 상태
//	GET  /healthz
//
// clients 나 server.clients_file 이 설정돼 있으면 Authorization: Bearer <client key> 로 호출자를 식별하고,
// 둘 다 없으면 인증 없이 모든 라우트를 연다(127.0.0.1 바인드 전제). clients 가 있는데 키 환경변수가 비어 있으면
// 그 클라이언트는 인증할 수 없을 뿐 서버가 열리지는 않는다 — 기동 전에 CheckClientKeys 로 확인한다.
func (g *Gateway) Handler() http.Handler {
	auth := newAuthenticator(g.cfg.Clients, g.clients)
	auth.onFail = func(r *http.Request) { g.recordDenied(r.Context(), ReasonAuth, "인증 실패") }
	admit := newInflight(g.cfg.Server.MaxInflight)
	g.inflightGauge = admit
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	// 콘솔 전용 라이브 상태(llmgw#26). LLMGW_ADMIN_TOKEN 이 비면 열지 않는다. nginx 는 /v1·/passthrough 만 중계하므로 밖에서 닿지 않는다.
	if tok := os.Getenv(AdminTokenEnv); tok != "" {
		mux.HandleFunc("GET /admin/state", g.adminState(tok, admit))
		mux.HandleFunc("POST /admin/providers/{name}/{op}", g.adminProviderOp(tok)) // 수동 조작(llmgw#1)
		mux.HandleFunc("POST /admin/reload", g.adminReload(tok))
		mux.HandleFunc("POST /admin/mcp/refresh", g.adminMCPRefresh(tok))
	}
	mux.HandleFunc("GET /stats", g.guard(auth.wrap(g.handleStats)))
	mux.HandleFunc("GET /v1/models", g.guard(auth.wrap(func(w http.ResponseWriter, _ *http.Request, client string) {
		writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": g.models(client)})
	})))
	// guard(호출처·IP 차단)가 맨 바깥 — 막힌 IP 는 동시 요청 한도 자리도 차지하지 않는다.
	mux.HandleFunc("POST /v1/chat/completions", withRequestID(g.guard(admit.wrap(auth.wrap(g.handleChat)))))
	mux.HandleFunc("POST /v1/responses", g.guard(admit.wrap(auth.wrap(g.handleResponses))))
	mux.HandleFunc("POST /v1/embeddings", g.guard(admit.wrap(auth.wrap(g.handleEmbeddings))))
	mux.HandleFunc("/passthrough/{provider}/{path...}", g.guard(admit.wrap(auth.wrap(g.handlePassthrough))))
	mux.HandleFunc("POST /mcp", withRequestID(g.guard(admit.wrap(auth.wrap(g.handleMCP)))))
	mux.HandleFunc("GET /mcp", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "POST")
		writeErr(w, http.StatusMethodNotAllowed, "method not allowed")
	})
	return mux
}

// inflight 는 서버가 동시에 붙잡는 요청 수를 제한한다. 넘치면 본문을 읽기 전에 503 으로 돌려보낸다.
// 대기열에서 기다리는 요청도 본문을 메모리에 들고 있으므로, 이 상한이 곧 요청 본문이 쓰는 메모리의 상한이다.
type inflight struct {
	limit int64 // 0 이하면 무제한
	n     atomic.Int64
	shed  atomic.Int64 // 503 으로 돌려보낸 수
}

func newInflight(limit int) *inflight { return &inflight{limit: int64(limit)} }

func (f *inflight) wrap(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if n := f.n.Add(1); f.limit > 0 && n > f.limit {
			f.n.Add(-1)
			f.shed.Add(1)
			w.Header().Set("Retry-After", "1")
			writeErr(w, http.StatusServiceUnavailable, "게이트웨이 동시 요청 한도(server.max_inflight) 초과")
			return
		}
		defer f.n.Add(-1)
		h(w, r)
	}
}

// handleStats는 인증된 클라이언트에 자신의 사용량과 접근 가능한 공급자 상태만 돌려준다.
func (g *Gateway) handleStats(w http.ResponseWriter, _ *http.Request, client string) {
	providers, clients := g.Stats(), g.ClientStats()
	if client != "" {
		reachable := make(map[string]bool)
		if entry := g.clients.get(client); entry != nil {
			cfg := entry.cfg
			for name := range providers {
				if cfg.AllowsPassthrough(name) {
					reachable[name] = true
				}
			}
			for name, route := range g.cfg.Routes {
				if cfg.Allows(name) {
					for _, step := range route.Steps {
						reachable[step.Provider] = true
					}
				}
			}
			if !cfg.ExternalAllowed() {
				for name, provider := range g.cfg.Providers {
					if provider.External {
						delete(reachable, name)
					}
				}
			}
		}
		for name := range providers {
			if !reachable[name] {
				delete(providers, name)
			}
		}
		for name := range clients {
			if name != client {
				delete(clients, name)
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"providers": providers, "clients": clients, "memory": g.MemoryStats()})
}

// models 는 /v1/models 목록이다. 호출자가 쓸 수 있는 라우트(이름순)와, 직접 부를 수 있는 provider 마다
// <provider>·<provider>/<기본 model> 두 항목(kind = "provider")을 준다. 직접 부를 수 있는 provider 는
// passthrough 목록에 있고(인증 없는 서버면 전부), 외부 차단 클라이언트면 external 이 아닌 것이다.
// provider 와 이름이 같은 라우트는 provider 직접 지정이 우선이라 라우트로는 싣지 않는다.
func (g *Gateway) models(client string) []map[string]any {
	var c *config.ClientConfig
	if client != "" {
		e := g.clients.get(client)
		if e == nil {
			return []map[string]any{} // 인증 뒤 clients_file 에서 빠졌다
		}
		c = e.cfg
	}
	names := g.Routes()
	sort.Strings(names)
	data := make([]map[string]any, 0, len(names)+2*len(g.cfg.Providers))
	for _, n := range names {
		if _, shadowed := g.cfg.Providers[n]; shadowed || (c != nil && !c.Allows(n)) {
			continue
		}
		data = append(data, map[string]any{"id": n, "object": "model", "owned_by": "llmgw", "kind": g.cfg.Routes[n].Kind})
	}
	provs := make([]string, 0, len(g.cfg.Providers))
	for n := range g.cfg.Providers {
		provs = append(provs, n)
	}
	sort.Strings(provs)
	for _, n := range provs {
		p := g.cfg.Providers[n]
		if c != nil && (!c.AllowsPassthrough(n) || (p.External && !c.ExternalAllowed())) {
			continue
		}
		item := func(id string) map[string]any {
			return map[string]any{"id": id, "object": "model", "owned_by": "llmgw", "kind": "provider", "provider": n}
		}
		data = append(data, item(n))
		if p.Model != "" {
			data = append(data, item(n+"/"+p.Model))
		}
	}
	return data
}

// authenticator 는 Bearer 키를 클라이언트 이름으로 바꾼다. 설정 파일 client 는 환경변수의 키와,
// clients_file 의 동적 client 는 키의 sha256 과 상수 시간으로 비교한다.
type authenticator struct {
	open   bool              // clients 도 clients_file 도 없을 때만 인증 없이 연다
	keys   map[string]string // 설정 파일 client → key
	reg    *clientRegistry
	onFail func(*http.Request) // 401 로 거절할 때(요청 로그에 남긴다, llmgw#20)
}

func newAuthenticator(clients map[string]*config.ClientConfig, reg *clientRegistry) *authenticator {
	a := &authenticator{open: len(clients) == 0 && !reg.fileBacked(), keys: map[string]string{}, reg: reg}
	for name, c := range clients {
		if k := os.Getenv(c.APIKeyEnv); k != "" {
			a.keys[name] = k
		}
	}
	return a
}

func (a *authenticator) wrap(h func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.open {
			h(w, r, "")
			return
		}
		a.reg.maybeReload() // clients_file 이 바뀌었으면 새 키로 인증한다(최대 2초에 한 번 stat)
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		for name, k := range a.keys {
			if subtle.ConstantTimeCompare([]byte(got), []byte(k)) == 1 {
				h(w, r, name)
				return
			}
		}
		if name, ok := a.reg.authenticate(got); ok {
			h(w, r, name)
			return
		}
		if a.onFail != nil {
			a.onFail(r)
		}
		writeErr(w, http.StatusUnauthorized, "unauthorized")
	}
}

// CheckClientKeys 는 clients 의 api_key_env 가 모두 채워져 있는지 확인한다. 서버 모드 기동 전에 부른다.
// clients_file 의 동적 client 는 키 해시를 파일에 들고 있으므로 여기서 보지 않는다.
func (g *Gateway) CheckClientKeys() error {
	var missing []string
	for name, c := range g.cfg.Clients {
		if os.Getenv(c.APIKeyEnv) == "" {
			missing = append(missing, name+"("+c.APIKeyEnv+")")
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return errors.New("client 키 환경변수가 비어 있음: " + strings.Join(missing, ", "))
}

func (g *Gateway) handleChat(w http.ResponseWriter, r *http.Request, client string) {
	var in struct {
		Model          string          `json:"model"`
		Messages       []Message       `json:"messages"`
		MaxTokens      int             `json:"max_tokens"`
		Temperature    *float64        `json:"temperature"`
		Stream         bool            `json:"stream"`
		ResponseFormat json.RawMessage `json:"response_format"`
		// 도구 호출(llmgw#86) — 그대로 provider 에 싣는다
		Tools             json.RawMessage `json:"tools"`
		ToolChoice        json.RawMessage `json:"tool_choice"`
		ParallelToolCalls *bool           `json:"parallel_tool_calls"`
		// 이미지 출력(llmgw#101) — images = true provider 에만 싣는다
		Modalities  []string        `json:"modalities"`
		ImageConfig json.RawMessage `json:"image_config"`
		// 호출자의 추론 설정 — reasoning=inherit step 이 따른다.
		ReasoningEffort    string `json:"reasoning_effort"`
		ChatTemplateKwargs struct {
			EnableThinking *bool `json:"enable_thinking"`
		} `json:"chat_template_kwargs"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(g.cfg.Server.MaxRequestBytes))).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("요청 본문이 server.max_request_bytes(%d) 초과", tooBig.Limit))
			return
		}
		writeErr(w, http.StatusBadRequest, "요청 JSON: "+err.Error())
		return
	}
	req := Request{
		Client: client, Route: in.Model, Messages: in.Messages, MaxTokens: in.MaxTokens,
		Temperature: in.Temperature, ResponseFormat: in.ResponseFormat,
		NoExternal: isTrue(r.Header.Get("X-LLMGW-No-External")),
		Reasoning:  normalizeReasoning(in.ReasoningEffort),
		Modalities: in.Modalities,
	}
	if len(in.ImageConfig) > 0 && string(in.ImageConfig) != "null" {
		req.ImageConfig = in.ImageConfig
	}
	if in.Stream && wantsImages(&req) {
		writeErr(w, http.StatusBadRequest, "이미지 출력(modalities 에 image)은 stream 을 지원하지 않음 — stream=false 로 보내세요")
		return
	}
	if hasTools(in.Tools) {
		req.Tools, req.ToolChoice, req.ParallelToolCalls = in.Tools, in.ToolChoice, in.ParallelToolCalls
	}
	if et := in.ChatTemplateKwargs.EnableThinking; et != nil && req.Reasoning == "" {
		req.Reasoning = map[bool]string{true: "on", false: "off"}[*et]
	}
	// 에이전트 도구 정책(llmgw#92): guide·block 클라이언트의 도구 선언 요청에 카탈로그 지침을 넣는다.
	pctx, note := g.applyPolicy(r.Context(), client, hasTools(req.Tools))
	if note != nil {
		r = r.WithContext(pctx)
		req.Messages = injectChatGuide(req.Messages, note.snap.guideFor(note.mode))
	}
	ctx, done := g.track(r.Context(), client, in.Model, "chat", in.Stream) // 진행 중 목록(llmgw#26)
	defer done()
	r = r.WithContext(ctx)
	if in.Stream {
		g.serveStream(w, r, req)
		return
	}
	var waited int64
	resp, err := g.callChat(r.Context(), req, &waited)
	if err != nil {
		g.writeCallErr(w, err)
		return
	}
	if note != nil && note.mode == toolpolicy.Block {
		cp := *resp // 캐시가 같은 응답을 들고 있을 수 있어 사본을 바꾼다
		if blockChatResponse(note, &cp) {
			resp = &cp
		}
	}
	label := in.Model // 응답의 llmgw.route — provider 직접 지정이면 provider:<name>
	if name, _, ok := g.resolveDirect(in.Model); ok {
		label = directPrefix + name
	}
	setMetaHeaders(w, resp)
	w.Header().Set("X-LLMGW-Wait-Ms", strconv.FormatInt(waited, 10))
	finish := resp.FinishReason
	if finish == "" {
		finish = "stop"
	}
	msg := map[string]any{"role": "assistant", "content": resp.Content, "reasoning_content": resp.Reasoning}
	if len(resp.Images) > 0 {
		msg["images"] = resp.Images // OpenRouter 형식 그대로(llmgw#101)
	}
	if len(resp.ToolCalls) > 0 {
		msg["tool_calls"] = resp.ToolCalls // OpenAI 처럼 도구 호출만 있으면 content 는 null
		if resp.Content == "" {
			msg["content"] = nil
		}
	}
	usage := map[string]any{
		"prompt_tokens": resp.Usage.PromptTokens, "completion_tokens": resp.Usage.CompletionTokens,
		"total_tokens": resp.Usage.PromptTokens + resp.Usage.CompletionTokens,
	}
	if resp.Usage.Cost > 0 {
		usage["cost"] = resp.Usage.Cost // provider 가 알려 준 비용(USD, OpenRouter, llmgw#101)
	}
	if resp.Usage.CachedTokens > 0 {
		usage["prompt_tokens_details"] = map[string]any{"cached_tokens": resp.Usage.CachedTokens} // 프롬프트 캐시 적중(llmgw#106)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":      "llmgw-" + time.Now().Format("20060102150405.000000"),
		"object":  "chat.completion",
		"created": time.Now().Unix(),
		"model":   resp.Model,
		"choices": []map[string]any{{
			"index":         0,
			"finish_reason": finish,
			"message":       msg,
		}},
		"usage": usage,
		"llmgw": map[string]any{"route": label, "provider": resp.Provider, "cached": resp.Cached, "attempts": resp.Attempts},
	})
}

// handleEmbeddings 는 OpenAI 호환 /v1/embeddings 다. model 에 embeddings 라우트 이름을 넣는다.
// provider 의 data 배열을 그대로 돌려주고, 처리 provider·시도 기록은 llmgw 필드와 X-LLMGW-* 헤더로 알린다.
func (g *Gateway) handleEmbeddings(w http.ResponseWriter, r *http.Request, client string) {
	var in struct {
		Model          string          `json:"model"`
		Input          json.RawMessage `json:"input"`
		EncodingFormat string          `json:"encoding_format"`
		Dimensions     int             `json:"dimensions"`
		User           string          `json:"user"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, int64(g.cfg.Server.MaxRequestBytes))).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("요청 본문이 server.max_request_bytes(%d) 초과", tooBig.Limit))
			return
		}
		writeErr(w, http.StatusBadRequest, "요청 JSON: "+err.Error())
		return
	}
	ctx, done := g.track(r.Context(), client, in.Model, config.RouteEmbeddings, false)
	defer done()
	resp, err := g.Embed(ctx, EmbedRequest{
		Client: client, Route: in.Model, Input: in.Input, EncodingFormat: in.EncodingFormat,
		Dimensions: in.Dimensions, User: in.User, NoExternal: isTrue(r.Header.Get("X-LLMGW-No-External")),
	})
	if err != nil {
		g.writeCallErr(w, err)
		return
	}
	h := w.Header()
	h.Set("X-LLMGW-Provider", resp.Provider)
	h.Set("X-LLMGW-Model", resp.Model)
	h.Set("X-LLMGW-Attempts", strconv.Itoa(len(resp.Attempts)))
	writeJSON(w, http.StatusOK, map[string]any{
		"object": "list",
		"data":   resp.Data,
		"model":  resp.Model,
		"usage":  map[string]any{"prompt_tokens": resp.Usage.PromptTokens, "total_tokens": resp.Usage.PromptTokens},
		"llmgw":  map[string]any{"route": in.Model, "provider": resp.Provider, "attempts": resp.Attempts},
	})
}

// serveStream 은 provider 의 SSE 를 그대로 흘려보낸다. 스트림이 시작되기 전에 실패하면 일반 JSON 에러를 준다.
func (g *Gateway) serveStream(w http.ResponseWriter, r *http.Request, req Request) {
	fl, _ := w.(http.Flusher)
	headerSent := false
	write := func(line []byte) error {
		if !headerSent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(http.StatusOK)
			headerSent = true
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		if fl != nil {
			fl.Flush()
		}
		return nil
	}
	onLine := write
	var cf *chatBlockFilter // block 단계: 도구 호출 구간을 모아 판정(llmgw#92)
	if n := policyFrom(r.Context()); n != nil && n.mode == toolpolicy.Block {
		cf = &chatBlockFilter{note: n, out: write, acc: chatToolAcc{full: true}}
		onLine = cf.line
	}
	_, err := g.streamWithStart(r.Context(), req, func(ctx context.Context, resp *Response) {
		setMetaHeaders(w, resp)
		w.Header().Set("X-LLMGW-Wait-Ms", strconv.FormatInt(waitMS(ctx, resp.Attempts), 10))
	}, onLine)
	if cf != nil && err == nil {
		cf.finish() // [DONE] 없이 끝난 스트림
	}
	if headerSent {
		return // 스트림이 시작된 뒤의 에러는 연결을 닫는 것으로 끝난다
	}
	g.writeCallErr(w, err)
}

// writeCallErr 는 Call·Stream 에러를 HTTP 상태로 옮긴다.
func (g *Gateway) writeCallErr(w http.ResponseWriter, err error) {
	var ce *ChainError
	switch {
	case errors.As(err, &ce):
		writeJSON(w, http.StatusBadGateway, map[string]any{
			"error": map[string]any{"message": err.Error(), "type": "all_steps_failed"}, "attempts": ce.Attempts,
		})
	case errors.Is(err, ErrUnknownRoute):
		writeErr(w, http.StatusNotFound, err.Error())
	case errors.Is(err, ErrUnknownClient): // 인증 뒤 clients_file 에서 빠진 client
		writeErr(w, http.StatusUnauthorized, "unauthorized")
	case errors.Is(err, ErrRouteKind), errors.Is(err, ErrNoModel), errors.Is(err, ErrNoImageStep):
		writeErr(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrRouteNotAllowed), errors.Is(err, ErrExternalBlocked), errors.Is(err, ErrModelNotAllowed):
		writeErr(w, http.StatusForbidden, err.Error())
	case errors.Is(err, ErrClientLimited):
		w.Header().Set("Retry-After", "5")
		writeErr(w, http.StatusTooManyRequests, err.Error())
	default:
		writeErr(w, http.StatusGatewayTimeout, err.Error())
	}
}

// handlePassthrough 는 provider API 를 그대로 중계한다. 인증 헤더만 provider 키로 바꾸고,
// provider 의 한도·동시 처리·대기열과 클라이언트 한도를 똑같이 적용한다.
func (g *Gateway) handlePassthrough(w http.ResponseWriter, r *http.Request, client string) {
	name, rest := r.PathValue("provider"), r.PathValue("path")
	skip := 1 // 원래 경로에서 provider 가 차지하는 세그먼트 수
	if _, ok := g.cfg.Providers[name]; !ok {
		// 묶음 멤버: /passthrough/<묶음>/<멤버>/<path> (llmgw#39)
		member, tail, _ := strings.Cut(rest, "/")
		if _, ok := g.cfg.Providers[name+"/"+member]; ok && member != "" {
			name, rest, skip = name+"/"+member, tail, 2
		}
	}
	p, ok := g.cfg.Providers[name]
	if !ok || !p.Passthrough {
		writeErr(w, http.StatusNotFound, "passthrough provider 없음: "+name)
		return
	}
	// 경로에 . / .. 이 있으면 base_url 밖으로 나갈 수 있으므로 거절한다. 전달은 인코딩된 원래 경로로 한다
	// (디코딩한 경로를 이어 붙이면 %3F 같은 인코딩이 풀려 쿼리가 끼어든다).
	for _, seg := range strings.Split(rest, "/") {
		if seg == ".." || seg == "." {
			writeErr(w, http.StatusBadRequest, "passthrough 경로에 . 또는 .. 을 쓸 수 없음")
			return
		}
	}
	ctx, done := g.track(r.Context(), client, directPrefix+name, "passthrough", false) // 진행 중 목록(llmgw#26)
	defer done()
	r = r.WithContext(ctx)
	markAttempt(ctx, 0, name, "")
	pm, release, rej := g.admitProvider(r.Context(), client, name, isTrue(r.Header.Get("X-LLMGW-No-External")), "passthrough")
	markAcquired(ctx)
	if rej != nil {
		rej.write(w)
		return
	}
	defer release()
	defer pm.Release()
	gt := g.gates[name]

	raw := strings.TrimPrefix(r.URL.EscapedPath(), "/passthrough/")
	rawPath := ""
	if parts := strings.SplitN(raw, "/", skip+1); len(parts) == skip+1 {
		rawPath = parts[skip]
	}
	target := p.BaseURL + "/" + rawPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	ctx, cancel := context.WithTimeout(r.Context(), p.Timeout.Duration)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, r.Method, target, http.MaxBytesReader(w, r.Body, 128<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, h := range []string{"Content-Type", "Accept", "Content-Encoding"} {
		if v := r.Header.Get(h); v != "" {
			out.Header.Set(h, v)
		}
	}
	out.ContentLength = r.ContentLength
	if k := g.keys.get(name); k != "" {
		out.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := g.hc.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			pm.ReportNeutral() // 호출자가 끊은 것은 provider 실패가 아니다
		} else {
			pm.Report(false)
		}
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		writeErr(w, http.StatusBadGateway, transportError(err, timedOut, false).public()) // 내부 주소를 내보내지 않는다
		return
	}
	defer resp.Body.Close()
	pm.Report(resp.StatusCode < 500 && resp.StatusCode != http.StatusTooManyRequests)
	if ra := parseRetryAfter(resp.Header.Get("Retry-After")); resp.StatusCode == http.StatusTooManyRequests && ra > 0 {
		gt.DeferRate(time.Now().Add(ra))
	}
	for _, h := range []string{"Content-Type", "Retry-After"} {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

// rejection 은 provider 를 직접 부르는 요청(passthrough·responses)을 들이기 전에 거절한 사유다.
type rejection struct {
	code  int
	msg   string
	cause error // 통계용 분류(ErrRouteNotAllowed·ErrExternalBlocked·ErrClientLimited 등)
}

func (e *rejection) Error() string { return e.msg }
func (e *rejection) Unwrap() error { return e.cause }

func (e *rejection) write(w http.ResponseWriter) {
	if e.code == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "5")
	}
	writeErr(w, e.code, e.msg)
}

// admitProvider 는 provider 를 직접 부르는 요청(passthrough·responses)을 차례로 확인한다:
// 클라이언트 passthrough 목록 → 외부 차단(헤더·allow_external) → 클라이언트 게이트 → provider 게이트.
// 통과하면 provider 자격(pm)과 클라이언트 자리 반납 함수를 돌려준다. what 은 403 메시지에 쓰는 요청 종류다.
func (g *Gateway) admitProvider(ctx context.Context, client, name string, noExternal bool, what string) (pm *gate.Permit, release func(), rej *rejection) {
	p := g.cfg.Providers[name]
	var e *clientEntry
	if client != "" {
		if e = g.clients.get(client); e == nil {
			return nil, nil, &rejection{http.StatusUnauthorized, "unauthorized", ErrUnknownClient}
		}
	}
	if e != nil && !e.cfg.AllowsPassthrough(name) {
		return nil, nil, &rejection{http.StatusForbidden, "허용되지 않은 " + what + ": " + name, ErrRouteNotAllowed}
	}
	if p.External && (noExternal || (e != nil && !e.cfg.ExternalAllowed())) {
		return nil, nil, &rejection{http.StatusForbidden, "외부 provider 차단: " + name, ErrExternalBlocked}
	}
	if g.keyMissing(name) {
		return nil, nil, &rejection{http.StatusServiceUnavailable, errNoKey.Error() + ": " + name + " — 콘솔 관리 > 공급자 키에서 등록", errNoKey}
	}
	release = func() {}
	if e != nil {
		rel, err := e.gate.Acquire(ctx)
		if err != nil {
			return nil, nil, &rejection{http.StatusTooManyRequests, "클라이언트 한도 초과: " + err.Error(), ErrClientLimited}
		}
		release = rel
		ctx = class.With(ctx, class.Admission{Class: e.cfg.Class}) // 배치 클라이언트는 provider 의 배치 몫 안에서(llmgw#41)
	}
	pm, err := g.gates[name].AcquireWithin(ctx, 0)
	if err != nil {
		release()
		if errors.Is(err, gate.ErrProviderDisabled) {
			return nil, nil, &rejection{http.StatusServiceUnavailable, err.Error() + ": " + name, err}
		}
		return nil, nil, &rejection{http.StatusTooManyRequests, "provider 대기열: " + err.Error(), err}
	}
	return pm, release, nil
}

// setMetaHeaders 는 실제 처리한 provider·모델·시도 횟수를 응답 헤더로 알린다.
// 스트림 응답에는 본문에 llmgw 필드를 넣을 수 없어서 헤더로만 알 수 있다.
func setMetaHeaders(w http.ResponseWriter, r *Response) {
	h := w.Header()
	h.Set("X-LLMGW-Provider", r.Provider)
	h.Set("X-LLMGW-Model", r.Model)
	h.Set("X-LLMGW-Attempts", strconv.Itoa(len(r.Attempts)))
	if r.Cached {
		h.Set("X-LLMGW-Cached", "1")
	}
	if n := len(r.Attempts); n > 0 && r.Attempts[n-1].Masked > 0 {
		h.Set("X-LLMGW-Masked", strconv.Itoa(r.Attempts[n-1].Masked))
	}
}

func isTrue(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]any{"error": map[string]string{"message": msg}})
}

// AdminTokenEnv 는 콘솔이 게이트웨이 라이브 상태(/admin/state)를 읽을 때 쓰는 공유 토큰의 환경변수 이름이다(llmgw#26).
const AdminTokenEnv = "LLMGW_ADMIN_TOKEN"

// adminState 는 진행 중 요청·provider 게이트 상태를 돌려준다. 토큰은 상수 시간으로 비교하고 응답·로그에 남기지 않는다.
func (g *Gateway) adminState(token string, admit *inflight) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"now":           time.Now().In(kstLoc).Format(logTSLayout),
			"started":       g.started.In(kstLoc).Format(logTSLayout),
			"config_loaded": g.configLoadedAt(), // 설정 다시 읽기 시각(llmgw#1). 기동 뒤 다시 읽지 않았으면 started 와 같다
			"can_reload":    g.reloader != nil,
			"active":        g.Active(),
			"providers":     g.Stats(),
			"key_sources":   g.KeySources(), // provider → db·env·"" (값 없음, llmgw#37)
			"inflight":       admit.n.Load(),
			"max_inflight":   g.cfg.Server.MaxInflight,
			"shed":           admit.shed.Load(),
			"mcp_servers":    g.mcp.statusMap(),
			"mcp_list_calls": g.mcp.listCalls.Load(),
		})
	}
}
