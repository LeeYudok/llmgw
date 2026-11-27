package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/store"
	"github.com/leeyudok/llmgw/toolpolicy"
	"gorm.io/gorm"
)

// 에이전트 도구 정책(llmgw#92). 클라이언트별 단계(agent_tool_policies)와 도구 카탈로그(agent_tool_catalogs)를 DB 에서 읽어
//   - guide·block: 도구를 선언한 요청에 카탈로그 지침을 넣는다(chat 은 앞쪽 system 메시지 뒤에 system 한 개, Responses 는 instructions 끝)
//   - block: 응답의 셸 도구 호출에 금지 명령이 있으면 그 응답의 도구 호출을 모두 빼고 안내 문장(toolpolicy.Notice)으로 바꾼다.
//     chat 은 요청 로그 policy 와 같은 parseToolCalls 로 읽는다 — 네이티브 tool_calls, 없으면 본문 <tool>{…}</tool> 태그(llmgw#153)
//
// 스트리밍은 첫 도구 호출이 시작되는 지점(chat 은 첫 tool_calls 조각이나 본문 태그 머리)부터 끝 이벤트까지 모아 두고 판정한다
// (그 앞의 추론·본문은 그대로 흘린다).

// policyRefreshEvery 는 정책·카탈로그 변경을 확인하는 최소 간격이다.
const policyRefreshEvery = 5 * time.Second

// toolPolicies 는 DB 의 정책·카탈로그 사본이다. 요청이 올 때 간격이 지났으면 그 요청이 한 번 다시 읽는다(나머지는 옛 사본).
type toolPolicies struct {
	db      *gorm.DB
	cur     atomic.Pointer[policySnapshot]
	checked atomic.Int64 // 마지막 확인 시각(UnixNano)
	mu      sync.Mutex   // 다시 읽기는 한 번에 하나만
	lastErr string
}

// policySnapshot 은 한 시점의 정책이다. 만든 뒤에는 고치지 않는다.
type policySnapshot struct {
	stamp      string
	modes      map[string]string // client → guide·block (observe 는 넣지 않는다)
	ix         toolpolicy.Index
	guide      string // guide 단계 지침
	guideBlock string // block 단계 지침(금지 명령을 막는다는 문장 포함)
}

func newToolPolicies(db *gorm.DB) *toolPolicies {
	if db == nil {
		return nil
	}
	p := &toolPolicies{db: db}
	p.cur.Store(&policySnapshot{modes: map[string]string{}})
	p.refresh()
	return p
}

// forClient 는 client 의 정책 단계와 그때의 사본이다. observe 면 사본은 nil 이다.
func (p *toolPolicies) forClient(client string) (string, *policySnapshot) {
	if p == nil || client == "" {
		return toolpolicy.Observe, nil
	}
	if time.Since(time.Unix(0, p.checked.Load())) >= policyRefreshEvery && p.mu.TryLock() {
		p.refreshLocked()
		p.mu.Unlock()
	}
	s := p.cur.Load()
	mode := s.modes[client]
	if mode == "" {
		return toolpolicy.Observe, nil
	}
	return mode, s
}

func (p *toolPolicies) refresh() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.refreshLocked()
}

