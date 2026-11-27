// Package store 는 llmgw 와 관리 콘솔이 함께 쓰는 DB 모델·접속이다(GORM). llm#126
//
// DSN 스킴으로 DB 를 고른다 — postgres://·postgresql:// 는 PostgreSQL, sqlite:// 또는 .db 로 끝나는 경로는 SQLite(순수 Go,
// cgo 없음). 쿼리는 GORM 빌더만 쓰므로 접속 문자열만 바꾸면 두 DB 에서 같게 돈다. 테스트는 sqlite 메모리 DB 로 돈다.
package store

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// ClientKey 는 콘솔이 발급한 동적 클라이언트 한 개다(옛 clients.json 의 항목 1:1). 인증은 sha256 으로만 하고, 원문은 마스터 키로 봉인해서만 둔다(llmgw#79).
type ClientKey struct {
	Name           string     `gorm:"primaryKey;size:64"`
	KeyHash        string     `gorm:"size:64;uniqueIndex;not null"`  // hex(sha256(키 전체))
	KeyPrefix      string     `gorm:"size:16;not null;default:''"`   // 키 앞 12자(표시용)
	KeySealed      string     `gorm:"type:text;not null;default:''"` // 키 원문을 마스터 키로 봉인한 값(llmgw#79). 비면 다시 볼 수 없다(재발급 전 키)
	Routes         StringList `gorm:"type:text;not null;default:'[]'"`
	Passthrough    StringList `gorm:"type:text;not null;default:'[]'"`
	RPM            int        `gorm:"not null;default:0"`
	MaxConcurrency int        `gorm:"not null;default:0"`
	MaxQueue       int        `gorm:"not null;default:0"`
	QueueTimeout   string     `gorm:"size:16;not null;default:''"` // "30s" 같은 duration 문자열. 비면 게이트웨이 기본 60s
	AllowExternal  bool       `gorm:"not null;default:false"`
	Class          string     `gorm:"size:16;not null;default:'interactive'"` // interactive | batch (llmgw#41)
	Disabled       bool       `gorm:"not null;default:false"`
	Note           string     `gorm:"type:text;not null;default:''"`
	Purposes       string     `gorm:"size:512;not null;default:''"`                   // 허용 용도 목록(쉼표 구분, 정규화 저장). 비면 형식이 맞는 용도는 모두 받고, 있으면 목록 밖 값은 게이트웨이가 unknown 으로 기록한다(llmgw#205)
	MCPServers     string     `gorm:"column:mcp_servers;size:512;not null;default:''"` // 허용 MCP 업스트림 서버 목록(쉼표 구분, 기본 거부 — 비면 MCP 도구 없음, llmgw#207)
	MCPTools       string     `gorm:"column:mcp_tools;size:512;not null;default:''"`   // MCP 도구 허용·차단(!) 패턴 목록(쉼표 구분 — 비면 허용 서버의 읽기 전용 도구만, llmgw#207)
	CreatedAt      time.Time  `gorm:"not null"`
	RotatedAt      *time.Time
	ExpiresAt      *time.Time // 이 시각부터 인증 거절(nil = 만료 없음, llmgw#50)
	UpdatedAt      time.Time  `gorm:"not null;index"` // 게이트웨이가 변경 감지에 쓴다(max(updated_at)·건수)
}

