package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/leeyudok/llmgw/toolpolicy"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gate"
)

// responsesBodyLimit 는 /v1/responses 요청 본문 상한이다(passthrough 와 같은 128MiB).
const responsesBodyLimit = 128 << 20

// msgResponsesUnsupported 는 responses = false provider 의 step 을 건너뛴 사유다(실패 원인 분류가 이 문구로 건너뜀을 안다).
const msgResponsesUnsupported = "responses 미지원"

// msgResponsesUnknownModel 은 /v1/responses 의 model 이 라우트도 provider 직접 지정도 아닐 때 돌려주는 안내다.
const msgResponsesUnknownModel = "model 은 chat 라우트 이름 또는 provider 직접 지정(<provider> 또는 <provider>/<model>)이어야 함"

// handleResponses 는 OpenAI Responses API(POST /v1/responses)를 provider 의 <base_url>/responses 로 중계한다.
// Codex 0.160+ 처럼 wire_api = "responses" 만 쓰는 클라이언트용이다. model 은 chat 과 같이 라우트 이름 또는
// provider 직접 지정(<provider>·<provider>/<model>)이다(llmgw#2).
//
//   - 라우트: steps 체인을 chat 과 같은 규칙(재시도·게이트·브레이커·spill·외부 차단·클라이언트 routes 허용)으로 탄다.
//     step 의 model·reasoning·max_tokens 는 Responses 본문(model·reasoning.effort·max_output_tokens)에 맞춰 넣는다.
//     provider 에 responses = false 면 그 step 은 건너뛴다. 폴백은 응답 헤더를 받기 전 실패에만 한다 — 2xx 가 시작되면
//     (SSE 포함) 그 뒤 실패는 연결을 닫는 것으로 끝난다. validate(must_contain 등)·cache_ttl·같은 요청 합치기·extra 는
//     responses 에 적용하지 않는다.
//   - provider 직접 지정: 한 step 짜리 체인(재시도 1회). 클라이언트 passthrough 목록을 본다.
//
// 본문은 model(과 step 이 정한 reasoning·max_output_tokens)만 바꾸고 나머지(stream 포함)는 그대로 보낸다. 본문 형식
// (input 배열·도구 정의 등)이 다양해 개인정보 마스킹은 하지 않는다. 응답은 상태·Content-Type·Retry-After·본문을
// 그대로 돌려주고(SSE 는 줄마다 바로 flush), usage 를 읽어 클라이언트 통계·요청 로그에 남긴다(라우트 이름 또는
// provider:<name>). 모든 step 이 실패하면 마지막 upstream 응답(4xx·5xx 본문)을 그대로, upstream 응답이 없었으면 502 다.
func (g *Gateway) handleResponses(w http.ResponseWriter, r *http.Request, client string) {
	start := time.Now()
	if ce := r.Header.Get("Content-Encoding"); ce != "" && !strings.EqualFold(ce, "identity") {
		writeErr(w, http.StatusUnsupportedMediaType, "압축된 요청 본문은 지원하지 않음(Content-Encoding: "+ce+")")
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, responsesBodyLimit))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("요청 본문이 %d 바이트 초과", tooBig.Limit))
			return
		}
		writeErr(w, http.StatusBadRequest, "요청 본문 읽기: "+err.Error())
		return
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil || body == nil {
		msg := "요청 JSON 이 객체가 아님"
		if err != nil {
			msg = "요청 JSON: " + err.Error()
		}
		writeErr(w, http.StatusBadRequest, msg)
		return
	}
	var model string
	if m, ok := body["model"]; ok && json.Unmarshal(m, &model) != nil {
		writeErr(w, http.StatusBadRequest, "model 은 문자열이어야 함")
		return
	}
	t, err := g.chatTarget(model)
	if err != nil {
		// chat 경로(Gateway.Call 의 지연 record)처럼 남긴다 — 설정이 틀린 Codex 의 400 이 콘솔에 보이게(llmgw#109).
		g.record(r.Context(), Request{Client: client, Route: t.label, RawInput: responsesInputLog(body)}, nil, err, time.Since(start))
		if errors.Is(err, ErrUnknownRoute) {
			writeErr(w, http.StatusBadRequest, msgResponsesUnknownModel+": "+strconv.Quote(model))
			return
		}
		g.writeCallErr(w, err)
		return
	}
	// 에이전트 도구 정책(llmgw#92): guide·block 클라이언트의 도구 선언 요청은 instructions 끝에 카탈로그 지침을 붙인다.
	if pctx, note := g.applyPolicy(r.Context(), client, hasTools(body["tools"])); note != nil {
		r = r.WithContext(pctx)
		injectResponsesGuide(body, note.snap.guideFor(note.mode))
	}
	rec := Request{Client: client, Route: t.label, RawInput: responsesInputLog(body)}
	var stream bool
	if raw, ok := body["stream"]; ok {
		json.Unmarshal(raw, &stream)
	}
	ctx, done := g.track(r.Context(), client, t.label, "responses", stream) // 진행 중 목록(llmgw#26)
	defer done()
	r = r.WithContext(ctx)
	noExternal := isTrue(r.Header.Get("X-LLMGW-No-External"))
	actx, release, err := g.admitClient(r.Context(), client, t, &noExternal)
	if err != nil {
		g.writeCallErr(w, err)
		g.record(r.Context(), rec, nil, err, time.Since(start))
		return
	}
	defer release()
	r = r.WithContext(actx)
	resp, err := g.runResponses(w, r, t.route, body, noExternal, start)
	g.record(r.Context(), rec, resp, err, time.Since(start))
}

