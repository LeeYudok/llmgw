package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/leeyudok/llmgw/config"
)

// Message 는 OpenAI chat 메시지다. 도구 호출 대화(llmgw#86)를 위해 assistant 의 tool_calls 와
// tool 메시지의 tool_call_id·name 을 그대로 나른다. content 가 null 이면 빈 문자열로 읽는다.
// content 가 파트 배열(멀티모달, llmgw#100)이면 원문을 Parts 에 두고 provider 로는 Parts 를 보낸다. 그때 Content 는
// 텍스트 파트와 자리표시([image] 등)를 이은 글 요약이라 요청 로그처럼 글만 보는 곳이 쓴다. 직렬화는 content.go.
type Message struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	Parts      []ContentPart   `json:"-"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// Usage 는 응답의 토큰 사용량이다. ReasoningTokens 는 제공하는 프로바이더만 채운다.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	ReasoningTokens  int `json:"reasoning_tokens,omitempty"`
	// Cost 는 provider 가 알려 준 요청 비용(USD, OpenRouter usage.cost)이다. 알려 주지 않으면 0(llmgw#101).
	Cost float64 `json:"cost,omitempty"`
	// CachedTokens 는 PromptTokens 중 provider 프롬프트 캐시에서 읽은 토큰이다(chat prompt_tokens_details.cached_tokens,
	// Responses input_tokens_details.cached_tokens). 알려 주지 않으면 0(llmgw#106).
	CachedTokens int `json:"cached_tokens,omitempty"`
}

// callError 는 HTTP 호출 실패다. retryable 이면 같은 step 에서 재시도할 수 있다.
type callError struct {
	status     int
	retryAfter time.Duration
	retryable  bool
	msg        string // 원문(내부 주소·upstream 응답 본문 포함) — 로그용
	kind       string // 호출자에게 보여줄 분류(status 가 없을 때)
}

// public 은 호출자에게 내보낼 에러 설명이다. upstream 원문·내부 주소를 담지 않는다.
func (e *callError) public() string {
	if e.status > 0 {
		return fmt.Sprintf("HTTP %d", e.status)
	}
	if e.kind != "" {
		return e.kind
	}
	return "호출 실패"
}

// transportError 는 hc.Do 실패를 분류한다. timedOut 이면 타임아웃, 아니면 연결 실패다.
func transportError(err error, timedOut, retryable bool) *callError {
	kind := "연결 실패"
	if timedOut {
		kind = "타임아웃"
	}
	return &callError{msg: err.Error(), kind: kind, retryable: retryable}
}

// providerFault 는 실패가 provider 쪽 문제(네트워크·타임아웃·408·429·5xx·깨진 응답)인지다.
// 호출자 요청이 잘못된 4xx 는 provider 탓이 아니므로 서킷 브레이커에 세지 않는다.
func (e *callError) providerFault() bool {
	return e.status == 0 || e.status == http.StatusRequestTimeout || e.status == http.StatusTooManyRequests || e.status >= 500
}

func (e *callError) Error() string {
	if e.status > 0 {
		return fmt.Sprintf("HTTP %d: %s", e.status, e.msg)
	}
	return e.msg
}

type completion struct {
	content, reasoning, model string
	usage                     Usage
	finish                    string
	toolCalls                 json.RawMessage // provider 가 준 tool_calls 원문(llmgw#86)
	images                    json.RawMessage // provider 가 만든 이미지 원문(message.images, llmgw#101)
}

// buildBody 는 step 설정을 프로바이더 방식에 맞는 요청 body 로 바꾼다.
func buildBody(p *config.ProviderConfig, s *config.StepConfig, req *Request) map[string]any {
	model := s.Model
	if model == "" {
		model = p.Model
	}
	maxTokens := s.MaxTokens
	if req.MaxTokens > 0 {
		maxTokens = req.MaxTokens
	}
	level := s.Reasoning
	if level == "inherit" {
		level = normalizeReasoning(req.Reasoning)
		if level == "" {
			level = "off"
		}
	}
	thinking := level != "off"
	// maxTokens 가 0 이면(provider 직접 지정에서 호출자가 max_tokens 를 안 보냄) 싣지 않고 provider 기본값을 따른다.
	// 라우트 step 은 기본값(1024)이 채워져 있어 늘 싣는다.
	if thinking && maxTokens > 0 && maxTokens < p.ReasoningMinTokens {
		maxTokens = p.ReasoningMinTokens
	}

	messages := req.Messages
	rf := responseFormatFor(p, &req.ResponseFormat, req.JSON)
	hint := schemaHint(p, req.ResponseFormat)
	if isJSONObject(rf) && !p.SupportsJSONObject() {
		// json_object 를 못 받는 provider(llmgw#83): response_format 을 빼고 지시문으로 JSON 을 요구한다.
		rf = nil
		if hint == "" {
			hint = jsonObjectHint
		}
	}
	if hint != "" {
		// json_schema 를 못 받는 provider: 스키마를 지시문으로 앞에 붙여 형식을 따르게 한다.
		messages = append([]Message{{Role: "system", Content: hint}}, messages...)
	}
	body := map[string]any{"model": model, "messages": messages}
	if maxTokens > 0 {
		body["max_tokens"] = maxTokens
	}
	for k, v := range p.Extra {
		body[k] = deepCopy(v) // 안쪽 map 까지 복사한다 — 요청마다 고쳐 쓰므로 provider 설정과 공유하면 안 된다
	}
	switch {
	case req.Temperature != nil:
		body["temperature"] = *req.Temperature
	case s.Temperature != nil:
		body["temperature"] = *s.Temperature
	}
	// 도구 호출(llmgw#86): 호출자가 준 값을 그대로 싣는다. 비어 있으면 싣지 않아 tools 를 모르는 provider 와 호환된다.
	if hasTools(req.Tools) {
		body["tools"] = req.Tools
		if len(req.ToolChoice) > 0 {
			body["tool_choice"] = req.ToolChoice
		}
		if req.ParallelToolCalls != nil {
			body["parallel_tool_calls"] = *req.ParallelToolCalls
		}
	}
	// 이미지 출력(llmgw#101): images = true provider 에만 싣는다 — 모르는 provider 는 modalities 를 400 으로 거절할 수 있다.
	if p.Images {
		if len(req.Modalities) > 0 {
			body["modalities"] = req.Modalities
		}
		if len(req.ImageConfig) > 0 {
			body["image_config"] = req.ImageConfig
		}
	}
	if rf != nil {
		if len(p.SchemaDropKeywords) > 0 {
			rf = dropSchemaKeywords(rf, p.SchemaDropKeywords)
		}
		body["response_format"] = rf
	}

	switch p.Reasoning {
	case "chat_template":
		kw, _ := body["chat_template_kwargs"].(map[string]any)
		if kw == nil {
			kw = map[string]any{}
		}
		kw["enable_thinking"] = thinking
		body["chat_template_kwargs"] = kw
	case "effort":
		if thinking {
			effort := level
			if effort == "on" {
				effort = "medium"
			}
			body["reasoning_effort"] = p.FitEffort(effort)
		}
	}
	for _, k := range p.DropParams {
		delete(body, k)
	}
	return body
}

// dropSchemaKeywords 는 json_schema response_format 의 스키마에서 keywords 를 중첩까지 뺀 사본을 돌려준다(llmgw#84).
// properties 아래의 속성 이름은 키워드가 아니므로 건드리지 않는다.
func dropSchemaKeywords(rf any, keywords []string) any {
	m, ok := rf.(map[string]any)
	if !ok || m["type"] != "json_schema" {
		return rf
	}
	js, ok := m["json_schema"].(map[string]any)
	if !ok {
		return rf
	}
	drop := make(map[string]bool, len(keywords))
	for _, k := range keywords {
		drop[k] = true
	}
	var walk func(v any, props bool) any
	walk = func(v any, props bool) any {
		switch x := v.(type) {
		case map[string]any:
			out := make(map[string]any, len(x))
			for k, e := range x {
				if !props && drop[k] {
					continue
				}
				out[k] = walk(e, !props && k == "properties")
			}
			return out
		case []any:
			out := make([]any, len(x))
			for i, e := range x {
				out[i] = walk(e, false)
			}
			return out
		}
		return v
	}
	nj := make(map[string]any, len(js))
	for k, v := range js {
		nj[k] = v
	}
	nj["schema"] = walk(js["schema"], false)
	nm := make(map[string]any, len(m))
	for k, v := range m {
		nm[k] = v
	}
	nm["json_schema"] = nj
	return nm
}

// jsonObjectHint 는 json_object 를 못 받는 provider 에 붙이는 지시문이다(llmgw#83).
const jsonObjectHint = "Respond with a single JSON object only. No prose, no code fences."

// isJSONObject 는 responseFormatFor 결과가 json_object 인지다.
func isJSONObject(rf any) bool {
	switch v := rf.(type) {
	case map[string]string:
		return v["type"] == "json_object"
	case map[string]any:
		return v["type"] == "json_object"
	}
	return false
}

// normalizeReasoning 은 호출자가 보낸 추론 수준을 off|on|low|medium|high 로 맞춘다.
// OpenAI SDK 의 "none"(추론 끔)·"minimal"·"xhigh" 도 받아들이고, 모르는 값은 "" (지정 없음)으로 본다.
func normalizeReasoning(v string) string {
	switch v = strings.ToLower(strings.TrimSpace(v)); v {
	case "off", "none", "false", "disabled":
		return "off"
	case "minimal", "low":
		return "low"
	case "xhigh", "high":
		return "high"
	case "on", "medium":
		return v
	}
	return ""
}

// deepCopy 는 설정에서 읽은 값(map·slice 중첩)을 통째로 복사한다.
func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = deepCopy(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = deepCopy(e)
		}
		return out
	}
	return v
}

// responseFormatFor 는 호출자가 준 response_format 을 provider 능력에 맞춘다.
// json_schema 를 지원하지 않는 provider 에는 json_object 로 낮춰 보낸다(응답은 게이트웨이가 JSON 인지 검증한다).
func responseFormatFor(p *config.ProviderConfig, raw *json.RawMessage, wantJSON bool) any {
	if raw == nil || len(*raw) == 0 || string(*raw) == "null" {
		if wantJSON {
			return map[string]string{"type": "json_object"}
		}
		return nil
	}
	var rf map[string]any
	if err := json.Unmarshal(*raw, &rf); err != nil {
		return nil
	}
	if rf["type"] == "json_schema" && !p.JSONSchema {
		return map[string]string{"type": "json_object"}
	}
	return rf
}

// schemaOf 는 response_format 이 json_schema 일 때 그 스키마(raw)를 꺼낸다.
func schemaOf(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var rf struct {
		Type       string `json:"type"`
		JSONSchema struct {
			Schema json.RawMessage `json:"schema"`
		} `json:"json_schema"`
	}
	if json.Unmarshal(raw, &rf) != nil || rf.Type != "json_schema" || len(rf.JSONSchema.Schema) == 0 {
		return nil
	}
	return rf.JSONSchema.Schema
}

// schemaHint 는 json_schema 미지원 provider 에 붙일 지시문이다(지원하면 빈 문자열).
func schemaHint(p *config.ProviderConfig, raw json.RawMessage) string {
	s := schemaOf(raw)
	if s == nil || p.JSONSchema {
		return ""
	}
	return "Respond with a single JSON object that conforms exactly to this JSON Schema. " +
		"Use only the listed property names and allowed enum values. No prose, no code fences.\n" + string(s)
}

// checkSchema 는 응답 JSON 이 스키마의 최상위 required 키와 enum 값을 지키는지 가볍게 확인한다.
// 전체 JSON Schema 검증기는 아니다 — 낮춰 보낸 provider 가 형식을 흘렸는지 잡는 용도다.
func checkSchema(content string, schema json.RawMessage) error {
	if schema == nil {
		return nil
	}
	var sc struct {
		Required   []string `json:"required"`
		Properties map[string]struct {
			Enum []any `json:"enum"`
		} `json:"properties"`
	}
	if json.Unmarshal(schema, &sc) != nil {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(stripFence(content)), &obj); err != nil {
		return fmt.Errorf("JSON 객체 아님")
	}
	for _, k := range sc.Required {
		if _, ok := obj[k]; !ok {
			return fmt.Errorf("필수 키 %q 없음", k)
		}
	}
	for k, prop := range sc.Properties {
		v, ok := obj[k]
		if !ok || len(prop.Enum) == 0 {
			continue
		}
		found := false
		for _, e := range prop.Enum {
			if fmt.Sprint(e) == fmt.Sprint(v) {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("%q 값 %v 가 enum 밖", k, v)
		}
	}
	return nil
}

// stripFence 는 ```json … ``` 코드펜스를 벗긴다.
func stripFence(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	return strings.TrimSpace(s)
}

// wantsJSON 은 응답을 JSON 으로 검증해야 하는지다.
func wantsJSON(req *Request) bool {
	if req.JSON {
		return true
	}
	var rf struct {
		Type string `json:"type"`
	}
	if len(req.ResponseFormat) > 0 && json.Unmarshal(req.ResponseFormat, &rf) == nil {
		return strings.HasPrefix(rf.Type, "json")
	}
	return false
}

// postJSON 은 provider 의 <base_url><path> 에 JSON body 를 POST 하고 2xx 응답 본문을 돌려준다.
// 실패는 callError 로 분류한다(429·5xx·네트워크·타임아웃은 재시도 대상, 그 외 4xx 는 아님).
func postJSON(ctx context.Context, hc *http.Client, p *config.ProviderConfig, apiKey, path string, body map[string]any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, &callError{msg: "요청 직렬화: " + err.Error(), kind: "요청 직렬화 실패"}
	}
	ctx, cancel := context.WithTimeout(ctx, p.Timeout.Duration)
	defer cancel()
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return nil, &callError{msg: err.Error(), kind: "요청 생성 실패"}
	}
	hreq.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		hreq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := hc.Do(hreq)
	if err != nil {
		// 호출자 취소가 아니면 네트워크·타임아웃이므로 재시도 대상이다.
		timedOut := errors.Is(ctx.Err(), context.DeadlineExceeded)
		return nil, transportError(err, timedOut, ctx.Err() == nil || timedOut)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10)) // 에러 본문은 앞부분만 읽는다(로그용)
		return nil, &callError{
			status:     resp.StatusCode,
			retryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
			retryable:  resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			msg:        truncate(string(raw), 300),
		}
	}
	limit := int64(p.MaxResponseBytes)
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, &callError{msg: "응답 읽기: " + err.Error(), kind: "응답 읽기 실패", retryable: true}
	}
	if int64(len(raw)) > limit {
		return nil, &callError{msg: fmt.Sprintf("응답이 max_response_bytes(%d) 초과", limit), kind: "응답이 너무 큼"}
	}
	return raw, nil
}

// doCall 은 OpenAI 호환 /chat/completions 를 1회 호출한다.
func doCall(ctx context.Context, hc *http.Client, p *config.ProviderConfig, apiKey string, body map[string]any) (*completion, error) {
	raw, err := postJSON(ctx, hc, p, apiKey, "/chat/completions", body)
	if err != nil {
		return nil, err
	}

	var r struct {
		Model   string `json:"model"`
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content          string          `json:"content"`
				ReasoningContent string          `json:"reasoning_content"`
				Reasoning        string          `json:"reasoning"`
				ToolCalls        json.RawMessage `json:"tool_calls"`
				Images           json.RawMessage `json:"images"`
			} `json:"message"`
		} `json:"choices"`
		Usage struct {
			PromptTokens            int     `json:"prompt_tokens"`
			CompletionTokens        int     `json:"completion_tokens"`
			Cost                    float64 `json:"cost"`
			CompletionTokensDetails struct {
				ReasoningTokens int `json:"reasoning_tokens"`
			} `json:"completion_tokens_details"`
			PromptTokensDetails struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, &callError{msg: "응답 JSON: " + err.Error(), kind: "응답 형식 오류"}
	}
	if len(r.Choices) == 0 {
		return nil, &callError{msg: "choices 비어 있음", kind: "choices 비어 있음"}
	}
	m := r.Choices[0].Message
	reasoning := m.ReasoningContent
	if reasoning == "" {
		reasoning = m.Reasoning
	}
	content, reasoning := splitThink(m.Content, reasoning)
	return &completion{
		content:   content,
		reasoning: reasoning,
		model:     r.Model,
		finish:    r.Choices[0].FinishReason,
		toolCalls: nonEmptyArray(m.ToolCalls),
		images:    nonEmptyArray(m.Images),
		usage: Usage{
			PromptTokens:     r.Usage.PromptTokens,
			CompletionTokens: r.Usage.CompletionTokens,
			ReasoningTokens:  r.Usage.CompletionTokensDetails.ReasoningTokens,
			Cost:             r.Usage.Cost,
			CachedTokens:     r.Usage.PromptTokensDetails.CachedTokens,
		},
	}, nil
}

// splitThink 는 <think>…</think> 가 본문에 섞여 있으면 reasoning 으로 분리하고 앞뒤 공백을 정리한다.
func splitThink(content, reasoning string) (string, string) {
	if i := strings.LastIndex(content, "</think>"); i >= 0 {
		if reasoning == "" {
			reasoning = strings.TrimPrefix(content[:i], "<think>")
		}
		content = content[i+len("</think>"):]
	}
	return strings.TrimSpace(content), strings.TrimSpace(reasoning)
}

// parseRetryAfter 는 초 단위 또는 HTTP 날짜 형식의 Retry-After 를 해석한다.
func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// nonEmptyArray 는 원소가 하나 이상인 JSON 배열이면 그대로, 아니면(null·[]·누락) nil 을 돌려준다.
func nonEmptyArray(raw json.RawMessage) json.RawMessage {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil
	}
	return raw
}