// RequestLog 는 요청 1건의 기록이다(옛 requests.jsonl 의 한 줄 1:1).
type RequestLog struct {
	ID               int64     `gorm:"primaryKey;autoIncrement"`
	TS               time.Time `gorm:"not null;index"`
	Client           string    `gorm:"size:64;not null;default:'';index"`
	Route            string    `gorm:"size:64;not null;default:'';index"`
	Kind             string    `gorm:"size:16;not null;default:''"` // embeddings 만 적는다(chat 은 비움)
	Provider         string    `gorm:"size:64;not null;default:''"`
	Model            string    `gorm:"size:128;not null;default:''"`
	OK               bool      `gorm:"not null;default:false"`
	Cached           bool      `gorm:"not null;default:false"`
	LatencyMS        int64     `gorm:"not null;default:0"`
	WaitMS           int64     `gorm:"not null;default:0"` // latency_ms 중 llmgw 안에서 기다린 시간(클라이언트 + provider 게이트, llmgw#41)
	Steps            int       `gorm:"not null;default:0"`
	PromptTokens     int64     `gorm:"not null;default:0"`
	CompletionTokens int64     `gorm:"not null;default:0"`
	ReasoningTokens  int64     `gorm:"not null;default:0"`
	Error            string    `gorm:"type:text;not null;default:''"`
	IP               string    `gorm:"size:64;not null;default:'';index"`  // 호출한 곳(프록시 뒤면 X-Real-IP). llmgw#20
	UserAgent        string    `gorm:"size:256;not null;default:''"`       // 호출 도구(User-Agent 앞 256자)
	Repeats          int64     `gorm:"not null;default:0"`                 // 이 행이 대신하는 같은 거절 추가 건수 — 행 하나 = 1 + repeats 건(llmgw#23)
	Reason           string    `gorm:"size:32;not null;default:'';index"`  // 실패 원인 코드(llmgw.Reason*, 성공이면 빈 값 — llmgw#25)
	Attempts         string    `gorm:"type:text;not null;default:''"`      // 공급자 시도 기록 JSON 배열(llmgw.Attempt, upstream 원문 제외). 캐시 응답·옛 행은 빈 값(llmgw#54)
	Input            string    `gorm:"type:text;not null;default:''"`      // 요청 입력 본문(상한 64KiB, llmgw#74). 목록 조회에선 빼고 상세(/api/requests/{id})에서만 읽는다
	Output           string    `gorm:"type:text;not null;default:''"`      // 응답 출력 본문(상한 64KiB, llmgw#74)
	Session          string    `gorm:"size:128;not null;default:'';index"` // 앱이 X-Session-Id 로 보낸 대화·케이스 식별자(llmgw#89)
	ToolCalls        string    `gorm:"size:512;not null;default:''"`       // 응답이 부른 도구 이름, 쉼표 구분 — 같은 도구 반복 호출은 반복 기록(llmgw#89)
	Commands         string    `gorm:"size:512;not null;default:''"`       // 셸 도구 호출이 실행하려는 명령 이름, 쉼표 구분 — 요청 안 중복 제거(llmgw#91)
	Policy           string    `gorm:"size:16;not null;default:''"`        // 적용한 도구 정책 — 빈 값(observe)·guide·block·blocked(금지 명령을 막음, llmgw#92)
	Cost             float64   `gorm:"not null;default:0"`                 // provider 가 알려 준 요청 비용(USD, OpenRouter usage.cost). 모르면 0(llmgw#101)
	CachedTokens     int64     `gorm:"not null;default:0"`                 // prompt_tokens 중 provider 프롬프트 캐시 적중 토큰. 모르면 0(llmgw#106)
	EstCost          float64   `gorm:"not null;default:0"`                 // cost 를 모를 때 provider_pricing 단가로 추정한 비용(USD, llmgw#112). cost 와 섞지 않는다
	Gateway          string    `gorm:"size:16;not null;default:''"`        // 요청을 받은 게이트웨이 — 빈 값은 Go(기본·옛 행 — Go 게이트웨이는 이 열을 쓰지 않았고 llmgw#179 에서 지웠다), Rust 는 -gateway-tag 값(예: rust, llmgw#178)

	// 호출 귀속·연결(llmgw#205·#206) — 게이트웨이가 요청 헤더·응답 헤더에서 채운다. 옛 행은 모두 빈 값
	Purpose   string `gorm:"size:32;not null;default:'';index"`                   // X-LLMGW-Purpose — 호출 기능(용도). 빈 값 = 미지정, unknown = 키 허용 목록 밖, invalid = 형식 오류
	Job       string `gorm:"size:64;not null;default:''"`                         // X-LLMGW-Job — 작업·실행 식별자
	RequestID string `gorm:"column:request_id;size:32;not null;default:'';index"` // 응답 X-LLMGW-Request-Id 와 같은 값(소문자 hex 32자 — 앞 12자는 Unix 밀리초)
	TraceID   string `gorm:"column:trace_id;size:32;not null;default:''"`         // W3C traceparent 의 trace-id(32 hex)
}

