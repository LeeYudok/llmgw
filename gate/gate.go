// Package gate 는 provider 하나의 입구다 — 대기열·동시 처리 슬롯·분당 한도·서킷 브레이커·최근 지연 창·하루 호출 수.
package gate

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
)

// ErrBatchWait 는 배치 요청이 provider 의 배치 몫을 대기 시간 안에 얻지 못한 경우다.
var ErrBatchWait = errors.New("배치 몫 대기 시간 초과")

// 게이트가 요청을 받지 않은 이유. 게이트웨이는 이 경우 재시도 없이 다음 step 으로 넘긴다.
var (
	ErrQueueFull    = errors.New("대기열 가득 참")
	ErrQueueTimeout = errors.New("대기열 대기 시간 초과")
	ErrBreakerOpen  = errors.New("서킷 브레이커 열림")
	// ErrWaitTooLong 은 예상 대기 시간이 step 의 max_wait 를 넘어 기다리지 않고 넘긴 경우다.
	ErrWaitTooLong = errors.New("예상 대기 초과")
	// ErrProviderDisabled 는 운영자가 콘솔에서 provider 를 잠시 끈 경우다(llmgw#1). 설정을 바꾸지 않는 런타임 플래그다.
	ErrProviderDisabled = errors.New("공급자 비활성화됨")
)

// Gate 는 프로바이더 하나의 입구다. 들어오는 순서대로 ①대기열 자리 ②동시 처리 슬롯 ③분당 한도 토큰을
// 얻어야 호출할 수 있다. 셋 다 대기열 제한 시간 안에 얻지 못하면 포기한다.
type Gate struct {
	maxQueue     int
	queueTimeout time.Duration

	slots      chan struct{} // 동시 처리 세마포어(nil = 무제한)
	batchSlots chan struct{} // 배치 클래스 몫(nil = 제한 없음, llmgw#41). 배치 요청은 이것을 먼저 얻고 slots 로 간다

	mu       sync.Mutex
	interval time.Duration // 요청 간 최소 간격 = 1분 / rpm (0 = 무제한)
	next     time.Time     // 다음 요청이 나갈 수 있는 시각

	breakerFailures int
	breakerCooldown time.Duration
	consecFail      int
	tripped         bool      // 브레이커가 열린 적이 있고 아직 성공으로 닫히지 않았다
	openUntil       time.Time // 이 시각까지는 모두 막는다
	probeUntil      time.Time // half-open 시험 요청이 진행 중인 동안 다른 요청을 막는다
	probeGen        uint64    // 시험 요청 세대. 시험 자리를 줄 때마다 1 씩 늘린다

	disabled atomic.Bool // 운영자가 끈 provider(llmgw#1) — 브레이커보다 먼저 막는다

	waiting        atomic.Int64
	blocked        atomic.Int64 // 동시 처리 슬롯을 기다리는 요청 수(waiting 의 일부)
	blockedBatch   atomic.Int64 // 배치 몫을 기다리는 배치 요청 수(waiting 의 일부)
	inFlight       atomic.Int64
	inFlightBatch  atomic.Int64  // inFlight 중 배치 클래스 요청 수
	adaptiveOnBusy int           // 대화형 진행 수가 이 이상이면 배치를 늦춘다(llmgw#111). 0 = 끔
	deferMax       time.Duration // 늦추는 최대 시간(BatchDeferMax, 테스트가 줄인다)
	deferPoll      time.Duration // 늦추는 동안 대화형 수를 다시 보는 간격
	Stats          ProviderStats
	lat            latencyWindow
	daily          *dailyCounter // 하루 호출 수(daily_limit 이 있을 때만, llmgw#121). 표시용 — 한도를 넘어도 막지 않는다
}

