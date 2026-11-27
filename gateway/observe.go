package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log"
	"math"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
)

type clientStats struct {
	Calls, OK, Fail, Rejected, Cached, PromptTokens, CompletionTokens atomic.Int64
}

// ClientStat 은 클라이언트별 누적 사용량이다.
type ClientStat struct {
	Calls, OK, Fail, Rejected, Cached int64
	PromptTokens, CompletionTokens    int64
	InFlight, Waiting                 int64
}

// ClientStats 는 클라이언트별 사용량 스냅샷을 돌려준다(설정 파일 client + clients_file 의 동적 client).
// 동적 client 는 다시 읽어도 이름이 같으면 카운터를 이어 가고, 파일에서 빠지면 목록에서도 빠진다.
func (g *Gateway) ClientStats() map[string]ClientStat {
	entries := g.clients.snapshot()
	out := make(map[string]ClientStat, len(entries))
	for name, e := range entries {
		s, gt := e.stats, e.gate
		out[name] = ClientStat{
			Calls: s.Calls.Load(), OK: s.OK.Load(), Fail: s.Fail.Load(), Rejected: s.Rejected.Load(),
			Cached: s.Cached.Load(), PromptTokens: s.PromptTokens.Load(), CompletionTokens: s.CompletionTokens.Load(),
			InFlight: gt.InFlight(), Waiting: gt.Waiting(),
		}
	}
	return out
}

// logTSLayout 은 요청 로그·콘솔이 쓰는 KST 시각 문자열이다.
const logTSLayout = "2006-01-02 15:04:05.000"

var kstLoc = func() *time.Location {
	if loc, err := time.LoadLocation("Asia/Seoul"); err == nil {
		return loc
	}
	return time.FixedZone("KST", 9*3600)
}()

// requestLog 는 요청 1건당 JSONL 한 줄(log_path)과 DB 한 행(request_logs)을 남긴다.
// 입·출력 본문(Input·Output)은 DB 행에만 남기고 JSONL 파일에는 넣지 않는다(llmgw#74).
// DB 쓰기는 요청 경로를 막지 않게 버퍼(ch)에 넣고 고루틴 하나가 배치 INSERT 한다. 버퍼가 차면 그 행은 버리고 Dropped 를 센다.
//
// 닫은 뒤의 쓰기(llmgw#148): 설정 다시 읽기는 옛 게이트웨이를 최대 10분 기다린 뒤 닫는다. 그보다 오래 간 스트림·거절 기록이
// 그 뒤에 쓴다. write 는 closeMu 읽기 잠금 안에서 closed 를 보고 보내고, close 는 쓰기 잠금으로 closed 를 세운 다음에야
// 채널·파일을 닫는다 — 닫힌 채널에 보내 panic 하는 일이 없다. 닫힌 뒤 온 행은 넘겨받은 로그(successor, 다시 읽기의 새 게이트웨이)에
// 쓰고, 넘겨받을 로그가 없으면(종료) 행 내용 없이 한 줄 남기고 버린다.
type requestLog struct {
	mu sync.Mutex
	f  *os.File // nil 이면 파일에 쓰지 않는다

	closeMu   sync.RWMutex
	closed    bool
	successor atomic.Pointer[requestLog] // 닫힌 뒤 온 행을 넘길 로그(CarryRuntime 이 단다)

	db      *gorm.DB
	ch      chan store.RequestLog
	done    chan struct{}
	dropped atomic.Int64 // 버린 행 수 — 큐가 찼거나, 닫힌 뒤 와서 넘길 로그가 없었다
	failed  atomic.Int64 // INSERT 실패로 잃은 행 수
	lastErr string

	pricing     atomic.Pointer[pricingTable] // provider_pricing 사본(llmgw#112), writer 가 est_cost 를 채운다
	stopPricing chan struct{}
}

// pricingTable 은 provider_pricing 행을 "공급자\x00모델" → 단가로 둔 것이다. 모델이 빈 키는 공급자 기본 단가다.
type pricingTable map[string]store.ProviderPricing

// pricingReload 는 provider_pricing 을 다시 읽는 간격이다.
const pricingReload = 30 * time.Second