// AgentMissingLog 는 에이전트가 없는 도구를 만난 기록 한 건이다(에이전트 툴 관제, llmgw#91).
// 폐쇄망 에이전트 셸의 agent-missing(command not found 훅)이 콘솔 POST /api/agent-tools/missing 으로 보낸다. 반입 명세의 근거가 된다.
type AgentMissingLog struct {
	ID         int64     `gorm:"primaryKey;autoIncrement"`
	TS         time.Time `gorm:"not null;index"` // 에이전트 쪽 발생 시각(없으면 수신 시각)
	ReceivedAt time.Time `gorm:"not null"`
	Client     string    `gorm:"size:64;not null;default:'';index"` // 보낸 클라이언트 키 이름(가져오기는 빈 값)
	IP         string    `gorm:"size:64;not null;default:''"`
	Host       string    `gorm:"size:128;not null;default:''"`
	User       string    `gorm:"column:user_name;size:64;not null;default:''"`
	Harness    string    `gorm:"size:32;not null;default:''"`           // 하네스 사번(AGENTS.<번호>.md)
	Agent      string    `gorm:"size:32;not null;default:''"`           // claude·codex·agy·shell
	OS         string    `gorm:"column:os;size:16;not null;default:''"` // windows·linux·mac, 모르면 빈 값(llmgw#175). 중복 판정 키에는 넣지 않는다
	Type       string    `gorm:"size:16;not null;default:''"`           // binary·pypi·npm·system·other
	Name       string    `gorm:"size:128;not null;index"`               // 없던 도구·패키지 이름
	Version    string    `gorm:"size:64;not null;default:''"`
	Reason     string    `gorm:"type:text;not null;default:''"` // 예: command not found: rg -n x
	Cwd        string    `gorm:"size:512;not null;default:''"`
	Resolved   bool      `gorm:"not null;default:false;index"` // 반입·설치 끝나 처리한 기록
	ResolvedAt *time.Time
	ResolvedBy string `gorm:"size:128;not null;default:''"`
	DedupKey   string `gorm:"size:64;not null;uniqueIndex"` // sha256(ts|type|name|reason|user|cwd|host) — 재전송·가져오기 중복 방지
}

// AgentToolCatalog 는 에이전트 도구 하나의 판정이다(llmgw#91). 상태는 recommended(권장)·allowed(허용)·prefer_alt(대체 권장 —
// Alternative 로 유도)·forbidden(금지). Commands 는 이 도구에 대응하는 셸 명령 이름들(request_logs.commands 와 맞춘다).
// Installed 는 도구 패키지(AGENT_TOOLS, 기본 /sw/pkg/agent-tools)에 반입·설치됐는지다.
type AgentToolCatalog struct {
	Name        string     `gorm:"primaryKey;size:64"`
	Label       string     `gorm:"size:128;not null;default:''"`
	Commands    StringList `gorm:"type:text;not null"`
	Status      string     `gorm:"size:16;not null;default:'allowed'"`
	Alternative string     `gorm:"size:64;not null;default:''"`
	// DangerousArgs — 금지가 아닌 도구라도 이 인자 패턴과 함께 쓰면 block 정책이 막는다(llmgw#110, toolpolicy.Tool.DangerousArgs).
	DangerousArgs StringList `gorm:"type:text;not null;default:''"`
	OS            StringList `gorm:"column:os;type:text;not null;default:''"` // 쓰는 운영체제 windows·linux·mac(JSON 배열), 비면 모든 OS(llmgw#175). 게이트웨이는 읽지 않는다
	Installed     bool       `gorm:"not null;default:false"`
	Priority      string     `gorm:"size:4;not null;default:''"` // p1 지금 필요 · p2 곧 필요 · p3 있으면 좋음
	Category      string     `gorm:"size:64;not null;default:''"`
	Kind          string     `gorm:"size:16;not null;default:''"` // binary·pypi·npm·system
	Size          string     `gorm:"size:32;not null;default:''"`
	License       string     `gorm:"size:64;not null;default:''"`
	Why           string     `gorm:"type:text;not null;default:''"` // 쓰는(또는 대체하는) 이유
	How           string     `gorm:"type:text;not null;default:''"` // 반입 방법
	Check         string     `gorm:"size:256;not null;default:''"`  // 확인 명령
	Note          string     `gorm:"type:text;not null;default:''"`
	UpdatedBy     string     `gorm:"size:128;not null;default:''"`
	UpdatedAt     time.Time  `gorm:"not null"`
}

// AgentToolPolicy 는 클라이언트(키) 하나의 도구 정책 단계다(llmgw#92). 행이 없으면 observe(관측만).
// guide 는 도구를 선언한 요청에 카탈로그 지침을 넣고, block 은 거기에 더해 금지 명령이 든 도구 호출을 안내 문장으로 바꾼다.
// 게이트웨이가 몇 초마다 다시 읽는다.
type AgentToolPolicy struct {
	Client    string    `gorm:"primaryKey;size:64"`
	Mode      string    `gorm:"size:16;not null;default:'observe'"`
	UpdatedBy string    `gorm:"size:128;not null;default:''"`
	UpdatedAt time.Time `gorm:"not null"`
}