// responsesPayload 는 step 설정을 Responses 본문에 입힌다: model(step → provider 기본), max_output_tokens(호출자가 안 보냈을 때만
// step 의 max_tokens), reasoning(step 이 inherit 가 아닐 때 — effort provider 는 reasoning.effort, chat_template provider 는
// chat_template_kwargs.enable_thinking), reasoning.effort 는 provider 의 reasoning_efforts 안으로 맞춘다.
// provider extra 는 chat 전용 키라 넣지 않는다. provider 에 priority_field 가 있으면 요청 클래스의 우선순위를 싣는다(llmgw#41).
// responses_strict_tools provider 면 input 의 도구 호출 히스토리를 chat 규칙에 맞춘다(strictToolInput, llmgw#75).
func responsesPayload(ctx context.Context, p *config.ProviderConfig, s *config.StepConfig, body map[string]json.RawMessage) ([]byte, string, error) {
	model := s.Model
	if model == "" {
		model = p.Model
	}
	if model == "" {
		return nil, "", fmt.Errorf("%w: provider %s 에 기본 model 이 없음", ErrNoModel, s.Provider)
	}
	out := make(map[string]json.RawMessage, len(body)+3)
	for k, v := range body {
		out[k] = v
	}
	out["model"], _ = json.Marshal(model)
	if _, ok := out["max_output_tokens"]; !ok && s.ExplicitMaxTokens() > 0 {
		out["max_output_tokens"], _ = json.Marshal(s.ExplicitMaxTokens())
	}
	if field, v, ok := priority(ctx, p); ok {
		out[field], _ = json.Marshal(v)
	}
	// Codex 는 도구 없는 보조 요청에도 tool_choice·parallel_tool_calls 를 싣는다. OpenAI 는 무시하지만 Upstage 등은
	// "only allowed when 'tools' are specified" 400 으로 거절한다 — 도구가 없으면 도구 전용 키를 뺀다.
	if !hasTools(out["tools"]) {
		for _, k := range toolOnlyKeys {
			delete(out, k)
		}
	}
	if p.ResponsesStrictTools {
		if in, ok := strictToolInput(out["input"]); ok {
			out["input"] = in
		}
	}
	if level := s.Reasoning; level != "" && level != "inherit" {
		thinking := level != "off"
		switch p.Reasoning {
		case "effort":
			if thinking {
				effort := level
				if effort == "on" {
					effort = "medium"
				}
				out["reasoning"], _ = json.Marshal(map[string]string{"effort": effort})
			} else {
				delete(out, "reasoning")
			}
		case "chat_template":
			kw := map[string]any{}
			if raw, ok := out["chat_template_kwargs"]; ok {
				json.Unmarshal(raw, &kw)
				if kw == nil { // "chat_template_kwargs": null 은 맵을 nil 로 만든다 — 빈 객체로 본다(llmgw#158)
					kw = map[string]any{}
				}
			}
			kw["enable_thinking"] = thinking
			out["chat_template_kwargs"], _ = json.Marshal(kw)
			if !thinking {
				delete(out, "reasoning")
			}
		}
	}
	// 호출자가 보낸 단계도 provider 가 받는 단계로 맞춘다(Codex 의 high → Qwen3.8 의 xhigh).
	if raw, ok := out["reasoning"]; ok && len(p.ReasoningEfforts) > 0 {
		var rs map[string]json.RawMessage
		var effort string
		if json.Unmarshal(raw, &rs) == nil && json.Unmarshal(rs["effort"], &effort) == nil {
			if fit := p.FitEffort(effort); fit != effort {
				rs["effort"], _ = json.Marshal(fit)
				out["reasoning"], _ = json.Marshal(rs)
			}
		}
	}
	var enc bytes.Buffer
	je := json.NewEncoder(&enc)
	je.SetEscapeHTML(false) // 코드가 많은 본문의 < > & 를 \u003c 로 부풀리지 않는다
	if err := je.Encode(out); err != nil {
		return nil, "", err
	}
	return enc.Bytes(), model, nil
}