// ProviderStats 는 provider 게이트의 누적 카운터다.
type ProviderStats struct {
	Calls, OK, Fail, QueueRejects, QueueTimeouts, BreakerSkips, EarlySpills atomic.Int64
	BreakerTrips                                                            atomic.Int64 // 닫힘 → 열림 전환 수(콘솔 알림이 주기 조회 사이에 열렸다 닫힌 것도 잡게, llmgw#36)
	BatchTimeouts                                                           atomic.Int64 // 배치 몫을 대기 시간 안에 못 얻은 수(llmgw#41)
	BatchDeferrals                                                          atomic.Int64 // 대화형 혼잡으로 늦춘 배치 요청 수(llmgw#111)
}

// BatchDeferMax 는 대화형 혼잡 때 배치 요청을 늦추는 최대 시간이다(llmgw#111). 대화형이 줄면 그 전에 간다.
const BatchDeferMax = 5 * time.Second

// latencyWindow 는 최근 호출 소요 시간을 고정 크기 링 버퍼에 담는다(대기 예측·통계용).
type latencyWindow struct {
	mu   sync.Mutex
	buf  [256]time.Duration
	n    int // 채워진 칸 수
	next int
	sum  time.Duration
}

func (w *latencyWindow) observe(d time.Duration) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.n == len(w.buf) {
		w.sum -= w.buf[w.next]
	} else {
		w.n++
	}
	w.buf[w.next] = d
	w.sum += d
	w.next = (w.next + 1) % len(w.buf)
}

func (w *latencyWindow) mean() time.Duration {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.n == 0 {
		return 0
	}
	return w.sum / time.Duration(w.n)
}

// percentiles 는 최근 호출의 p50·p95 다. 기록이 없으면 0.
func (w *latencyWindow) percentiles() (p50, p95 time.Duration) {
	w.mu.Lock()
	s := slices.Clone(w.buf[:w.n])
	w.mu.Unlock()
	if len(s) == 0 {
		return 0, 0
	}
	slices.Sort(s)
	return s[(len(s)-1)*50/100], s[(len(s)-1)*95/100]
}

// New 는 provider(또는 클라이언트 한도를 옮긴 ProviderConfig) 설정으로 게이트를 만든다.
func New(p *config.ProviderConfig) *Gate {
	g := &Gate{
		maxQueue:        p.MaxQueue,
		queueTimeout:    p.QueueTimeout.Duration,
		breakerFailures: p.BreakerFailures,
		breakerCooldown: p.BreakerCooldown.Duration,
	}
	if p.MaxConcurrency > 0 {
		g.slots = make(chan struct{}, p.MaxConcurrency)
	}
	if p.BatchMaxConcurrency > 0 {
		g.batchSlots = make(chan struct{}, p.BatchMaxConcurrency)
	}
	if p.RPM > 0 {
		g.interval = time.Minute / time.Duration(p.RPM)
	}
	g.adaptiveOnBusy, g.deferMax, g.deferPoll = p.BatchAdaptiveOnBusy, BatchDeferMax, 50*time.Millisecond
	if p.DailyLimit > 0 {
		loc, err := time.LoadLocation(p.DailyReset) // config.Validate 가 이미 거른다. 빈 값은 UTC
		if err != nil {
			loc = time.UTC
		}
		g.daily = &dailyCounter{limit: p.DailyLimit, loc: loc, now: time.Now}
	}
	return g
}

// dailyCounter 는 provider 하루 호출 수다(llmgw#121). 하루 경계는 loc 의 자정이고, 날이 바뀌면 0 에서 다시 센다.
type dailyCounter struct {
	limit int
	loc   *time.Location
	now   func() time.Time

	mu   sync.Mutex
	day  time.Time // 지금 세는 날의 시작(loc 자정)
	used int
}

// dayStart 는 t 가 속한 날의 loc 자정이다.
func dayStart(t time.Time, loc *time.Location) time.Time {
	y, m, d := t.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, loc)
}