// refreshLocked 는 두 테이블의 행 수·최근 수정 시각이 바뀌었을 때만 다시 만든다. 읽기 실패면 옛 사본을 둔다.
func (p *toolPolicies) refreshLocked() {
	p.checked.Store(time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	db := p.db.WithContext(ctx)
	stamp, err := policyStamp(db)
	if err != nil {
		p.logErr("에이전트 도구 정책 읽기 실패: " + err.Error())
		return
	}
	if stamp == p.cur.Load().stamp {
		return
	}
	var pols []store.AgentToolPolicy
	var cats []store.AgentToolCatalog
	if err := db.Find(&pols).Error; err != nil {
		p.logErr("에이전트 도구 정책 읽기 실패: " + err.Error())
		return
	}
	if err := db.Order("name").Find(&cats).Error; err != nil {
		p.logErr("에이전트 도구 카탈로그 읽기 실패: " + err.Error())
		return
	}
	s := &policySnapshot{stamp: stamp, modes: map[string]string{}}
	for _, r := range pols {
		if r.Mode == toolpolicy.Guide || r.Mode == toolpolicy.Block {
			s.modes[r.Client] = r.Mode
		}
	}
	tools := CatalogTools(cats)
	s.ix = toolpolicy.NewIndex(tools)
	s.guide, _ = toolpolicy.BuildGuide(tools, false)
	s.guideBlock, _ = toolpolicy.BuildGuide(tools, true)
	p.cur.Store(s)
	p.lastErr = ""
	if len(s.modes) > 0 {
		log.Printf("llmgw: 에이전트 도구 정책 반영 — guide·block 클라이언트 %d개, 카탈로그 %d개", len(s.modes), len(cats))
	}
}

func (p *toolPolicies) logErr(msg string) {
	if msg != p.lastErr {
		p.lastErr = msg
		log.Print("llmgw: " + msg)
	}
}

// policyStamp 는 정책·카탈로그 테이블의 변경 표지다(행 수 + 최근 수정 시각).
func policyStamp(db *gorm.DB) (string, error) {
	var parts []string
	for _, m := range []any{&store.AgentToolPolicy{}, &store.AgentToolCatalog{}} {
		var n int64
		var at any
		if err := db.Model(m).Select("COUNT(*), MAX(updated_at)").Row().Scan(&n, &at); err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%d/%v", n, at))
	}
	return strings.Join(parts, "|"), nil
}

// CatalogTools 는 카탈로그 행을 정책 판정용 항목으로 바꾼다(콘솔도 쓴다).
func CatalogTools(rows []store.AgentToolCatalog) []toolpolicy.Tool {
	out := make([]toolpolicy.Tool, 0, len(rows))
	for _, r := range rows {
		out = append(out, toolpolicy.Tool{Name: r.Name, Label: r.Label, Commands: []string(r.Commands), Status: r.Status,
			Alternative: r.Alternative, Installed: r.Installed, Why: r.Why, DangerousArgs: []string(r.DangerousArgs)})
	}
	return out
}

func (s *policySnapshot) guideFor(mode string) string {
	if mode == toolpolicy.Block {
		return s.guideBlock
	}
	return s.guide
}

// ── 요청 한 건의 정책 ────────────────────────────────────────────────────────

// policyNote 는 요청 한 건에 적용한 정책이다. 요청 로그(policy 컬럼)와 막기 판정이 같은 사본을 본다.
type policyNote struct {
	mode string
	snap *policySnapshot
}

type policyKey struct{}

func withPolicy(ctx context.Context, n *policyNote) context.Context {
	return context.WithValue(ctx, policyKey{}, n)
}

func policyFrom(ctx context.Context) *policyNote {
	n, _ := ctx.Value(policyKey{}).(*policyNote)
	return n
}

// blocks 는 이 요청이 block 단계일 때 도구 호출들의 금지 명령·위험 인자다(llmgw#110).
func (n *policyNote) blocks(calls []toolCall) []toolpolicy.Blocked {
	if n == nil || n.mode != toolpolicy.Block || n.snap == nil || len(calls) == 0 {
		return nil
	}
	return n.snap.ix.Blocks(callsInvocations(calls))
}

// policyLabel 은 요청 로그 policy 컬럼 값이다 — observe 는 빈 값, 금지 명령을 막았으면 blocked.
func policyLabel(ctx context.Context, resp *Response) string {
	n := policyFrom(ctx)
	if n == nil || n.mode == toolpolicy.Observe {
		return ""
	}
	if len(n.blocks(parseToolCalls(resp))) > 0 {
		return "blocked"
	}
	return n.mode
}

// applyPolicy 는 client 의 정책을 찾아 ctx 에 싣는다. tools 가 없는 요청(에이전트가 아닌 호출)은 정책을 적용하지 않는다.
func (g *Gateway) applyPolicy(ctx context.Context, client string, tools bool) (context.Context, *policyNote) {
	if !tools {
		return ctx, nil
	}
	mode, snap := g.policies.forClient(client)
	if snap == nil {
		return ctx, nil
	}
	n := &policyNote{mode: mode, snap: snap}
	return withPolicy(ctx, n), n
}

// injectChatGuide 는 앞쪽 system·developer 메시지 바로 뒤에 지침 system 메시지를 넣은 새 목록이다(호출자 프롬프트가 맨 앞에 남아 캐시 접두가 유지된다).
func injectChatGuide(msgs []Message, guide string) []Message {
	i := 0
	for i < len(msgs) && (msgs[i].Role == "system" || msgs[i].Role == "developer") {
		i++
	}
	out := make([]Message, 0, len(msgs)+1)
	out = append(out, msgs[:i]...)
	out = append(out, Message{Role: "system", Content: guide})
	return append(out, msgs[i:]...)
}

// injectResponsesGuide 는 Responses 본문 instructions 끝에 지침을 붙인다(없거나 문자열이 아니면 지침만).
func injectResponsesGuide(body map[string]json.RawMessage, guide string) {
	var inst string
	if raw, ok := body["instructions"]; ok {
		json.Unmarshal(raw, &inst)
	}
	if strings.TrimSpace(inst) != "" {
		inst += "\n\n" + guide
	} else {
		inst = guide
	}
	b, _ := json.Marshal(inst)
	body["instructions"] = b
}

// ── chat 응답 막기 ───────────────────────────────────────────────────────────

// blockChatResponse 는 비스트리밍 chat 응답의 도구 호출에 금지 명령이 있으면 도구 호출을 지우고 안내 문장으로 바꾼다.
// 도구 호출은 요청 로그 policy(policyLabel)와 같은 parseToolCalls 로 읽는다 — 네이티브 tool_calls, 없으면 본문의
// <tool>{…}</tool> 태그·[도구 호출: …] 머리줄(llmgw#153, 본문 태그를 실행하는 Hermes 류 클라이언트). 네이티브면 본문 뒤에
// 안내를 붙이고, 본문에서 읽었으면 첫 호출 머리부터 끝까지를 안내로 바꾼다(호출자가 태그를 받지 않게).
func blockChatResponse(n *policyNote, resp *Response) bool {
	if resp == nil {
		return false
	}
	calls, keep := nativeToolCalls(resp.ToolCalls), resp.Content
	if len(calls) == 0 {
		calls = contentToolCalls(resp.Content)
		if i := contentToolStart(keep); i >= 0 {
			keep = strings.TrimSpace(keep[:i])
		}
	}
	b := n.blocks(calls)
	if len(b) == 0 {
		return false
	}
	notice := toolpolicy.Notice(b)
	if strings.TrimSpace(keep) != "" {
		notice = keep + "\n\n" + notice
	}
	resp.Content, resp.ToolCalls, resp.FinishReason = notice, nil, "stop"
	return true
}

// chatToolAcc 는 chat SSE 의 delta.tool_calls 조각을 index 별로 모은다.
// 요청 로그용(full=false)은 인자를 logBodyMax 까지만 모은다. 막기 판정용(full=true, chatBlockFilter)은 자르지 않는다 —
// 자른 인자는 JSON 이 깨져 명령을 하나도 못 읽어, 긴 명령이 스트림일 때만 정책을 지나갔다(llmgw#146).
// 막기 필터는 판정까지 줄을 전부 모아 두므로 인자를 다 모아도 메모리 상한은 그대로다.
type chatToolAcc struct {
	calls []chatToolCall
	full  bool
}

type chatToolCall struct {
	ID       string `json:"id,omitempty"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

// add 는 SSE 한 줄을 읽어 tool_calls 조각을 더한다. 조각이 있었으면 true.
func (a *chatToolAcc) add(line []byte) bool {
	data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:"))
	if !ok || !bytes.Contains(data, []byte(`"tool_calls"`)) {
		return false
	}
	var ch struct {
		Choices []struct {
			Delta struct {
				ToolCalls []struct {
					Index    int    `json:"index"`
					ID       string `json:"id"`
					Type     string `json:"type"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ch) != nil {
		return false
	}
	found := false
	for _, c := range ch.Choices {
		for _, t := range c.Delta.ToolCalls {
			if t.Index < 0 || t.Index > 255 {
				continue
			}
			found = true
			for len(a.calls) <= t.Index {
				a.calls = append(a.calls, chatToolCall{Type: "function"})
			}
			cur := &a.calls[t.Index]
			if t.ID != "" {
				cur.ID = t.ID
			}
			if t.Type != "" {
				cur.Type = t.Type
			}
			cur.Function.Name += t.Function.Name
			if a.full || len(cur.Function.Arguments) < logBodyMax {
				cur.Function.Arguments += t.Function.Arguments
			}
		}
	}
	return found
}