// toolOnlyKeys 는 tools 가 있을 때만 의미가 있는 Responses 본문 키다.
var toolOnlyKeys = []string{"tool_choice", "parallel_tool_calls", "max_tool_calls"}

// hasTools 는 Responses 본문의 tools 가 비어 있지 않은 배열인지다.
func hasTools(raw json.RawMessage) bool {
	var tools []json.RawMessage
	return json.Unmarshal(raw, &tools) == nil && len(tools) > 0
}

// runResponses 는 라우트 체인을 돌며 relayResponses 로 중계한다. 성공·헤더 전송 뒤 실패·호출자 취소면 그 자리에서 끝나고,
// 모든 step 이 헤더 전에 실패하면 마지막 upstream 응답(없으면 502)을 쓴다. 돌려주는 Response·error 는 요청 로그용이다.
func (g *Gateway) runResponses(w http.ResponseWriter, r *http.Request, route *config.RouteConfig, body map[string]json.RawMessage, noExternal bool, start time.Time) (*Response, error) {
	ctx := r.Context()
	var attempts []Attempt
	var last relayOutcome
	skip := func(i int, s *config.StepConfig, model, why string) {
		attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning, Error: why})
	}
	guard := newChainGuard(ctx, noExternal)
	for i := range route.Steps {
		s := &route.Steps[i]
		p := g.cfg.Providers[s.Provider]
		gt := g.gates[s.Provider]
		payload, model, err := responsesPayload(ctx, p, s, body)
		if err != nil {
			skip(i, s, model, err.Error())
			continue
		}
		if why := g.stepSkip(guard, s.Provider); why != "" {
			skip(i, s, model, why)
			continue
		}
		if !p.SupportsResponses() {
			skip(i, s, model, msgResponsesUnsupported+"(responses = false)")
			continue
		}
		if why := g.autoSpill(ctx, route, i, guard.spillNoExternal()); why != "" {
			skip(i, s, model, why)
			continue
		}
		for try := 0; ; try++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			a := Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning}
			markAttempt(ctx, i, s.Provider, model) // 진행 중 목록: 이 provider 를 기다리는 중(llmgw#26)
			t0 := time.Now()
			pm, err := gt.AcquireWithin(ctx, g.stepMaxWait(route, i, guard.spillNoExternal()))
			a.WaitedMS = time.Since(t0).Milliseconds()
			markAcquired(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				guard.rejected(err)
				a.Error = err.Error() // 대기열·브레이커 거절 → 재시도 없이 다음 step
				attempts = append(attempts, a)
				break
			}
			out := g.relayResponses(w, r, pm, s.Provider, payload, &a, attempts)
			pm.Release()
			attempts = append(attempts, a)
			resp := &Response{
				Content: out.content, Reasoning: out.reasoning, Provider: s.Provider, Model: model,
				Usage: out.usage, Attempts: attempts, Latency: config.Duration{Duration: time.Since(start)},
			}
			if out.ok {
				gt.ObserveLatency(time.Duration(a.LatencyMS) * time.Millisecond)
				return resp, nil
			}
			if out.started || ctx.Err() != nil {
				return resp, &ChainError{Attempts: attempts} // 이미 보냈거나 호출자가 떠났다 — 폴백 불가
			}
			last = out
			ce := out.err
			if ce == nil || !ce.retryable || try >= s.Retries {
				break
			}
			wait := backoff(try)
			if ce.retryAfter > 0 {
				gt.DeferRate(time.Now().Add(ce.retryAfter))
				wait = ce.retryAfter
			}
			if wait > s.MaxRetryWait.Duration {
				break
			}
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	err := &ChainError{Attempts: attempts}
	last.writeFinal(w, err)
	return &Response{Attempts: attempts, Latency: config.Duration{Duration: time.Since(start)}}, err
}