// roll 은 날이 바뀌었으면 카운트를 0 으로 되돌리고 지금 세는 날의 시작을 돌려준다. c.mu 를 잡은 채로 부른다.
// 시계가 뒤로 가도(시각 보정) 이미 센 날을 버리지 않는다.
func (c *dailyCounter) roll() time.Time {
	if start := dayStart(c.now(), c.loc); start.After(c.day) {
		c.day, c.used = start, 0
	}
	return c.day
}

// SetClock 은 하루 호출 수의 날짜 경계를 정하는 시계를 바꾼다(테스트·게이트웨이 주입용, 호출을 받기 전에 부른다).
// 브레이커·분당 한도·대기열은 계속 실제 시계를 쓴다.
func (g *Gate) SetClock(now func() time.Time) {
	if g.daily == nil || now == nil {
		return
	}
	g.daily.mu.Lock()
	g.daily.now = now
	g.daily.mu.Unlock()
}

// DailyStart 는 하루 호출 수를 세는 오늘(daily_reset 시간대)의 시작 시각이다. daily_limit 이 없으면 ok=false.
func (g *Gate) DailyStart() (start time.Time, ok bool) {
	if g.daily == nil {
		return time.Time{}, false
	}
	g.daily.mu.Lock()
	defer g.daily.mu.Unlock()
	return g.daily.roll(), true
}

// SeedDaily 는 day(DailyStart 값)에 이미 n 번 불렀다고 채운다 — 기동·설정 다시 읽기 때 요청 로그로 센 값(llmgw#121).
// 그새 날이 바뀌었으면 버리고, 이미 센 값이 더 크면 그대로 둔다.
func (g *Gate) SeedDaily(day time.Time, n int) {
	if g.daily == nil {
		return
	}
	g.daily.mu.Lock()
	defer g.daily.mu.Unlock()
	if g.daily.roll().Equal(day) && n > g.daily.used {
		g.daily.used = n
	}
}

// CarryDaily 는 설정 다시 읽기로 바꿔 끼우기 전 게이트(old)의 오늘 호출 수를 이어받는다. 요청 로그 시드는 아직 기록되지 않은
// 호출(진행 중·DB 쓰기 대기)을 놓칠 수 있어 둘 중 큰 쪽을 쓴다. 시간대가 바뀌었거나 날이 다르면 이어받지 않는다.
func (g *Gate) CarryDaily(old *Gate) {
	if g.daily == nil || old == nil || old.daily == nil || g.daily.loc.String() != old.daily.loc.String() {
		return
	}
	old.daily.mu.Lock()
	day, used := old.daily.roll(), old.daily.used
	old.daily.mu.Unlock()
	g.SeedDaily(day, used)
}

// Daily 는 오늘 호출 수·한도·다음 초기화 시각이다. daily_limit 이 없으면 ok=false.
func (g *Gate) Daily() (used, limit int, resetAt time.Time, ok bool) {
	if g.daily == nil {
		return 0, 0, time.Time{}, false
	}
	g.daily.mu.Lock()
	defer g.daily.mu.Unlock()
	day := g.daily.roll()
	return g.daily.used, g.daily.limit, time.Date(day.Year(), day.Month(), day.Day()+1, 0, 0, 0, 0, g.daily.loc), true
}

// countDaily 는 업스트림 호출 한 번을 오늘 호출 수에 더한다.
func (g *Gate) countDaily() {
	if g.daily == nil {
		return
	}
	g.daily.mu.Lock()
	g.daily.roll()
	g.daily.used++
	g.daily.mu.Unlock()
}

// Permit 은 게이트를 통과한 요청 한 건의 자격이다. 호출이 끝나면 Release 하고, 결과는 Report 로 알린다.
// probe 는 half-open 시험 요청의 세대 번호다(0 이면 시험 요청이 아님). 브레이커는 지금 세대의 시험 요청
// 결과만 받는다 — 쿨다운보다 오래 걸린 옛 시험 요청의 결과가 새 시험 요청의 판정을 뒤집지 않게.
type Permit struct {
	g     *Gate
	probe uint64
	batch bool // 배치 몫을 잡고 있다
	once  sync.Once
}

