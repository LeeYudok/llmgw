package config

import "slices"

// effortLevels 는 effort 단계를 낮은 것부터 늘어놓은 것이다.
var effortLevels = []string{"minimal", "low", "medium", "high", "xhigh"}

// EffortRank 는 effort 단계의 순서다(모르는 값은 -1).
func EffortRank(e string) int {
	return slices.Index(effortLevels, e)
}

// FitEffort 는 effort 를 provider 의 reasoning_efforts 안으로 맞춘다: 목록에 있으면 그대로, 없으면 바로 윗단계,
// 윗단계가 없으면 가장 높은 단계. 목록이 비었거나 모르는 값("none" 등)이면 그대로 둔다.
func (p *ProviderConfig) FitEffort(e string) string {
	r := EffortRank(e)
	if len(p.ReasoningEfforts) == 0 || r < 0 || slices.Contains(p.ReasoningEfforts, e) {
		return e
	}
	up, top := "", ""
	for _, s := range p.ReasoningEfforts {
		sr := EffortRank(s)
		if sr > r && (up == "" || sr < EffortRank(up)) {
			up = s
		}
		if top == "" || sr > EffortRank(top) {
			top = s
		}
	}
	if up != "" {
		return up
	}
	return top
}
