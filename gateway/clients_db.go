package gateway

import (
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/leeyudok/llmgw/store"
)

// dbStamp 는 client_keys 테이블의 "바뀌었나" 요약이다 — 건수와 updated_at 최댓값. 2초마다 한 줄짜리 집계만 돌리고,
// 둘 중 하나라도 다르면 전체를 다시 읽는다. 삭제는 건수로, 변경·추가는 updated_at 으로 잡힌다
// (삭제+추가가 같은 2초 안에 일어나 건수가 같아도 추가 쪽 updated_at 이 더 크다).
type dbStamp struct {
	n   int64
	max time.Time
	set bool
}

// reloadDB 는 DB 모드의 reload 다. 읽기 실패면 이전 목록을 그대로 두고 stderr 에 한 번만 남긴다(닫힌 쪽으로 실패하지 않는다 —
// DB 가 잠깐 끊겼다고 모든 키를 거절하면 장애가 번진다).
func (r *clientRegistry) reloadDB(force bool) {
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	var n int64
	if err := r.db.Model(&store.ClientKey{}).Count(&n).Error; err != nil {
		r.logOnce(fmt.Sprintf("llmgw: client_keys 확인 실패 — 이전 목록 유지: %v", err))
		return
	}
	// max(updated_at) 집계는 sqlite 가 문자열로 돌려줘 시각으로 못 읽는다 → 최신 행 하나를 모델로 읽는다(PG·sqlite 공통).
	var latest []store.ClientKey
	if err := r.db.Select("name", "updated_at").Order("updated_at desc").Limit(1).Find(&latest).Error; err != nil {
		r.logOnce(fmt.Sprintf("llmgw: client_keys 확인 실패 — 이전 목록 유지: %v", err))
		return
	}
	cur := dbStamp{n: n, set: true}
	if len(latest) == 1 {
		cur.max = latest[0].UpdatedAt
	}
	if !force && r.dbStamp.set && r.dbStamp.n == cur.n && r.dbStamp.max.Equal(cur.max) {
		return
	}
	var rows []store.ClientKey
	if err := r.db.Order("name").Find(&rows).Error; err != nil {
		r.logOnce(fmt.Sprintf("llmgw: client_keys 읽기 실패 — 이전 목록 유지: %v", err))
		return
	}
	r.dbStamp = cur
	r.lastErr = ""
	list := make([]loadedClient, 0, len(rows))
	for _, k := range rows {
		d := dynamicFromKey(k)
		lc, err := d.load()
		if err != nil {
			log.Printf("llmgw: client_keys %q 건너뜀: %v", k.Name, err)
			continue
		}
		list = append(list, lc)
	}
	applied, disabled := r.apply(list)
	log.Printf("llmgw: client_keys 반영 — 동적 클라이언트 %d개(비활성 %d)", applied, disabled)
}

// dynamicFromKey 는 DB 행을 파일 항목과 같은 모양으로 바꾼다 — 검증·기본값 규칙(dynamicClient.load)을 한 곳에 둔다.
func dynamicFromKey(k store.ClientKey) dynamicClient {
	allow := k.AllowExternal
	var expires string
	if k.ExpiresAt != nil {
		expires = k.ExpiresAt.In(kstLoc).Format(logTSLayout)
	}
	return dynamicClient{
		ExpiresAt: expires,
		Name:      k.Name, KeyHash: k.KeyHash, KeyPrefix: k.KeyPrefix, Routes: []string(k.Routes), Passthrough: []string(k.Passthrough),
		MCPServers: splitCSV(k.MCPServers), MCPTools: splitCSV(k.MCPTools),
		RPM: k.RPM, MaxConcurrency: k.MaxConcurrency, MaxQueue: k.MaxQueue, QueueTimeout: k.QueueTimeout,
		AllowExternal: &allow, Class: k.Class, Disabled: k.Disabled, CreatedAt: k.CreatedAt.In(kstLoc).Format(logTSLayout), Note: k.Note,
	}
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