// Release 는 잡은 자리를 돌려준다. 여러 번 불러도 한 번만 돌려준다.
func (p *Permit) Release() {
	p.once.Do(func() {
		p.g.inFlight.Add(-1)
		if p.g.slots != nil {
			<-p.g.slots
		}
		if p.batch {
			p.g.inFlightBatch.Add(-1)
			<-p.g.batchSlots
		}
	})
}

// Report 는 호출 결과(ok)를 서킷 브레이커와 통계에 알린다.
func (p *Permit) Report(ok bool) { p.g.report(ok, p.probe) }

// ReportNeutral 은 provider 탓이 아닌 실패를 통계에만 알린다(브레이커는 그대로).
func (p *Permit) ReportNeutral() { p.g.reportNeutral(p.probe) }

// Abandon 은 호출자가 취소해 판정 없이 끝난 요청이다. 통계에는 남기지 않고, 시험 요청이었다면 자리만 돌려준다.
func (p *Permit) Abandon() { p.g.releaseProbe(p.probe) }

// Acquire 는 호출 자격을 얻을 때까지 기다린다. 성공하면 Release 를 반드시 호출해야 한다.
// 결과를 브레이커에 알리지 않는 곳(client 게이트)에서 쓴다.
func (g *Gate) Acquire(ctx context.Context) (release func(), err error) {
	pm, err := g.AcquireWithin(ctx, 0)
	if err != nil {
		return nil, err
	}
	return pm.Release, nil
}