const (
	logQueueSize = 4096                   // 버퍼 행 수. 배치 1건이 1ms 라면 4096 행은 수 초치 — DB 가 그보다 오래 막히면 버린다
	logBatchMax  = 256                    // 한 INSERT 에 넣는 최대 행 수
	logBatchWait = 300 * time.Millisecond // 행이 하나라도 있으면 이만큼 모아서 쓴다
	logBodyMax   = 64 << 10               // 요청·응답 본문 저장 상한(64KiB, llmgw#74)
)

// openRequestLog 는 path 가 있으면 파일을 열고, db 가 있으면 배치 쓰기 고루틴을 띄운다.
func openRequestLog(path string, db *gorm.DB) (*requestLog, error) {
	l := &requestLog{db: db}
	if path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o640)
		if err != nil {
			return nil, err
		}
		l.f = f
	}
	if db != nil {
		l.ch = make(chan store.RequestLog, logQueueSize)
		l.done = make(chan struct{})
		l.stopPricing = make(chan struct{})
		l.loadPricing()
		go l.writer()
		go l.reloadPricing()
	}
	return l, nil
}

// write 는 한 줄을 파일과 DB 큐에 넣는다. 닫힌 뒤면 late 로 넘긴다.
func (l *requestLog) write(line logLine) {
	l.closeMu.RLock()
	if l.closed {
		l.closeMu.RUnlock()
		l.late(line)
		return
	}
	defer l.closeMu.RUnlock()
	if l.f != nil {
		b, _ := json.Marshal(line)
		l.mu.Lock()
		l.f.Write(append(b, '\n'))
		l.mu.Unlock()
	}
	if l.ch == nil {
		return
	}
	select {
	case l.ch <- line.row():
	default:
		l.dropped.Add(1)
	}
}

// late 는 닫힌 뒤 온 행이다 — 넘겨받은 로그가 있으면 거기에 쓰고(그 로그도 닫혔으면 다시 그다음으로), 없으면 버린다.
// 버릴 때 남기는 줄에는 행 내용(본문·클라이언트·라우트)을 넣지 않는다.
func (l *requestLog) late(line logLine) {
	if next := l.successor.Load(); next != nil && next != l {
		next.write(line)
		return
	}
	n := l.dropped.Add(1)
	log.Printf("llmgw: 닫힌 요청 로그에 늦게 온 행 1개를 버림(넘겨받을 로그 없음, 버린 행 누적 %d)", n)
}

// handOff 는 이 로그가 닫힌 뒤 온 행을 next 에 쓰게 한다(설정 다시 읽기, llmgw#148). next 가 nil 이면 넘기지 않는다.
func (l *requestLog) handOff(next *requestLog) {
	if next != l {
		l.successor.Store(next)
	}
}

// row 는 JSONL 한 줄을 DB 행으로 바꾼다. ts 는 KST 문자열이라 다시 시각으로 읽는다.
func (l logLine) row() store.RequestLog {
	ts, err := time.ParseInLocation(logTSLayout, l.TS, kstLoc)
	if err != nil {
		ts = time.Now()
	}
	return store.RequestLog{
		TS: ts, Client: l.Client, Route: l.Route, Kind: l.Kind, Provider: l.Provider, Model: l.Model, OK: l.OK, Cached: l.Cached,
		LatencyMS: l.LatencyMS, WaitMS: l.WaitMS, Steps: l.Steps, PromptTokens: int64(l.PromptTokens), CompletionTokens: int64(l.CompletionTokens),
		ReasoningTokens: int64(l.ReasoningTokens), Error: l.Error, IP: l.IP, UserAgent: l.UserAgent, Repeats: int64(l.Repeats), Reason: l.Reason,
		Attempts: attemptsJSON(l.Attempts), Input: l.Input, Output: l.Output, Session: l.Session, ToolCalls: l.ToolCalls, Commands: l.Commands, Policy: l.Policy,
		Cost: l.Cost, CachedTokens: int64(l.CachedTokens), RequestID: l.RequestID,
	}
}

// estCost 는 provider 가 비용을 알려 주지 않은 행(cost = 0)의 추정 비용이다(llmgw#112).
// 단가는 (공급자, 모델) 행이 먼저, 없으면 공급자 기본(모델 빈 값) 행. 캐시 응답·실패·단가 없음은 0.
// 캐시 적중 입력은 PerMCachedInput(0 이면 입력 단가)으로, 나머지 입력은 PerMInput 으로 센다.
func (t pricingTable) estCost(r store.RequestLog) float64 {
	if t == nil || r.Cost > 0 || r.Cached || !r.OK {
		return 0
	}
	p, ok := t[r.Provider+"\x00"+r.Model]
	if !ok {
		if p, ok = t[r.Provider+"\x00"]; !ok {
			return 0
		}
	}
	cached := min(max(r.CachedTokens, 0), r.PromptTokens)
	cachedPrice := p.PerMCachedInput
	if cachedPrice == 0 {
		cachedPrice = p.PerMInput
	}
	return (float64(r.PromptTokens-cached)*p.PerMInput + float64(cached)*cachedPrice + float64(r.CompletionTokens)*p.PerMOutput) / 1e6
}

