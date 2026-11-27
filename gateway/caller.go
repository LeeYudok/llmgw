package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
)

// 호출처(IP·User-Agent) 판별과 IP 차단(llmgw#20·#21).

// Caller 는 HTTP 요청을 보낸 곳이다. 요청 로그에 남긴다.
type Caller struct {
	IP        string
	UserAgent string
	Session   string // 앱이 SessionHeader 로 보낸 대화·케이스 식별자(llmgw#89)
}

type callerKey struct{}
type requestIDKey struct{}

const requestIDHeader = "X-LLMGW-Request-Id"

func withRequestID(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var random [10]byte
		rand.Read(random[:])
		ms := uint64(time.Now().UnixMilli()) & 0xffff_ffff_ffff
		id := fmt.Sprintf("%012x%s", ms, hex.EncodeToString(random[:]))
		w.Header().Set(requestIDHeader, id)
		next(w, r.WithContext(context.WithValue(r.Context(), requestIDKey{}, id)))
	}
}

func requestID(ctx context.Context) string {
	id, _ := ctx.Value(requestIDKey{}).(string)
	return id
}

func withCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// callerFrom 은 ctx 의 호출처다(HTTP 밖 — CLI call 등 — 이면 빈 값).
func callerFrom(ctx context.Context) Caller {
	c, _ := ctx.Value(callerKey{}).(Caller)
	return c
}

// userAgentMax 는 요청 로그에 남기는 User-Agent 최대 길이다(store.RequestLog.UserAgent 컬럼 크기).
const userAgentMax = 256

// defaultTrustedProxies 는 server.trusted_proxies 를 비웠을 때 X-Real-IP 를 믿는 직전 홉이다 — loopback 과 사설 대역.
// 게이트웨이는 127.0.0.1 에 바인드하고 호스트 nginx(X-Real-IP 를 $remote_addr 로 덮어씀)·같은 호스트 컨테이너만 직접 닿는다는 전제다.
var defaultTrustedProxies = []string{"127.0.0.0/8", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"}

func inPrefixes(a netip.Addr, list []netip.Prefix) bool {
	for _, p := range list {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// remoteAddr 는 요청을 보낸 곳의 IP 다. 직전 홉이 신뢰 프록시면 X-Real-IP 를 쓴다(X-Forwarded-For 는 맨 앞을 호출자가
// 꾸밀 수 있어 보지 않는다). 읽을 수 없으면 zero Addr.
func remoteAddr(r *http.Request, trusted []netip.Prefix) netip.Addr {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}
	}
	a = a.Unmap()
	if inPrefixes(a, trusted) {
		if v, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil {
			return v.Unmap()
		}
	}
	return a
}

// ipBlocklist 는 차단 대역이다 — 설정 파일 server.blocked_ips(고정)와 DB ip_blocks(콘솔이 관리, DB 모드만).
// DB 목록은 요청이 올 때 최대 every 에 한 번 변경 여부(건수·최대 id)를 보고 바뀌었으면 다시 읽는다. 읽기 실패면 이전 목록을 유지한다
// (DB 가 잠깐 끊겼다고 차단이 풀리거나 모두가 막히지 않게).
type ipBlocklist struct {
	static []netip.Prefix
	db     *gorm.DB
	every  time.Duration

	lastCheck atomic.Int64
	mu        sync.RWMutex
	dynamic   []netip.Prefix

	reloadMu sync.Mutex
	stamp    [2]int64 // 건수·최대 id(reloadMu 로 보호)
	loaded   bool
	lastErr  string
}

func newIPBlocklist(static []netip.Prefix, db *gorm.DB) *ipBlocklist {
	b := &ipBlocklist{static: static, db: db, every: 2 * time.Second}
	b.reload()
	return b
}

// match 는 a 를 막는 대역을 돌려준다(없으면 false).
func (b *ipBlocklist) match(a netip.Addr) (netip.Prefix, bool) {
	if !a.IsValid() {
		return netip.Prefix{}, false
	}
	for _, p := range b.static {
		if p.Contains(a) {
			return p, true
		}
	}
	if b.db == nil {
		return netip.Prefix{}, false
	}
	now := time.Now().UnixNano()
	if last := b.lastCheck.Load(); now-last >= int64(b.every) && b.lastCheck.CompareAndSwap(last, now) {
		b.reload()
	}
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, p := range b.dynamic {
		if p.Contains(a) {
			return p, true
		}
	}
	return netip.Prefix{}, false
}

func (b *ipBlocklist) reload() {
	if b.db == nil {
		return
	}
	b.reloadMu.Lock()
	defer b.reloadMu.Unlock()
	var st struct {
		N     int64
		MaxID int64
	}
	if err := b.db.Model(&store.IPBlock{}).Select("count(*) as n, coalesce(max(id), 0) as max_id").Scan(&st).Error; err != nil {
		b.logOnce(fmt.Sprintf("llmgw: ip_blocks 확인 실패 — 이전 목록 유지: %v", err))
		return
	}
	if b.loaded && b.stamp == [2]int64{st.N, st.MaxID} {
		return
	}
	var rows []store.IPBlock
	if err := b.db.Order("id").Find(&rows).Error; err != nil {
		b.logOnce(fmt.Sprintf("llmgw: ip_blocks 읽기 실패 — 이전 목록 유지: %v", err))
		return
	}
	list := make([]netip.Prefix, 0, len(rows))
	for _, r := range rows {
		p, err := store.ParseCIDR(r.CIDR)
		if err != nil {
			log.Printf("llmgw: ip_blocks %q 건너뜀: %v", r.CIDR, err)
			continue
		}
		list = append(list, p)
	}
	b.mu.Lock()
	b.dynamic = list
	b.mu.Unlock()
	b.stamp, b.loaded, b.lastErr = [2]int64{st.N, st.MaxID}, true, ""
	log.Printf("llmgw: ip_blocks 반영 — %d개", len(list))
}

func (b *ipBlocklist) logOnce(msg string) {
	if msg != b.lastErr {
		log.Print(msg)
		b.lastErr = msg
	}
}

// denyLogEvery 는 같은 IP·사유의 거절(차단·인증 실패)을 요청 로그에 한 줄로 묶는 창이다 — 두드리는 곳이 로그를 채우지 않게.
// 창의 첫 거절은 바로 한 줄 남기고, 창 안의 나머지는 세었다가 창이 끝나면 repeats 를 단 묶음 행 하나로 남긴다(llmgw#23).
const denyLogEvery = 10 * time.Second

// denyWindow 는 IP·사유 하나의 묶음 창이다.
type denyWindow struct {
	start                time.Time
	n                    int // 창을 연 뒤 행으로 남기지 않은 거절 수
	ip, code, reason, ua string
}

// denyThrottle 은 (IP, 사유) 별 묶음 창이다.
type denyThrottle struct {
	mu sync.Mutex
	m  map[string]*denyWindow
}

// hit 은 거절 하나를 센다. 창이 없거나 지났으면 새 창을 열고 logNow = true(바로 한 줄)이며, 지난 창에 쌓인 몫이 있으면 carry 로 돌려준다.
// 창 안이면 세기만 한다.
func (t *denyThrottle) hit(ip, code, reason, ua string, now time.Time) (logNow bool, carry *denyWindow) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[string]*denyWindow{}
	}
	k := ip + "\x00" + reason
	if w := t.m[k]; w != nil && now.Sub(w.start) < denyLogEvery {
		w.n++
		w.ua = ua
		return false, nil
	} else if w != nil && w.n > 0 {
		c := *w
		carry = &c
	}
	t.m[k] = &denyWindow{start: now, ip: ip, code: code, reason: reason, ua: ua}
	return true, carry
}