// AcquireWithin 은 Acquire 와 같되, maxWait(>0)이 있으면 예상 대기가 그보다 길 때 기다리지 않고 바로
// ErrWaitTooLong 을 돌려주고, 실제 대기도 maxWait 로 자른다(queue_timeout 이 더 짧으면 그쪽).
// ctx 의 클래스가 배치이고 batch_max_concurrency 가 있으면 배치 몫 → 동시 처리 슬롯 순으로 얻는다(llmgw#41). 배치 몫을
// 기다리는 동안도 대기열(waiting)에 들고 같은 대기 시간 안에서 기다린다. 배치 몫을 못 얻고 시간이 다 되면 ErrBatchWait.
func (g *Gate) AcquireWithin(ctx context.Context, maxWait time.Duration) (pm *Permit, err error) {
	if g.disabled.Load() {
		return nil, ErrProviderDisabled
	}
	admit, probe := g.breakerAdmit()
	if !admit {
		g.Stats.BreakerSkips.Add(1)
		return nil, ErrBreakerOpen
	}
	if probe != 0 {
		// 시험 자리를 얻었는데 호출까지 못 가면(대기열·max_wait·시간 초과) 자리를 돌려준다.
		defer func() {
			if err != nil {
				g.releaseProbe(probe)
			}
		}()
	}
	if g.maxQueue > 0 && g.waiting.Load() >= int64(g.maxQueue) {
		g.Stats.QueueRejects.Add(1)
		return nil, ErrQueueFull
	}
	batch := g.batchSlots != nil && class.Of(ctx) == class.Batch
	if maxWait > 0 {
		if est := g.EstimateWaitFor(batch); est > maxWait {
			g.Stats.EarlySpills.Add(1)
			return nil, fmt.Errorf("%w: 예상 %s > max_wait %s", ErrWaitTooLong, est.Round(time.Millisecond), maxWait)
		}
	}
	g.waiting.Add(1)
	defer g.waiting.Add(-1)

	timeout := g.queueTimeout
	capped := maxWait > 0 && maxWait < timeout // max_wait 가 대기 시간을 줄였는가
	if capped {
		timeout = maxWait
	}
	stop := func() error {
		if capped && ctx.Err() == nil {
			g.Stats.EarlySpills.Add(1)
			return fmt.Errorf("%w: max_wait %s 동안 자리 없음", ErrWaitTooLong, maxWait)
		}
		return g.waitErr(ctx)
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if batch {
		g.blockedBatch.Add(1)
		// 대화형이 붐비면 배치 몫을 잡기 전에 잠깐 늦춘다(llmgw#111). 대기열·대기 시간(max_wait·queue_timeout) 안에서 기다린다.
		if !g.deferBatch(wctx) {
			g.blockedBatch.Add(-1)
			if capped || ctx.Err() != nil {
				return nil, stop()
			}
			g.Stats.BatchTimeouts.Add(1)
			return nil, ErrBatchWait
		}
		select {
		case g.batchSlots <- struct{}{}:
			g.blockedBatch.Add(-1)
		case <-wctx.Done():
			g.blockedBatch.Add(-1)
			if capped || ctx.Err() != nil {
				return nil, stop()
			}
			g.Stats.BatchTimeouts.Add(1)
			return nil, ErrBatchWait
		}
		defer func() {
			if err != nil {
				<-g.batchSlots
			}
		}()
	}
	if g.slots != nil {
		g.blocked.Add(1)
		select {
		case g.slots <- struct{}{}:
			g.blocked.Add(-1)
		case <-wctx.Done():
			g.blocked.Add(-1)
			return nil, stop()
		}
	}
	if err := g.waitRate(wctx); err != nil {
		if g.slots != nil {
			<-g.slots
		}
		return nil, stop()
	}
	g.inFlight.Add(1)
	if batch {
		g.inFlightBatch.Add(1)
	}
	g.Stats.Calls.Add(1)
	g.countDaily() // 자격을 얻은 요청은 곧 업스트림을 부른다 — 재시도는 시도마다 자격을 다시 얻으므로 따로 센다(llmgw#121)
	return &Permit{g: g, probe: probe, batch: batch}, nil
}

// EstimateWait 는 지금 들어온 (대화형) 요청이 호출을 시작하기까지 기다릴 시간을 어림한다.
//   - 분당 한도: 이미 예약된 다음 발송 시각까지 + 슬롯을 기다리는 요청 수 × 요청 간격
//   - 동시 처리: 앞에 밀린 요청 수 ÷ 동시 처리 수 × 최근 평균 소요 시간(기록이 없으면 0 으로 본다)
//
// 둘 중 긴 쪽을 쓴다. 정확한 값이 아니라 "기다려 봐야 소용없다"를 미리 알아채는 용도다.
func (g *Gate) EstimateWait() time.Duration { return g.EstimateWaitFor(false) }

// EstimateWaitFor 는 EstimateWait 에 배치 몫 대기를 더한다 — batch 면 배치 몫에서 앞에 밀린 요청 수 ÷ 배치 몫 × 평균 소요도 본다.
func (g *Gate) EstimateWaitFor(batch bool) time.Duration {
	var d time.Duration
	blocked := g.blocked.Load()
	g.mu.Lock()
	r := time.Until(g.next) // 분당 한도 예약, 또는 429 Retry-After 로 밀린 시각
	g.mu.Unlock()
	d = max(r, 0) + time.Duration(blocked)*g.interval
	if g.slots != nil {
		c := int64(cap(g.slots))
		if ahead := int64(len(g.slots)) + blocked + 1 - c; ahead > 0 {
			if avg := g.lat.mean(); avg > 0 {
				d = max(d, time.Duration(ahead)*avg/time.Duration(c))
			}
		}
	}
	if batch && g.batchSlots != nil {
		c := int64(cap(g.batchSlots))
		if ahead := int64(len(g.batchSlots)) + g.blockedBatch.Load() + 1 - c; ahead > 0 {
			if avg := g.lat.mean(); avg > 0 {
				d = max(d, time.Duration(ahead)*avg/time.Duration(c))
			}
		}
	}
	return d
}

// Admits 는 지금 요청을 받을 수 있는 상태인지다(브레이커가 닫혀 있고 대기열에 자리가 있다).
func (g *Gate) Admits() bool {
	return !g.disabled.Load() && !g.BreakerBlocked() && (g.maxQueue == 0 || g.waiting.Load() < int64(g.maxQueue))
}

// ExpectedFinish 는 지금 들어온 요청이 끝날 때까지의 예상 시간(대기 + 최근 평균 소요)이다. batch 면 배치 몫 대기를 넣는다.
// 소요 시간 기록이 없으면 ok=false.
func (g *Gate) ExpectedFinish(batch bool) (d time.Duration, ok bool) {
	avg := g.lat.mean()
	if avg == 0 {
		return 0, false
	}
	return g.EstimateWaitFor(batch) + avg, true
}

// waitErr 는 대기 중단 사유를 가른다: 호출자 ctx 가 끝났으면 그 에러, 아니면 대기열 시간 초과.
func (g *Gate) waitErr(ctx context.Context) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	g.Stats.QueueTimeouts.Add(1)
	return ErrQueueTimeout
}