// loadPricing 은 provider_pricing 을 읽어 사본을 바꾼다. 실패하면 이전 사본을 둔다.
func (l *requestLog) loadPricing() {
	var rows []store.ProviderPricing
	if err := l.db.Find(&rows).Error; err != nil {
		log.Printf("llmgw: provider_pricing 읽기 실패 — 이전 단가 유지: %v", err)
		return
	}
	t := make(pricingTable, len(rows))
	for _, r := range rows {
		t[r.Provider+"\x00"+r.Model] = r
	}
	l.pricing.Store(&t)
}

// reloadPricing 은 pricingReload 마다 단가를 다시 읽는다. close 가 멈춘다.
func (l *requestLog) reloadPricing() {
	tick := time.NewTicker(pricingReload)
	defer tick.Stop()
	for {
		select {
		case <-l.stopPricing:
			return
		case <-tick.C:
			l.loadPricing()
		}
	}
}

// applyPricing 은 배치의 est_cost 를 채운다.
func (l *requestLog) applyPricing(rows []store.RequestLog) {
	t := l.pricing.Load()
	if t == nil {
		return
	}
	for i := range rows {
		rows[i].EstCost = t.estCost(rows[i])
	}
}

// writer 는 큐를 비우며 배치로 INSERT 한다. 채널이 닫히면 남은 것까지 쓰고 done 을 닫는다.
func (l *requestLog) writer() {
	defer close(l.done)
	batch := make([]store.RequestLog, 0, logBatchMax)
	flush := func() {
		if len(batch) == 0 {
			return
		}
		l.applyPricing(batch)
		if err := l.db.CreateInBatches(batch, logBatchMax).Error; err != nil {
			l.failed.Add(int64(len(batch)))
			if msg := err.Error(); msg != l.lastErr {
				log.Printf("llmgw: request_logs INSERT 실패(%d행 잃음): %v", len(batch), err)
				l.lastErr = msg
			}
		} else {
			l.lastErr = ""
		}
		batch = batch[:0]
	}
	var timer *time.Timer
	var wait <-chan time.Time
	for {
		select {
		case r, ok := <-l.ch:
			if !ok {
				flush()
				return
			}
			batch = append(batch, r)
			if len(batch) >= logBatchMax {
				flush()
				wait = nil
				continue
			}
			if wait == nil {
				if timer == nil {
					timer = time.NewTimer(logBatchWait)
				} else {
					timer.Reset(logBatchWait)
				}
				wait = timer.C
			}
		case <-wait:
			wait = nil
			flush()
		}
	}
}

// flush 는 큐에 쌓인 행을 지금 쓴다(테스트·종료용). 큐가 비고 진행 중인 배치가 끝날 때까지 기다린다.
func (l *requestLog) flush() {
	if l.ch == nil {
		return
	}
	for len(l.ch) > 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(logBatchWait + 50*time.Millisecond)
}

// close 는 파일을 닫고 DB 큐를 비운다. 먼저 closed 를 세워 그 뒤의 write 가 채널·파일에 닿지 않게 한다(llmgw#148).
// 여러 번 불러도 한 번만 닫는다.
func (l *requestLog) close() error {
	l.closeMu.Lock()
	if l.closed {
		l.closeMu.Unlock()
		return nil
	}
	l.closed = true
	l.closeMu.Unlock()
	if l.stopPricing != nil {
		close(l.stopPricing)
	}
	if l.ch != nil {
		close(l.ch)
		select {
		case <-l.done:
		case <-time.After(10 * time.Second):
			log.Print("llmgw: request_logs 큐 비우기 10초 초과 — 남은 행을 버림")
		}
	}
	if l.f != nil {
		return l.f.Close()
	}
	return nil
}

