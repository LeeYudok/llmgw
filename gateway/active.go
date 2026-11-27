package gateway

import (
	"context"
	"sort"
	"sync"
	"time"
)

// 진행 중인 요청 목록(llmgw#26). 요청 로그는 요청이 끝난 뒤에 쓰이므로, 긴 스트리밍 요청은 끝나기 전엔 보이지 않았다.
// HTTP 핸들러가 model 을 읽은 뒤 등록하고, 체인이 step 을 시도할 때마다 지금 부르는 provider 를 갱신한다.

// ActiveRequest 는 진행 중인 요청 하나의 스냅샷이다. 본문은 담지 않는다.
type ActiveRequest struct {
	ID        uint64 `json:"id"`
	Client    string `json:"client"`
	IP        string `json:"ip"`
	UserAgent string `json:"user_agent"`
	Route     string `json:"route"`
	Kind      string `json:"kind"` // chat · responses · embeddings · passthrough
	Stream    bool   `json:"stream,omitempty"`
	Step      int    `json:"step"`               // 지금 시도 중인 step(0부터, 아직 시도 전이면 -1)
	Queued    bool   `json:"queued,omitempty"`   // provider 동시 처리 자리·rpm 을 기다리는 중
	Shared    bool   `json:"shared,omitempty"`   // 같은 내용의 요청이 이미 진행 중이라 그 결과를 기다리는 중(합치기)
	Provider  string `json:"provider,omitempty"` // 지금 시도 중인 provider
	Model     string `json:"model,omitempty"`
	Started   string `json:"started"` // KST "2006-01-02 15:04:05.000"
	ElapsedMS int64  `json:"elapsed_ms"`
}

type activeEntry struct {
	mu    sync.Mutex
	a     ActiveRequest
	start time.Time
}

type activeKey struct{}

// activeSet 은 진행 중 요청 표다.
type activeSet struct {
	mu  sync.Mutex
	seq uint64
	m   map[uint64]*activeEntry
}

// track 은 요청을 진행 중 목록에 올리고, 그 항목을 실은 ctx 와 끝낼 때 부를 함수를 돌려준다.
func (g *Gateway) track(ctx context.Context, client, route, kind string, stream bool) (context.Context, func()) {
	c := callerFrom(ctx)
	now := time.Now()
	s := &g.active
	s.mu.Lock()
	if s.m == nil {
		s.m = map[uint64]*activeEntry{}
	}
	s.seq++
	e := &activeEntry{start: now, a: ActiveRequest{
		ID: s.seq, Client: client, IP: c.IP, UserAgent: c.UserAgent, Route: route, Kind: kind, Stream: stream, Step: -1,
		Started: now.In(kstLoc).Format(logTSLayout),
	}}
	s.m[e.a.ID] = e
	s.mu.Unlock()
	return context.WithValue(ctx, activeKey{}, e), func() {
		s.mu.Lock()
		delete(s.m, e.a.ID)
		s.mu.Unlock()
	}
}

// markAttempt 는 ctx 의 진행 중 요청이 step 의 provider 자리를 기다리기 시작했다고 적는다(추적 중이 아니면 아무것도 안 한다).
func markAttempt(ctx context.Context, step int, provider, model string) {
	if e, _ := ctx.Value(activeKey{}).(*activeEntry); e != nil {
		e.mu.Lock()
		e.a.Step, e.a.Provider, e.a.Model, e.a.Queued = step, provider, model, true
		e.mu.Unlock()
	}
}

// markShared 는 같은 요청 합치기로 다른 호출의 결과를 기다린다고 적는다.
func markShared(ctx context.Context) {
	if e, _ := ctx.Value(activeKey{}).(*activeEntry); e != nil {
		e.mu.Lock()
		e.a.Shared = true
		e.mu.Unlock()
	}
}

// markAcquired 는 자리를 받았(거나 기다림을 끝냈)다고 적는다.
func markAcquired(ctx context.Context) {
	if e, _ := ctx.Value(activeKey{}).(*activeEntry); e != nil {
		e.mu.Lock()
		e.a.Queued = false
		e.mu.Unlock()
	}
}

// attemptedProvider 는 ctx 의 요청이 마지막으로 부르던(기다리던) provider·model 이다 — 호출자 취소처럼 시도 기록 없이
// 끝난 실패에도 어느 provider 에서 멈췄는지 요청 로그에 남긴다.
func attemptedProvider(ctx context.Context) (provider, model string) {
	if e, _ := ctx.Value(activeKey{}).(*activeEntry); e != nil {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.a.Provider, e.a.Model
	}
	return "", ""
}

// Active 는 진행 중인 요청을 오래된 것부터 돌려준다.
func (g *Gateway) Active() []ActiveRequest {
	now := time.Now()
	s := &g.active
	s.mu.Lock()
	out := make([]ActiveRequest, 0, len(s.m))
	for _, e := range s.m {
		e.mu.Lock()
		a := e.a
		e.mu.Unlock()
		a.ElapsedMS = now.Sub(e.start).Milliseconds()
		out = append(out, a)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}
