// Package toolpolicy 는 에이전트 도구 카탈로그로 에이전트를 유도·통제하는 규칙이다(llmgw#92).
//
// 게이트웨이와 콘솔이 함께 쓴다 — 게이트웨이는 클라이언트 정책(observe·guide·block)에 따라 지침을 요청에 넣고
// 금지 명령이 든 도구 호출을 막는다. 콘솔은 같은 지침을 보여 주고 내려받게 한다.
package toolpolicy

import (
	"fmt"
	"path"
	"sort"
	"strings"
)

// 클라이언트 정책 단계.
const (
	Observe = "observe" // 관측만(기본) — 요청을 바꾸지 않는다
	Guide   = "guide"   // 도구를 선언한 요청에 지침을 넣는다
	Block   = "block"   // guide + 금지 명령이 든 도구 호출을 안내 문장으로 바꾼다
)

// Modes 는 유효한 정책 단계다.
var Modes = map[string]bool{Observe: true, Guide: true, Block: true}

// 카탈로그 판정 상태(store.AgentToolCatalog.Status).
const (
	Recommended = "recommended"
	Allowed     = "allowed"
	PreferAlt   = "prefer_alt"
	Forbidden   = "forbidden"
)

// GuideMax 는 주입하는 지침의 최대 바이트다(대략 1천 토큰). 넘으면 권장 목록 뒤쪽을 "외 N개"로 줄인다.
const GuideMax = 4000

// Tool 은 카탈로그 항목에서 정책에 쓰는 부분이다.
type Tool struct {
	Name        string
	Label       string
	Commands    []string
	Status      string
	Alternative string
	Installed   bool
	Why         string
	// DangerousArgs 는 금지가 아닌 도구라도 이 인자와 함께 쓰면 막는 패턴이다(llmgw#110). 금지 도구는 인자와 상관없이 늘 막는다.
	// 패턴 하나는 공백으로 나눈 토큰이 모두 있어야 걸린다 — "push --force", "reset --hard", "-rf"(-r 과 -f, 붙여 쓰든 따로 쓰든).
	// 토큰: "-rf" 같은 짧은 옵션은 글자마다 본다, "--force" 는 그대로 또는 "--force=…", 그 밖("/", "/*")은 인자 하나와 경로 패턴 일치.
	DangerousArgs []string
}

// Invocation 은 셸 명령 조각 하나 — 실행 명령 이름과 그 뒤 인자들이다.
type Invocation struct {
	Name string
	Args []string
}

// Index 는 명령 이름·도구 이름(소문자) → 카탈로그 항목이다. 명령 이름이 먼저다.
type Index struct {
	byName map[string]*Tool
	byCmd  map[string]*Tool
}

// NewIndex 는 카탈로그로 색인을 만든다. 같은 명령이 여러 항목에 있으면 먼저 나온 항목이 이긴다.
func NewIndex(tools []Tool) Index {
	ix := Index{byName: map[string]*Tool{}, byCmd: map[string]*Tool{}}
	for i := range tools {
		t := &tools[i]
		ix.byName[strings.ToLower(t.Name)] = t
		for _, c := range t.Commands {
			if _, dup := ix.byCmd[strings.ToLower(c)]; !dup {
				ix.byCmd[strings.ToLower(c)] = t
			}
		}
	}
	return ix
}

// Match 는 명령 이름에 해당하는 카탈로그 항목이다(없으면 nil).
func (ix Index) Match(cmd string) *Tool {
	k := strings.ToLower(cmd)
	if t := ix.byCmd[k]; t != nil {
		return t
	}
	return ix.byName[k]
}

// Verdict 는 명령의 판정이다 — 카탈로그 상태, 없으면 local(./ 로컬 스크립트) 또는 unregistered(미등록).
func Verdict(cmd string, t *Tool) string {
	if t != nil {
		return t.Status
	}
	if strings.HasPrefix(cmd, "./") {
		return "local"
	}
	return "unregistered"
}

// command 는 도구를 대표하는 명령 이름이다 — 도구 이름과 같은 명령, 없으면 첫 명령, 그것도 없으면 도구 이름.
func command(t *Tool) string {
	for _, c := range t.Commands {
		if strings.EqualFold(c, t.Name) {
			return c
		}
	}
	if len(t.Commands) > 0 && t.Commands[0] != "" {
		return t.Commands[0]
	}
	return t.Name
}

// commandSet 은 도구의 명령 이름들을 / 로 이은 것이다(카탈로그 명령 목록은 정렬돼 있어 대표 이름이 앞에 온다는 보장이 없다).
func commandSet(t *Tool) string {
	var cs []string
	for _, c := range t.Commands {
		if c != "" {
			cs = append(cs, c)
		}
	}
	if len(cs) == 0 {
		return t.Name
	}
	return strings.Join(cs, "/")
}