// IPBlock 은 게이트웨이가 거절하는 IP·대역 하나다(llmgw#21). 콘솔이 추가·삭제하고 게이트웨이가 2초마다 다시 읽는다.
type IPBlock struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	CIDR      string    `gorm:"column:cidr;size:64;not null;uniqueIndex"` // 정규화한 대역(단일 IP 는 /32·/128)
	Note      string    `gorm:"type:text;not null;default:''"`
	CreatedBy string    `gorm:"size:64;not null;default:''"`
	CreatedAt time.Time `gorm:"not null"`
}

// ProviderKey 는 provider 의 원래 API 키다(llmgw#37). DB 가 SSOT — 게이트웨이는 여기서 먼저 찾고 없으면 provider 의
// api_key_env 환경변수로 폴백한다. 값은 마스터 키(MasterKeyEnv)로 봉인한 Cipher 로만 두고, 원문은 다시 보여 주지 않는다.
type ProviderKey struct {
	Provider  string    `gorm:"primaryKey;size:64"`
	Cipher    string    `gorm:"type:text;not null"`          // SealProviderKey 결과(base64(nonce|암호문))
	Hint      string    `gorm:"size:32;not null;default:''"` // 표시용(KeyHint) — 앞 6자…끝 4자
	KeyID     string    `gorm:"size:16;not null;default:''"` // 봉인한 마스터 키의 지문(MasterKey.ID) — 다른 마스터 키로 봉인한 행을 가린다
	UpdatedBy string    `gorm:"size:64;not null;default:''"`
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null;index"` // 게이트웨이가 변경 감지에 쓴다(건수·최신 updated_at)
}

// MCPServerKey 는 MCP 업스트림 서버의 서비스 토큰이다(llmgw#207). provider 키와 같은 방식으로 마스터 키(MasterKeyEnv)로
// 봉인한 Cipher 만 두고 원문은 다시 보여 주지 않는다(힌트만). 게이트웨이가 5초마다 변경을 감지해 읽는다.
type MCPServerKey struct {
	Server    string    `gorm:"primaryKey;size:64"`
	Cipher    string    `gorm:"type:text;not null"`
	Hint      string    `gorm:"size:32;not null;default:''"`
	KeyID     string    `gorm:"size:16;not null;default:''"`
	UpdatedBy string    `gorm:"size:64;not null;default:''"`
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null;index"`
}

func (MCPServerKey) TableName() string { return "mcp_server_keys" }

// RouteOverride 는 콘솔에서 바꾼 라우트 step 체인이다(llmgw#82). 행이 있으면 게이트웨이가 기동·설정 다시 읽기 때 설정 파일의
// 그 라우트 steps 대신 쓴다. 공급자 정의·한도와 라우트의 다른 값(kind·cache_ttl·validate)은 계속 설정 파일이 기준이다.
type RouteOverride struct {
	Route     string    `gorm:"primaryKey;size:64"`
	Steps     string    `gorm:"type:text;not null"` // []config.StepConfig JSON(config.DecodeSteps)
	UpdatedBy string    `gorm:"size:64;not null;default:''"`
	UpdatedAt time.Time `gorm:"not null"`
}

// ConsoleProvider 는 콘솔에서 더한 단독 공급자다(llmgw#149). Definition 은 설정 파일 [providers."<name>"] 표의 본문(TOML — 뿌리 키가
// provider 키)이고, 게이트웨이는 기동·설정 다시 읽기 때 설정 파일 공급자 위에 얹는다(config.AddConsoleProvider — 설정 파일과 같은
// 엄격한 읽기·검증, 이름이 설정 파일 공급자·라우트와 겹치거나 깨진 행은 건너뜀). 키는 여기 두지 않는다 — provider_keys 에 같은 이름으로 봉인한다.
type ConsoleProvider struct {
	Name       string    `gorm:"primaryKey;size:64"`
	Definition string    `gorm:"type:text;not null"`
	CreatedBy  string    `gorm:"size:64;not null;default:''"`
	UpdatedBy  string    `gorm:"size:64;not null;default:''"`
	CreatedAt  time.Time `gorm:"not null"`
	UpdatedAt  time.Time `gorm:"not null"`
}

