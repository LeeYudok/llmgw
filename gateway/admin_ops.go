package gateway

import (
	"crypto/subtle"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"
)

// 콘솔 수동 조작(llmgw#1): provider 브레이커 닫기·열기, provider 비활성·재활성, 설정 다시 읽기.
// /admin/state 와 같은 공유 토큰(LLMGW_ADMIN_TOKEN)으로만 열린다. 비활성은 설정을 바꾸지 않는 런타임 플래그라서
// 재시작하면 풀린다. 다시 읽기는 serve 가 새 게이트웨이로 바꿔 끼울 때 이어 붙인다(CarryRuntime).

// 수동 조작 이름.
const (
	OpBreakerReset = "reset"   // 브레이커 닫기
	OpBreakerOpen  = "open"    // 브레이커 쿨다운 한 번 강제로 열기
	OpDisable      = "disable" // 비활성
	OpEnable       = "enable"  // 재활성
)

var errUnknownProvider = errors.New("없는 공급자")

// ProviderOp 는 provider 하나에 수동 조작을 적용한다.
func (g *Gateway) ProviderOp(name, op string) error {
	gt := g.gates[name]
	if gt == nil {
		return errUnknownProvider
	}
	switch op {
	case OpBreakerReset:
		gt.ResetBreaker()
	case OpBreakerOpen:
		if err := gt.OpenBreaker(); err != nil {
			return err
		}
	case OpDisable:
		gt.SetDisabled(true)
	case OpEnable:
		gt.SetDisabled(false)
	default:
		return errors.New("알 수 없는 조작: " + op)
	}
	log.Printf("llmgw: 수동 조작 %s %s", name, op)
	return nil
}

// DisabledProviders 는 운영자가 끈 provider 목록이다(정렬).
func (g *Gateway) DisabledProviders() []string {
	var out []string
	for name, gt := range g.gates {
		if gt.Disabled() {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// CarryRuntime 은 설정 다시 읽기로 갈아 끼우기 전 게이트웨이(old)의 런타임 상태를 이어받는다 — 기동 시각(콘솔이 재시작으로
// 오인해 알리지 않게, llmgw#36)과 비활성 목록, 오늘 호출 수(요청 로그 시드와 큰 쪽, llmgw#121). 새 설정에 없는 provider 는 버린다.
// 브레이커·대기열·통계는 새로 시작한다. 옛 요청 로그는 닫힌 뒤 늦게 끝난 요청(10분 넘는 스트림 등)의 행을 새 로그에 쓴다(llmgw#148).
func (g *Gateway) CarryRuntime(old *Gateway) {
	g.started = old.started
	if old.log != nil && g.log != nil {
		old.log.handOff(g.log)
	}
	for _, name := range old.DisabledProviders() {
		if gt := g.gates[name]; gt != nil {
			gt.SetDisabled(true)
		}
	}
	for name, gt := range g.gates {
		gt.CarryDaily(old.gates[name])
	}
}

// ReloadResult 는 설정 다시 읽기 결과다. Warnings 는 다시 읽어도 반영되지 않는 항목(주소 변경 등)이다.
type ReloadResult struct {
	Providers int      `json:"providers"`
	Routes    int      `json:"routes"`
	Clients   int      `json:"clients"`
	Warnings  []string `json:"warnings,omitempty"`
	// RouteOverrides — 콘솔이 바꾼 step 체인을 쓴 라우트(llmgw#82). 콘솔은 저장한 라우트가 여기 있는지로 반영을 확인한다.
	RouteOverrides []string `json:"route_overrides,omitempty"`
	// ConsoleProviders — 설정에 더한 콘솔 공급자(llmgw#149, 이름순). 콘솔은 더한 공급자가 여기 있는지로 반영을 확인한다.
	ConsoleProviders []string `json:"console_providers,omitempty"`
	// ConsoleOverrides·ConsoleHidden — 콘솔 덮어쓰기를 쓴 설정 파일 공급자와 삭제 표시로 뺀 공급자(llmgw#156, 이름순).
	// 콘솔은 저장한 덮어쓰기·삭제 표시가 여기 있는지(되살리기면 없는지)로 반영을 확인한다.
	ConsoleOverrides []string `json:"console_overrides,omitempty"`
	ConsoleHidden    []string `json:"console_hidden,omitempty"`
}

// SetReloader 는 POST /admin/reload 가 부를 함수를 단다. serve 만 단다(없으면 501).
func (g *Gateway) SetReloader(fn func() (*ReloadResult, error)) { g.reloader = fn }

// ConfigSummary 는 ReloadResult 의 개수 부분이다.
func (g *Gateway) ConfigSummary() *ReloadResult {
	return &ReloadResult{Providers: len(g.cfg.Providers), Routes: len(g.cfg.Routes), Clients: len(g.cfg.Clients), RouteOverrides: g.routeOverrides,
		ConsoleProviders: g.consoleNames, ConsoleOverrides: g.overridden, ConsoleHidden: g.hiddenNames}
}

// ServerAddr 는 이 게이트웨이 설정의 listen 주소다(다시 읽기에서 바뀌었는지 본다).
func (g *Gateway) ServerAddr() string { return g.cfg.Server.Addr }

// ActiveCount 는 진행 중 요청 수다(갈아 끼운 옛 게이트웨이를 닫아도 되는지 본다).
func (g *Gateway) ActiveCount() int {
	g.active.mu.Lock()
	defer g.active.mu.Unlock()
	return len(g.active.m)
}

func adminAuthorized(r *http.Request, token string) bool {
	got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	return subtle.ConstantTimeCompare([]byte(got), []byte(token)) == 1
}

// adminProviderOp 는 POST /admin/providers/{name}/{op} 다.
func (g *Gateway) adminProviderOp(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		name, op := r.PathValue("name"), r.PathValue("op")
		if err := g.ProviderOp(name, op); err != nil {
			code := http.StatusBadRequest
			if errors.Is(err, errUnknownProvider) {
				code = http.StatusNotFound
			}
			writeErr(w, code, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"provider": name, "op": op, "state": g.Stats()[name]})
	}
}

// adminReload 는 POST /admin/reload 다. 설정 파일을 다시 읽어 검증하고, 통과하면 새 게이트웨이로 갈아 끼운다.
// 실패하면 지금 설정을 그대로 둔다.
func (g *Gateway) adminReload(token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !adminAuthorized(r, token) {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		if g.reloader == nil {
			writeErr(w, http.StatusNotImplemented, "이 실행 모드는 설정 다시 읽기를 지원하지 않는다")
			return
		}
		res, err := g.reloader()
		if err != nil {
			writeErr(w, http.StatusUnprocessableEntity, "설정을 다시 읽지 못해 지금 설정을 유지한다: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, res)
	}
}

// configLoadedAt 은 /admin/state 에 싣는 설정 적용 시각이다.
func (g *Gateway) configLoadedAt() string { return g.configLoaded.In(kstLoc).Format(logTSLayout) }

// drainAndClose 는 옛 게이트웨이가 진행 중 요청을 다 끝내면(최대 wait) 닫는다.
func (g *Gateway) drainAndClose(wait time.Duration) {
	deadline := time.Now().Add(wait)
	for g.ActiveCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Second)
	}
	if err := g.Close(); err != nil {
		log.Printf("llmgw: 옛 게이트웨이 닫기: %v", err)
	}
}

// DrainAndClose 는 drainAndClose 를 백그라운드로 돌린다.
func (g *Gateway) DrainAndClose(wait time.Duration) { go g.drainAndClose(wait) }