// errRateBeyondDeadline 은 분당 한도 자리가 대기 마감보다 뒤라서 예약하지 않았다는 뜻이다.
var errRateBeyondDeadline = errors.New("분당 한도 자리가 대기 마감 뒤")

// waitRate 는 분당 한도를 요청 간 고정 간격으로 지킨다(버스트 없음). 자리를 먼저 예약하고 그 시각까지 잔다.
// rpm 이 없어도 429 Retry-After 로 밀린 시각(next)까지는 기다린다. 예약할 자리가 대기 마감(ctx deadline)보다
// 뒤면 예약하지 않고 바로 돌려준다 — 기다려도 못 쓸 자리를 붙잡아 뒤 요청을 막지 않기 위해서다.
func (g *Gate) waitRate(ctx context.Context) error {
	g.mu.Lock()
	now := time.Now()
	at := g.next
	if at.Before(now) {
		at = now
	}
	if dl, ok := ctx.Deadline(); ok && at.After(dl) {
		g.mu.Unlock()
		return errRateBeyondDeadline
	}
	if g.interval > 0 {
		g.next = at.Add(g.interval)
	}
	g.mu.Unlock()

	d := time.Until(at)
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		// 예약한 자리를 반납한다(뒤에 예약한 사람이 없을 때만 안전하게 되돌릴 수 있다).
		if g.interval > 0 {
			g.mu.Lock()
			if g.next.Equal(at.Add(g.interval)) {
				g.next = at
			}
			g.mu.Unlock()
		}
		return ctx.Err()
	}
}

// DeferRate 는 429 의 Retry-After 를 받았을 때 이후 요청 전체를 그 시각 뒤로 민다.
func (g *Gate) DeferRate(until time.Time) {
	g.mu.Lock()
	if until.After(g.next) {
		g.next = until
	}
	g.mu.Unlock()
}