// relayOutcome 은 relayResponses 의 결과다. started 가 false 면 호출자에게 아무것도 보내지 않았으므로 다음 step 으로 넘길 수 있다.
type relayOutcome struct {
	usage              Usage
	content, reasoning string
	ok                 bool       // 2xx 를 끝까지 옮겼다
	started            bool       // 호출자에게 헤더를 이미 보냈다(폴백 불가)
	err                *callError // 실패 사유(started 가 false 일 때)
	// upstream 비 2xx 응답(마지막 step 까지 실패하면 그대로 돌려준다)
	status     int
	ct         string
	retryAfter string
	body       []byte
}

// writeFinal 은 체인이 모두 실패했을 때 호출자에게 보낼 응답이다 — upstream 응답이 있으면 그대로(4xx·5xx 본문 포함), 없으면 502 와 시도 기록.
func (o relayOutcome) writeFinal(w http.ResponseWriter, chain *ChainError) {
	if o.status > 0 {
		h := w.Header()
		if o.ct != "" {
			h.Set("Content-Type", o.ct)
		}
		if o.retryAfter != "" {
			h.Set("Retry-After", o.retryAfter)
		}
		w.WriteHeader(o.status)
		w.Write(o.body)
		return
	}
	writeJSON(w, http.StatusBadGateway, map[string]any{
		"error": map[string]any{"message": chain.Error(), "type": "all_steps_failed"}, "attempts": chain.Attempts,
	})
}

// responsesErrBodyMax 는 upstream 에러 본문을 담아 두는 상한이다(마지막 step 까지 실패하면 그대로 돌려준다).
const responsesErrBodyMax = 256 << 10