// due 는 창이 끝난(all 이면 전부) 묶음을 지우고, 그중 행으로 남길 몫이 있는 것을 돌려준다.
func (t *denyThrottle) due(now time.Time, all bool) []denyWindow {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []denyWindow
	for k, w := range t.m {
		if !all && now.Sub(w.start) < denyLogEvery {
			continue
		}
		if w.n > 0 {
			out = append(out, *w)
		}
		delete(t.m, k)
	}
	return out
}

// guard 는 호출처를 ctx 에 싣고, 차단 대역이면 인증·본문 읽기 전에 403 으로 끝낸다.
func (g *Gateway) guard(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a := remoteAddr(r, g.trustedProxies)
		ua := r.Header.Get("User-Agent")
		if len(ua) > userAgentMax {
			ua = ua[:userAgentMax]
		}
		c := Caller{UserAgent: strings.ToValidUTF8(ua, ""), Session: sessionOf(r.Header)}
		if a.IsValid() {
			c.IP = a.String()
		}
		ctx := withCaller(r.Context(), c)
		if p, blocked := g.blocks.match(a); blocked {
			g.recordDenied(ctx, ReasonIPBlocked, "IP 차단 "+p.String())
			writeErr(w, http.StatusForbidden, "차단된 IP")
			return
		}
		h(w, r.WithContext(ctx))
	}
}

// recordDenied 는 게이트웨이가 거절한 요청(IP 차단·인증 실패)을 kind = denied 로 요청 로그에 남긴다.
// 같은 IP·사유는 denyLogEvery 창마다 첫 건 한 줄 + 나머지를 묶은 한 줄(repeats)이다.
func (g *Gateway) recordDenied(ctx context.Context, code, reason string) {
	if g.log == nil {
		return
	}
	c := callerFrom(ctx)
	now := time.Now()
	logNow, carry := g.denied.hit(c.IP, code, reason, c.UserAgent, now)
	if carry != nil {
		g.writeDenied(*carry, now)
	}
	if logNow {
		g.log.write(logLine{TS: now.In(kstLoc).Format(logTSLayout), Kind: KindDenied, Reason: code, Error: reason, IP: c.IP, UserAgent: c.UserAgent, RequestID: requestID(ctx)})
	}
}

// writeDenied 는 묶음 창에 쌓인 거절 n 건을 한 줄로 남긴다(행 하나 = 1 + repeats 건).
func (g *Gateway) writeDenied(w denyWindow, now time.Time) {
	g.log.write(logLine{
		TS: now.In(kstLoc).Format(logTSLayout), Kind: KindDenied, Reason: w.code, Error: w.reason, IP: w.ip, UserAgent: w.ua, Repeats: w.n - 1,
	})
}

// flushDenied 는 창이 끝난 묶음을 주기적으로 남긴다. stop 이 닫히면 남은 묶음을 모두 남기고 끝낸다.
func (g *Gateway) flushDenied(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-stop:
			for _, w := range g.denied.due(time.Now(), true) {
				g.writeDenied(w, time.Now())
			}
			return
		case now := <-tick.C:
			for _, w := range g.denied.due(now, false) {
				g.writeDenied(w, now)
			}
		}
	}
}

// KindDenied 는 게이트웨이가 라우트에 닿기 전에 거절한 요청의 요청 로그 kind 다(IP 차단·인증 실패).
const KindDenied = "denied"
