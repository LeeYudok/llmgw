// Package config 는 llmgw 게이트웨이 설정(TOML·YAML)의 타입·읽기·기본값·검증이다.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/mask"
	"gopkg.in/yaml.v3"
)

// Config 는 게이트웨이 전체 설정이다. TOML·YAML 둘 다 같은 키로 읽는다.
type Config struct {
	Providers  map[string]*ProviderConfig  `toml:"providers" yaml:"providers"`
	Routes     map[string]*RouteConfig     `toml:"routes" yaml:"routes"`
	Clients    map[string]*ClientConfig    `toml:"clients" yaml:"clients"`
	MCPServers map[string]*MCPServerConfig `toml:"mcp_servers" yaml:"mcp_servers"`
	Server     ServerConfig                `toml:"server" yaml:"server"`
	// LogPath 에 요청 1건당 JSONL 한 줄(클라이언트·라우트·처리 provider·지연·토큰·에러)을 남긴다.
	// 프롬프트·응답 본문은 남기지 않는다. 비우면 기록하지 않는다.
	LogPath string `toml:"log_path" yaml:"log_path"`
	// Mask 는 provider 로 보내기 전에 프롬프트의 개인정보·비밀값을 가리는 규칙이다.
	Mask mask.Config `toml:"mask" yaml:"mask"`
	// CacheMaxBytes — 응답 캐시가 쓸 최대 메모리(기본 "64MiB"). 항목 수 상한(1024)과 함께 적용한다.
	CacheMaxBytes ByteSize `toml:"cache_max_bytes" yaml:"cache_max_bytes"`

	// hidden 은 콘솔이 삭제 표시한 설정 파일 공급자다(llmgw#156, HideProvider). Providers 에서 빠졌지만 이름은 설정 파일 것이라
	// 콘솔 공급자가 그 이름을 쓰지 못한다.
	hidden map[string]struct{}
}

// MCPServerConfig 는 게이트웨이 /mcp 가 중계하는 내부 HTTP MCP 업스트림 서버 하나다(llmgw#207).
type MCPServerConfig struct {
	URL             string   `toml:"url" yaml:"url"`                           // 내부 주소만(127.0.0.1·사설 IP·컨테이너 호스트)
	APIKeyEnv       string   `toml:"api_key_env" yaml:"api_key_env"`           // 토큰 환경변수 이름(DB mcp_server_keys 폴백·import 용)
	Auth            string   `toml:"auth" yaml:"auth"`                         // bearer(기본) | header | none
	AuthHeader      string   `toml:"auth_header" yaml:"auth_header"`           // auth = "header" 일 때 헤더 이름(bearer 기본 Authorization)
	Timeout         Duration `toml:"timeout" yaml:"timeout"`                   // 요청 타임아웃(기본 30s)
	MaxConcurrency  int      `toml:"max_concurrency" yaml:"max_concurrency"`   // 동시 처리 수(기본 4)
	ListCacheTTL    Duration `toml:"list_cache_ttl" yaml:"list_cache_ttl"`     // tools/list 캐시 시간(기본 60s)
	ReadOnlyDefault *bool    `toml:"read_only_default" yaml:"read_only_default"` // 기본 true — 키가 쓰기 도구를 명시 허용하지 않으면 readOnlyHint 도구만 노출
}

// IsReadOnlyDefault 는 명시 허용 패턴이 없을 때 읽기 전용 도구만 노출할지다(기본 true, llmgw#207).
func (m *MCPServerConfig) IsReadOnlyDefault() bool {
	return m.ReadOnlyDefault == nil || *m.ReadOnlyDefault
}