// relayResponses 는 provider 에 payload 를 보내고 2xx 응답을 w 로 그대로 옮긴다. 시도 결과는 a 에 채우고, provider 게이트에
// 성공·실패를 알린다(passthrough 와 같이 5xx·429·네트워크 오류만 실패). 헤더를 받기 전 실패·비 2xx 응답은 호출자에게 쓰지 않고
// outcome 으로 돌려준다(체인이 다음 step 으로 넘기거나 마지막에 그대로 쓴다). 응답 헤더를 받을 때까지는 provider timeout,
// SSE 가 시작된 뒤에는 줄 사이 간격에 stream_idle_timeout 을 적용한다(스트림 전체 길이 제한 없음). SSE 가 아닌 응답은
// timeout 이 본문까지 포함한다. prev 는 앞선 시도(응답 헤더 X-LLMGW-Attempts 용).
func (g *Gateway) relayResponses(w http.ResponseWriter, r *http.Request, pm *gate.Permit, name string, payload []byte, a *Attempt, prev []Attempt) relayOutcome {
	p := g.cfg.Providers[name]
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	var timedOut atomic.Bool
	timer := time.AfterFunc(p.Timeout.Duration, func() { timedOut.Store(true); cancel() })
	defer timer.Stop()
	t1 := time.Now()
	defer func() { a.LatencyMS = time.Since(t1).Milliseconds() }()

	fail := func(ce *callError) relayOutcome {
		a.setError(ce)
		return relayOutcome{err: ce}
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, p.BaseURL+"/responses", bytes.NewReader(payload))
	if err != nil {
		pm.ReportNeutral()
		return fail(&callError{msg: err.Error(), kind: "요청 생성 실패"})
	}
	out.Header.Set("Content-Type", "application/json")
	if v := r.Header.Get("Accept"); v != "" {
		out.Header.Set("Accept", v)
	}
	if k := g.keys.get(name); k != "" {
		out.Header.Set("Authorization", "Bearer "+k)
	}
	up, err := g.hc.Do(out)
	if err != nil {
		if r.Context().Err() != nil {
			pm.ReportNeutral() // 호출자가 끊은 것은 provider 실패가 아니다
			return fail(&callError{msg: err.Error(), kind: "호출자 취소"})
		}
		pm.Report(false)
		return fail(transportError(err, timedOut.Load(), !timedOut.Load()))
	}
	defer up.Body.Close()
	ra := parseRetryAfter(up.Header.Get("Retry-After"))
	if up.StatusCode == http.StatusTooManyRequests && ra > 0 {
		g.gates[name].DeferRate(time.Now().Add(ra))
	}
	if up.StatusCode < 200 || up.StatusCode > 299 {
		// 에러 본문은 passthrough 처럼 그대로 돌려줄 수 있게 담아 둔다(Codex 가 컨텍스트 초과 등을 읽는다). 로그에는 앞부분만.
		fault := up.StatusCode >= 500 || up.StatusCode == http.StatusTooManyRequests || up.StatusCode == http.StatusRequestTimeout
		pm.Report(!fault)
		buf, _ := io.ReadAll(io.LimitReader(up.Body, responsesErrBodyMax))
		io.Copy(io.Discard, up.Body)
		ce := &callError{status: up.StatusCode, msg: truncate(string(buf), 300), retryable: fault, retryAfter: ra}
		if up.StatusCode == http.StatusNotFound || up.StatusCode == http.StatusMethodNotAllowed {
			ce.msg = "responses 미지원: " + ce.msg
		}
		o := fail(ce)
		o.status, o.ct, o.retryAfter, o.body = up.StatusCode, up.Header.Get("Content-Type"), up.Header.Get("Retry-After"), buf
		return o
	}
	h := w.Header()
	for _, k := range []string{"Content-Type", "Retry-After"} {
		if v := up.Header.Get(k); v != "" {
			h.Set(k, v)
		}
	}
	setMetaHeaders(w, &Response{Provider: name, Model: a.Model, Attempts: append(append([]Attempt(nil), prev...), *a)})

	if isEventStream(up.Header.Get("Content-Type")) {
		usage, content, reasoning, ok, started, ce := relayResponsesSSE(w, r, up, p, pm, a, timer, &timedOut)
		if !started { // 다음 시도가 헤더를 새로 정하게 이 시도의 응답 헤더를 지운다
			h.Del("Content-Type")
			h.Del("Retry-After")
		}
		return relayOutcome{usage: usage, content: content, reasoning: reasoning, ok: ok, started: started, err: ce}
	}

	// 스트림이 아닌 응답: max_response_bytes 까지는 모아서 usage 를 읽고, 넘으면 그대로 흘려보낸다(usage 없음).
	// 본문을 다 받기 전 실패는 아직 호출자에게 아무것도 안 보냈으므로 다음 step 으로 넘길 수 있다.
	limit := int64(p.MaxResponseBytes)
	buf, err := io.ReadAll(io.LimitReader(up.Body, limit+1))
	if err != nil {
		if r.Context().Err() != nil {
			pm.ReportNeutral()
			return fail(&callError{msg: "응답 읽기: " + err.Error(), kind: "호출자 취소"})
		}
		pm.Report(false)
		kind := "응답 읽기 실패"
		if timedOut.Load() {
			kind = "타임아웃"
		}
		return fail(&callError{msg: "응답 읽기: " + err.Error(), kind: kind, retryable: true})
	}
	pm.Report(true)
	if int64(len(buf)) > limit {
		w.WriteHeader(up.StatusCode)
		w.Write(buf)
		io.Copy(w, up.Body)
		return relayOutcome{ok: true, started: true}
	}
	w.WriteHeader(up.StatusCode)
	w.Write(blockResponsesJSON(policyFrom(r.Context()), buf)) // block 단계면 금지 명령 도구 호출을 안내 문장으로(llmgw#92)
	usage, _ := usageFromResponses(buf)
	content, reasoning := outputFromResponses(buf)
	return relayOutcome{usage: usage, content: content, reasoning: reasoning, ok: true, started: true}
}

