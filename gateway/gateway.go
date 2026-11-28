package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gate"
	"github.com/leeyudok/llmgw/mask"
	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
)

// Request 는 게이트웨이 호출 1건이다. Route 가 step 체인을 고른다.
// Route 에 provider 이름(<provider>) 이나 <provider>/<model> 을 넣으면 라우트 대신 그 provider 를 한 step 으로
// 직접 부른다(resolveDirect 참고). 클라이언트는 passthrough 목록에 그 provider 가 있어야 한다.
type Request struct {
	Client      string    `json:"client,omitempty"` // 호출한 클라이언트 이름(설정의 clients·clients_file). 비우면 제한 없음
	Route       string    `json:"route"`
	Messages    []Message `json:"messages"`
	MaxTokens   int       `json:"max_tokens,omitempty"`  // 0 이면 step 값
	Temperature *float64  `json:"temperature,omitempty"` // nil 이면 step 값
	JSON        bool      `json:"json,omitempty"`        // JSON 객체 응답 강제 + 검증
	// ResponseFormat 은 OpenAI response_format 을 그대로 받는다(json_object, json_schema 등).
	// json_schema 를 지원하지 않는 provider 로 가면 json_object 로 낮춘다.
	ResponseFormat json.RawMessage `json:"response_format,omitempty"`
	// Reasoning 은 호출자가 원하는 추론 수준(off|on|low|medium|high). reasoning=inherit 인 step 만 따른다.
	Reasoning string `json:"reasoning,omitempty"`
	// NoExternal 이면 external provider step 을 건너뛴다(클라이언트 allow_external=false 와 같은 효과).
	NoExternal bool `json:"no_external,omitempty"`
	// Tools·ToolChoice·ParallelToolCalls 는 OpenAI 도구 호출 필드를 그대로 받아 provider 에 싣는다(llmgw#86).
	// 캐시 키(requestKey)는 Request 전체를 쓰므로 도구 정의가 다르면 다른 요청이다.
	Tools             json.RawMessage `json:"tools,omitempty"`
	ToolChoice        json.RawMessage `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool           `json:"parallel_tool_calls,omitempty"`
	// Modalities·ImageConfig 는 이미지 출력 요청 필드(OpenRouter modalities ["image","text"]·image_config)다(llmgw#101).
	// images = true 인 provider 에만 싣는다. Modalities 에 "image" 가 있으면 그런 provider 의 step 만 시도한다(wantsImages).
	Modalities  []string        `json:"modalities,omitempty"`
	ImageConfig json.RawMessage `json:"image_config,omitempty"`
	// RawInput 은 /v1/responses 등 Messages 밖 경로에서 요청 로그에 남길 입력 본문이다(캐시 키 제외, llmgw#74).
	RawInput string `json:"-"`
}

// Response 는 최종 성공 응답과 거쳐온 시도 기록이다.
type Response struct {
	Content   string `json:"content"`
	Reasoning string `json:"reasoning,omitempty"`
	// FinishReason 은 provider 가 준 종료 사유(stop, length 등)다. length 면 max_tokens 에서 잘린 것이다.
	FinishReason string `json:"finish_reason,omitempty"`
	// ToolCalls 는 모델이 부른 도구 목록 원문(OpenAI tool_calls)이다. 있으면 Content 가 비어 있어도 성공이다(llmgw#86).
	ToolCalls json.RawMessage `json:"tool_calls,omitempty"`
	// Images 는 모델이 만든 이미지 목록 원문(OpenRouter message.images — [{"type":"image_url","image_url":{"url":"data:…"}}])이다.
	// 있으면 Content 가 비어 있어도 성공이고, 캐시하지 않는다(llmgw#101).
	Images   json.RawMessage `json:"images,omitempty"`
	Provider string          `json:"provider"`
	Model    string          `json:"model"`
	Usage    Usage           `json:"usage"`
	Attempts []Attempt       `json:"attempts"`
	Cached   bool            `json:"cached,omitempty"`
	Latency  config.Duration `json:"-"`
}

// Attempt 는 시도 1회의 결과다. Error 가 비어 있으면 성공이다.
type Attempt struct {
	Step      int    `json:"step"`
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Reasoning string `json:"reasoning"`
	Status    int    `json:"status,omitempty"`
	Error     string `json:"error,omitempty"`
	WaitedMS  int64  `json:"waited_ms"`
	LatencyMS int64  `json:"latency_ms"`
	Masked    int    `json:"masked,omitempty"` // 이 시도에서 가린 개인정보·비밀값 수
	// Detail 은 upstream 에러 원문(내부 주소·응답 본문 포함)이다. 호출자에게는 내보내지 않고 요청 로그에만 남긴다.
	Detail string `json:"-"`
}

// ErrAllFailed 는 체인의 모든 step 이 실패했을 때 반환한다. errors.As 로 *ChainError 를 꺼낼 수 있다.
var ErrAllFailed = errors.New("모든 step 실패")

// ErrExternalBlocked 는 외부 차단 요청에서 external step 을 건너뛴 사유다.
var ErrExternalBlocked = errors.New("외부 provider 차단")

// ErrUnknownRoute 는 설정에 없는 라우트를 부를 때 반환한다.
var ErrUnknownRoute = errors.New("라우트 없음")

// ErrNoModel 은 provider 직접 지정인데 모델을 정할 수 없을 때(<provider> 만 주고 provider 기본 model 이 없을 때) 반환한다.
var ErrNoModel = errors.New("모델 없음")

// ErrModelNotAllowed 는 provider 직접 지정 모델이 그 provider 의 allowed_models 에 없을 때 반환한다(llmgw#80). 403.
var ErrModelNotAllowed = errors.New("허용되지 않은 모델")

// msgImagesUnsupported 는 이미지 출력 요청에서 images = false provider 의 step 을 건너뛴 시도 기록이다(llmgw#101).
const msgImagesUnsupported = "이미지 출력 미지원(images = false)"

// ErrNoImageStep 은 이미지 출력 요청(modalities 에 "image")인데 체인에 images = true provider 의 step 이 없을 때다(llmgw#101).
var ErrNoImageStep = errors.New("이미지 출력을 받는 step 없음")

// 클라이언트 단위 거절 사유.
var (
	ErrUnknownClient   = errors.New("알 수 없는 클라이언트")
	ErrRouteNotAllowed = errors.New("허용되지 않은 라우트")
	ErrClientLimited   = errors.New("클라이언트 한도 초과")
)

// ChainError 는 전 step 실패 시 시도 기록을 담는다.
type ChainError struct{ Attempts []Attempt }

func (e *ChainError) Error() string {
	parts := make([]string, 0, len(e.Attempts))
	for _, a := range e.Attempts {
		parts = append(parts, fmt.Sprintf("%s: %s", a.Provider, a.Error))
	}
	return ErrAllFailed.Error() + " (" + strings.Join(parts, "; ") + ")"
}

func (e *ChainError) Unwrap() error { return ErrAllFailed }

// Detail 은 upstream 원문을 포함한 에러 설명이다(서버 로그·CLI 용 — 호출자에게 내보내지 않는다).
func (e *ChainError) Detail() string {
	parts := make([]string, 0, len(e.Attempts))
	for _, a := range e.Attempts {
		d := a.Error
		if a.Detail != "" && a.Detail != a.Error {
			d += " — " + a.Detail
		}
		parts = append(parts, fmt.Sprintf("%s: %s", a.Provider, d))
	}
	return ErrAllFailed.Error() + " (" + strings.Join(parts, "; ") + ")"
}

// setError 는 시도 기록에 에러를 남긴다. 호출자에게 보이는 Error 는 분류만, 원문은 Detail 에 둔다.
func (a *Attempt) setError(err error) {
	var ce *callError
	if errors.As(err, &ce) {
		a.Status = ce.status
		a.Error = ce.public()
		a.Detail = ce.Error()
		return
	}
	a.Error = err.Error()
}

// Gateway 는 설정을 들고 요청을 라우팅한다. 여러 고루틴에서 동시에 써도 된다.
type Gateway struct {
	cfg      *config.Config
	gates    map[string]*gate.Gate // provider 별
	clients  *clientRegistry       // client 별 설정·게이트·통계(toml + clients_file)
	keys     *providerKeys         // provider 원래 키 — DB(provider_keys) → api_key_env 순(llmgw#37)
	policies *toolPolicies         // 클라이언트별 에이전트 도구 정책(DB 모드만, nil 이면 전부 observe — llmgw#92)
	mcp      *mcpState             // MCP 게이트웨이 업스트림 상태·키(llmgw#207)
	hc       *http.Client
	log      *requestLog
	db       *gorm.DB // server.database_url_env 가 가리키는 DB(없으면 nil — 파일 모드). llm#126
	masker   *mask.Masker
	// inflightGauge 는 Handler 가 만든 서버 동시 요청 카운터다(통계용, 서버 모드가 아니면 nil).
	inflightGauge *inflight
	// 호출처 판별·IP 차단(llmgw#20·#21)
	trustedProxies []netip.Prefix
	blocks         *ipBlocklist
	denied         denyThrottle
	denyStop       chan struct{} // flushDenied 종료 신호(로그가 있을 때만)
	denyDone       chan struct{}
	active         activeSet                     // 진행 중 요청(llmgw#26)
	started        time.Time                     // 기동 시각 — 콘솔이 재시작을 알아챈다(/admin/state, llmgw#36)
	reloader       func() (*ReloadResult, error) // POST /admin/reload 가 부른다(llmgw#1). serve 가 SetReloader 로 단다
	configLoaded   time.Time                     // 이 게이트웨이를 만든 설정을 읽은 시각
	routeOverrides []string                      // 콘솔이 바꾼 step 체인을 쓴 라우트(DB route_overrides, llmgw#82)
	consoleNames   []string                      // 콘솔에서 더한 공급자(DB console_providers, llmgw#149) — 이름순
	console        map[string]struct{}           // consoleNames 의 집합(키 필요 판단)
	overridden     []string                      // 콘솔이 덮어쓴 설정 파일 공급자(DB provider_overrides, llmgw#156) — 이름순
	hiddenNames    []string                      // 콘솔이 삭제 표시해 설정에서 뺀 설정 파일 공급자(llmgw#156) — 이름순
	ownKeyOnly     map[string]bool               // base_url 을 바꾼 덮어쓰기 — 자기 이름의 DB 키만 쓴다(llmgw#156)
	closeOnce      sync.Once
	closeErr       error

	mu         sync.Mutex
	inflight   map[string]*flight // 같은 요청 동시 호출 합치기
	cache      map[string]cacheEntry
	cacheBytes int64 // 캐시 항목 size 합계(g.mu 로 보호)
}

// flight 는 같은 요청을 한 번만 호출하는 공유 호출이다. 호출은 기다리는 사람이 한 명이라도 남아 있는 동안
// 계속되고, 모두 떠나면(각자 ctx 취소) 그때 취소된다 — 먼저 온 호출자가 취소해도 뒤에 붙은 호출자는 영향이 없다.
type flight struct {
	done    chan struct{}
	resp    *Response
	err     error
	waiters int                // g.mu 로 보호
	cancel  context.CancelFunc // 마지막 대기자가 떠날 때 호출
}

// maxCacheEntries 는 응답 캐시의 최대 항목 수다. 넘치면 만료된 항목을, 그래도 넘치면 오래된 항목부터 버린다.
const maxCacheEntries = 1024

type cacheEntry struct {
	resp    *Response
	size    int64 // responseBytes 어림값
	added   time.Time
	expires time.Time
}

// New 는 설정으로 게이트웨이를 만든다. provider 키는 DB provider_keys(마스터 키로 봉인, DB 모드만)가 먼저이고
// 없으면 각 프로바이더의 api_key_env 환경변수에서 읽는다(llmgw#37).
func New(cfg *config.Config) (*Gateway, error) { return newGateway(cfg, time.Now) }

// newGateway 는 New 와 같되 provider 하루 호출 수의 날짜 경계를 정하는 시계를 받는다(테스트가 자정 경계를 만든다, llmgw#121).
func newGateway(cfg *config.Config, clock func() time.Time) (*Gateway, error) {
	g := &Gateway{
		cfg:      cfg,
		gates:    map[string]*gate.Gate{},
		console:  map[string]struct{}{},
		hc:       newUpstreamClient(),
		inflight: map[string]*flight{},
		cache:    map[string]cacheEntry{},
		started:  time.Now(),
	}
	g.configLoaded = g.started
	if dsn := os.Getenv(cfg.Server.DatabaseURLEnv); dsn != "" {
		db, err := store.Open(dsn)
		if err != nil {
			return nil, err
		}
		if err := store.Migrate(db); err != nil {
			return nil, err
		}
		g.db = db
		log.Printf("llmgw: DB %s 사용(%s) — 동적 클라이언트·요청 로그를 DB 에 둔다", store.Kind(dsn), store.Redact(dsn))
		if cfg.Server.ClientsFile != "" {
			log.Printf("llmgw: DB 모드라 clients_file %s 는 쓰지 않음", cfg.Server.ClientsFile)
		}
		// 순서: 설정 파일 → 설정 파일 공급자 덮어쓰기·삭제 표시(llmgw#156) → 콘솔 공급자(#149) → 라우트 순서(#82).
		// 콘솔 공급자를 라우트 순서보다 먼저 얹는다 — route_overrides 가 콘솔 공급자를 가리킬 수 있게.
		ov := applyProviderOverrides(cfg, db)
		g.overridden, g.hiddenNames, g.ownKeyOnly = ov.Overridden, ov.Hidden, ov.OwnKeyOnly
		g.consoleNames = applyConsoleProviders(cfg, db)
		g.routeOverrides = applyRouteOverrides(cfg, db)
	}
	for _, name := range g.consoleNames {
		g.console[name] = struct{}{}
	}
	g.clients = newClientRegistry(cfg.Clients, cfg.Server.ClientsFile, g.db)
	g.policies = newToolPolicies(g.db)
	mcpSt, err := newMCPState(cfg, g.db)
	if err != nil {
		return nil, err
	}
	g.mcp = mcpSt
	trusted := cfg.Server.TrustedProxies
	if trusted == nil {
		trusted = defaultTrustedProxies
	}
	tp, err := config.ParseIPPrefixes(trusted)
	if err != nil {
		return nil, fmt.Errorf("server.trusted_proxies: %w", err)
	}
	g.trustedProxies = tp
	static, err := config.ParseIPPrefixes(cfg.Server.BlockedIPs)
	if err != nil {
		return nil, fmt.Errorf("server.blocked_ips: %w", err)
	}
	g.blocks = newIPBlocklist(static, g.db)
	g.clients.reload(true) // clients_file 이 없거나 깨졌으면(DB 를 못 읽으면) 동적 클라이언트 0개로 시작한다(stderr 에 남김)
	for name := range cfg.Routes {
		if _, ok := cfg.Providers[name]; ok {
			log.Printf("llmgw: route %q 는 provider 이름과 같아 model = %q 는 provider 직접 지정으로 처리됨 — 라우트로 부를 수 없음", name, name)
		}
	}
	m, err := mask.New(cfg.Mask)
	if err != nil {
		return nil, err
	}
	g.masker = m
	if cfg.LogPath != "" || g.db != nil {
		l, err := openRequestLog(cfg.LogPath, g.db)
		if err != nil {
			return nil, err
		}
		g.log = l
		g.denyStop, g.denyDone = make(chan struct{}), make(chan struct{})
		go g.flushDenied(g.denyStop, g.denyDone)
	}
	keys, err := newProviderKeys(cfg.Providers, g.db, g.ownKeyOnly)
	if err != nil {
		return nil, err
	}
	g.keys = keys
	for name, p := range cfg.Providers {
		g.gates[name] = gate.New(p)
		g.gates[name].SetClock(clock)
		if g.dbKeyOnly(name) && keys.get(name) == "" {
			log.Printf("llmgw: 콘솔 공급자·주소를 바꾼 공급자 %s 키 없음 — 자기 이름의 DB 키를 넣을 때까지 이 provider 는 건너뛴다", name)
			continue
		}
		if p.APIKeyEnv != "" && keys.get(name) == "" {
			if !p.KeyOptional {
				return nil, fmt.Errorf("provider %s: 키 없음 — DB provider_keys 에도, 환경변수 %s 에도 없다", name, p.APIKeyEnv)
			}
			log.Printf("llmgw: provider %s 키 없음(key_optional) — 콘솔 공급자 키에서 넣을 때까지 이 provider 는 건너뛴다", name)
		}
	}
	g.seedDaily()
	return g, nil
}

// applyRouteOverrides 는 DB route_overrides(콘솔에서 바꾼 step 체인, llmgw#82)를 설정 위에 얹고 반영한 라우트 이름을 돌려준다.
// 읽을 수 없거나 검증에 걸린 행은 그 라우트만 설정 파일 값으로 두고 로그를 남긴다 — override 하나 때문에 기동·다시 읽기가 막히지 않게.
func applyRouteOverrides(cfg *config.Config, db *gorm.DB) []string {
	var rows []store.RouteOverride
	if err := db.Order("route").Find(&rows).Error; err != nil {
		log.Printf("llmgw: route_overrides 를 읽을 수 없음 — 설정 파일 순서로 둔다: %v", err)
		return nil
	}
	var applied []string
	for _, row := range rows {
		steps, err := config.DecodeSteps([]byte(row.Steps))
		if err == nil {
			err = cfg.OverrideSteps(row.Route, steps)
		}
		if err != nil {
			log.Printf("llmgw: route %s 의 콘솔 순서를 쓰지 않음 — 설정 파일 순서로 둔다: %v", row.Route, err)
			continue
		}
		applied = append(applied, row.Route)
	}
	if len(applied) > 0 {
		log.Printf("llmgw: 콘솔에서 바꾼 라우트 순서 반영 — %s", strings.Join(applied, ", "))
	}
	return applied
}

// Call 은 라우트의 step 을 위에서부터 시도해 첫 성공 응답을 돌려준다.
// 같은 내용의 요청이 동시에 들어오면 한 번만 호출하고 결과를 나눠 쓴다(cache_ttl 이 있으면 그동안 재사용).
// Route 가 provider 직접 지정이면 그 provider 한 step 으로 부르고 Route 를 provider:<name> 으로 기록한다.
func (g *Gateway) Call(ctx context.Context, req Request) (*Response, error) {
	return g.callChat(ctx, req, nil)
}

func (g *Gateway) callChat(ctx context.Context, req Request, waited *int64) (resp *Response, err error) {
	start := time.Now()
	t, err := g.chatTarget(req.Route)
	defer func() {
		if waited != nil && resp != nil {
			attempts := resp.Attempts
			if resp.Cached {
				attempts = nil
			}
			*waited = waitMS(ctx, attempts)
		}
		g.record(ctx, Request{Client: req.Client, Route: t.label, Messages: req.Messages, Tools: req.Tools}, resp, err, time.Since(start))
	}()
	if err != nil {
		return nil, err
	}
	if wantsImages(&req) && !g.routeHasImages(t.route) {
		return nil, fmt.Errorf("%w: %s 에 images = true provider 가 없음", ErrNoImageStep, t.label)
	}
	ctx, release, err := g.admitClient(ctx, req.Client, t, &req.NoExternal)
	if err != nil {
		return nil, err
	}
	defer release()
	return g.callRoute(ctx, t.route, req)
}

// wantsImages 는 이미지 출력 요청(modalities 에 "image")인지다(llmgw#101).
func wantsImages(req *Request) bool {
	for _, m := range req.Modalities {
		if m == "image" {
			return true
		}
	}
	return false
}

// routeHasImages 는 체인에 images = true provider 의 step 이 하나라도 있는지다.
func (g *Gateway) routeHasImages(route *config.RouteConfig) bool {
	for _, s := range route.Steps {
		if p := g.cfg.Providers[s.Provider]; p != nil && p.Images {
			return true
		}
	}
	return false
}

// directPrefix 는 provider 직접 지정 호출을 통계·요청 로그에 남길 때 라우트 자리에 쓰는 접두어다.
const directPrefix = "provider:"

// directRetries 는 provider 직접 지정 step 의 429·5xx·네트워크 오류 재시도 횟수다(max_retry_wait 10s 는 step 기본값과 같다).
const directRetries = 1

// target 은 chat·embeddings 호출이 실행할 체인이다. 라우트이거나, provider 직접 지정이면 한 step 짜리 체인이다.
type target struct {
	route    *config.RouteConfig
	label    string // 통계·로그에 남길 이름: 라우트 이름 또는 provider:<name>
	provider string // provider 직접 지정이면 provider 이름(라우트면 비움)
}

// resolveDirect 는 model 이 provider 직접 지정(<provider> 또는 <provider>/<model>)인지 가린다. 순서:
//  1. provider 이름과 정확히 같으면 provider(모델은 provider 기본값). 같은 이름의 라우트보다 우선한다.
//  2. 라우트 이름과 정확히 같으면 라우트(ok=false) — 기존 호출은 그대로 동작한다.
//  3. 첫 '/' 앞이 provider 이름이면 provider, 뒤는 모델 이름("qwen/Qwen/Qwen3.8-27B-FP8" → qwen, "Qwen/Qwen3.8-27B-FP8").
//
// bare 가 비면 provider 기본 model 을 쓴다.
func (g *Gateway) resolveDirect(model string) (provider, bare string, ok bool) {
	if _, ok := g.cfg.Providers[model]; ok {
		return model, "", true
	}
	if _, ok := g.cfg.Routes[model]; ok {
		return "", "", false
	}
	// <provider>/<모델> — 묶음 멤버(dokrouter/qwen)는 이름에 '/' 가 있으므로 가장 긴 provider 이름이 맞는 것을 고른다(llmgw#39).
	best := ""
	for name := range g.cfg.Providers {
		if len(name) > len(best) && strings.HasPrefix(model, name+"/") {
			best = name
		}
	}
	if best != "" {
		return best, model[len(best)+1:], true
	}
	return "", "", false
}

// directModel 은 provider 직접 지정의 실제 모델 이름이다(bare 가 비면 provider 기본값).
// 모델이 provider 의 allowed_models 에 없으면 ErrModelNotAllowed(llmgw#80).
func (g *Gateway) directModel(provider, bare string) (string, error) {
	p := g.cfg.Providers[provider]
	if bare != "" {
		if !p.AllowsModel(bare) {
			return "", fmt.Errorf("%w: %s/%s (허용: %s)", ErrModelNotAllowed, provider, bare, strings.Join(p.AllowedModels, ", "))
		}
		return bare, nil
	}
	if m := p.Model; m != "" {
		return m, nil
	}
	return "", fmt.Errorf("%w: provider %s 에 기본 model 이 없음 — model = %s/<모델> 로 지정", ErrNoModel, provider, provider)
}

// directRoute 는 provider 직접 지정을 한 step 짜리 chat 체인으로 만든다. 추론은 호출자 설정을 따르고(inherit),
// max_tokens 는 호출자가 보낼 때만 싣는다(라우트 step 의 기본 1024 로 자르지 않는다). 검증·캐시는 없다.
func directRoute(provider, model string) *config.RouteConfig {
	return &config.RouteConfig{Kind: config.RouteChat, Steps: []config.StepConfig{{
		Provider: provider, Model: model, Reasoning: "inherit", Retries: directRetries,
		MaxRetryWait: config.Duration{Duration: 10 * time.Second},
	}}}
}

// chatTarget 은 chat 호출의 model(라우트 이름 또는 provider 직접 지정)을 실행할 체인으로 바꾼다.
func (g *Gateway) chatTarget(model string) (target, error) {
	if name, bare, ok := g.resolveDirect(model); ok {
		t := target{label: directPrefix + name, provider: name}
		m, err := g.directModel(name, bare)
		if err != nil {
			return t, err
		}
		t.route = directRoute(name, m)
		return t, nil
	}
	route, ok := g.cfg.Routes[model]
	if !ok {
		return target{label: model}, fmt.Errorf("%w: %q", ErrUnknownRoute, model)
	}
	if route.Kind != config.RouteChat {
		return target{label: model}, fmt.Errorf("%w: %q 는 %s 라우트", ErrRouteKind, model, route.Kind)
	}
	return target{route: route, label: model}, nil
}

// callRoute 는 같은 요청 합치기·캐시를 거쳐 라우트를 실행한다.
func (g *Gateway) callRoute(ctx context.Context, route *config.RouteConfig, req Request) (*Response, error) {
	key := requestKey(req)

	g.mu.Lock()
	if e, ok := g.cache[key]; ok && time.Now().Before(e.expires) {
		g.mu.Unlock()
		r := *e.resp
		r.Cached = true
		return &r, nil
	}
	f, joined := g.inflight[key]
	if !joined {
		// 호출은 첫 호출자의 ctx 와 떼어 낸다(값은 유지). 취소는 대기자가 모두 떠났을 때만 한다.
		fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f = &flight{done: make(chan struct{}), cancel: cancel}
		g.inflight[key] = f
		go g.fly(fctx, key, f, route, req)
	}
	f.waiters++
	g.mu.Unlock()
	if joined {
		markShared(ctx) // 진행 중 목록: 같은 요청이 이미 돌고 있어 그 결과를 기다린다(llmgw#26)
	}

	select {
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		if !joined {
			return f.resp, nil
		}
		r := *f.resp
		r.Cached = true
		return &r, nil
	case <-ctx.Done():
		g.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			f.cancel()
			if g.inflight[key] == f {
				delete(g.inflight, key) // 취소된 호출에 새 요청이 붙지 않게
			}
		}
		g.mu.Unlock()
		return nil, ctx.Err()
	}
}

// fly 는 공유 호출을 실행하고 결과를 캐시에 넣은 뒤 대기자에게 알린다.
func (g *Gateway) fly(ctx context.Context, key string, f *flight, route *config.RouteConfig, req Request) {
	defer f.cancel()
	f.resp, f.err = g.run(ctx, route, req)

	g.mu.Lock()
	if g.inflight[key] == f {
		delete(g.inflight, key)
	}
	if f.err == nil && route.CacheTTL.Duration > 0 && len(f.resp.Images) == 0 { // 이미지 응답은 크고 매번 달라야 해서 캐시하지 않는다(llmgw#101)
		g.putCache(key, f.resp, route.CacheTTL.Duration)
	}
	g.mu.Unlock()
	close(f.done)
}

// responseBytes 는 캐시에 둔 응답이 차지하는 메모리를 어림한다(본문·추론·시도 기록).
func responseBytes(r *Response) int64 {
	n := len(r.Content) + len(r.Reasoning) + len(r.ToolCalls) + len(r.Images) + len(r.Provider) + len(r.Model) + 256
	for _, a := range r.Attempts {
		n += 128 + len(a.Error) + len(a.Detail)
	}
	return int64(n)
}

// putCache 는 g.mu 를 잡은 채로 부른다. 항목 수는 maxCacheEntries, 메모리는 cache_max_bytes 를 넘지 않게 한다.
// 넘치면 만료된 항목을, 그래도 넘치면 오래된 항목부터 버린다. 혼자서 상한을 넘는 응답은 캐시하지 않는다.
func (g *Gateway) putCache(key string, resp *Response, ttl time.Duration) {
	size := responseBytes(resp)
	limit := int64(g.cfg.CacheMaxBytes)
	if limit > 0 && size > limit {
		return
	}
	if old, ok := g.cache[key]; ok {
		g.cacheBytes -= old.size
		delete(g.cache, key)
	}
	full := func() bool {
		return len(g.cache) >= maxCacheEntries || (limit > 0 && g.cacheBytes+size > limit)
	}
	now := time.Now()
	if full() {
		for k, e := range g.cache {
			if now.After(e.expires) {
				g.cacheBytes -= e.size
				delete(g.cache, k)
			}
		}
	}
	for full() && len(g.cache) > 0 {
		var oldest string
		var at time.Time
		for k, e := range g.cache {
			if oldest == "" || e.added.Before(at) {
				oldest, at = k, e.added
			}
		}
		g.cacheBytes -= g.cache[oldest].size
		delete(g.cache, oldest)
	}
	g.cache[key] = cacheEntry{resp: resp, size: size, added: now, expires: now.Add(ttl)}
	g.cacheBytes += size
}

func (g *Gateway) run(ctx context.Context, route *config.RouteConfig, req Request) (*Response, error) {
	start := time.Now()
	var attempts []Attempt
	guard := newChainGuard(ctx, req.NoExternal)
	images := wantsImages(&req)
	for i := range route.Steps {
		s := &route.Steps[i]
		p := g.cfg.Providers[s.Provider]
		gt := g.gates[s.Provider]
		body := buildBody(p, s, &req)
		setPriority(ctx, p, body)
		model, _ := body["model"].(string)
		if images && !p.Images { // 이미지 출력 요청은 이미지를 만드는 provider 만(llmgw#101)
			attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning, Error: msgImagesUnsupported})
			continue
		}
		if why := g.stepSkip(guard, s.Provider); why != "" {
			attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning, Error: why})
			continue
		}
		masked := g.maskBody(p, body)
		if why := g.autoSpill(ctx, route, i, guard.spillNoExternal()); why != "" {
			attempts = append(attempts, Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning, Error: why})
			continue
		}

		for try := 0; ; try++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			a := Attempt{Step: i, Provider: s.Provider, Model: model, Reasoning: s.Reasoning, Masked: masked}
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
			c, err := doCall(ctx, g.hc, p, g.keys.get(s.Provider), body)
			pm.Release()
			a.LatencyMS = time.Since(t1).Milliseconds()

			if err == nil {
				var verr error
				// 도구 호출·이미지 응답은 content 가 비는 게 정상이고 본문 검증(글자 수·JSON·스키마)의 대상이 아니다(llmgw#86·#101).
				switch {
				case images && len(c.images) == 0:
					verr = errors.New("이미지 없음") // 이미지를 원했는데 글만 왔으면(거절·안전 필터 등) 다음 step 으로
				case len(c.toolCalls) == 0 && len(c.images) == 0:
					verr = validate(c.content, route.Validate, wantsJSON(&req))
					if verr == nil {
						verr = checkSchema(c.content, schemaOf(req.ResponseFormat))
					}
				}
				if verr != nil {
					pm.ReportNeutral() // 요청 내용에 따라 갈리는 실패라 provider 전체를 막지 않는다
					a.Error = "검증 실패: " + verr.Error()
					attempts = append(attempts, a)
					break // 같은 설정으로 다시 불러도 같은 결과일 가능성이 커서 다음 step 으로
				}
				pm.Report(true)
				gt.ObserveLatency(time.Since(t1))
				attempts = append(attempts, a)
				if c.model == "" {
					c.model = model
				}
				return &Response{
					Content: c.content, Reasoning: c.reasoning, FinishReason: c.finish, ToolCalls: c.toolCalls, Images: c.images, Provider: s.Provider, Model: c.model,
					Usage: c.usage, Attempts: attempts, Latency: config.Duration{Duration: time.Since(start)},
				}, nil
			}

			if ctx.Err() != nil {
				pm.Abandon()          // 시험 요청이 취소로 끝났으면 자리를 돌려준다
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
				gt.DeferRate(time.Now().Add(ce.retryAfter)) // 같은 프로바이더를 쓰는 다른 요청도 같이 늦춘다
				wait = ce.retryAfter
			}
			if wait > s.MaxRetryWait.Duration {
				break // 오래 기다려야 하면 기다리지 말고 다음 step 으로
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

// maskBody 는 provider 규칙에 따라 body 의 messages 를 가리고 가린 건수를 돌려준다.
func (g *Gateway) maskBody(p *config.ProviderConfig, body map[string]any) int {
	if !(p.Mask || (p.External && g.cfg.Mask.External)) {
		return 0
	}
	msgs, _ := body["messages"].([]Message)
	out, n := maskMessages(g.masker, msgs)
	body["messages"] = out
	return n
}

// autoSpill 은 step i 가 spill=auto 일 때, 다음으로 시도할 step 에서 처리하는 편이 빨리 끝날 것으로 보이면
// 그 사유를 돌려준다(아니면 ""). 다음 step 은 외부 차단으로 건너뛸 step 을 뺀 첫 step 이다.
// 배치 요청(ctx)이면 양쪽 예상에 배치 몫 대기도 넣는다(llmgw#41).
func (g *Gateway) autoSpill(ctx context.Context, route *config.RouteConfig, i int, noExternal bool) string {
	if route.Steps[i].Spill != "auto" {
		return ""
	}
	for j := i + 1; j < len(route.Steps); j++ {
		np := g.cfg.Providers[route.Steps[j].Provider]
		if np.External && noExternal {
			continue
		}
		ng := g.gates[route.Steps[j].Provider]
		if !ng.Admits() {
			return "" // 넘겨 봐야 바로 거절될 곳이면 여기서 기다린다
		}
		batch := class.Of(ctx) == class.Batch
		here, ok1 := g.gates[route.Steps[i].Provider].ExpectedFinish(batch)
		next, ok2 := ng.ExpectedFinish(batch)
		if ok1 && ok2 && here > next {
			g.gates[route.Steps[i].Provider].Stats.EarlySpills.Add(1)
			return fmt.Sprintf("%s: 예상 완료 %s > %s %s", gate.ErrWaitTooLong, here.Round(time.Millisecond), route.Steps[j].Provider, next.Round(time.Millisecond))
		}
		return ""
	}
	return ""
}

// stepMaxWait 는 i 번째 step 의 max_wait 다. 뒤에 실제로 시도할 step 이 없으면(마지막 step 이거나,
// 남은 step 이 모두 외부 차단으로 건너뛸 external provider 면) 넘길 곳이 없으므로 적용하지 않는다.
func (g *Gateway) stepMaxWait(route *config.RouteConfig, i int, noExternal bool) time.Duration {
	for j := i + 1; j < len(route.Steps); j++ {
		if !(noExternal && g.cfg.Providers[route.Steps[j].Provider].External) {
			return route.Steps[i].MaxWait.Duration
		}
	}
	return 0
}

// backoff 는 0.5s·1s·2s… 지수 증가에 0~250ms 지터를 더한다(최대 8s).
func backoff(try int) time.Duration {
	d := min(500*time.Millisecond<<try, 8*time.Second)
	return d + time.Duration(rand.Int64N(int64(250*time.Millisecond)))
}

func validate(content string, v config.Validation, wantJSON bool) error {
	if strings.TrimSpace(content) == "" {
		return errors.New("빈 응답")
	}
	if v.MinChars > 0 && len([]rune(content)) < v.MinChars {
		return fmt.Errorf("%d자 미만", v.MinChars)
	}
	if v.RequireJSON || wantJSON {
		if !json.Valid([]byte(stripFence(content))) {
			return errors.New("JSON 아님")
		}
	}
	for _, m := range v.MustContain {
		if !strings.Contains(content, m) {
			return fmt.Errorf("%q 없음", m)
		}
	}
	return nil
}

func requestKey(req Request) string {
	b, _ := json.Marshal(req)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// ProviderStat 은 프로바이더별 누적·현재 상태다.
type ProviderStat struct {
	Calls, OK, Fail, QueueRejects, QueueTimeouts, BreakerSkips int64
	BreakerTrips                                               int64 // 기동 뒤 브레이커가 열린 횟수(llmgw#36)
	EarlySpills                                                int64 // 예상 대기가 max_wait 를 넘어 바로 다음 step 으로 넘긴 수
	InFlight, Waiting                                          int64
	LatencyP50MS, LatencyP95MS                                 int64 // 최근 성공 호출 256건의 소요 시간
	EstWaitMS                                                  int64 // 지금 들어오면 예상되는 대기 시간
	// 라이브 상태판(llmgw#26): 브레이커와 설정 한도
	Breaker                       string // closed · open · half_open
	BreakerEnabled                bool   // breaker_failures > 0 — 수동으로 열 수 있다(llmgw#1)
	Disabled                      bool   // 운영자가 콘솔에서 끈 상태(llmgw#1)
	BreakerRemainMS               int64  // open 일 때 남은 쿨다운
	ConsecFail                    int
	MaxConcurrency, MaxQueue, RPM int // 0 = 무제한
	// 배치 몫(llmgw#41): 진행 중·대기 중 배치 요청 수, 몫(0 = 제한 없음), 몫을 기다리다 시간 초과한 수
	InFlightBatch, WaitingBatch int64
	BatchMaxConcurrency         int
	BatchTimeouts               int64
	BatchDeferrals              int64 // 대화형 혼잡으로 늦춘 배치 요청 수(llmgw#111)
	// 하루 호출 수(llmgw#121): daily_limit 이 있는 provider 만 싣는다. 표시용 — 한도를 넘어도 호출은 계속 간다.
	DailyUsed    *int   `json:"daily_used,omitempty"`     // 오늘(daily_reset 시간대 자정부터) 업스트림 호출 수(재시도 포함)
	DailyLimit   int    `json:"daily_limit,omitempty"`    // 설정 daily_limit
	DailyResetAt string `json:"daily_reset_at,omitempty"` // 다음 초기화 시각(KST "YYYY-MM-DD HH:MM")
}

// Stats 는 프로바이더별 상태 스냅샷을 돌려준다.
func (g *Gateway) Stats() map[string]ProviderStat {
	out := make(map[string]ProviderStat, len(g.gates))
	for name, gt := range g.gates {
		p50, p95 := gt.Percentiles()
		out[name] = ProviderStat{
			Calls: gt.Stats.Calls.Load(), OK: gt.Stats.OK.Load(), Fail: gt.Stats.Fail.Load(),
			QueueRejects: gt.Stats.QueueRejects.Load(), QueueTimeouts: gt.Stats.QueueTimeouts.Load(),
			BreakerSkips: gt.Stats.BreakerSkips.Load(), EarlySpills: gt.Stats.EarlySpills.Load(),
			BreakerTrips: gt.Stats.BreakerTrips.Load(),
			InFlight:     gt.InFlight(), Waiting: gt.Waiting(),
			LatencyP50MS: p50.Milliseconds(), LatencyP95MS: p95.Milliseconds(),
			EstWaitMS: gt.EstimateWait().Milliseconds(),
		}
		st := out[name]
		var remain time.Duration
		st.Breaker, remain, st.ConsecFail = gt.BreakerState(time.Now())
		st.BreakerRemainMS = remain.Milliseconds()
		st.BreakerEnabled, st.Disabled = gt.BreakerEnabled(), gt.Disabled()
		st.MaxConcurrency, st.MaxQueue, st.RPM = gt.Limits()
		st.InFlightBatch, st.WaitingBatch = gt.InFlightBatch(), gt.WaitingBatch()
		st.BatchMaxConcurrency, st.BatchTimeouts = gt.BatchLimit(), gt.Stats.BatchTimeouts.Load()
		st.BatchDeferrals = gt.Stats.BatchDeferrals.Load()
		if used, limit, resetAt, ok := gt.Daily(); ok {
			st.DailyUsed, st.DailyLimit, st.DailyResetAt = &used, limit, resetAt.In(kstLoc).Format("2006-01-02 15:04")
		}
		out[name] = st
	}
	return out
}

// Routes 는 설정된 라우트 이름 목록이다.
func (g *Gateway) Routes() []string {
	out := make([]string, 0, len(g.cfg.Routes))
	for name := range g.cfg.Routes {
		out = append(out, name)
	}
	return out
}