// ProviderConfig 는 OpenAI 호환 엔드포인트 하나와 그 트래픽 제어값이다.
type ProviderConfig struct {
	BaseURL   string `toml:"base_url" yaml:"base_url"`       // 예: https://api.upstage.ai/v1
	APIKeyEnv string `toml:"api_key_env" yaml:"api_key_env"` // 키를 담은 환경변수 이름(값은 설정에 쓰지 않는다)
	// KeyOptional — 키가 아직 없어도 기동·llmgw check 를 막지 않는다(경고만, llmgw#45). 콘솔 관리 > 공급자 키에서 넣으면 5초 안에 쓰고,
	// 키가 없는 동안 이 provider 의 step 은 호출하지 않고 건너뛴다(공급자 키 없음). 새 provider 를 넣고 키는 나중에 등록할 때 쓴다.
	KeyOptional bool   `toml:"key_optional" yaml:"key_optional"`
	Model       string `toml:"model" yaml:"model"`
	// AllowedModels — provider 직접 지정(<provider>/<모델>)과 라우트 step 이 쓸 수 있는 모델 이름 패턴(llmgw#80). '*' 는 '/' 를 포함한
	// 아무 문자열에 맞는다(예 "deepseek/*", "*:free"). 비우면 제한 없음. OpenRouter 처럼 모델을 여럿 파는 provider 에서 키가 비싼 모델을
	// 마음대로 부르지 못하게 한다. 원본 중계는 본문에서 모델을 확실히 가릴 수 없어 passthrough = true 와 함께 쓸 수 없다.
	AllowedModels []string `toml:"allowed_models" yaml:"allowed_models"`

	// Reasoning 은 추론 on/off 를 요청에 싣는 방식이다.
	//   "chat_template" — body.chat_template_kwargs.enable_thinking (vLLM Qwen·EXAONE)
	//   "effort"        — body.reasoning_effort = low|medium|high (Upstage·OpenAI)
	//   "none"          — 추론 설정을 보내지 않는다
	Reasoning string `toml:"reasoning" yaml:"reasoning"`
	// ReasoningEfforts — 이 provider 가 받는 effort 단계(minimal|low|medium|high|xhigh 중). 예: vLLM Qwen3.8 은
	// ["low","medium","xhigh"] 라 high·minimal 을 400 으로 거부한다. 목록 밖 단계는 바로 윗단계(없으면 가장 높은 단계)로
	// 바꿔 보낸다(chat 의 reasoning_effort, responses 의 reasoning.effort). "none" 등 모르는 값은 그대로. 비우면 바꾸지 않는다.
	ReasoningEfforts []string `toml:"reasoning_efforts" yaml:"reasoning_efforts"`
	// ReasoningMinTokens — 추론을 켠 step 의 max_tokens 가 이보다 작으면 이 값으로 올린다.
	// 추론 토큰과 본문 토큰이 max_tokens 를 공유해 본문이 빈 채로 잘리는 것을 막는다.
	ReasoningMinTokens int `toml:"reasoning_min_tokens" yaml:"reasoning_min_tokens"`

	RPM            int      `toml:"rpm" yaml:"rpm"`                         // 분당 요청 한도(0 = 무제한)
	MaxConcurrency int      `toml:"max_concurrency" yaml:"max_concurrency"` // 동시 처리 수(0 = 무제한)
	MaxQueue       int      `toml:"max_queue" yaml:"max_queue"`             // 대기열 길이. 넘치면 즉시 다음 step 으로
	QueueTimeout   Duration `toml:"queue_timeout" yaml:"queue_timeout"`     // 대기열에서 기다릴 최대 시간
	Timeout        Duration `toml:"timeout" yaml:"timeout"`                 // 요청 1회 타임아웃
	// DailyLimit — 하루 호출 한도(0 = 끔, llmgw#121). 있으면 실제 업스트림 호출(재시도 포함)을 provider 별로 하루 단위로 세어
	// /admin/state·콘솔 상태판에 "오늘 N / 한도" 로 보인다. 표시용이다 — 한도를 넘어도 호출을 막거나 건너뛰지 않는다.
	// 무료 등급의 하루 요청 한도(OpenRouter 1000·OrcaRouter 800)를 적는다. DB 모드면 기동·설정 다시 읽기 때 오늘 요청 로그로 카운트를 채운다.
	DailyLimit int `toml:"daily_limit" yaml:"daily_limit"`
	// DailyReset — 하루 호출 수를 0 으로 되돌리는 자정의 시간대(IANA 이름, 기본 "UTC"). 예: "Asia/Seoul".
	DailyReset string `toml:"daily_reset" yaml:"daily_reset"`
	// BatchMaxConcurrency — 배치 클래스 클라이언트(class = "batch")가 이 provider 에서 동시에 쓸 수 있는 최대 수(0 = 제한 없음,
	// llmgw#41). max_concurrency 와 별개로 이 몫을 먼저 얻어야 들어간다. 대화형은 이 몫과 상관없이 바로 provider 자리로 간다.
	BatchMaxConcurrency int `toml:"batch_max_concurrency" yaml:"batch_max_concurrency"`
	// BatchAdaptiveOnBusy — 대화형(배치 제외) 요청이 이 수 이상 진행 중이면 배치 요청이 배치 몫을 잡기 전에 최대 5초
	// (gateway-rs/src/gate.rs BATCH_DEFER_MAX) 기다린다. 대화형이 줄면 바로 간다. 기다리는 동안도 대기열·max_wait·queue_timeout 에 든다
	// (0 = 끔, batch_max_concurrency 와 함께 써야 한다, llmgw#111).
	BatchAdaptiveOnBusy int `toml:"batch_adaptive_on_busy" yaml:"batch_adaptive_on_busy"`
	// PriorityField — 업스트림이 요청 우선순위를 받으면(SGLang --enable-priority-scheduling) chat·responses 본문에 실을 필드 이름
	// (예 "priority", llmgw#41). 비우면 싣지 않는다. 값은 클래스별 PriorityInteractive·PriorityBatch — SGLang 은 기본으로 클수록 먼저다.
	// SGLang 은 우선순위 스케줄링을 켜면 priority 없는 요청을 가장 낮게 보므로, 켤 때는 두 클래스 값을 모두 정해 둔다.
	PriorityField       string `toml:"priority_field" yaml:"priority_field"`
	PriorityInteractive int    `toml:"priority_interactive" yaml:"priority_interactive"`
	PriorityBatch       int    `toml:"priority_batch" yaml:"priority_batch"`

	// 서킷 브레이커: 연속 BreakerFailures 번 실패하면 BreakerCooldown 동안 이 프로바이더를 건너뛴다.
	BreakerFailures int      `toml:"breaker_failures" yaml:"breaker_failures"`
	BreakerCooldown Duration `toml:"breaker_cooldown" yaml:"breaker_cooldown"`

	// JSONSchema — response_format.type=json_schema 를 지원하는가. false 면 json_object 로 낮춰 보낸다.
	JSONSchema bool `toml:"json_schema" yaml:"json_schema"`
	// JSONObject — response_format.type=json_object 를 받는가(기본 true). false 면 response_format 을 빼고
	// "JSON 객체 하나로만 답하라" 지시문을 붙인다(Anthropic OpenAI 호환 계층은 json_schema 만 받는다, llmgw#83).
	// 응답 JSON 검증은 요청 기준이라 그대로 돈다.
	JSONObject *bool `toml:"json_object" yaml:"json_object"`
	// DropParams — 요청 body 에서 뺄 키(llmgw#83). 모델이 거절하는 값, 예: Claude 5 의 temperature("deprecated for this model").
	DropParams []string `toml:"drop_params" yaml:"drop_params"`
	// SchemaDropKeywords — json_schema 를 보낼 때 스키마 안(중첩 포함)에서 뺄 키워드(llmgw#84). 공급자가 지원하지 않는
	// 제약, 예: Anthropic 의 maxItems("For 'array' type, property 'maxItems' is not supported"). 응답 검증은 호출자 몫이다.
	SchemaDropKeywords []string `toml:"schema_drop_keywords" yaml:"schema_drop_keywords"`
	// Passthrough — true 면 서버의 /passthrough/<provider>/<path> 로 OpenAI 형식이 아닌 API 도
	// 이 provider 의 키·한도·대기열을 거쳐 그대로 중계한다(예: 문서 파싱 API).
	Passthrough bool `toml:"passthrough" yaml:"passthrough"`
	// External — 조직 밖으로 데이터가 나가는 provider(외부 API). 외부 차단 요청·클라이언트는 이 step 을 건너뛴다.
	External bool `toml:"external" yaml:"external"`
	// Responses — provider 가 OpenAI Responses API(<base_url>/responses)를 받는지(기본 true). false 면 /v1/responses 라우트 체인에서
	// 이 provider 의 step 을 건너뛴다(llmgw#2). 직접 지정으로 부르면 upstream 의 404/405 가 그대로 돌아간다.
	Responses *bool `toml:"responses" yaml:"responses"`
	// ResponsesStrictTools — Responses 입력을 chat 규칙(tool_calls 바로 뒤에 tool 메시지, 함수 이름 [A-Za-z0-9_-]{1,64})으로
	// 검증하는 provider(Upstage). true 면 input 의 도구 호출 이름을 고치고 호출 묶음 바로 뒤에 output 을 모은다(llmgw#75).
	ResponsesStrictTools bool `toml:"responses_strict_tools" yaml:"responses_strict_tools"`
	// Images — provider 가 이미지 출력(요청 modalities·image_config, 응답 message.images)을 받는지(llmgw#101, OpenRouter 이미지 모델).
	// true 인 provider 에만 modalities·image_config 를 싣고, modalities 에 "image" 가 든 요청은 이 provider 의 step 만 시도한다.
	Images bool `toml:"images" yaml:"images"`
	// Audio — provider 가 오디오 출력(요청 modalities·audio, 응답 message.audio·스트림 delta.audio)을 받는지(llmgw#211, OpenRouter
	// Lyria·gpt-audio). true 인 provider 에만 modalities·audio 를 싣고, modalities 에 "audio" 가 든 요청은 이 provider 의 step 만 시도한다.
	Audio bool `toml:"audio" yaml:"audio"`
	// Messages — provider 가 Anthropic Messages API(<base_url>/messages)를 받는지(llmgw#212, 기본 false). true 인 provider 만
	// /v1/messages·/v1/messages/count_tokens 라우트 체인에 들고, 아니면 그 step 을 건너뛴다. 게이트웨이(gateway-rs)만 읽는다.
	Messages bool `toml:"messages" yaml:"messages"`
	// Mask — true 면 external 여부와 상관없이 이 provider 로 보내는 요청을 mask 규칙으로 가린다.
	Mask bool `toml:"mask" yaml:"mask"`
	// StreamIdleTimeout — 스트림이 시작된 뒤 이 시간 동안 새 줄이 오지 않으면 끊는다(기본 60s).
	// timeout 은 스트림에서는 응답 헤더를 받을 때까지만 적용된다.
	StreamIdleTimeout Duration `toml:"stream_idle_timeout" yaml:"stream_idle_timeout"`
	// StreamUsage — true 면 스트림 요청에 stream_options.include_usage 를 붙여 토큰 사용량을 받는다(vLLM·OpenAI 지원).
	// 마지막에 choices 가 빈 청크가 하나 더 오므로, 그것을 처리하지 못하는 호출자가 있으면 끈다.
	StreamUsage bool `toml:"stream_usage" yaml:"stream_usage"`
	// MaxResponseBytes — 일반 응답 본문과 스트림 한 줄의 최대 크기(기본 "8MiB"). 넘으면 그 시도를 실패로 보고 다음 step 으로.
	MaxResponseBytes ByteSize `toml:"max_response_bytes" yaml:"max_response_bytes"`

	Extra map[string]any `toml:"extra" yaml:"extra"` // 요청 body 에 그대로 합칠 추가 필드
}