// relayResponsesSSE 는 SSE 응답을 줄 단위로 옮기며 response.completed 이벤트의 usage 와 출력 본문을 읽는다.
// 호출자에게 헤더(200)는 첫 줄을 쓸 때 보낸다(started). 그 전의 idle 타임아웃·읽기 실패·빈 스트림은 아무것도 보내지 않았으므로
// started=false 와 재시도 가능한 ce 로 돌려 같은 step 재시도·다음 step 으로 넘긴다(chat 의 doStream 과 같다, llmgw#113).
// 스트림이 시작된 뒤의 에러는 연결을 닫는 것으로 끝난다(이미 200 을 보냈다). 끝 이벤트(response.completed·
// response.incomplete)를 호출자에게 넘긴 뒤의 끊김·읽기 오류는 성공으로 친다 — Codex 는 끝 이벤트를 받자마자 연결을
// 닫고, Upstage 처럼 그 뒤 EOF 를 늦게 주는 provider 가 있어 응답을 다 받고도 "호출자 취소"로 남았다.
func relayResponsesSSE(w http.ResponseWriter, r *http.Request, up *http.Response, p *config.ProviderConfig, pm *gate.Permit, a *Attempt, timer *time.Timer, timedOut *atomic.Bool) (usage Usage, content, reasoning string, ok, started bool, preStart *callError) {
	fl, _ := w.(http.Flusher)
	start := func() { // 첫 줄을 쓰기 직전에 한 번 — 이때부터 폴백 불가
		if !started {
			started = true
			w.Header().Set("Cache-Control", "no-cache")
			w.WriteHeader(up.StatusCode)
		}
	}
	idle := p.StreamIdleTimeout.Duration
	timer.Reset(idle)
	rd := bufio.NewReaderSize(up.Body, 64<<10)
	done := false                // 끝 이벤트를 호출자에게 넘겼다
	var bf *responsesBlockFilter // block 단계: 도구 호출 항목부터 끝 이벤트까지 모아 판정(llmgw#92)
	if n := policyFrom(r.Context()); n != nil && n.mode == toolpolicy.Block {
		bf = &responsesBlockFilter{note: n}
	}
	var textBuf, reasonBuf strings.Builder
	var completedContent, completedReason string
	finish := func() (string, string) {
		c, rs := strings.TrimSpace(textBuf.String()), strings.TrimSpace(reasonBuf.String())
		if completedContent != "" {
			c = completedContent
		}
		if completedReason != "" {
			rs = completedReason
		}
		return splitThink(c, rs)
	}
	for {
		line, rerr := readLine(rd, int(p.MaxResponseBytes))
		if len(line) > 0 {
			timer.Stop() // 호출자에게 넘기는 동안은 idle 로 세지 않는다
			if u, found := usageFromResponsesSSE(line); found {
				usage = u
			}
			if dc, dr, fc, fr := outputFromResponsesSSE(line); dc != "" || dr != "" || fc != "" || fr != "" {
				if dc != "" && textBuf.Len() < logBodyMax {
					textBuf.WriteString(dc)
				}
				if dr != "" && reasonBuf.Len() < logBodyMax {
					reasonBuf.WriteString(dr)
				}
				if fc != "" {
					completedContent = fc
				}
				if fr != "" {
					completedReason = fr
				}
			}
			outLines := [][]byte{line}
			if bf != nil {
				outLines = bf.feed(line)
			}
			var err error
			for _, ol := range outLines {
				start()
				if _, err = w.Write(ol); err != nil {
					break
				}
			}
			if err != nil {
				content, reasoning = finish()
				if done {
					pm.Report(true)
					return usage, content, reasoning, true, started, nil
				}
				pm.ReportNeutral() // 호출자 쪽 전달 실패는 provider 탓이 아니다
				a.Error, a.Detail = "호출자 전달 실패", err.Error()
				return usage, content, reasoning, false, started, nil
			}
			if fl != nil && started {
				fl.Flush()
			}
			done = done || responsesSSEDone(line)
			timer.Reset(idle)
		}
		if rerr == nil {
			continue
		}
		content, reasoning = finish()
		if rerr == io.EOF || done {
			if bf != nil {
				for _, ol := range bf.end() { // 끝 이벤트 없이 끝났으면 붙잡아 둔 줄을 그대로
					start()
					w.Write(ol)
				}
			}
			if !started { // 줄 하나 없이 끝난 스트림 — 아무것도 안 보냈으니 다음 시도로
				ce := &callError{msg: "빈 스트림", kind: "빈 스트림", retryable: true}
				pm.Report(false)
				a.setError(ce)
				return usage, content, reasoning, false, false, ce
			}
			pm.Report(true)
			return usage, content, reasoning, true, true, nil
		}
		var ce *callError
		switch {
		case rerr == errLineTooLong:
			ce = &callError{msg: fmt.Sprintf("스트림 한 줄이 max_response_bytes(%d) 초과", p.MaxResponseBytes), kind: "스트림 줄이 너무 김"}
		case timedOut.Load():
			ce = &callError{msg: fmt.Sprintf("스트림 %s 동안 응답 없음", idle), kind: "스트림 idle 타임아웃"}
		case r.Context().Err() != nil:
			pm.ReportNeutral()
			a.Error, a.Detail = "호출자 취소", rerr.Error()
			return usage, content, reasoning, false, started, nil
		default:
			ce = &callError{msg: "스트림 읽기: " + rerr.Error(), kind: "스트림 읽기 실패"}
		}
		pm.Report(false)
		a.setError(ce)
		if !started {
			ce.retryable = true
			return usage, content, reasoning, false, false, ce
		}
		return usage, content, reasoning, false, true, nil
	}
}

