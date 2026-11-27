package gateway

import (
	"log"
	"maps"
	"slices"
	"strings"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
)

// applyConsoleProviders 는 DB console_providers(콘솔에서 더한 단독 공급자, llmgw#149)를 설정에 더하고 더한 이름을 돌려준다(이름순).
// 설정 파일 공급자·라우트와 이름이 겹치거나, 본문을 읽을 수 없거나, 더하면 설정 검증에 걸리는 행은 그 행만 건너뛰고 로그를 남긴다 —
// 행 하나 때문에 기동·다시 읽기가 막히지 않게(route_overrides 와 같은 규칙). route_overrides 보다 먼저 불러야 라우트 순서가
// 콘솔 공급자를 가리킬 수 있다.
func applyConsoleProviders(cfg *config.Config, db *gorm.DB) []string {
	var rows []store.ConsoleProvider
	if err := db.Order("name").Find(&rows).Error; err != nil {
		log.Printf("llmgw: console_providers 를 읽을 수 없음 — 설정 파일 공급자만 쓴다: %v", err)
		return nil
	}
	var applied []string
	for _, row := range rows {
		if err := cfg.AddConsoleProvider(row.Name, row.Definition); err != nil {
			log.Printf("llmgw: 콘솔 공급자 %s 를 쓰지 않음: %v", row.Name, err)
			continue
		}
		applied = append(applied, row.Name)
	}
	if len(applied) > 0 {
		log.Printf("llmgw: 콘솔 공급자 반영 — %s", strings.Join(applied, ", "))
	}
	return applied
}

// applyProviderOverrides 는 DB provider_overrides(설정 파일 공급자 덮어쓰기·삭제 표시, llmgw#156)를 설정에 얹는다 — 콘솔 공급자보다 먼저.
// 걸린 행은 그 행만 건너뛰고(설정 파일 값 유지) 로그를 남긴다. 삭제 표시는 DB 라우트 순서·발급 키가 가리키면 하지 않고,
// base_url 을 바꾼 덮어쓰기는 provider_keys 에 그 이름의 행이 있어야 쓴다(config.ApplyProviderOverrides).
func applyProviderOverrides(cfg *config.Config, db *gorm.DB) config.ProviderOverrideResult {
	var rows []store.ProviderOverride
	if err := db.Order("name").Find(&rows).Error; err != nil {
		log.Printf("llmgw: provider_overrides 를 읽을 수 없음 — 설정 파일 공급자 그대로 쓴다: %v", err)
		return config.ProviderOverrideResult{}
	}
	if len(rows) == 0 {
		return config.ProviderOverrideResult{}
	}
	var keyNames []string
	if err := db.Model(&store.ProviderKey{}).Pluck("provider", &keyNames).Error; err != nil {
		log.Printf("llmgw: provider_keys 를 읽을 수 없음 — 주소를 바꾼 덮어쓰기는 쓰지 않는다: %v", err)
	}
	refs, err := store.ProviderRefs(db)
	if err != nil {
		// 가리키는 곳을 모르면 빼지 않는다 — 라우트 순서·발급 키가 사라진 공급자를 부르지 않게.
		log.Printf("llmgw: 공급자 참조를 읽을 수 없음 — 삭제 표시는 쓰지 않는다: %v", err)
	}
	in := make([]config.ProviderOverrideRow, len(rows))
	for i, r := range rows {
		in[i] = config.ProviderOverrideRow{Name: r.Name, Definition: r.Definition, Hidden: r.Hidden}
	}
	res := cfg.ApplyProviderOverrides(in, func(n string) bool { return slices.Contains(keyNames, n) }, func(n string) []string {
		if err != nil {
			return []string{"참조를 읽을 수 없음"}
		}
		return refs[n]
	})
	for _, name := range slices.Sorted(maps.Keys(res.Skipped)) {
		log.Printf("llmgw: 설정 파일 공급자 %s 의 콘솔 덮어쓰기·삭제 표시를 쓰지 않음 — 설정 파일 값으로 둔다: %s", name, res.Skipped[name])
	}
	if len(res.Overridden) > 0 {
		log.Printf("llmgw: 콘솔 덮어쓰기 반영 — %s", strings.Join(res.Overridden, ", "))
	}
	if len(res.Hidden) > 0 {
		log.Printf("llmgw: 콘솔 삭제 표시 반영(설정에서 뺌) — %s", strings.Join(res.Hidden, ", "))
	}
	return res
}

// dbKeyOnly 는 name 의 키가 자기 이름의 DB provider_keys 행뿐인지다 — 콘솔 공급자(llmgw#149)와 base_url 을 바꾼 설정 파일 공급자(#156).
// 키가 없으면 key_optional 처럼 그 step 을 건너뛴다.
func (g *Gateway) dbKeyOnly(name string) bool { return g.isConsoleProvider(name) || g.ownKeyOnly[name] }

// isConsoleProvider 는 name 이 콘솔에서 더한 공급자인지다. 콘솔 공급자의 키는 DB provider_keys 에만 있고(api_key_env 없음),
// 키가 없으면 key_optional 처럼 그 step 을 건너뛴다.
func (g *Gateway) isConsoleProvider(name string) bool {
	_, ok := g.console[name]
	return ok
}