// ClientConfig 는 게이트웨이를 호출하는 쪽(서비스·앱) 하나다. 서버 모드에서 Bearer 키로 식별한다.
// clients 를 하나도 정의하지 않고 server.clients_file 도 비우면 서버는 인증 없이 모든 라우트를 연다(로컬 전용 운용).
// server.clients_file 의 동적 클라이언트도 같은 구조로 바뀌어 같은 규칙을 따른다.
type ClientConfig struct {
	APIKeyEnv string   `toml:"api_key_env" yaml:"api_key_env"` // 이 클라이언트가 쓸 키를 담은 환경변수 이름
	Routes    []string `toml:"routes" yaml:"routes"`           // 허용 라우트. 비우거나 "*" 면 전부
	// Passthrough — 직접 부를 수 있는 provider 이름("*" = 전부). 비우면 아무 provider 도 허용하지 않는다(routes 와 반대).
	// /passthrough/<provider>/… 중계(provider 에 passthrough = true 필요)와 provider 직접 지정
	// (/v1/chat/completions·/v1/responses 의 model = <provider> 또는 <provider>/<model>)을 함께 허용한다.
	Passthrough    []string `toml:"passthrough" yaml:"passthrough"`
	RPM            int      `toml:"rpm" yaml:"rpm"`                         // 이 클라이언트의 분당 요청 한도(0 = 무제한)
	MaxConcurrency int      `toml:"max_concurrency" yaml:"max_concurrency"` // 동시 요청 수(0 = 무제한)
	MaxQueue       int      `toml:"max_queue" yaml:"max_queue"`             // 넘치면 즉시 429
	QueueTimeout   Duration `toml:"queue_timeout" yaml:"queue_timeout"`
	// AllowExternal — false 면 이 클라이언트의 요청은 external provider step 을 모두 건너뛴다(기본 true).
	AllowExternal *bool `toml:"allow_external" yaml:"allow_external"`
	// Class — "interactive"(기본) 또는 "batch"(llmgw#41). batch 는 provider 의 batch_max_concurrency 몫 안에서만 동시에 돌고,
	// 혼잡(대기열·대기 시간)으로 밀려도 external step 으로 넘어가지 않으며, priority_field 가 있으면 priority_batch 를 싣는다.
	Class      string   `toml:"class" yaml:"class"`
	MCPServers []string `toml:"mcp_servers" yaml:"mcp_servers"` // 허용 MCP 업스트림 서버 목록("*" = 전부, 비우면 없음, llmgw#207)
	MCPTools   []string `toml:"mcp_tools" yaml:"mcp_tools"`     // MCP 도구 허용·차단(!) 패턴 목록(llmgw#207)
}