// ProviderOverride 는 콘솔이 설정 파일 공급자에 남긴 덮어쓰기·삭제 표시다(llmgw#156). 게이트웨이는 기동·설정 다시 읽기 때
// 설정 파일 위에 콘솔 공급자(console_providers)보다 먼저 얹는다(config.ApplyProviderOverrides). Definition 은 바꾼 필드만 담은
// [providers."<name>"] 표 본문 TOML(키 연결 api_key_env·key_optional 은 못 씀), Hidden 이면 그 공급자를 설정에서 뺀다.
// 행을 지우면 설정 파일 정의로 돌아간다. console_providers 와 따로 두는 이유: 그 표에서 설정 파일 공급자와 이름이 겹친 행은
// "쓰지 않는 행"(#149)이라, 같은 표에서 덮어쓰기로 읽으면 옛 행이 설정 파일 공급자를 바꿔 버린다.
type ProviderOverride struct {
	Name       string    `gorm:"primaryKey;size:64"`
	Definition string    `gorm:"type:text;not null;default:''"`
	Hidden     bool      `gorm:"not null;default:false"`
	UpdatedBy  string    `gorm:"size:64;not null;default:''"`
	CreatedAt  time.Time `gorm:"not null"`
	UpdatedAt  time.Time `gorm:"not null"`
}

// ProviderModelExtra 는 콘솔에서 공급자별로 직접 추가한 모델이다(llmgw#152). 공급자 GET /models 가 알려 주지 않는 모델
// (예: Upstage 임베딩)을 콘솔 모델 목록·플레이그라운드에 공급자 응답과 합쳐 보인다. 게이트웨이는 읽지 않는다 — 호출 라우팅과 무관.
// Kind 는 chat 또는 embedding. Model 은 공백·제어 문자 없는 1~200자.
type ProviderModelExtra struct {
	Provider  string    `gorm:"primaryKey;size:64"`
	Model     string    `gorm:"primaryKey;size:200"`
	Kind      string    `gorm:"size:16;not null;default:'chat'"`
	Note      string    `gorm:"size:200;not null;default:''"`
	CreatedBy string    `gorm:"size:64;not null;default:''"`
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null"`
}

// SeedMarker 는 한 번만 넣는 초기값을 이미 넣었다는 표시다(llmgw#152 — Upstage 임베딩 직접 추가 모델). 초기값 행을 관리자가
// 지워도 다음 기동에 다시 넣지 않게, 넣은 사실을 행과 따로 남긴다.
type SeedMarker struct {
	Name      string    `gorm:"primaryKey;size:64"`
	CreatedAt time.Time `gorm:"not null"`
}

// Prompt 는 콘솔에서 함께 쓰는 프롬프트 한 개다(llmgw#223). 목록·검색·복사는 로그인 사용자, 생성·수정·삭제는 관리자만 한다.
// 게이트웨이는 읽지 않는다 — 호출 라우팅과 무관하고 콘솔 화면(/prompts)만 쓴다.
type Prompt struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Title     string    `gorm:"size:200;not null;uniqueIndex"`
	Body      string    `gorm:"type:text;not null"`
	CreatedBy string    `gorm:"size:128;not null;default:''"`
	UpdatedBy string    `gorm:"size:128;not null;default:''"`
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null;index"`
}

// PlaygroundState 는 콘솔 플레이그라운드의 로그인 주체(principal — admin 또는 패스키 이메일)별 작업 상태다(llmgw#48).
// 게이트웨이는 읽지 않는다. 클라이언트 키는 지금 평문이다 — 테스트 키만 쓰기로 하고 봉인은 llmgw#49 로 미뤘다.
type PlaygroundState struct {
	Actor      string    `gorm:"primaryKey;size:128"`
	ClientKey  string    `gorm:"type:text;not null;default:''"`
	Model      string    `gorm:"size:256;not null;default:''"`
	System     string    `gorm:"type:text;not null;default:''"`
	Draft      string    `gorm:"type:text;not null;default:''"` // 아직 보내지 않은 user 입력
	Stream     bool      `gorm:"not null;default:false"`
	NoExternal bool      `gorm:"not null;default:false"`
	ChatID     int64     `gorm:"not null;default:0"` // 이어 쓰는 대화(PlaygroundChat.ID, 0 = 새 대화)
	UpdatedAt  time.Time `gorm:"not null"`
}

// PlaygroundChat 은 플레이그라운드 대화 하나다(멀티턴 히스토리, llmgw#48). 요청 로그와 달리 본문을 남긴다 — 사용자가 플레이그라운드에서
// 직접 보낸 것만. Messages 는 JSON 배열 [{role: user|assistant, content, error?, meta?}] 이다.
type PlaygroundChat struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Actor     string    `gorm:"size:128;not null;index"`
	Title     string    `gorm:"size:256;not null;default:''"` // 첫 user 메시지 앞부분
	Model     string    `gorm:"size:256;not null;default:''"`
	System    string    `gorm:"type:text;not null;default:''"`
	Messages  string    `gorm:"type:text;not null"`
	Turns     int       `gorm:"not null;default:0"` // user 메시지 수
	CreatedAt time.Time `gorm:"not null"`
	UpdatedAt time.Time `gorm:"not null;index"`
}

