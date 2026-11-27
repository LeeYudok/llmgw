package gateway

import (
	"encoding/json"
	"fmt"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/leeyudok/llmgw/store"
)

// notCalledReasons 는 provider 를 부르기 전에 끝난 실패 원인이다 — 시도 기록이 없는 행을 하루 호출 수에 넣을지 가른다(llmgw#121).
var notCalledReasons = map[string]bool{
	ReasonBreaker: true, ReasonQueue: true, ReasonExternalBlocked: true, ReasonNoKey: true, ReasonDisabled: true,
	ReasonRoute: true, ReasonForbidden: true, ReasonClientLimit: true, ReasonIPBlocked: true, ReasonAuth: true,
}

// seedDaily 는 DB 모드에서 daily_limit 이 있는 provider 의 오늘 호출 수를 요청 로그로 채운다(llmgw#121) — 재시작·설정 다시 읽기에도
// 카운트가 0 으로 돌아가지 않게. 오늘은 provider 마다 daily_reset 시간대의 자정부터다. 시도 기록(attempts)이 있으면 실제로 부른
// 시도마다 1(브레이커·대기열·외부 차단 등으로 넘긴 시도는 빼고), 없는 옛 행은 provider 칸으로 1 을 센다. 캐시 응답은 세지 않는다.
// 요청 로그에 남지 않는 passthrough 호출과 아직 기록되지 않은 진행 중 호출은 빠진다(다시 읽기는 CarryRuntime 이 옛 메모리 값으로 메운다).
func (g *Gateway) seedDaily() {
	if g.db == nil {
		return
	}
	starts := map[string]time.Time{}
	var since time.Time
	for name, gt := range g.gates {
		if start, ok := gt.DailyStart(); ok {
			starts[name] = start
			if since.IsZero() || start.Before(since) {
				since = start
			}
		}
	}
	if len(starts) == 0 {
		return
	}
	// ts 는 KST 로 기록한다 — SQLite 는 시각을 문자열로 비교하므로 같은 시간대로 넘긴다. 정확한 경계는 provider 별로 Go 에서 다시 본다.
	rows, err := g.db.Model(&store.RequestLog{}).Select("ts", "provider", "reason", "attempts").
		Where("ts >= ? AND cached = ?", since.In(kstLoc), false).Rows()
	if err != nil {
		log.Printf("llmgw: 하루 호출 수를 요청 로그로 채우지 못함 — 0 에서 센다: %v", err)
		return
	}
	defer rows.Close()
	counts := map[string]int{}
	for rows.Next() {
		var r store.RequestLog
		if err := g.db.ScanRows(rows, &r); err != nil {
			log.Printf("llmgw: 하루 호출 수 시드 행 읽기: %v", err)
			return
		}
		countDailyCalls(r, starts, counts)
	}
	if err := rows.Err(); err != nil {
		log.Printf("llmgw: 하루 호출 수 시드: %v", err)
		return
	}
	var seeded []string
	for name, start := range starts {
		g.gates[name].SeedDaily(start, counts[name])
		used, limit, _, _ := g.gates[name].Daily()
		seeded = append(seeded, fmt.Sprintf("%s %d/%d", name, used, limit))
	}
	slices.Sort(seeded)
	log.Printf("llmgw: 오늘 호출 수(요청 로그) — %s", strings.Join(seeded, ", "))
}

// countDailyCalls 는 요청 로그 한 행에서 provider 별 실제 호출 수를 counts 에 더한다. starts 에 있는 provider 의 그날 행만 센다.
func countDailyCalls(r store.RequestLog, starts map[string]time.Time, counts map[string]int) {
	add := func(provider string) {
		if start, ok := starts[provider]; ok && !r.TS.Before(start) {
			counts[provider]++
		}
	}
	var attempts []Attempt
	if r.Attempts != "" && json.Unmarshal([]byte(r.Attempts), &attempts) == nil && len(attempts) > 0 {
		for _, a := range attempts {
			if !skippedAttempt(a, attemptReason(a)) {
				add(a.Provider)
			}
		}
		return
	}
	if r.Provider != "" && !notCalledReasons[r.Reason] {
		add(r.Provider)
	}
}