// ExternalAllowed 는 이 클라이언트가 external provider 를 쓸 수 있는지다(allow_external 이 없으면 true).
func (c *ClientConfig) ExternalAllowed() bool { return c.AllowExternal == nil || *c.AllowExternal }

// Allows 는 라우트 허용 여부다.
func (c *ClientConfig) Allows(route string) bool {
	if len(c.Routes) == 0 {
		return true
	}
	for _, r := range c.Routes {
		if r == "*" || r == route {
			return true
		}
	}
	return false
}

// AllowsPassthrough 는 provider 를 직접 부를 수 있는지다(/passthrough 중계와 provider 직접 지정 공통).
// 목록이 비면 false — routes 와 달리 "비움 = 전부" 가 아니다. "*" 가 있으면 모든 provider 를, 묶음 이름(dokrouter)이 있으면
// 그 묶음의 멤버(dokrouter/qwen …) 전부를 허용한다(llmgw#39).
func (c *ClientConfig) AllowsPassthrough(provider string) bool {
	group := providerGroup(provider)
	for _, p := range c.Passthrough {
		if p == "*" || p == provider || (group != "" && p == group) {
			return true
		}
	}
	return false
}

// AllowsModel 은 provider 로 model 을 부를 수 있는지다(llmgw#80). AllowedModels 가 비면 언제나 true.
func (p *ProviderConfig) AllowsModel(model string) bool {
	if len(p.AllowedModels) == 0 {
		return true
	}
	for _, pat := range p.AllowedModels {
		if MatchModel(pat, model) {
			return true
		}
	}
	return false
}

// MatchModel 은 model 이 패턴 pat 에 맞는지다. '*' 는 '/' 를 포함한 0자 이상 아무 문자열, 나머지는 글자 그대로(대소문자 구분).
func MatchModel(pat, model string) bool {
	parts := strings.Split(pat, "*")
	if len(parts) == 1 {
		return pat == model
	}
	if !strings.HasPrefix(model, parts[0]) {
		return false
	}
	rest := model[len(parts[0]):]
	last := parts[len(parts)-1]
	for _, mid := range parts[1 : len(parts)-1] {
		i := strings.Index(rest, mid)
		if i < 0 {
			return false
		}
		rest = rest[i+len(mid):]
	}
	return len(rest) >= len(last) && strings.HasSuffix(rest, last)
}

// providerGroup 은 provider 이름의 묶음 부분이다 — "dokrouter/qwen" 이면 "dokrouter", 묶음 없는 이름이면 "" (llmgw#39).
// 묶음 멤버는 각자 base_url·키·한도·브레이커를 갖는 보통 provider 이고, 묶음은 이름·허용 목록·화면에서 함께 다루는 단위다.
func providerGroup(name string) string {
	if g, _, ok := strings.Cut(name, "/"); ok {
		return g
	}
	return ""
}

// isProviderRef 는 name 이 provider 이름이거나 묶음 이름인지다(클라이언트 passthrough 목록 검증).
func (c *Config) isProviderRef(name string) bool {
	if _, ok := c.Providers[name]; ok {
		return true
	}
	for p := range c.Providers {
		if providerGroup(p) == name {
			return true
		}
	}
	return false
}

// 라우트 종류.
const (
	RouteChat       = "chat"
	RouteEmbeddings = "embeddings"
)

// RouteConfig 는 호출 이름 하나(예: news-deep)의 step 체인과 공통 규칙이다.
type RouteConfig struct {
	// Kind 는 라우트 종류다. "chat"(기본) 은 /v1/chat/completions, "embeddings" 는 /v1/embeddings 로만 부를 수 있다.
	// embeddings 라우트의 step 은 provider·model·retries·max_retry_wait·max_wait·spill 만 쓴다(추론·토큰 상한은 무시).
	Kind     string       `toml:"kind" yaml:"kind"`
	Steps    []StepConfig `toml:"steps" yaml:"steps"`
	CacheTTL Duration     `toml:"cache_ttl" yaml:"cache_ttl"` // 같은 요청 결과를 재사용할 시간(0 = 캐시 안 함)
	Validate Validation   `toml:"validate" yaml:"validate"`
}

// StepConfig 는 체인의 한 칸이다. 위에서부터 순서대로 시도한다.
// json 태그는 콘솔이 DB route_overrides 에 저장하는 형식이다(llmgw#82, DecodeSteps).
type StepConfig struct {
	Provider     string   `toml:"provider" yaml:"provider" json:"provider"`
	Model        string   `toml:"model" yaml:"model" json:"model,omitempty"`             // 비우면 프로바이더 기본 모델
	Reasoning    string   `toml:"reasoning" yaml:"reasoning" json:"reasoning,omitempty"` // off | on | low | medium | high | inherit(호출자가 보낸 값, 없으면 off)
	MaxTokens    int      `toml:"max_tokens" yaml:"max_tokens" json:"max_tokens,omitempty"`
	Temperature  *float64 `toml:"temperature" yaml:"temperature" json:"temperature,omitempty"`
	Retries      int      `toml:"retries" yaml:"retries" json:"retries,omitempty"`                     // 429·5xx·네트워크 오류 재시도 횟수
	MaxRetryWait Duration `toml:"max_retry_wait" yaml:"max_retry_wait" json:"max_retry_wait,omitzero"` // Retry-After 가 이보다 길면 재시도 대신 다음 step
	// MaxWait — 이 step 의 provider 에서 자리를 기다릴 최대 시간. 예상 대기가 이보다 길면 기다리지 않고 바로
	// 다음 step 으로 넘긴다. 0 이면 provider 의 queue_timeout 만 적용한다. 마지막 step 에는 적용하지 않는다.
	MaxWait Duration `toml:"max_wait" yaml:"max_wait" json:"max_wait,omitzero"`
	// Spill — "auto" 면 이 provider 에서 기다렸다 처리하는 예상 완료 시간(대기 + 평균 소요)이 다음 step 보다
	// 길 때 바로 다음 step 으로 넘긴다. 두 provider 모두 소요 시간 기록이 쌓인 뒤에만 동작한다. 마지막 step 에는 적용하지 않는다.
	Spill string `toml:"spill" yaml:"spill" json:"spill,omitempty"`

	maxTokensDefaulted bool
}