// Blocked 는 막은 명령 하나와 그 사유다.
type Blocked struct {
	Command     string // 막은 명령 — 금지 도구면 명령 이름, 위험 인자면 "명령 패턴"(예 "git push --force")
	Tool        string
	Why         string
	Alternative string // 대신 쓸 명령(카탈로그 alternative 의 대표 명령)
	Args        string // 걸린 위험 인자 패턴(llmgw#110). 금지 도구로 막았으면 빈 값
}

// Forbidden 은 cmds(명령 이름) 중 카탈로그가 금지한 명령이다(입력 순서, 중복 없음). 인자를 모르므로 위험 인자는 보지 않는다.
func (ix Index) Forbidden(cmds []string) []Blocked {
	invs := make([]Invocation, len(cmds))
	for i, c := range cmds {
		invs[i] = Invocation{Name: c}
	}
	return ix.Blocks(invs)
}

// Blocks 는 명령 조각들 중 막을 것이다(입력 순서, 같은 명령·사유는 한 번).
// 금지 도구의 명령은 인자와 상관없이 막고, 금지가 아닌 도구는 DangerousArgs 패턴에 걸리는 인자와 함께 쓴 경우만 막는다(llmgw#110).
func (ix Index) Blocks(invs []Invocation) []Blocked {
	var out []Blocked
	seen := map[string]bool{}
	for _, v := range invs {
		t := ix.Match(v.Name)
		if t == nil {
			continue
		}
		if t.Status == Forbidden {
			if seen[v.Name] {
				continue
			}
			seen[v.Name] = true
			b := Blocked{Command: v.Name, Tool: t.Name, Why: oneLine(t.Why, 120)}
			if alt := ix.byName[strings.ToLower(t.Alternative)]; alt != nil {
				b.Alternative = command(alt)
			} else if t.Alternative != "" {
				b.Alternative = t.Alternative
			}
			out = append(out, b)
			continue
		}
		for _, pat := range DangerousHits(v.Args, t.DangerousArgs) {
			cmd := v.Name + " " + pat
			if seen[cmd] {
				continue
			}
			seen[cmd] = true
			out = append(out, Blocked{Command: cmd, Tool: t.Name, Why: "위험 인자 " + pat, Args: pat})
		}
	}
	return out
}

// DangerousHits 는 args 가 걸리는 patterns 다(patterns 순서). 패턴 문법은 Tool.DangerousArgs.
// "--" 뒤 인자는 옵션이 아니라 피연산자로 본다.
func DangerousHits(args, patterns []string) []string {
	if len(patterns) == 0 || len(args) == 0 {
		return nil
	}
	short := map[rune]bool{}
	long := map[string]bool{}
	var operands []string
	opts := true
	for _, a := range args {
		a = strings.Trim(a, `"'`)
		switch {
		case opts && a == "--":
			opts = false
		case opts && strings.HasPrefix(a, "--"):
			name, _, _ := strings.Cut(a, "=")
			long[name] = true
		case opts && len(a) > 1 && a[0] == '-' && isShortCluster(a[1:]):
			for _, r := range a[1:] {
				short[r] = true
			}
		default:
			operands = append(operands, a)
		}
	}
	var hits []string
	for _, pat := range patterns {
		toks := strings.Fields(pat)
		if len(toks) == 0 {
			continue
		}
		all := true
		for _, tok := range toks {
			if !tokenHit(tok, short, long, operands) {
				all = false
				break
			}
		}
		if all {
			hits = append(hits, strings.Join(toks, " "))
		}
	}
	return hits
}

func tokenHit(tok string, short map[rune]bool, long map[string]bool, operands []string) bool {
	switch {
	case strings.HasPrefix(tok, "--"):
		return long[tok]
	case len(tok) > 1 && tok[0] == '-' && isShortCluster(tok[1:]):
		for _, r := range tok[1:] {
			if !short[r] {
				return false
			}
		}
		return true
	}
	for _, o := range operands {
		if o == tok {
			return true
		}
		if ok, _ := path.Match(tok, o); ok {
			return true
		}
	}
	return false
}

