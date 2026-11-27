package store

import (
	"encoding/json"
	"fmt"
	"sort"

	"gorm.io/gorm"
)

// ProviderRefs 는 DB 가 공급자를 가리키는 곳이다(llmgw#156) — 공급자 이름 → ["라우트 <이름>(콘솔 순서)", "API 키 <이름>"].
// route_overrides 의 step provider 와 client_keys 의 routes·passthrough 를 본다. 삭제 표시한 설정 파일 공급자를 게이트웨이가
// 설정에서 빼기 전에, 콘솔이 거절하기 전에 같은 목록을 본다. 행의 JSON 이 깨졌으면 그 행은 건너뛴다(그 라우트 순서는 게이트웨이도 쓰지 않는다).
func ProviderRefs(db *gorm.DB) (map[string][]string, error) {
	out := map[string][]string{}
	add := func(name, ref string) {
		for _, r := range out[name] {
			if r == ref {
				return
			}
		}
		out[name] = append(out[name], ref)
	}
	var routes []RouteOverride
	if err := db.Order("route").Find(&routes).Error; err != nil {
		return nil, fmt.Errorf("route_overrides 를 읽을 수 없다: %w", err)
	}
	for _, r := range routes {
		var steps []struct {
			Provider string `json:"provider"`
		}
		if json.Unmarshal([]byte(r.Steps), &steps) != nil {
			continue
		}
		for _, s := range steps {
			add(s.Provider, "라우트 "+r.Route+"(콘솔 순서)")
		}
	}
	var keys []ClientKey
	if err := db.Select("name", "routes", "passthrough").Order("name").Find(&keys).Error; err != nil {
		return nil, fmt.Errorf("client_keys 를 읽을 수 없다: %w", err)
	}
	for _, k := range keys {
		for _, n := range append(append([]string(nil), k.Routes...), k.Passthrough...) {
			add(n, "API 키 "+k.Name)
		}
	}
	for _, refs := range out {
		sort.Strings(refs)
	}
	return out, nil
}