// DecodeSteps 는 콘솔이 저장한 step 체인 JSON 을 읽는다(llmgw#82). 모르는 키는 오타로 보고 에러다.
func DecodeSteps(b []byte) ([]StepConfig, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var steps []StepConfig
	if err := dec.Decode(&steps); err != nil {
		return nil, fmt.Errorf("steps JSON: %w", err)
	}
	return steps, nil
}

// OverrideSteps 는 라우트 name 의 step 체인을 steps 로 바꾸고(기본값 채움) 설정 전체를 다시 검증한다(llmgw#82).
// 라우트가 없거나 검증에 걸리면 원래 체인으로 되돌리고 에러를 돌려준다. 라우트의 다른 값(kind·cache_ttl·validate)은 그대로다.
func (c *Config) OverrideSteps(name string, steps []StepConfig) error {
	r, ok := c.Routes[name]
	if !ok {
		return fmt.Errorf("route %s 없음", name)
	}
	next := append([]StepConfig(nil), steps...)
	for i := range next {
		applyStepDefaults(&next[i])
	}
	old := r.Steps
	r.Steps = next
	if err := c.Validate(); err != nil {
		r.Steps = old
		return err
	}
	return nil
}

// Validation 은 응답을 받아들일 조건이다. 어기면 재시도하지 않고 다음 step 으로 넘긴다.
type Validation struct {
	MinChars    int      `toml:"min_chars" yaml:"min_chars"`
	RequireJSON bool     `toml:"require_json" yaml:"require_json"`
	MustContain []string `toml:"must_contain" yaml:"must_contain"`
}

// ServerConfig 는 OpenAI 호환 HTTP 서버 모드 설정이다.
type ServerConfig struct {
	Addr string `toml:"addr" yaml:"addr"` // 기본 127.0.0.1:17902
	// MaxInflight — 서버가 동시에 붙잡는 chat·passthrough 요청 수(기본 512, 음수면 무제한). 넘치면 본문을 읽기 전에
	// 503 으로 돌려보낸다. 대기열에서 기다리는 요청도 본문을 메모리에 들고 있으므로 이 값이 메모리 상한을 정한다.
	MaxInflight int `toml:"max_inflight" yaml:"max_inflight"`
	// MaxRequestBytes — chat 요청 본문 최대 크기(기본 "32MiB"). 넘으면 413.
	MaxRequestBytes ByteSize `toml:"max_request_bytes" yaml:"max_request_bytes"`
	// MemoryLimit — Go 런타임 메모리 목표(예: "2GiB"). 이 근처에 오면 GC 를 더 자주 돌려 OOM 킬을 피한다.
	// GOMEMLIMIT 환경변수와 같다. 비우면 설정하지 않는다. 컨테이너 한도의 80~90% 정도로 둔다.
	MemoryLimit ByteSize `toml:"memory_limit" yaml:"memory_limit"`
	// ClientsFile — 관리 콘솔이 발급한 동적 클라이언트 키 목록(JSON, 예: /etc/llmgw/data/clients.json).
	// 기동 때 읽고, 인증 요청이 올 때 최대 2초에 한 번 파일 상태를 봐서 바뀌었으면 재시작 없이 다시 읽는다.
	// 설정하면 clients 가 비어 있어도 서버를 인증 없이 열지 않는다. 비우면 쓰지 않는다. 형식은 clientsFile 참고.
	ClientsFile string `toml:"clients_file" yaml:"clients_file"`
	// DatabaseURLEnv — DB 접속 문자열(DSN)을 담은 환경변수 이름(기본 LLMGW_DATABASE_URL). 값이 있으면 동적 클라이언트 키와
	// 요청 로그를 DB(GORM — postgres://·sqlite://)에 두고 clients_file 은 쓰지 않는다. 비어 있으면 지금처럼 파일 모드다.
	// log_path 는 DB 모드에서도 설정돼 있으면 같이 쓴다(JSONL 사본). llm#126
	DatabaseURLEnv string `toml:"database_url_env" yaml:"database_url_env"`
	// TrustedProxies — X-Real-IP 를 믿는 직전 홉(IP·CIDR). 요청 로그의 호출처와 IP 차단 판정에 쓴다(llmgw#20).
	// 비우면 loopback·사설 대역(호스트 nginx·같은 호스트 컨테이너). [] 로 두면 X-Real-IP 를 보지 않는다.
	TrustedProxies []string `toml:"trusted_proxies" yaml:"trusted_proxies"`
	// BlockedIPs — 늘 막는 IP·CIDR(llmgw#21). 콘솔에서 관리하는 차단 목록(DB ip_blocks)과 합쳐 인증 전에 403 으로 거절한다.
	BlockedIPs []string `toml:"blocked_ips" yaml:"blocked_ips"`
}

// SupportsResponses 는 Responses API 중계 대상인지다(responses 가 없거나 true).
func (p *ProviderConfig) SupportsResponses() bool { return p.Responses == nil || *p.Responses }

// SupportsJSONObject 는 response_format.type=json_object 를 보내도 되는지다(json_object 가 없으면 true, llmgw#83).
func (p *ProviderConfig) SupportsJSONObject() bool { return p.JSONObject == nil || *p.JSONObject }