// isShortCluster 는 "-rf" 의 "rf" 처럼 짧은 옵션 글자 묶음인지다(영문·숫자만).
func isShortCluster(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

// Notice 는 막은 도구 호출 대신 돌려줄 안내 문장이다(에이전트와 사람이 함께 읽는다).
func Notice(blocked []Blocked) string {
	var b strings.Builder
	b.WriteString("[llmgw 도구 정책] 금지 명령(또는 위험 인자)이 든 도구 호출이라 실행하지 않았습니다.")
	for _, x := range blocked {
		b.WriteString("\n- ")
		b.WriteString(x.Command)
		if x.Why != "" {
			b.WriteString(": ")
			b.WriteString(x.Why)
		}
		if x.Alternative != "" {
			b.WriteString(" (대신 ")
			b.WriteString(x.Alternative)
			b.WriteString(")")
		}
	}
	b.WriteString("\n그 명령·인자 없이 다른 방법으로 다시 진행하세요.")
	return b.String()
}

// GuideStats 는 지침에 들어간 항목 수다(콘솔 표시용).
type GuideStats struct {
	Recommended  int `json:"recommended"`
	Alternatives int `json:"alternatives"`
	Forbidden    int `json:"forbidden"`
	Dangerous    int `json:"dangerous"` // 위험 인자 패턴 수(llmgw#110)
	Omitted      int `json:"omitted"`   // GuideMax 때문에 줄인 권장 명령 수
	Bytes        int `json:"bytes"`
}

// BuildGuide 는 카탈로그로 에이전트 지침(마크다운)을 만든다. block 이면 금지 명령을 게이트웨이가 막는다는 문장을 더한다.
//
//   - 우선 사용: 권장이면서 반입·설치된 도구의 명령들(rg/ripgrep)
//   - 대체 규칙: 대체 권장 도구의 명령 → alternative 의 대표 명령(alternative 가 카탈로그에 있고 설치된 것만)
//   - 금지: 금지 도구의 명령과 사유
//   - 없는 도구: 직접 설치하지 말고 agent-missing 으로 기록
func BuildGuide(tools []Tool, block bool) (string, GuideStats) {
	ix := NewIndex(tools)
	var rec []string
	type rule struct{ from, to string }
	var rules []rule
	var forb []string
	var danger []string
	seenRec := map[string]bool{}
	for i := range tools {
		t := &tools[i]
		if t.Status != Forbidden {
			for _, pat := range t.DangerousArgs {
				if pat = strings.Join(strings.Fields(pat), " "); pat != "" {
					danger = append(danger, command(t)+" "+pat)
				}
			}
		}
		switch t.Status {
		case Recommended:
			if c := commandSet(t); t.Installed && !seenRec[c] {
				seenRec[c] = true
				rec = append(rec, c)
			}
		case PreferAlt:
			alt := ix.byName[strings.ToLower(t.Alternative)]
			if alt == nil || !alt.Installed {
				continue
			}
			for _, c := range t.Commands {
				rules = append(rules, rule{c, command(alt)})
			}
		case Forbidden:
			why := oneLine(t.Why, 80)
			for _, c := range t.Commands {
				if why != "" {
					forb = append(forb, c+"("+why+")")
				} else {
					forb = append(forb, c)
				}
			}
		}
	}
	sort.Strings(rec)
	sort.Slice(rules, func(i, j int) bool { return rules[i].from < rules[j].from })
	sort.Strings(forb)
	sort.Strings(danger)

	head := "## 셸 도구 정책 (llmgw)\n\n셸 명령을 실행할 때 아래 규칙을 따른다. 규칙은 llmgw 콘솔의 에이전트 도구 카탈로그에서 만든다.\n\n"
	var rulesLine, forbLine string
	if len(rules) > 0 {
		parts := make([]string, len(rules))
		for i, r := range rules {
			parts[i] = r.from + " → " + r.to
		}
		rulesLine = "- 대체 규칙: " + strings.Join(parts, ", ") + ". 왼쪽 명령 대신 오른쪽 도구를 쓴다.\n"
	}
	if len(forb) > 0 {
		forbLine = "- 금지: " + strings.Join(forb, ", ") + ". 이 명령은 실행하지 않는다."
		if block {
			forbLine += " 금지 명령이 든 도구 호출은 게이트웨이가 막는다."
		}
		forbLine += "\n"
	}
	var dangerLine string
	if len(danger) > 0 {
		dangerLine = "- 위험 인자: " + strings.Join(danger, ", ") + ". 이 인자와 함께 실행하지 않는다."
		if block {
			dangerLine += " 이런 도구 호출은 게이트웨이가 막는다."
		}
		dangerLine += "\n"
	}
	tail := "- 목록에 없는 도구가 필요하거나 command not found 가 나면 직접 설치(pip·npm·curl 내려받기 등)하지 않는다. " +
		"`agent-missing <binary|pypi|npm|system> <이름> [버전] [사유]` 로 기록하고 다른 방법으로 진행한다.\n"

	recLine := func(n int) string {
		if len(rec) == 0 {
			return ""
		}
		s := "- 우선 사용(반입·설치됨): " + strings.Join(rec[:n], ", ")
		if n < len(rec) {
			s += fmt.Sprintf(" 외 %d개", len(rec)-n)
		}
		return s + "\n"
	}
	n := len(rec)
	text := head + recLine(n) + rulesLine + forbLine + dangerLine + tail
	for len(text) > GuideMax && n > 0 {
		n--
		text = head + recLine(n) + rulesLine + forbLine + dangerLine + tail
	}
	if len(text) > GuideMax { // 대체·금지 목록만으로도 넘치면 자른다(카탈로그가 비정상적으로 큰 경우)
		text = truncateUTF8(text, GuideMax)
	}
	return text, GuideStats{Recommended: n, Alternatives: len(rules), Forbidden: len(forb), Dangerous: len(danger), Omitted: len(rec) - n, Bytes: len(text)}
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	return truncateUTF8(s, max-3) + "..."
}

func truncateUTF8(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && (s[max]&0xC0) == 0x80 {
		max--
	}
	return s[:max]
}