// WorkDoc 은 작업 문서 판본 하나다(llmgw#44) — 종류(plan·review·blueprint) × 이슈(repo#number) 마다 판본이 쌓이고, 최신은
// 가장 큰 version 이다. 고치면 새 행을 넣고 옛 판본은 지우지 않는다(이력).
type WorkDoc struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Kind      string    `gorm:"size:16;not null;uniqueIndex:idx_work_doc_version,priority:1"`
	Repo      string    `gorm:"size:64;not null;uniqueIndex:idx_work_doc_version,priority:2"`
	Number    int       `gorm:"not null;uniqueIndex:idx_work_doc_version,priority:3"`
	Version   int       `gorm:"not null;uniqueIndex:idx_work_doc_version,priority:4"`
	Title     string    `gorm:"size:200;not null;default:''"`
	Body      string    `gorm:"type:text;not null"`
	Author    string    `gorm:"size:64;not null;default:''"`
	CreatedAt time.Time `gorm:"not null;index"`
}

// AuditLog 는 관리 콘솔의 행위 기록이다(llmgw#5). append-only — 수정·삭제 API 가 없고, 각 행이 바로 앞 행의 hash 를
// prev_hash 로 물고 hash = sha256(prev_hash | 내용) 이라 중간 행을 고치거나 빼면 그 뒤 체인이 전부 깨진다(Verify 로 검출).
// Detail 에는 시크릿·키 원문·키 해시를 넣지 않는다.
type AuditLog struct {
	ID       int64     `gorm:"primaryKey;autoIncrement"`
	TS       time.Time `gorm:"not null;index"`
	Actor    string    `gorm:"size:64;not null;default:''"` // 행위자(관리자 계정 — 지금은 admin 하나)
	IP       string    `gorm:"size:64;not null;default:'';index"`
	Action   string    `gorm:"size:48;not null;index"`        // login.ok · login.fail · login.locked · logout · password.change · key.create · key.rotate · key.patch · key.delete · ipblock.create · ipblock.delete · provider_key.set · provider_key.import · provider_key.delete · doc.put
	Target   string    `gorm:"size:128;not null;default:''"`  // 대상(클라이언트 이름 등)
	Result   string    `gorm:"size:16;not null;default:'ok'"` // ok · fail
	Detail   string    `gorm:"type:text;not null;default:''"` // JSON(변경 필드·실패 사유)
	PrevHash string    `gorm:"size:64;not null;default:''"`
	Hash     string    `gorm:"size:64;not null;uniqueIndex"`
}

// StringList 는 문자열 배열을 JSON 텍스트 컬럼으로 넣고 꺼낸다(PG·SQLite 공통).
type StringList []string

func (l StringList) Value() (driver.Value, error) {
	if l == nil {
		l = StringList{}
	}
	b, err := json.Marshal([]string(l))
	return string(b), err
}

func (l *StringList) Scan(v any) error {
	var b []byte
	switch x := v.(type) {
	case nil:
		*l = StringList{}
		return nil
	case string:
		b = []byte(x)
	case []byte:
		b = x
	default:
		return fmt.Errorf("StringList: %T 는 읽을 수 없음", v)
	}
	if len(b) == 0 {
		*l = StringList{}
		return nil
	}
	var out []string
	if err := json.Unmarshal(b, &out); err != nil {
		return err
	}
	if out == nil {
		out = []string{}
	}
	*l = out
	return nil
}