// ByteSize 는 "64MiB", "512KB", "1GiB", "1048576" 같은 문자열을 받는 바이트 수다.
type ByteSize int64

func (b *ByteSize) UnmarshalText(t []byte) error {
	s := strings.TrimSpace(string(t))
	num := strings.TrimRight(s, "KMGTiBkb")
	unit := strings.ToUpper(strings.TrimSpace(s[len(num):]))
	n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil || n < 0 {
		return fmt.Errorf("byte size %q: 숫자+단위(KiB·MiB·GiB·KB·MB·GB)로 쓴다", s)
	}
	mult := map[string]float64{
		"": 1, "B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KIB": 1 << 10, "MIB": 1 << 20, "GIB": 1 << 30, "TIB": 1 << 40,
	}[unit]
	if mult == 0 {
		return fmt.Errorf("byte size %q: 모르는 단위 %q", s, unit)
	}
	*b = ByteSize(n * mult)
	return nil
}

func (b *ByteSize) UnmarshalYAML(n *yaml.Node) error { return b.UnmarshalText([]byte(n.Value)) }

// Duration 은 "30s", "2m" 같은 문자열을 받는 time.Duration 이다.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalText(b []byte) error {
	v, err := time.ParseDuration(string(b))
	if err != nil {
		return fmt.Errorf("duration %q: %w", b, err)
	}
	d.Duration = v
	return nil
}

func (d *Duration) UnmarshalYAML(n *yaml.Node) error { return d.UnmarshalText([]byte(n.Value)) }

// MarshalText 는 "5s" 꼴로 쓴다(콘솔 route_overrides JSON, llmgw#82).
func (d Duration) MarshalText() ([]byte, error) { return []byte(d.Duration.String()), nil }

// IsZero 는 json omitzero 용이다.
func (d Duration) IsZero() bool { return d.Duration == 0 }

// LoadConfig 는 확장자(.toml / .yaml / .yml)로 형식을 골라 읽고 기본값을 채운 뒤 검증한다.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	switch strings.ToLower(filepath.Ext(path)) {
	case ".toml":
		md, err := toml.Decode(string(b), &c)
		if err != nil {
			return nil, fmt.Errorf("toml %s: %w", path, err)
		}
		// 모르는 키는 오타이거나 다른 표([server] 아래 등)에 잘못 들어간 키다. 조용히 무시하지 않는다.
		if u := md.Undecoded(); len(u) > 0 {
			keys := make([]string, len(u))
			for i, k := range u {
				keys[i] = k.String()
			}
			return nil, fmt.Errorf("toml %s: 모르는 키 %s", path, strings.Join(keys, ", "))
		}
	case ".yaml", ".yml":
		dec := yaml.NewDecoder(bytes.NewReader(b))
		dec.KnownFields(true) // 모르는 키는 에러
		if err := dec.Decode(&c); err != nil && err != io.EOF {
			return nil, fmt.Errorf("yaml %s: %w", path, err)
		}
	default:
		return nil, fmt.Errorf("설정 형식을 알 수 없음(.toml/.yaml): %s", path)
	}
	c.ApplyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

// ApplyDefaults 는 비운 값에 기본값을 채운다. LoadConfig 가 부르며, 코드로 만든 설정은 Validate 전에 직접 부른다.
func (c *Config) ApplyDefaults() {
	if c.Server.Addr == "" {
		c.Server.Addr = "127.0.0.1:17902"
	}
	if c.Server.MaxInflight == 0 {
		c.Server.MaxInflight = 512
	}
	if c.Server.MaxRequestBytes == 0 {
		c.Server.MaxRequestBytes = 32 << 20
	}
	if c.Server.DatabaseURLEnv == "" {
		c.Server.DatabaseURLEnv = "LLMGW_DATABASE_URL"
	}
	if c.CacheMaxBytes == 0 {
		c.CacheMaxBytes = 64 << 20
	}
	for _, p := range c.Providers {
		applyProviderDefaults(p)
	}
	for _, cl := range c.Clients {
		if cl.QueueTimeout.Duration == 0 {
			cl.QueueTimeout.Duration = 60 * time.Second
		}
	}
	for _, r := range c.Routes {
		if r.Kind == "" {
			r.Kind = RouteChat
		}
		for i := range r.Steps {
			applyStepDefaults(&r.Steps[i])
		}
	}
	for _, m := range c.MCPServers {
		applyMCPServerDefaults(m)
	}
}

func applyMCPServerDefaults(m *MCPServerConfig) {
	m.URL = strings.TrimSpace(m.URL)
	if m.Auth == "" {
		m.Auth = "bearer"
	}
	if m.Auth == "bearer" && m.AuthHeader == "" {
		m.AuthHeader = "Authorization"
	}
	if m.Timeout.Duration == 0 {
		m.Timeout.Duration = 30 * time.Second
	}
	if m.MaxConcurrency == 0 {
		m.MaxConcurrency = 4
	}
	if m.ListCacheTTL.Duration == 0 {
		m.ListCacheTTL.Duration = 60 * time.Second
	}
}

// ValidMCPServerName 은 MCP 업스트림 서버 이름이 ^[a-z][a-z0-9-]{0,30}$ 에 맞는지다(llmgw#207, '__' 구분자와 겹치지 않는다).
func ValidMCPServerName(name string) bool {
	if len(name) == 0 || len(name) > 31 {
		return false
	}
	if name[0] < 'a' || name[0] > 'z' {
		return false
	}
	for i := 1; i < len(name); i++ {
		b := name[i]
		if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-') {
			return false
		}
	}
	return true
}

