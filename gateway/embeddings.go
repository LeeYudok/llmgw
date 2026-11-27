package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
)

// EmbedRequest 는 임베딩 호출 1건이다. Route 는 kind = "embeddings" 인 라우트여야 한다.
type EmbedRequest struct {
	Client string `json:"client,omitempty"` // 호출한 클라이언트 이름(설정의 clients). 비우면 제한 없음
	Route  string `json:"route"`
	// Input 은 OpenAI `input` 을 그대로 전달한다 — string | []string | []int | [][]int.
	Input json.RawMessage `json:"input"`
	// EncodingFormat("float"|"base64")·Dimensions·User 는 값이 있을 때만 provider 에 보낸다.
	EncodingFormat string `json:"encoding_format,omitempty"`
	Dimensions     int    `json:"dimensions,omitempty"`
	User           string `json:"user,omitempty"`
	// NoExternal 이면 external provider step 을 건너뛴다(클라이언트 allow_external=false 와 같은 효과).
	NoExternal bool `json:"no_external,omitempty"`
}

// EmbedResponse 는 임베딩 결과다. Data 는 provider 의 `data` 배열(각 항목 object/index/embedding) 그대로다 —
// 벡터를 다시 인코딩하지 않으므로 encoding_format 이 base64 여도 그대로 전달된다.
type EmbedResponse struct {
	Data     json.RawMessage `json:"data"`
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Usage    Usage           `json:"usage"`
	Attempts []Attempt       `json:"attempts"`
	Latency  config.Duration `json:"-"`
}

// ErrRouteKind 는 라우트 종류와 다른 엔드포인트로 불렀을 때 반환한다(chat 라우트를 /v1/embeddings 로, 또는 반대로).
var ErrRouteKind = errors.New("라우트 종류가 다름")

type embedding struct {
	data  json.RawMessage
	model string
	usage Usage
}

// Embed 는 embeddings 라우트의 step 을 위에서부터 시도해 첫 성공 응답을 돌려준다.
// 임베딩은 입력이 크고(수백 건 배치) 결정적이라 chat 의 응답 캐시·같은 요청 합치기는 적용하지 않는다.
func (g *Gateway) Embed(ctx context.Context, req EmbedRequest) (resp *EmbedResponse, err error) {
	start := time.Now()
	defer func() { g.recordEmbed(ctx, req, resp, err, time.Since(start)) }()

	route, ok := g.cfg.Routes[req.Route]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrUnknownRoute, req.Route)
	}
	if route.Kind != config.RouteEmbeddings {
		return nil, fmt.Errorf("%w: %q 는 %s 라우트", ErrRouteKind, req.Route, route.Kind)
	}
	if len(req.Input) == 0 || string(req.Input) == "null" {
		return nil, errors.New("input 이 비어 있음")
	}
	ctx, release, err := g.admitClient(ctx, req.Client, target{route: route, label: req.Route}, &req.NoExternal)
	if err != nil {
		return nil, err
	}
	defer release()
	return g.runEmbed(ctx, route, req)
}

// admitClient 는 클라이언트 식별·라우트 허용·외부 차단·클라이언트 게이트를 처리한다. Call·Stream·Embed 가 같이 쓴다.
// provider 직접 지정이면 라우트 대신 클라이언트의 passthrough 목록으로 허용을 가리고, 그 provider 가 external 인데
// 외부 차단(클라이언트 allow_external=false 또는 요청의 NoExternal)이면 넘길 step 이 없으므로 ErrExternalBlocked 로 거절한다.
// 클라이언트 이름이 비어 있으면 허용·한도 검사 없이 통과한다.
// 통과하면 클라이언트 클래스와 클라이언트 게이트 대기 시간을 실은 ctx 를 돌려준다(llmgw#41 — provider 게이트의 배치 몫·
// 업스트림 priority·요청 로그 wait_ms 가 읽는다). 거절이면 받은 ctx 를 그대로 돌려준다.
func (g *Gateway) admitClient(ctx context.Context, client string, t target, noExternal *bool) (_ context.Context, release func(), err error) {
	var e *clientEntry
	if client != "" {
		if e = g.clients.get(client); e == nil {
			return ctx, nil, fmt.Errorf("%w: %q", ErrUnknownClient, client)
		}
		if t.provider != "" {
			if !e.cfg.AllowsPassthrough(t.provider) {
				return ctx, nil, fmt.Errorf("%w: client %q → provider %q (passthrough 목록에 없음)", ErrRouteNotAllowed, client, t.provider)
			}
		} else if !e.cfg.Allows(t.label) {
			return ctx, nil, fmt.Errorf("%w: client %q → route %q", ErrRouteNotAllowed, client, t.label)
		}
		if !e.cfg.ExternalAllowed() {
			*noExternal = true
		}
	}
	if t.provider != "" && *noExternal && g.cfg.Providers[t.provider].External {
		return ctx, nil, fmt.Errorf("%w: %s", ErrExternalBlocked, t.provider)
	}
	if e == nil {
		return ctx, func() {}, nil
	}
	t0 := time.Now()
	release, err = e.gate.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return ctx, nil, ctx.Err()
		}
		return ctx, nil, fmt.Errorf("%w: %s (%v)", ErrClientLimited, client, err)
	}
	return class.With(ctx, class.Admission{Class: e.cfg.Class, Waited: time.Since(t0)}), release, nil
}