// raw 는 모은 도구 호출을 OpenAI tool_calls 원문으로 바꾼다(없으면 nil).
func (a *chatToolAcc) raw() json.RawMessage {
	if len(a.calls) == 0 {
		return nil
	}
	b, _ := json.Marshal(a.calls)
	return b
}

// chatBlockFilter 는 block 단계 chat 스트림을 중계한다. 첫 tool_calls 조각, 또는 모은 본문에 도구 호출 머리
// (<tool>·[도구 호출: , llmgw#153)가 나타난 줄부터 [DONE] 까지 모아 두었다가 금지 명령이 없으면 그대로, 있으면 안내 문장 조각 +
// finish_reason stop + [DONE] 으로 바꿔 보낸다. 머리가 조각 경계에 걸치면 그 앞 조각(머리 앞부분, 예 "<to")은 이미 나갔지만
// 머리가 온전한 태그는 호출자에게 가지 않는다. 판정은 요청 로그 policy 와 같은 parseToolCalls(모은 tool_calls, 본문)다.
type chatBlockFilter struct {
	note      *policyNote
	out       func([]byte) error
	acc       chatToolAcc
	content   strings.Builder // delta.content 전부(본문 태그 판정, 요청 로그와 같은 splitThink 뒤 본문을 본다)
	buffering bool
	resolved  bool
	dropped   bool // 막았다 — 뒤따르는 upstream 줄은 버린다
	buf       [][]byte
	id, model string
}