// IsInternalMCPURL 은 MCP 업스트림 주소가 내부 주소(루프백·사설 IP·컨테이너 호스트)인지 검사한다(llmgw#207).
func IsInternalMCPURL(raw string) bool {
	rest := ""
	switch {
	case strings.HasPrefix(raw, "http://"):
		rest = raw[len("http://"):]
	case strings.HasPrefix(raw, "https://"):
		rest = raw[len("https://"):]
	default:
		return false
	}
	auth := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		auth = rest[:i]
	}
	if auth == "" || strings.Contains(auth, "@") {
		return false
	}
	host, port := "", ""
	if strings.HasPrefix(auth, "[") {
		end := strings.IndexByte(auth, ']')
		if end < 0 {
			return false
		}
		host = auth[1:end]
		tail := auth[end+1:]
		if tail != "" {
			if !strings.HasPrefix(tail, ":") {
				return false
			}
			port = tail[1:]
		}
	} else if h, p, ok := strings.Cut(auth, ":"); ok {
		host, port = h, p
	} else {
		host = auth
	}
	if host == "" {
		return false
	}
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || strconv.Itoa(n) != port {
			return false
		}
	}
	h := strings.ToLower(host)
	if h == "localhost" || h == "host.docker.internal" || h == "host.containers.internal" || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local") {
		return true
	}
	if ip, err := parseIPAddr(h); err == nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	if !strings.Contains(h, ".") && !strings.Contains(h, ":") && h[0] != '-' && h[len(h)-1] != '-' {
		allDigits := true
		for i := 0; i < len(h); i++ {
			b := h[i]
			if !((b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '-' || b == '_') {
				return false
			}
			if b < '0' || b > '9' {
				allDigits = false
			}
		}
		return !allDigits
	}
	return false
}

// applyProviderDefaults 는 provider 하나의 비운 값에 기본값을 채운다(설정 파일·콘솔 공급자 공통, llmgw#149).
func applyProviderDefaults(p *ProviderConfig) {
	p.BaseURL = strings.TrimRight(p.BaseURL, "/")
	if p.Reasoning == "" {
		p.Reasoning = "none"
	}
	if p.ReasoningMinTokens == 0 {
		p.ReasoningMinTokens = 4096
	}
	if p.Timeout.Duration == 0 {
		p.Timeout.Duration = 120 * time.Second
	}
	if p.QueueTimeout.Duration == 0 {
		p.QueueTimeout.Duration = 30 * time.Second
	}
	if p.BreakerCooldown.Duration == 0 {
		p.BreakerCooldown.Duration = 30 * time.Second
	}
	if p.MaxResponseBytes == 0 {
		p.MaxResponseBytes = 8 << 20
	}
	if p.StreamIdleTimeout.Duration == 0 {
		p.StreamIdleTimeout.Duration = 60 * time.Second
	}
	if p.DailyReset == "" {
		p.DailyReset = "UTC"
	}
}

// ExplicitMaxTokens는 설정에서 지정한 상한만 반환한다. Chat 기본값은 Responses로 보내지 않는다.
func (s StepConfig) ExplicitMaxTokens() int {
	if s.maxTokensDefaulted {
		return 0
	}
	return s.MaxTokens
}

// applyStepDefaults 는 step 의 비운 값을 채운다.
func applyStepDefaults(s *StepConfig) {
	if s.Reasoning == "" {
		s.Reasoning = "off"
	}
	if s.MaxTokens == 0 {
		s.MaxTokens = 1024
		s.maxTokensDefaulted = true
	}
	if s.MaxRetryWait.Duration == 0 {
		s.MaxRetryWait.Duration = 10 * time.Second
	}
}