type logLine struct {
	RequestID        string    `json:"request_id,omitempty"`
	TS               string    `json:"ts"`
	Client           string    `json:"client,omitempty"`
	Route            string    `json:"route"`
	Kind             string    `json:"kind,omitempty"` // embeddings 만 적는다(chat 은 비움 — 기존 로그와 같은 모양)
	Provider         string    `json:"provider,omitempty"`
	Model            string    `json:"model,omitempty"`
	OK               bool      `json:"ok"`
	Cached           bool      `json:"cached,omitempty"`
	LatencyMS        int64     `json:"latency_ms"`
	WaitMS           int64     `json:"wait_ms"` // latency_ms 중 llmgw 대기(클라이언트·provider 게이트) — 나머지가 업스트림(llmgw#41)
	Steps            int       `json:"steps,omitempty"`
	PromptTokens     int       `json:"prompt_tokens,omitempty"`
	CompletionTokens int       `json:"completion_tokens,omitempty"`
	ReasoningTokens  int       `json:"reasoning_tokens,omitempty"`
	Cost             float64   `json:"cost,omitempty"`          // provider 가 알려 준 비용(USD, OpenRouter usage.cost, llmgw#101)
	CachedTokens     int       `json:"cached_tokens,omitempty"` // prompt_tokens 중 provider 프롬프트 캐시 적중(llmgw#106)
	Error            string    `json:"error,omitempty"`
	IP               string    `json:"ip,omitempty"`         // 호출처(llmgw#20)
	UserAgent        string    `json:"user_agent,omitempty"` // 호출 도구
	Session          string    `json:"session,omitempty"`    // 앱이 보낸 세션 식별자(SessionHeader, llmgw#89)
	ToolCalls        string    `json:"tool_calls,omitempty"` // 응답이 부른 도구 이름, 쉼표 구분(toolCallNames, llmgw#89)
	Commands         string    `json:"commands,omitempty"`   // 셸 도구 호출이 실행하려는 명령 이름, 쉼표 구분(toolCallCommands, llmgw#91)
	Policy           string    `json:"policy,omitempty"`     // 적용한 도구 정책 — guide·block·blocked(policyLabel, llmgw#92)
	Repeats          int       `json:"repeats,omitempty"`    // 이 행이 대신하는 같은 거절 추가 건수(묶음 행, llmgw#23)
	Reason           string    `json:"reason,omitempty"`     // 실패 원인 코드(FailReason, llmgw#25)
	Attempts         []Attempt `json:"attempts,omitempty"`   // 공급자 시도 기록 — 콘솔 상세 패널의 타임라인(llmgw#54). Detail(upstream 원문)은 json:"-" 라 빠진다
	Input            string    `json:"-"`                    // 요청 입력 본문(DB request_logs 전용, llmgw#74)
	Output           string    `json:"-"`                    // 응답 출력 본문(DB request_logs 전용, llmgw#74)
}

// attemptsJSON 은 시도 기록을 request_logs.attempts 에 넣을 JSON 으로 바꾼다. 없으면 빈 문자열.
func attemptsJSON(a []Attempt) string {
	if len(a) == 0 {
		return ""
	}
	b, err := json.Marshal(a)
	if err != nil {
		return ""
	}
	return string(b)
}

// truncateBody 는 s 를 UTF-8 경계에 맞춰 maxBytes 이하로 자른다.
func truncateBody(s string) string {
	return truncateUTF8(s, logBodyMax)
}

func truncateUTF8(s string, maxBytes int) string {
	s = strings.TrimSpace(s)
	if len(s) <= maxBytes {
		return s
	}
	for maxBytes > 0 && !utf8.ValidString(s[:maxBytes]) {
		maxBytes--
	}
	return s[:maxBytes] + "…"
}

func marshalMessages(msgs []Message) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msgs); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