func (g *Gateway) runEmbed(ctx context.Context, route *config.RouteConfig, req EmbedRequest) (*EmbedResponse, error) {
	start := time.Now()
	var attempts []Attempt
	guard := newChainGuard(ctx, req.NoExternal)
	for i := range route.Steps {
		s := &route.Steps[i]
		p := g.cfg.Providers[s.Provider]
		gt := g.gates[s.Provider]
		body, model := buildEmbedBody(p, s, &req)
		if why := g.stepSkip(guard, s.Provider); why != "" {
			attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Error: why})
			continue
		}
		masked := g.maskEmbedBody(p, body)
		if why := g.autoSpill(ctx, route, i, guard.spillNoExternal()); why != "" {
			attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Error: why})
			continue
		}

		for try := 0; ; try++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			a := Attempt{Step: i, Provider: s.Provider, Model: model, Masked: masked}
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
			t1 := time.Now()
			e, err := doEmbed(ctx, g.hc, p, g.keys.get(s.Provider), body)
			pm.Release()
			a.LatencyMS = time.Since(t1).Milliseconds()

			if err == nil {
				pm.Report(true)
				gt.ObserveLatency(time.Since(t1))
				attempts = append(attempts, a)
				if e.model == "" {
					e.model = model
				}
				return &EmbedResponse{
					Data: e.data, Provider: s.Provider, Model: e.model, Usage: e.usage,
					Attempts: attempts, Latency: config.Duration{Duration: time.Since(start)},
				}, nil
			}

			if ctx.Err() != nil {
				pm.Abandon()
				return nil, ctx.Err() // 호출자 취소는 provider 실패로 세지 않는다
			}
			var ce *callError
			errors.As(err, &ce)
			if ce != nil && !ce.providerFault() {
				pm.ReportNeutral()
			} else {
				pm.Report(false)
			}
			a.setError(err)
			attempts = append(attempts, a)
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
	return nil, &ChainError{Attempts: attempts}
}

// buildEmbedBody 는 step 설정을 OpenAI /embeddings 요청 body 로 바꾼다. 추론·토큰 상한 같은 chat 전용 값은 쓰지 않는다.
func buildEmbedBody(p *config.ProviderConfig, s *config.StepConfig, req *EmbedRequest) (map[string]any, string) {
	model := s.Model
	if model == "" {
		model = p.Model
	}
	body := map[string]any{"model": model, "input": req.Input}
	for k, v := range p.Extra {
		body[k] = deepCopy(v)
	}
	if req.EncodingFormat != "" {
		body["encoding_format"] = req.EncodingFormat
	}
	if req.Dimensions > 0 {
		body["dimensions"] = req.Dimensions
	}
	if req.User != "" {
		body["user"] = req.User
	}
	return body, model
}

// maskEmbedBody 는 provider 규칙에 따라 문자열 입력(string·[]string)을 가리고 가린 건수를 돌려준다.
// 토큰 배열 입력은 원문을 알 수 없어 가리지 않는다.
func (g *Gateway) maskEmbedBody(p *config.ProviderConfig, body map[string]any) int {
	if !(p.Mask || (p.External && g.cfg.Mask.External)) {
		return 0
	}
	raw, _ := body["input"].(json.RawMessage)
	var one string
	if json.Unmarshal(raw, &one) == nil {
		out, n := g.masker.Mask(one)
		body["input"] = out
		return n
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		total := 0
		for i, s := range many {
			var n int
			many[i], n = g.masker.Mask(s)
			total += n
		}
		body["input"] = many
		return total
	}
	return 0
}

// doEmbed 는 OpenAI 호환 /embeddings 를 1회 호출한다. data 배열은 파싱하지 않고 그대로 들고 온다.
func doEmbed(ctx context.Context, hc *http.Client, p *config.ProviderConfig, apiKey string, body map[string]any) (*embedding, error) {
	raw, err := postJSON(ctx, hc, p, apiKey, "/embeddings", body)
	if err != nil {
		return nil, err
	}
	var r struct {
		Model string            `json:"model"`
		Data  []json.RawMessage `json:"data"`
		Usage struct {
			PromptTokens int `json:"prompt_tokens"`
			TotalTokens  int `json:"total_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, &callError{msg: "응답 JSON: " + err.Error(), kind: "응답 형식 오류"}
	}
	if len(r.Data) == 0 {
		return nil, &callError{msg: "data 비어 있음", kind: "data 비어 있음"}
	}
	data, _ := json.Marshal(r.Data)
	tokens := r.Usage.PromptTokens
	if tokens == 0 {
		tokens = r.Usage.TotalTokens
	}
	return &embedding{data: data, model: r.Model, usage: Usage{PromptTokens: tokens}}, nil
}