// isEventStream 은 Content-Type 이 SSE 인지다.
func isEventStream(ct string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(ct)), "text/event-stream")
}

// responsesUsage 는 Responses API 의 usage 객체다. cost 는 OpenRouter 가 더 싣는 요청 비용(USD)이다(llmgw#106).
type responsesUsage struct {
	InputTokens        int     `json:"input_tokens"`
	OutputTokens       int     `json:"output_tokens"`
	Cost               float64 `json:"cost"`
	InputTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
	OutputTokensDetails struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"output_tokens_details"`
}

func (u *responsesUsage) usage() Usage {
	return Usage{PromptTokens: u.InputTokens, CompletionTokens: u.OutputTokens, ReasoningTokens: u.OutputTokensDetails.ReasoningTokens,
		Cost: u.Cost, CachedTokens: u.InputTokensDetails.CachedTokens}
}

// usageFromResponses 는 스트림이 아닌 응답 본문({"usage":{...}})에서 usage 를 꺼낸다.
func usageFromResponses(raw []byte) (Usage, bool) {
	var r struct {
		Usage *responsesUsage `json:"usage"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Usage == nil {
		return Usage{}, false
	}
	return r.Usage.usage(), true
}

// usageFromResponsesSSE 는 SSE data 줄이 response.completed 이벤트면 response.usage 를 꺼낸다.
// response.incomplete·response.failed 에 usage 가 실려 있으면 그것도 받는다(중간에 끝나도 쓴 토큰은 센다).
// responsesSSEDone 은 SSE 줄이 정상 끝 이벤트(response.completed·response.incomplete)인지다.
func responsesSSEDone(line []byte) bool {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok || (!bytes.Contains(data, []byte(`"response.completed"`)) && !bytes.Contains(data, []byte(`"response.incomplete"`))) {
		return false
	}
	var ev struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(bytes.TrimSpace(data), &ev) == nil && (ev.Type == "response.completed" || ev.Type == "response.incomplete")
}