// chatInputLog 는 메시지 배열을 JSON 문자열로 바꾼다. logBodyMax 를 넘으면 앞머리(도구 목록 tools·시스템 지시문)와 최신 대화 위주로 줄여 유효한 JSON 을 유지한다(llmgw#74·#85).
// 파트 배열(멀티모달) 메시지는 글 요약(텍스트 + [image] 자리표시)으로 남기고 base64 원문은 남기지 않는다(llmgw#100).
func chatInputLog(msgs []Message) string {
	if len(msgs) == 0 {
		return ""
	}
	msgs = logMessages(msgs)
	if s := marshalMessages(msgs); len(s) <= logBodyMax {
		return s
	}
	const perMsgMax = 16 << 10
	trimmed := make([]Message, len(msgs))
	for i, m := range msgs {
		trimmed[i] = Message{Role: m.Role, Content: truncateUTF8(m.Content, perMsgMax)}
	}
	if s := marshalMessages(trimmed); len(s) <= logBodyMax {
		return s
	}
	var head []Message
	startIdx := 0
	for startIdx < len(trimmed) && (trimmed[startIdx].Role == "tools" || trimmed[startIdx].Role == "system" || trimmed[startIdx].Role == "developer") {
		head = append(head, Message{Role: trimmed[startIdx].Role, Content: truncateUTF8(trimmed[startIdx].Content, 8<<10)})
		startIdx++
	}
	var tail []Message
	for i := len(trimmed) - 1; i >= startIdx; i-- {
		cand := append([]Message{trimmed[i]}, tail...)
		probe := append(append([]Message(nil), head...), cand...)
		if i > startIdx {
			probe = append(append([]Message(nil), head...), append([]Message{{Role: "system", Content: "…(이전 대화 생략)…"}}, cand...)...)
		}
		if len(marshalMessages(probe)) > logBodyMax {
			if len(tail) == 0 {
				budget := logBodyMax - len(marshalMessages(head)) - 256
				if budget < 512 {
					budget = 512
				}
				tail = []Message{{Role: trimmed[i].Role, Content: truncateUTF8(trimmed[i].Content, budget)}}
			}
			break
		}
		tail = cand
	}
	out := append([]Message(nil), head...)
	if len(head)+len(tail) < len(trimmed) {
		out = append(out, Message{Role: "system", Content: "…(이전 대화 생략)…"})
	}
	out = append(out, tail...)
	return truncateBody(marshalMessages(out))
}

// chatOutputLog 는 응답의 추론·본문을 합쳐 저장 문자열로 만든다(llmgw#74).
func chatOutputLog(resp *Response) string {
	if resp == nil {
		return ""
	}
	c, r := strings.TrimSpace(resp.Content), strings.TrimSpace(resp.Reasoning)
	if len(resp.ToolCalls) > 0 { // 요청 로그에서 도구 호출 응답이 빈 칸으로 보이지 않게(llmgw#86)
		if c != "" {
			c += "\n\n"
		}
		c += "tool_calls: " + string(resp.ToolCalls)
	}
	if s := imagesLog(resp.Images); s != "" { // 생성 이미지는 base64 대신 형식·크기·해시만(llmgw#101)
		if c != "" {
			c += "\n\n"
		}
		c += s
	}
	if c == "" && r == "" {
		return ""
	}
	if r != "" {
		if c == "" {
			return truncateBody("<think>\n" + r + "\n</think>")
		}
		return truncateBody("<think>\n" + r + "\n</think>\n\n" + c)
	}
	return truncateBody(c)
}

// statsOf 는 클라이언트의 통계 카운터다(없으면 nil).
func (g *Gateway) statsOf(client string) *clientStats {
	if client == "" {
		return nil
	}
	if e := g.clients.get(client); e != nil {
		return e.stats
	}
	return nil
}

// rejected 는 클라이언트 통계에서 거절(Rejected)로 셀 에러인지다 — 한도 초과·허용 밖·외부 차단.
func rejected(err error) bool {
	return errors.Is(err, ErrClientLimited) || errors.Is(err, ErrRouteNotAllowed) || errors.Is(err, ErrExternalBlocked)
}