func (f *chatBlockFilter) line(l []byte) error {
	if f.dropped {
		return nil
	}
	if f.resolved {
		return f.out(l)
	}
	f.meta(l)
	native := f.acc.add(l)
	marker := f.addContent(l)
	if !f.buffering {
		if !native && !marker {
			return f.out(l)
		}
		f.buffering = true
	}
	f.buf = append(f.buf, append([]byte(nil), l...))
	if data, ok := bytes.CutPrefix(bytes.TrimSpace(l), []byte("data:")); ok && string(bytes.TrimSpace(data)) == "[DONE]" {
		return f.finish()
	}
	return nil
}

func (f *chatBlockFilter) meta(l []byte) {
	if f.id != "" {
		return
	}
	data, ok := bytes.CutPrefix(bytes.TrimSpace(l), []byte("data:"))
	if !ok {
		return
	}
	var ch struct {
		ID    string `json:"id"`
		Model string `json:"model"`
	}
	if json.Unmarshal(bytes.TrimSpace(data), &ch) == nil {
		f.id, f.model = ch.ID, ch.Model
	}
}

// addContent 는 줄의 delta.content 를 모으고, 모은 본문에 도구 호출 머리가 이번 줄로 나타났으면(조각 경계에 걸친 것 포함) true.
func (f *chatBlockFilter) addContent(l []byte) bool {
	c, _ := deltaFromSSE(l)
	if c == "" {
		return false
	}
	from := max(f.content.Len()-(contentToolMarkerMax-1), 0)
	f.content.WriteString(c)
	return contentToolStart(f.content.String()[from:]) >= 0
}