func usageFromResponsesSSE(line []byte) (Usage, bool) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"usage"`)) {
		return Usage{}, false
	}
	if !bytes.Contains(data, []byte(`"response.completed"`)) && !bytes.Contains(data, []byte(`"response.incomplete"`)) &&
		!bytes.Contains(data, []byte(`"response.failed"`)) {
		return Usage{}, false
	}
	var ev struct {
		Type     string `json:"type"`
		Response struct {
			Usage *responsesUsage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ev) != nil || ev.Response.Usage == nil {
		return Usage{}, false
	}
	switch ev.Type {
	case "response.completed", "response.incomplete", "response.failed":
		return ev.Response.Usage.usage(), true
	}
	return Usage{}, false
}

// responsesInputLog 는 Responses 요청 본문에서 instructions 와 input 을 꺼내 메시지 배열 JSON(chatInputLog)으로 바꾼다(llmgw#74).
// 도구 정의(tools)는 크기가 크고 요청마다 반복되므로 스키마는 제외하고 이름 목록만 role "tools" 메시지로 맨 앞에 남긴다(llmgw#85).
func responsesInputLog(body map[string]json.RawMessage) string {
	var msgs []Message
	if names := responsesToolNames(body["tools"]); len(names) > 0 {
		msgs = append(msgs, Message{Role: "tools", Content: strings.Join(names, ", ")})
	}
	if raw, ok := body["instructions"]; ok {
		var inst string
		if json.Unmarshal(raw, &inst) == nil && strings.TrimSpace(inst) != "" {
			msgs = append(msgs, Message{Role: "system", Content: inst})
		}
	}
	raw, ok := body["input"]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return chatInputLog(msgs)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		msgs = append(msgs, Message{Role: "user", Content: s})
		return chatInputLog(msgs)
	}
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil {
		return truncateBody(string(raw))
	}
	for _, item := range items {
		var it struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Name      string          `json:"name"`
			Arguments string          `json:"arguments"`
			Output    json.RawMessage `json:"output"`
			Content   json.RawMessage `json:"content"`
		}
		if json.Unmarshal(item, &it) != nil {
			continue
		}
		switch {
		case it.Type == "function_call":
			msgs = append(msgs, Message{Role: "assistant", Content: "[도구 호출: " + it.Name + "]\n" + it.Arguments})
		case it.Type == "function_call_output":
			msgs = append(msgs, Message{Role: "tool", Content: responsesContentText(it.Output)})
		case it.Role != "":
			if txt := responsesContentText(it.Content); txt != "" {
				msgs = append(msgs, Message{Role: it.Role, Content: txt})
			}
		}
	}
	if len(msgs) > 0 {
		return chatInputLog(msgs)
	}
	return truncateBody(string(raw))
}

// responsesToolNames 는 Responses 본문 tools 배열의 도구 이름이다. function·custom 은 name, 그 밖(web_search 등)은 type 을 쓴다.
func responsesToolNames(raw json.RawMessage) []string {
	var tools []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		n := strings.TrimSpace(t.Name)
		if n == "" {
			n = strings.TrimSpace(t.Type)
		}
		if n != "" {
			names = append(names, n)
		}
	}
	return names
}

func responsesContentText(raw json.RawMessage) string {
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) == nil && len(parts) > 0 {
		var out []string
		for _, p := range parts {
			if strings.TrimSpace(p.Text) != "" {
				out = append(out, p.Text)
			} else if ph := mediaPlaceholder(p.Type); ph != "" {
				out = append(out, ph) // input_image 등은 base64 원문 대신 자리표시로(llmgw#100)
			}
		}
		if len(out) > 0 {
			return strings.Join(out, "\n")
		}
	}
	return strings.TrimSpace(string(raw))
}

type responsesOutputItem struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
	Content   []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Summary []struct {
		Text string `json:"text"`
	} `json:"summary"`
}

func parseResponsesOutputItems(items []responsesOutputItem) (content, reasoning string) {
	var cParts, rParts []string
	for _, it := range items {
		switch it.Type {
		case "reasoning":
			for _, s := range it.Summary {
				if strings.TrimSpace(s.Text) != "" {
					rParts = append(rParts, s.Text)
				}
			}
			for _, c := range it.Content {
				if strings.TrimSpace(c.Text) != "" {
					rParts = append(rParts, c.Text)
				}
			}
		case "function_call":
			cParts = append(cParts, "[도구 호출: "+it.Name+"]\n"+it.Arguments)
		default:
			for _, c := range it.Content {
				if strings.TrimSpace(c.Text) != "" {
					cParts = append(cParts, c.Text)
				}
			}
		}
	}
	return splitThink(strings.Join(cParts, "\n\n"), strings.Join(rParts, "\n\n"))
}

// outputFromResponses 는 비스트리밍 Responses 응답 본문에서 출력·추론 텍스트를 꺼낸다(llmgw#74).
func outputFromResponses(raw []byte) (content, reasoning string) {
	var r struct {
		Output []responsesOutputItem `json:"output"`
	}
	if json.Unmarshal(raw, &r) == nil && len(r.Output) > 0 {
		c, rs := parseResponsesOutputItems(r.Output)
		if c != "" || rs != "" {
			return c, rs
		}
	}
	return "", ""
}

// outputFromResponsesSSE 는 Responses SSE 한 줄에서 델타 조각(deltaContent, deltaReason) 또는 완료 이벤트의 전체 출력(fullContent, fullReason)을 꺼낸다.
func outputFromResponsesSSE(line []byte) (deltaContent, deltaReason, fullContent, fullReason string) {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok {
		return "", "", "", ""
	}
	data = bytes.TrimSpace(data)
	if bytes.Contains(data, []byte(`.delta"`)) {
		var ev struct {
			Type  string `json:"type"`
			Delta string `json:"delta"`
		}
		if json.Unmarshal(data, &ev) == nil && ev.Delta != "" {
			switch ev.Type {
			case "response.output_text.delta":
				return ev.Delta, "", "", ""
			case "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
				return "", ev.Delta, "", ""
			}
		}
		return "", "", "", ""
	}
	if bytes.Contains(data, []byte(`"response.completed"`)) || bytes.Contains(data, []byte(`"response.incomplete"`)) {
		var ev struct {
			Type     string `json:"type"`
			Response struct {
				Output []responsesOutputItem `json:"output"`
			} `json:"response"`
		}
		if json.Unmarshal(data, &ev) == nil && (ev.Type == "response.completed" || ev.Type == "response.incomplete") && len(ev.Response.Output) > 0 {
			fc, fr := parseResponsesOutputItems(ev.Response.Output)
			return "", "", fc, fr
		}
	}
	return "", "", "", ""
}