// Open 은 DSN 으로 DB 를 연다. 접속만 하고 스키마는 손대지 않는다 — Migrate 를 따로 부른다.
func Open(dsn string) (*gorm.DB, error) {
	dsn = strings.TrimSpace(dsn)
	if dsn == "" {
		return nil, errors.New("DSN 이 비어 있음")
	}
	cfg := &gorm.Config{Logger: logger.Default.LogMode(logger.Error), TranslateError: true}
	var dial gorm.Dialector
	switch {
	case strings.HasPrefix(dsn, "postgres://"), strings.HasPrefix(dsn, "postgresql://"):
		dial = postgres.Open(dsn)
	case strings.HasPrefix(dsn, "sqlite://"):
		dial = sqlite.Open(sqliteDSN(strings.TrimPrefix(dsn, "sqlite://")))
	case strings.HasSuffix(dsn, ".db"), strings.HasPrefix(dsn, "file:"), dsn == ":memory:":
		dial = sqlite.Open(sqliteDSN(dsn))
	default:
		return nil, fmt.Errorf("DSN 스킴을 모름(postgres://·sqlite://): %q", redact(dsn))
	}
	db, err := gorm.Open(dial, cfg)
	if err != nil {
		return nil, fmt.Errorf("DB 접속 실패(%s): %w", kind(dsn), err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}
	if kind(dsn) == "sqlite" {
		sqlDB.SetMaxOpenConns(1) // 메모리 DB 는 접속마다 다른 DB 가 되고, 파일 DB 는 쓰기가 한 번에 하나다
	} else {
		sqlDB.SetMaxOpenConns(8)
		sqlDB.SetMaxIdleConns(4)
		sqlDB.SetConnMaxIdleTime(5 * time.Minute)
	}
	if err := sqlDB.Ping(); err != nil {
		return nil, fmt.Errorf("DB 접속 실패(%s): %w", kind(dsn), err)
	}
	return db, nil
}

// sqliteDSN 은 WAL·busy_timeout 을 켠다(콘솔 조회와 게이트웨이 쓰기가 서로 막히지 않게).
func sqliteDSN(path string) string {
	if strings.Contains(path, "_pragma") {
		return path
	}
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)"
}

// Migrate 는 테이블·인덱스를 만들거나 맞춘다(여러 번 불러도 안전). 게이트웨이·콘솔 둘 다 기동 때 부른다.
// Integration 은 외부 연동 시스템(오피넷 등) 하나의 인증키·일 한도다(llmgw#93). 연동 정의(이름·주소·키 파라미터)는 콘솔 코드에 있고,
// 이 행은 운영 값만 든다. 키는 마스터 키로 봉인한다(SealIntegrationKey) — 화면엔 힌트만.
type Integration struct {
	Name       string    `gorm:"primaryKey;size:32"`
	Cipher     string    `gorm:"type:text;not null;default:''"` // 빈 값이면 키 없음
	Hint       string    `gorm:"size:32;not null;default:''"`
	KeyID      string    `gorm:"size:16;not null;default:''"`
	DailyLimit int       `gorm:"not null;default:0"` // 0 = 지정 안 함. 넘으면 콘솔이 중계를 거절한다(원 시스템 한도 보호)
	UpdatedBy  string    `gorm:"size:128;not null;default:''"`
	CreatedAt  time.Time `gorm:"not null"`
	UpdatedAt  time.Time `gorm:"not null"`
}

// IntegrationCall 은 연동 중계 호출 1건이다(llmgw#93). Upstream 이 false 면 콘솔이 원 시스템을 부르지 않고 거절한 호출(키 없음·한도 초과)이다.
type IntegrationCall struct {
	ID          uint      `gorm:"primaryKey"`
	TS          time.Time `gorm:"not null;index:idx_integration_calls_name_ts,priority:2"`
	Integration string    `gorm:"size:32;not null;index:idx_integration_calls_name_ts,priority:1"`
	Client      string    `gorm:"size:64;not null;default:''"` // 클라이언트 키 이름. 콘솔 연결 확인은 "console"
	API         string    `gorm:"size:64;not null;default:''"` // 원 시스템 경로(예 avgAllPrice.do)
	Status      int       `gorm:"not null;default:0"`          // 원 시스템 HTTP 상태(부르지 못했으면 0)
	OK          bool      `gorm:"not null;default:false"`
	Upstream    bool      `gorm:"not null;default:false"` // GORM 은 false 를 빼고 넣으므로 기본값도 false 여야 한다
	LatencyMs   int       `gorm:"not null;default:0"`
	Bytes       int       `gorm:"not null;default:0"`
	Error       string    `gorm:"size:256;not null;default:''"` // 키 값은 넣지 않는다
}

// ProviderPricing 은 공급자·모델별 토큰 단가(USD / 100만 토큰)다(llmgw#112). 공급자가 비용을 알려 주지 않은 요청
// (자체 호스팅 등)의 request_logs.est_cost 를 이 값으로 추정한다. Model 이 빈 행은 그 공급자의 기본 단가다.
// 공급자가 알려 준 비용(request_logs.cost)은 바꾸지 않는다. 콘솔 CLI `llmgw-admin provider-pricing` 로 넣는다.
type ProviderPricing struct {
	Provider        string    `gorm:"primaryKey;size:64"`
	Model           string    `gorm:"primaryKey;size:256;default:''"`
	PerMInput       float64   `gorm:"not null;default:0"` // 입력(캐시 적중 제외) 100만 토큰당 USD
	PerMCachedInput float64   `gorm:"not null;default:0"` // 캐시 적중 입력 100만 토큰당 USD(0 = 입력 단가와 같음)
	PerMOutput      float64   `gorm:"not null;default:0"` // 출력 100만 토큰당 USD
	UpdatedBy       string    `gorm:"size:128;not null;default:''"`
	UpdatedAt       time.Time `gorm:"not null"`
}