// finish 는 모아 둔 줄을 판정해 내보낸다. 스트림이 [DONE] 없이 끝났을 때도 부른다.
func (f *chatBlockFilter) finish() error {
	if f.resolved || !f.buffering {
		f.resolved = true
		return nil
	}
	f.resolved = true
	content, _ := splitThink(f.content.String(), "")
	b := f.note.blocks(parseToolCalls(&Response{ToolCalls: f.acc.raw(), Content: content}))
	if len(b) == 0 {
		for _, l := range f.buf {
			if err := f.out(l); err != nil {
				return err
			}
		}
		return nil
	}
	f.dropped = true
	chunk := func(delta map[string]any, finish any) []byte {
		j, _ := json.Marshal(map[string]any{
			"id": f.id, "object": "chat.completion.chunk", "created": time.Now().Unix(), "model": f.model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		return append(append([]byte("data: "), j...), '\n', '\n')
	}
	for _, l := range [][]byte{
		chunk(map[string]any{"content": "\n\n" + toolpolicy.Notice(b)}, nil),
		chunk(map[string]any{}, "stop"),
		[]byte("data: [DONE]\n\n"),
	} {
		if err := f.out(l); err != nil {
			return err
		}
	}
	return nil
}

// ── Responses 응답 막기 ──────────────────────────────────────────────────────

// responsesToolItem 은 Responses 출력 항목 중 도구 호출로 보는 것이다.
func responsesToolItem(typ string) bool {
	switch typ {
	case "function_call", "local_shell_call", "custom_tool_call", "shell_call":
		return true
	}
	return false
}

// responsesItemCall 은 Responses 출력 항목 하나를 도구 호출로 읽는다(셸 명령 판정용).
func responsesItemCall(raw json.RawMessage) (toolCall, bool) {
	var it struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Input     string          `json:"input"`
		Action    json.RawMessage `json:"action"`
	}
	if json.Unmarshal(raw, &it) != nil || !responsesToolItem(it.Type) {
		return toolCall{}, false
	}
	switch it.Type {
	case "local_shell_call", "shell_call": // action.command 가 argv 배열
		return toolCall{Name: "local_shell", Args: string(it.Action)}, true
	case "custom_tool_call":
		return toolCall{Name: it.Name, Args: it.Input}, true
	}
	return toolCall{Name: it.Name, Args: it.Arguments}, true
}

// noticeItem 은 막은 도구 호출 대신 넣는 assistant 메시지 항목이다.
func noticeItem(text, status string) map[string]any {
	content := []any{}
	if status == "completed" {
		content = []any{map[string]any{"type": "output_text", "text": text, "annotations": []any{}}}
	}
	return map[string]any{"type": "message", "id": "msg_llmgw_policy", "role": "assistant", "status": status, "content": content}
}

// blockResponsesOutput 은 Responses response 객체(JSON)의 output 에서 도구 호출을 판정해, 금지 명령이 있으면
// keep 개 앞 항목(이미 보낸 것)과 비도구 항목만 남기고 안내 메시지를 붙인 새 객체를 돌려준다. keep < 0 이면 도구 호출만 뺀다.
func blockResponsesOutput(n *policyNote, resp json.RawMessage, keep int) (json.RawMessage, string, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(resp, &obj) != nil {
		return nil, "", false
	}
	var items []json.RawMessage
	if json.Unmarshal(obj["output"], &items) != nil {
		return nil, "", false
	}
	var calls []toolCall
	for _, it := range items {
		if c, ok := responsesItemCall(it); ok {
			calls = append(calls, c)
		}
	}
	b := n.blocks(calls)
	if len(b) == 0 {
		return nil, "", false
	}
	notice := toolpolicy.Notice(b)
	kept := []any{}
	for i, it := range items {
		if keep >= 0 && i >= keep {
			break
		}
		if _, isCall := responsesItemCall(it); isCall {
			continue
		}
		kept = append(kept, it)
	}
	kept = append(kept, noticeItem(notice, "completed"))
	obj["output"], _ = json.Marshal(kept)
	out, _ := json.Marshal(obj)
	return out, notice, true
}

// blockResponsesJSON 은 비스트리밍 Responses 응답 본문을 판정해 바꾼다(바꿀 게 없으면 원문).
func blockResponsesJSON(n *policyNote, body []byte) []byte {
	if n == nil || n.mode != toolpolicy.Block {
		return body
	}
	if out, _, ok := blockResponsesOutput(n, body, -1); ok {
		return out
	}
	return body
}

// responsesBlockFilter 는 block 단계 Responses SSE 를 중계한다. 도구 호출 항목(response.output_item.added)이 시작되면
// 끝 이벤트(response.completed·incomplete)까지 모아 두었다가, 금지 명령이 없으면 그대로, 있으면 안내 메시지 이벤트와
// 도구 호출을 뺀 끝 이벤트로 바꿔 내보낸다. event: 줄은 짝 data: 줄을 볼 때까지 붙잡아 둔다.
type responsesBlockFilter struct {
	note      *policyNote
	pending   [][]byte
	buffering bool
	resolved  bool
	dropped   bool // 막았다 — 끝 이벤트 뒤 upstream 줄은 버린다
	buf       [][]byte
	passed    int // 그대로 보낸 출력 항목 수(output_item.added 기준)
}

// feed 는 upstream 한 줄을 받아 지금 호출자에게 보낼 줄들을 돌려준다.
func (f *responsesBlockFilter) feed(line []byte) [][]byte {
	if f.resolved {
		if f.dropped {
			return nil
		}
		return [][]byte{line}
	}
	l := append([]byte(nil), line...)
	t := bytes.TrimSpace(l)
	if f.buffering {
		f.buf = append(f.buf, l)
		if data, ok := bytes.CutPrefix(t, []byte("data:")); ok {
			var ev struct {
				Type     string          `json:"type"`
				Response json.RawMessage `json:"response"`
			}
			if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil && (ev.Type == "response.completed" || ev.Type == "response.incomplete") {
				return f.resolve(ev.Type, ev.Response)
			}
		}
		return nil
	}
	if bytes.HasPrefix(t, []byte("event:")) {
		f.pending = append(f.pending, l)
		return nil
	}
	if data, ok := bytes.CutPrefix(t, []byte("data:")); ok {
		var ev struct {
			Type string `json:"type"`
			Item struct {
				Type string `json:"type"`
			} `json:"item"`
		}
		if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil && ev.Type == "response.output_item.added" {
			if responsesToolItem(ev.Item.Type) {
				f.buffering = true
				f.buf = append(f.pending, l)
				f.pending = nil
				return nil
			}
			f.passed++
		}
	}
	out := append(f.pending, l)
	f.pending = nil
	return out
}

// end 는 스트림이 끝 이벤트 없이 끝났을 때 붙잡아 둔 줄을 그대로 돌려준다.
func (f *responsesBlockFilter) end() [][]byte {
	if f.resolved {
		return nil
	}
	f.resolved = true
	return append(f.pending, f.buf...)
}

func (f *responsesBlockFilter) resolve(typ string, resp json.RawMessage) [][]byte {
	f.resolved = true
	newResp, notice, ok := blockResponsesOutput(f.note, resp, f.passed)
	if !ok {
		return f.buf
	}
	f.dropped = true
	var out [][]byte
	emit := func(evType string, v map[string]any) {
		v["type"] = evType
		j, _ := json.Marshal(v)
		out = append(out, []byte("event: "+evType+"\n"), append(append([]byte("data: "), j...), '\n'), []byte("\n"))
	}
	idx := f.passed
	emit("response.output_item.added", map[string]any{"output_index": idx, "item": noticeItem("", "in_progress")})
	emit("response.output_text.delta", map[string]any{"item_id": "msg_llmgw_policy", "output_index": idx, "content_index": 0, "delta": notice})
	emit("response.output_text.done", map[string]any{"item_id": "msg_llmgw_policy", "output_index": idx, "content_index": 0, "text": notice})
	emit("response.output_item.done", map[string]any{"output_index": idx, "item": noticeItem(notice, "completed")})
	emit(typ, map[string]any{"response": newResp})
	return out
}