// record 는 호출 1건을 클라이언트 통계와 요청 로그에 반영한다.
// (provider 직접 지정·/v1/responses 는 Route 가 provider:<name>).
func (g *Gateway) record(ctx context.Context, req Request, resp *Response, err error, d time.Duration) {
	if s := g.statsOf(req.Client); s != nil {
		s.Calls.Add(1)
		switch {
		case err == nil:
			s.OK.Add(1)
			if resp.Cached {
				s.Cached.Add(1)
			}
			if !resp.Cached { // 캐시·합치기로 받은 응답은 upstream 을 다시 부르지 않았으므로 토큰을 세지 않는다
				s.PromptTokens.Add(int64(resp.Usage.PromptTokens))
				s.CompletionTokens.Add(int64(resp.Usage.CompletionTokens))
			}
		case rejected(err):
			s.Rejected.Add(1)
		default:
			s.Fail.Add(1)
		}
	}
	if g.log == nil {
		return
	}
	c := callerFrom(ctx)
	inLog := req.RawInput
	if inLog == "" && len(req.Messages) > 0 {
		msgs := req.Messages
		if names := chatToolNames(req.Tools); len(names) > 0 { // 선언된 도구는 이름만 맨 앞에(/v1/responses 와 같은 모양, llmgw#85·#89)
			msgs = append([]Message{{Role: "tools", Content: strings.Join(names, ", ")}}, msgs...)
		}
		inLog = chatInputLog(msgs)
	}
	// 원문을 그대로 남기는 경로(Responses 입력 등)의 base64 data URL 도 자리표시로 바꾼다(llmgw#100).
	inLog = redactDataURLs(inLog)
	l := logLine{
		TS: time.Now().In(kstLoc).Format(logTSLayout), Client: req.Client, Route: req.Route,
		OK: err == nil, LatencyMS: d.Milliseconds(), IP: c.IP, UserAgent: c.UserAgent, Session: c.Session, RequestID: requestID(ctx),
		Input: truncateBody(inLog), Output: chatOutputLog(resp), ToolCalls: toolCallNames(resp), Commands: toolCallCommands(resp),
		Policy: policyLabel(ctx, resp),
	}
	var attempts []Attempt
	if resp != nil {
		l.Provider, l.Model, l.Cached, l.Steps = resp.Provider, resp.Model, resp.Cached, len(resp.Attempts)
		l.PromptTokens, l.CompletionTokens, l.ReasoningTokens = resp.Usage.PromptTokens, resp.Usage.CompletionTokens, resp.Usage.ReasoningTokens
		if !resp.Cached { // 캐시·합치기로 받은 응답의 시도 기록은 다른 호출의 것이다
			attempts = resp.Attempts
			l.Cost = resp.Usage.Cost // 캐시 응답은 비용이 들지 않았다
			l.CachedTokens = resp.Usage.CachedTokens
		}
	}
	if err != nil {
		l.Reason = FailReason(err)
		l.Error = err.Error()
		var ce *ChainError
		if errors.As(err, &ce) {
			l.Steps = len(ce.Attempts)
			l.Error = redactDataURLs(ce.Detail()) // 서버 로그에는 upstream 원문까지 남긴다(되돌려 준 data URL 은 지움, llmgw#100)
			attempts = ce.Attempts
		}
		l.Provider, l.Model = failedProvider(ctx, err, l.Provider, l.Model)
	}
	l.WaitMS = waitMS(ctx, attempts)
	l.Attempts = attempts
	g.log.write(l)
}

// waitMS 는 요청 한 건이 llmgw 안에서 기다린 시간이다 — 클라이언트 게이트 대기 + 시도마다 provider 게이트 대기(llmgw#41).
// latency_ms 에서 이것을 빼면 업스트림(재시도 간격 포함)에 쓴 시간이다.
func waitMS(ctx context.Context, attempts []Attempt) int64 {
	n := class.FromContext(ctx).Waited.Milliseconds()
	for _, a := range attempts {
		n += a.WaitedMS
	}
	return n
}

// recordEmbed 는 임베딩 호출 1건을 클라이언트 통계와 요청 로그에 반영한다. 토큰은 prompt_tokens 만 있다.
func (g *Gateway) recordEmbed(ctx context.Context, req EmbedRequest, resp *EmbedResponse, err error, d time.Duration) {
	if s := g.statsOf(req.Client); s != nil {
		s.Calls.Add(1)
		switch {
		case err == nil:
			s.OK.Add(1)
			s.PromptTokens.Add(int64(resp.Usage.PromptTokens))
		case rejected(err):
			s.Rejected.Add(1)
		default:
			s.Fail.Add(1)
		}
	}
	if g.log == nil {
		return
	}
	l := logLine{
		TS: time.Now().In(kstLoc).Format(logTSLayout), Client: req.Client, Route: req.Route, Kind: config.RouteEmbeddings,
		OK: err == nil, LatencyMS: d.Milliseconds(), Input: truncateBody(string(req.Input)),
	}
	c := callerFrom(ctx)
	l.IP, l.UserAgent, l.Session = c.IP, c.UserAgent, c.Session
	var attempts []Attempt
	if resp != nil {
		l.Provider, l.Model, l.Steps, l.PromptTokens = resp.Provider, resp.Model, len(resp.Attempts), resp.Usage.PromptTokens
		l.Output = truncateUTF8(string(resp.Data), 4<<10)
		attempts = resp.Attempts
	}
	if err != nil {
		l.Reason = FailReason(err)
		l.Error = err.Error()
		var ce *ChainError
		if errors.As(err, &ce) {
			l.Steps = len(ce.Attempts)
			l.Error = ce.Detail()
			attempts = ce.Attempts
		}
		l.Provider, l.Model = failedProvider(ctx, err, l.Provider, l.Model)
	}
	l.WaitMS = waitMS(ctx, attempts)
	l.Attempts = attempts
	g.log.write(l)
}