// breakerAdmit 은 브레이커가 요청을 들여보내는지다. 열린 뒤 쿨다운이 지나면(half-open) 시험 요청 한 건만
// 들여보내고, 그 결과가 나올 때까지(최대 쿨다운 한 번) 나머지는 계속 막는다.
func (g *Gate) breakerAdmit() (admit bool, probe uint64) {
	if g.breakerFailures <= 0 {
		return true, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.tripped {
		return true, 0
	}
	now := time.Now()
	if now.Before(g.openUntil) || now.Before(g.probeUntil) {
		return false, 0
	}
	g.probeUntil = now.Add(g.breakerCooldown) // 시험 요청 자리. 결과가 안 오면 이 시각 뒤 다른 요청이 시험한다
	g.probeGen++
	return true, g.probeGen
}

// ownsProbe 는 probe 세대가 지금 시험 자리를 가진 시험 요청인지다. g.mu 를 잡은 채로 부른다.
func (g *Gate) ownsProbe(probe uint64) bool {
	return probe != 0 && probe == g.probeGen && g.tripped && !g.probeUntil.IsZero()
}

// releaseProbe 는 시험 요청 자리를 돌려준다(시험 요청이 판정 없이 끝났을 때). 다음 요청이 다시 시험한다.
// 이미 다음 세대로 넘어간 옛 시험 요청이면 아무것도 하지 않는다.
// deferBatch 는 대화형 진행 수(배치 제외)가 adaptiveOnBusy 이상인 동안 deferMax 까지 기다린다.
// 대화형이 줄거나 deferMax 가 지나면 true, 그 전에 ctx 가 끝나면 false.
func (g *Gate) deferBatch(ctx context.Context) bool {
	busy := func() bool {
		return g.adaptiveOnBusy > 0 && g.inFlight.Load()-g.inFlightBatch.Load() >= int64(g.adaptiveOnBusy)
	}
	if !busy() {
		return true
	}
	g.Stats.BatchDeferrals.Add(1)
	deadline := time.NewTimer(g.deferMax)
	defer deadline.Stop()
	tick := time.NewTicker(g.deferPoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-deadline.C:
			return true
		case <-tick.C:
			if !busy() {
				return true
			}
		}
	}
}

func (g *Gate) releaseProbe(probe uint64) {
	if probe == 0 {
		return
	}
	g.mu.Lock()
	if g.ownsProbe(probe) {
		g.probeUntil = time.Time{}
	}
	g.mu.Unlock()
}

// BreakerBlocked 는 지금 요청이 브레이커에 막힐지다(시험 자리를 쓰지 않는다).
func (g *Gate) BreakerBlocked() bool {
	if g.breakerFailures <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	return g.tripped && (now.Before(g.openUntil) || now.Before(g.probeUntil))
}

// reportNeutral 은 provider 탓이 아닌 실패(호출자 요청 오류·응답 검증 실패)를 통계에만 반영한다.
// 서킷 브레이커의 연속 실패 횟수는 건드리지 않는다. 시험 요청이었다면 판정 없이 끝난 것이므로 자리를 돌려준다.
func (g *Gate) reportNeutral(probe uint64) {
	g.Stats.Fail.Add(1)
	g.releaseProbe(probe)
}

// report 는 호출 결과를 서킷 브레이커와 통계에 반영한다. 브레이커가 열린 동안에는 시험 요청(probe)의
// 결과만 센다 — 열리기 전에 들어가 있던 요청이 늦게 성공해도 쿨다운 중에 닫히지 않는다.
func (g *Gate) report(ok bool, probe uint64) {
	if ok {
		g.Stats.OK.Add(1)
	} else {
		g.Stats.Fail.Add(1)
	}
	if g.breakerFailures <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if probe != 0 && !g.ownsProbe(probe) {
		return // 자리를 잃은 옛 시험 요청(쿨다운보다 오래 걸렸다)의 결과는 무시한다
	}
	if g.tripped && probe == 0 {
		return // 열리기 전에 들어가 있던 요청의 결과는 쿨다운 중인 브레이커를 바꾸지 않는다
	}
	if ok {
		g.consecFail = 0
		g.tripped = false
		g.probeUntil = time.Time{}
		return
	}
	g.consecFail++
	// half-open 시험 요청이 실패하면 기다리지 않고 바로 다시 연다.
	if probe != 0 || g.consecFail >= g.breakerFailures {
		if !g.tripped {
			g.Stats.BreakerTrips.Add(1)
		}
		g.tripped = true
		g.openUntil = time.Now().Add(g.breakerCooldown)
		g.probeUntil = time.Time{}
		g.consecFail = 0
	}
}