// Validate 는 설정 전체를 검사해 문제를 모두 모아 돌려준다(없으면 nil).
func (c *Config) Validate() error {
	var errs []error
	if len(c.Providers) == 0 {
		errs = append(errs, errors.New("providers 가 비어 있음"))
	}
	for name, p := range c.Providers {
		// 묶음 멤버 이름 <묶음>/<멤버> — '/' 는 하나만, 묶음 이름이 provider 이름이면 "<묶음>/<모델>" 직접 지정과 헷갈린다(llmgw#39).
		if g, m, ok := strings.Cut(name, "/"); ok {
			if _, clash := c.Providers[g]; g == "" || m == "" || strings.Contains(m, "/") || clash {
				errs = append(errs, fmt.Errorf("provider %s: 묶음 이름은 <묶음>/<멤버>(묶음이 provider 이름과 겹치면 안 됨)", name))
			}
		}
		if p.BaseURL == "" {
			errs = append(errs, fmt.Errorf("provider %s: base_url 없음", name))
		}
		switch p.Reasoning {
		case "none", "chat_template", "effort":
		default:
			errs = append(errs, fmt.Errorf("provider %s: reasoning %q (none|chat_template|effort)", name, p.Reasoning))
		}
		for _, e := range p.ReasoningEfforts {
			if EffortRank(e) < 0 {
				errs = append(errs, fmt.Errorf("provider %s: reasoning_efforts 의 %q (minimal|low|medium|high|xhigh)", name, e))
			}
		}
		for _, m := range p.AllowedModels {
			if strings.TrimSpace(m) == "" {
				errs = append(errs, fmt.Errorf("provider %s: allowed_models 에 빈 패턴", name))
			}
		}
		if len(p.AllowedModels) > 0 && p.Passthrough {
			errs = append(errs, fmt.Errorf("provider %s: allowed_models 는 passthrough = true 와 함께 쓸 수 없음(원본 중계는 모델을 가릴 수 없다)", name))
		}
		if p.Model != "" && !p.AllowsModel(p.Model) {
			errs = append(errs, fmt.Errorf("provider %s: 기본 model %q 가 allowed_models 에 없음", name, p.Model))
		}
		for _, k := range p.DropParams {
			if k == "" || k == "model" || k == "messages" || k == "stream" {
				errs = append(errs, fmt.Errorf("provider %s: drop_params 에 %q 는 뺄 수 없음", name, k))
			}
		}
		if p.BatchMaxConcurrency < 0 || (p.MaxConcurrency > 0 && p.BatchMaxConcurrency > p.MaxConcurrency) {
			errs = append(errs, fmt.Errorf("provider %s: batch_max_concurrency %d (0 이상, max_concurrency %d 이하)", name, p.BatchMaxConcurrency, p.MaxConcurrency))
		}
		if p.BatchAdaptiveOnBusy < 0 || (p.BatchAdaptiveOnBusy > 0 && p.BatchMaxConcurrency == 0) {
			errs = append(errs, fmt.Errorf("provider %s: batch_adaptive_on_busy %d (0 이상, batch_max_concurrency 와 함께)", name, p.BatchAdaptiveOnBusy))
		}
		if p.DailyLimit < 0 {
			errs = append(errs, fmt.Errorf("provider %s: daily_limit %d (0 이상, 0 = 끔)", name, p.DailyLimit))
		}
		if _, err := time.LoadLocation(p.DailyReset); err != nil {
			errs = append(errs, fmt.Errorf("provider %s: daily_reset %q — IANA 시간대 이름(예 UTC·Asia/Seoul)", name, p.DailyReset))
		}
	}
	if _, err := ParseIPPrefixes(c.Server.TrustedProxies); err != nil {
		errs = append(errs, fmt.Errorf("server.trusted_proxies: %w", err))
	}
	if _, err := ParseIPPrefixes(c.Server.BlockedIPs); err != nil {
		errs = append(errs, fmt.Errorf("server.blocked_ips: %w", err))
	}
	for name, r := range c.Routes {
		if len(r.Steps) == 0 {
			errs = append(errs, fmt.Errorf("route %s: steps 가 비어 있음", name))
		}
		switch r.Kind {
		case RouteChat, RouteEmbeddings:
		default:
			errs = append(errs, fmt.Errorf("route %s: kind %q (chat|embeddings)", name, r.Kind))
		}
		if r.Kind == RouteEmbeddings && r.CacheTTL.Duration > 0 {
			errs = append(errs, fmt.Errorf("route %s: embeddings 라우트는 cache_ttl 을 지원하지 않음", name))
		}
		for i, s := range r.Steps {
			p, ok := c.Providers[s.Provider]
			if !ok {
				errs = append(errs, fmt.Errorf("route %s step %d: provider %q 없음", name, i, s.Provider))
				continue
			}
			if s.Model == "" && p.Model == "" {
				errs = append(errs, fmt.Errorf("route %s step %d: model 없음", name, i))
			}
			if s.Model != "" && !p.AllowsModel(s.Model) {
				errs = append(errs, fmt.Errorf("route %s step %d: model %q 가 provider %s 의 allowed_models 에 없음", name, i, s.Model, s.Provider))
			}
			if s.Spill != "" && s.Spill != "auto" {
				errs = append(errs, fmt.Errorf("route %s step %d: spill %q (auto 또는 비움)", name, i, s.Spill))
			}
			switch s.Reasoning {
			case "off", "on", "low", "medium", "high", "inherit":
			default:
				errs = append(errs, fmt.Errorf("route %s step %d: reasoning %q (off|on|low|medium|high|inherit)", name, i, s.Reasoning))
			}
		}
	}
	known := map[string]bool{}
	for _, k := range mask.Kinds() {
		known[k] = true
	}
	for _, k := range c.Mask.Kinds {
		if !known[k] {
			errs = append(errs, fmt.Errorf("mask.kinds: %q (%s)", k, strings.Join(mask.Kinds(), "|")))
		}
	}
	if _, err := mask.New(c.Mask); err != nil {
		errs = append(errs, err)
	}
	for name, cl := range c.Clients {
		if cl.APIKeyEnv == "" {
			errs = append(errs, fmt.Errorf("client %s: api_key_env 없음", name))
		}
		if !class.Valid(cl.Class) {
			errs = append(errs, fmt.Errorf("client %s: class %q (interactive|batch)", name, cl.Class))
		}
		for _, r := range cl.Routes {
			if _, ok := c.Routes[r]; !ok && r != "*" {
				errs = append(errs, fmt.Errorf("client %s: route %q 없음", name, r))
			}
		}
		// passthrough 목록은 provider 직접 지정에도 쓰이므로 provider 가 있기만 하면 된다.
		// /passthrough/ 중계는 따로 provider 의 passthrough = true 를 요구한다(아니면 404).
		for _, p := range cl.Passthrough {
			if p != "*" && !c.isProviderRef(p) {
				errs = append(errs, fmt.Errorf("client %s: passthrough provider %q 없음", name, p))
			}
		}
	}
	for name, m := range c.MCPServers {
		if !ValidMCPServerName(name) {
			errs = append(errs, fmt.Errorf("mcp_server %s: 이름은 영문 소문자로 시작하고 소문자·숫자·- 로 1~31자여야 함", name))
		}
		if m.URL == "" {
			errs = append(errs, fmt.Errorf("mcp_server %s: url 없음", name))
		} else if !IsInternalMCPURL(m.URL) {
			errs = append(errs, fmt.Errorf("mcp_server %s: url %q 은 내부 주소(127.0.0.1·사설 IP·컨테이너 호스트)만 허용함", name, m.URL))
		}
		switch m.Auth {
		case "bearer", "header", "none":
		default:
			errs = append(errs, fmt.Errorf("mcp_server %s: auth %q (bearer|header|none)", name, m.Auth))
		}
		if m.Auth == "header" && strings.TrimSpace(m.AuthHeader) == "" {
			errs = append(errs, fmt.Errorf("mcp_server %s: auth = \"header\" 일 때 auth_header 없음", name))
		}
		if m.MaxConcurrency < 0 {
			errs = append(errs, fmt.Errorf("mcp_server %s: max_concurrency %d (0 이상)", name, m.MaxConcurrency))
		}
		if m.Timeout.Duration < 0 {
			errs = append(errs, fmt.Errorf("mcp_server %s: timeout %s (0보다 커야 함)", name, m.Timeout.Duration))
		}
		if m.ListCacheTTL.Duration < 0 {
			errs = append(errs, fmt.Errorf("mcp_server %s: list_cache_ttl %s (0보다 커야 함)", name, m.ListCacheTTL.Duration))
		}
	}
	return errors.Join(errs...)
}