// failedProvider 는 실패 행에 남길 provider·model 이다 — 응답이 있으면 그것, 체인 실패면 원인이 된 시도(llmgw#25),
// 시도 기록 없이 끝난 실패(호출자 취소 등)면 그때 부르던 provider(llmgw#26).
func failedProvider(ctx context.Context, err error, provider, model string) (string, string) {
	if provider != "" {
		return provider, model
	}
	var ce *ChainError
	if errors.As(err, &ce) {
		if p, m := ce.failedAt(); p != "" {
			return p, m
		}
	}
	return attemptedProvider(ctx)
}

// MemoryStat 은 게이트웨이 프로세스의 메모리 상태다(OOM 감시용).
type MemoryStat struct {
	HeapAllocBytes uint64 // 살아 있는 힙
	HeapSysBytes   uint64 // OS 에서 받은 힙
	GCLimitBytes   int64  // server.memory_limit(GOMEMLIMIT). 없으면 -1
	Goroutines     int
	CacheEntries   int
	CacheBytes     int64
	Inflight       int64 // 서버가 지금 붙잡고 있는 요청 수
	Shed           int64 // server.max_inflight 로 503 을 돌려준 수
}

// MemoryStats 는 메모리 스냅샷을 돌려준다.
func (g *Gateway) MemoryStats() MemoryStat {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	lim := debug.SetMemoryLimit(-1) // -1 은 읽기만 한다
	if lim == math.MaxInt64 {
		lim = -1
	}
	g.mu.Lock()
	entries, bytes := len(g.cache), g.cacheBytes
	g.mu.Unlock()
	st := MemoryStat{HeapAllocBytes: ms.HeapAlloc, HeapSysBytes: ms.HeapSys, GCLimitBytes: lim,
		Goroutines: runtime.NumGoroutine(), CacheEntries: entries, CacheBytes: bytes}
	if f := g.inflightGauge; f != nil {
		st.Inflight, st.Shed = f.n.Load(), f.shed.Load()
	}
	return st
}

// Close 는 요청 로그 파일을 닫고 DB 큐를 비운 뒤 DB 접속을 닫는다.
// 여러 번 불러도 한 번만 닫는다 — 설정 다시 읽기로 갈아 끼운 옛 게이트웨이를 serve 와 main 이 함께 닫을 수 있다(llmgw#1).
func (g *Gateway) Close() error {
	g.closeOnce.Do(func() { g.closeErr = g.close() })
	return g.closeErr
}

func (g *Gateway) close() error {
	var err error
	if g.hc != nil {
		g.hc.CloseIdleConnections() // 다시 읽기로 갈아 끼운 옛 게이트웨이의 유휴 provider 연결을 놓는다(llmgw#119)
	}
	if g.denyStop != nil {
		close(g.denyStop) // 남은 거절 묶음을 로그에 넘긴 뒤 로그를 닫는다
		<-g.denyDone
		g.denyStop = nil
	}
	if g.log != nil {
		err = g.log.close()
	}
	if g.db != nil {
		if sqlDB, e := g.db.DB(); e == nil {
			sqlDB.Close()
		}
	}
	return err
}

// DB 는 게이트웨이가 쓰는 DB 다(파일 모드면 nil). CLI 의 import 명령이 쓴다.
func (g *Gateway) DB() *gorm.DB { return g.db }

// LogStats 는 DB 요청 로그 큐에서 버리거나 실패한 행 수다. 버린 행에는 닫힌 뒤 와서 넘길 곳이 없던 행도 든다(파일 모드는 그것만 센다).
func (g *Gateway) LogStats() (dropped, failed int64) {
	if g.log == nil {
		return 0, 0
	}
	return g.log.dropped.Load(), g.log.failed.Load()
}