// BreakerState 는 지금 브레이커 상태다(llmgw#26 라이브 상태판). open = 쿨다운 중 모두 막음, half_open = 쿨다운이 지나
// 시험 요청을 기다리거나 진행 중, closed = 정상. remain 은 open 일 때 남은 쿨다운.
func (g *Gate) BreakerState(now time.Time) (state string, remain time.Duration, consecFail int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case !g.tripped:
		state = "closed"
	case now.Before(g.openUntil):
		state, remain = "open", g.openUntil.Sub(now)
	default:
		state = "half_open"
	}
	return state, remain, g.consecFail
}

// Limits 는 설정 한도다 — 동시 처리(0 = 무제한)·대기열·분당 요청.
func (g *Gate) Limits() (maxConcurrency, maxQueue, rpm int) {
	if g.slots != nil {
		maxConcurrency = cap(g.slots)
	}
	if g.interval > 0 {
		rpm = int(time.Minute / g.interval)
	}
	return maxConcurrency, g.maxQueue, rpm
}

// BatchLimit 은 배치 몫(0 = 제한 없음)이다.
func (g *Gate) BatchLimit() int {
	if g.batchSlots == nil {
		return 0
	}
	return cap(g.batchSlots)
}

// InFlight 는 지금 호출 중인 요청 수다.
func (g *Gate) InFlight() int64 { return g.inFlight.Load() }

// Waiting 은 대기열에서 자리를 기다리는 요청 수다.
func (g *Gate) Waiting() int64 { return g.waiting.Load() }

// InFlightBatch 는 InFlight 중 배치 클래스 요청 수다.
func (g *Gate) InFlightBatch() int64 { return g.inFlightBatch.Load() }

// WaitingBatch 는 배치 몫을 기다리는 배치 요청 수다(Waiting 의 일부).
func (g *Gate) WaitingBatch() int64 { return g.blockedBatch.Load() }

// BreakerEnabled 는 서킷 브레이커를 쓰는지다(breaker_failures > 0).
func (g *Gate) BreakerEnabled() bool { return g.breakerFailures > 0 }

// Disabled 는 운영자가 끈 provider 인지다(llmgw#1).
func (g *Gate) Disabled() bool { return g.disabled.Load() }

// SetDisabled 는 provider 를 끄거나 다시 켠다. 설정을 바꾸지 않는 런타임 플래그다.
func (g *Gate) SetDisabled(v bool) { g.disabled.Store(v) }

// ObserveLatency 는 호출 소요 시간 하나를 최근 지연 창에 넣는다(대기 예측·통계용).
func (g *Gate) ObserveLatency(d time.Duration) { g.lat.observe(d) }

// Percentiles 는 최근 호출의 p50·p95 다. 기록이 없으면 0.
func (g *Gate) Percentiles() (p50, p95 time.Duration) { return g.lat.percentiles() }

// errBreakerOff 는 breaker_failures 가 0 이라 브레이커를 수동으로 열 수 없다는 뜻이다(llmgw#1).
var errBreakerOff = errors.New("이 공급자는 브레이커를 쓰지 않는다(breaker_failures = 0)")

// ResetBreaker 는 브레이커를 닫는다 — 연속 실패 수와 쿨다운·시험 자리를 지운다(llmgw#1 수동 조작).
// 진행 중인 옛 시험 요청의 결과는 세대가 바뀌어 무시된다.
func (g *Gate) ResetBreaker() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.tripped = false
	g.consecFail = 0
	g.openUntil = time.Time{}
	g.probeUntil = time.Time{}
	g.probeGen++
}

// OpenBreaker 는 브레이커를 쿨다운 한 번 동안 강제로 연다. 쿨다운이 지나면 평소처럼 시험 요청으로 닫힌다.
func (g *Gate) OpenBreaker() error {
	if g.breakerFailures <= 0 {
		return errBreakerOff
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.tripped {
		g.Stats.BreakerTrips.Add(1)
	}
	g.tripped = true
	g.openUntil = time.Now().Add(g.breakerCooldown)
	g.probeUntil = time.Time{}
	g.probeGen++
	g.consecFail = 0
	return nil
}