// TableName 은 provider_pricing 이다(GORM 기본 복수형 provider_pricings 대신).
func (ProviderPricing) TableName() string { return "provider_pricing" }

// ConsoleUser 는 콘솔 로그인 계정 하나다(llmgw#130). 이메일·비밀번호로 로그인하고 감사 로그 행위자는 이메일이다.
// PasswordHash 는 관리자 비밀번호와 같은 pbkdf2-sha256(600,000회, 32바이트 솔트)을 "pbkdf2-sha256$반복$솔트$해시" 로 적은 값이다 —
// 응답·로그·감사에 내지 않는다. SessionVersion 은 세션 쿠키에 실려, 비밀번호 재설정·변경·비활성 때 올리면 그 사용자의 기존 세션이 바로 끊긴다.
// Role 은 "admin"(사용자 관리 가능) 또는 "user"(llmgw#131). 컬럼 기본값이 user 라 이 필드가 생기기 전 행은 user 가 된다.
type ConsoleUser struct {
	ID             int64      `gorm:"primaryKey;autoIncrement"`
	Email          string     `gorm:"size:64;not null;uniqueIndex"` // 소문자로 정규화해 넣고 비교한다. 64자 = audit_logs.actor 폭
	Name           string     `gorm:"size:64;not null;default:''"`
	Role           string     `gorm:"size:16;not null;default:'user'"`
	PasswordHash   string     `gorm:"size:256;not null"`
	Disabled       bool       `gorm:"not null;default:false"`
	SessionVersion int        `gorm:"not null;default:1"`
	CreatedAt      time.Time  `gorm:"not null"`
	UpdatedAt      time.Time  `gorm:"not null"`
	LastLoginAt    *time.Time // 마지막 로그인 성공 시각(nil = 아직 없음)
	CreatedBy      string     `gorm:"size:128;not null;default:''"`
}

func Migrate(db *gorm.DB) error {
	if err := db.AutoMigrate(&ClientKey{}, &RequestLog{}, &AuditLog{}, &IPBlock{}, &ProviderKey{}, &MCPServerKey{}, &WorkDoc{}, &PlaygroundState{}, &PlaygroundChat{}, &RouteOverride{}, &AgentMissingLog{}, &AgentToolCatalog{}, &AgentToolPolicy{}, &Integration{}, &IntegrationCall{}, &ProviderPricing{}, &ConsoleUser{}, &ConsoleProvider{}, &ProviderOverride{}, &ProviderModelExtra{}, &SeedMarker{}, &Prompt{}, &SkillRelease{}); err != nil {
		return fmt.Errorf("DB 스키마 적용 실패: %w", err)
	}
	return nil
}

// Kind 는 DSN 이 가리키는 DB 종류다("postgres"·"sqlite"). 로그·화면 표시용.
func Kind(dsn string) string { return kind(dsn) }

func kind(dsn string) string {
	if strings.HasPrefix(dsn, "postgres") {
		return "postgres"
	}
	return "sqlite"
}

// Redact 는 DSN 의 비밀번호를 가린다(로그·화면용).
func Redact(dsn string) string { return redact(dsn) }

func redact(dsn string) string {
	i := strings.Index(dsn, "://")
	if i < 0 {
		return dsn
	}
	rest := dsn[i+3:]
	at := strings.LastIndex(rest, "@")
	if at < 0 {
		return dsn
	}
	cred := rest[:at]
	if c := strings.Index(cred, ":"); c >= 0 {
		cred = cred[:c] + ":***"
	}
	return dsn[:i+3] + cred + rest[at:]
}

// ParseCIDR 는 "1.2.3.4" 또는 "1.2.3.0/24" 를 대역으로 읽어 정규화한다(단일 IP 는 /32·/128, 호스트 비트는 지운다).
// ip_blocks.cidr 은 이 결과의 String() 이다(게이트웨이·콘솔 공통, llmgw#21).
func ParseCIDR(s string) (netip.Prefix, error) {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return netip.Prefix{}, fmt.Errorf("IP 대역 %q: %w", s, err)
		}
		if p.Addr().Is4In6() {
			p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
		}
		return p.Masked(), nil
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, fmt.Errorf("IP %q: %w", s, err)
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}
