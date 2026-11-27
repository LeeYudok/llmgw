// Package mask 는 provider 로 보내기 전에 프롬프트의 개인정보·비밀값을 가리는 규칙이다.
package mask

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// Config 는 프롬프트 마스킹 규칙이다. 가린 값은 [REDACTED:<종류>] 로 바뀌고 원문은 어디에도 남지 않는다.
// passthrough 요청 본문(파일 등)은 형식을 알 수 없어 가리지 않는다.
type Config struct {
	External bool              `toml:"external" yaml:"external"` // external provider 로 보내는 요청을 가린다
	Kinds    []string          `toml:"kinds" yaml:"kinds"`       // 쓸 기본 패턴(rrn, card, phone, account, email, secret). 비우면 전부
	Custom   map[string]string `toml:"custom" yaml:"custom"`     // 추가 패턴: 이름 → 정규식(RE2)
}

// 기본 마스킹 패턴. 순서가 중요하다 — 주민번호·카드·전화번호를 먼저 가려야 계좌번호 패턴이 그 일부를 잘못 먹지 않는다.
// check 는 일치 하나를 가릴지 정한다 — 앞뒤 문맥을 볼 수 있게 지금 글 전체와 일치 위치를 받는다(nil 이면 정규식만으로 판단).
// public 은 가리는 자리가 공개 연락처로 보이는지 표시만 한다(가리기는 그대로, Finding.Public).
// 오탐 제외(llmgw#134): 카드는 소수 자리·더 긴 숫자열, 계좌는 검증식이 맞는 사업자등록번호(3-2-5), 주민번호는 법인 단서가 있는
// 법인등록번호를 가리지 않는다. 각 조건은 checks.go 의 검사 함수에 적는다.
var defaultMaskKinds = []kindRule{
	// 주민등록번호·외국인등록번호: YYMMDD-[1-8]NNNNNN (하이픈·공백 생략 가능)
	{"rrn", regexp.MustCompile(`\b\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])[-\s]?[1-8]\d{6}\b`), rrnCheck, nil},
	// 카드번호: 16자리(4자리씩 하이픈·공백 구분 가능) + Luhn 검사
	{"card", regexp.MustCompile(`\b\d{4}[-\s]?\d{4}[-\s]?\d{4}[-\s]?\d{4}\b`), cardCheck, nil},
	// 휴대전화·유선전화
	{"phone", regexp.MustCompile(`\b(?:01[016789]|02|0[3-6][1-5]|070)[-\s]?\d{3,4}[-\s]?\d{4}\b`), nil, publicContact},
	// 계좌번호: 하이픈으로 3~4 묶음, 숫자 합계 10~16자리(날짜·시각 같은 짧은 숫자열은 제외).
	// Luhn 이 맞지 않는 4-4-4-4 숫자열도 여기서 통째로 가린다(오타 난 카드번호일 수 있어 넓게 가리는 쪽을 택한다).
	{"account", regexp.MustCompile(`\b\d{2,6}-\d{2,6}-\d{2,7}(?:-\d{1,6})?\b`), accountCheck, nil},
	{"email", regexp.MustCompile(`\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b`), nil, publicContact},
	// API 키·토큰: OpenAI(sk-), Upstage(up_), AWS access key, Bearer 토큰
	{"secret", regexp.MustCompile(`\b(?:sk-[A-Za-z0-9_-]{20,}|up_[A-Za-z0-9]{20,}|AKIA[0-9A-Z]{16})\b|Bearer\s+[A-Za-z0-9._~+/-]{20,}=*`), nil, nil},
}

// kindRule 은 기본 마스킹 규칙 하나다.
type kindRule struct {
	name   string
	re     *regexp.Regexp
	check  func(text string, start, end int) bool // text[start:end] 를 가릴지. text 는 지금 글 전체(앞 규칙이 가린 자리는 자리표시). nil 이면 정규식만
	public func(before string) bool               // 일치 앞 글(같은 규칙의 앞 일치 뒤부터)로 보아 공개 연락처인가(표시만). nil 이면 false
}

// Kinds 는 기본 제공 마스킹 패턴 이름이다.
func Kinds() []string {
	out := make([]string, 0, len(defaultMaskKinds))
	for _, k := range defaultMaskKinds {
		out = append(out, k.name)
	}
	return out
}

type maskRule struct {
	name   string
	re     *regexp.Regexp
	check  func(text string, start, end int) bool // kindRule.check 와 같다(추가 패턴은 nil)
	public func(before string) bool               // kindRule.public 과 같다(추가 패턴은 nil)
	custom bool                                   // 설정의 추가 패턴(mask.custom)이면 true
}

// Masker 는 프롬프트의 개인정보·비밀값을 [REDACTED:<종류>] 로 바꾼다. 되돌릴 수 없다(원문은 보관하지 않는다).
type Masker struct{ rules []maskRule }

// New 는 c 의 기본 패턴·추가 패턴으로 Masker 를 만든다. 추가 패턴 정규식이 틀리면 에러다.
func New(c Config) (*Masker, error) {
	want := map[string]bool{}
	for _, k := range c.Kinds {
		want[k] = true
	}
	m := &Masker{}
	for _, k := range defaultMaskKinds {
		if len(want) == 0 || want[k.name] {
			m.rules = append(m.rules, maskRule{name: k.name, re: k.re, check: k.check, public: k.public})
		}
	}
	names := make([]string, 0, len(c.Custom))
	for name := range c.Custom {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		re, err := regexp.Compile(c.Custom[name])
		if err != nil {
			return nil, fmt.Errorf("mask.custom %s: %w", name, err)
		}
		m.rules = append(m.rules, maskRule{name: name, re: re, custom: true})
	}
	return m, nil
}

// Rules 는 이 Masker 가 적용하는 규칙 이름이다 — 기본 종류(적용 순서)와 추가 패턴(이름순).
func (m *Masker) Rules() (kinds, custom []string) {
	kinds, custom = []string{}, []string{}
	for _, r := range m.rules {
		if r.custom {
			custom = append(custom, r.name)
		} else {
			kinds = append(kinds, r.name)
		}
	}
	return kinds, custom
}

// Finding 은 Mask 가 가리는 자리 하나다. 위치는 원문 기준이다.
type Finding struct {
	Kind      string `json:"kind"`  // 규칙 이름(기본 종류 또는 추가 패턴 이름) — 자리표시 [REDACTED:<Kind>] 의 그 이름
	Start     int    `json:"start"` // 원문 바이트 위치 [Start, End)
	End       int    `json:"end"`
	RuneStart int    `json:"rune_start"` // 원문 글자(코드 포인트) 위치 [RuneStart, RuneEnd) — 화면 강조용
	RuneEnd   int    `json:"rune_end"`
	Text      string `json:"text"`             // 원문에서 가리는 값
	Public    bool   `json:"public,omitempty"` // 공개 연락처로 보인다(대표 전화·기자 이메일 등 앞 문맥 단서, llmgw#134). 표시용 — 가리기는 그대로
}

// Mask 는 s 를 가린 결과와 가린 건수를 돌려준다.
func (m *Masker) Mask(s string) (string, int) {
	out, found := m.apply(s)
	return out, len(found)
}

// Detect 는 Mask 가 s 에서 가리는 자리를 원문 위치로 돌려준다(시작 위치 순). 규칙·검증·적용 순서·겹침 처리는 Mask 와 같다 —
// 둘 다 apply 하나로 계산한다.
func (m *Masker) Detect(s string) []Finding {
	_, found := m.Scan(s)
	return found
}

// Scan 은 Mask 결과와 Detect 결과를 한 번에 돌려준다.
func (m *Masker) Scan(s string) (string, []Finding) {
	out, found := m.apply(s)
	sort.SliceStable(found, func(i, j int) bool {
		if found[i].Start != found[j].Start {
			return found[i].Start < found[j].Start
		}
		return found[i].End < found[j].End
	})
	runeOffsets(s, found)
	return out, found
}

// piece 는 규칙을 차례로 적용하는 동안의 "지금 글" 한 조각이다 — 원문 그대로인 조각이거나 앞 규칙이 넣은 자리표시다.
type piece struct {
	text       string
	start, end int  // 원문 바이트 범위. 자리표시면 그것이 가린 원문 범위
	orig       bool // text == 원문[start:end]
}

// apply 는 규칙을 순서대로 하나씩 적용한다. 규칙마다 지금 글(앞 규칙이 가린 결과)에서 겹치지 않는 왼쪽부터의 일치를 찾아
// 검증(check — 지금 글과 일치 위치로 앞뒤 문맥까지 본다)을 통과한 것만 [REDACTED:<이름>] 으로 바꾼다 — 앞 규칙이 가린 자리는
// 뒤 규칙이 다시 보지 않는다(자리표시에는 숫자가 없다). 일치마다 원문 위치와 공개 연락처 표시(public — 지금 글에서 앞 검출 뒤의
// 앞 문맥으로 판단)를 함께 적는다.
// 글자 위치(RuneStart·RuneEnd)는 비워 둔다(Scan 이 채운다).
func (m *Masker) apply(s string) (string, []Finding) {
	cur := s
	var pieces []piece // 처음 바뀔 때 만든다 — 대부분의 글은 아무 규칙에도 걸리지 않는다
	var found []Finding
	for _, r := range m.rules {
		locs := r.re.FindAllStringIndex(cur, -1)
		if len(locs) == 0 {
			continue
		}
		spans := locs[:0]
		var public []bool // spans 와 같은 순서. public 규칙이 없으면 nil
		prevEnd := 0      // 이 규칙의 앞 일치 끝 — 공개 단서는 그 뒤에서만 찾는다(앞 연락처의 단서를 물려받지 않게)
		for _, a := range locs {
			if r.check == nil || r.check(cur, a[0], a[1]) {
				spans = append(spans, a)
				if r.public != nil {
					public = append(public, r.public(cur[prevEnd:a[0]]))
				}
				prevEnd = a[1]
			}
		}
		if len(spans) == 0 {
			continue
		}
		if pieces == nil {
			pieces = []piece{{text: s, start: 0, end: len(s), orig: true}}
		}
		pieces, found = replaceSpans(s, pieces, spans, public, r.name, found)
		var b strings.Builder
		b.Grow(len(cur))
		for _, p := range pieces {
			b.WriteString(p.text)
		}
		cur = b.String()
	}
	return cur, found
}

// replaceSpans 는 지금 글의 구간들(겹치지 않고 오름차순)을 자리표시 조각으로 바꾼 새 조각 목록과, 그 구간의 원문 위치를 덧붙인 found 를 돌려준다.
// public 은 구간마다 공개 연락처 표시다(nil 이면 전부 false). 구간이 오름차순이라 조각을 앞에서부터 한 번만 훑는다.
func replaceSpans(s string, pieces []piece, spans [][]int, public []bool, name string, found []Finding) ([]piece, []Finding) {
	c := cursor{pieces: pieces}
	ph := "[REDACTED:" + name + "]"
	out := make([]piece, 0, len(pieces)+2*len(spans))
	pos := 0 // 지금 글에서 아직 옮기지 않은 첫 위치
	for i, a := range spans {
		out = c.keep(out, pos, a[0])
		start := c.origStart(a[0], len(s))
		end := start
		if a[1] > a[0] {
			end = c.origEnd(a[1])
		}
		out = append(out, piece{text: ph, start: start, end: end})
		found = append(found, Finding{Kind: name, Start: start, End: end, Text: s[start:end], Public: public != nil && public[i]})
		pos = a[1]
	}
	out = c.keep(out, pos, math.MaxInt)
	return out, found
}

// cursor 는 조각 목록을 앞으로만 움직이며 지금 글 위치를 조각·원문 위치로 옮긴다. seek 에 주는 위치는 줄지 않아야 한다.
type cursor struct {
	pieces []piece
	i, off int // pieces[i] 는 지금 글 off 에서 시작한다
}

// seek 은 위치 x 를 담은 조각으로 간다(x 가 글 끝이면 i == len(pieces)).
func (c *cursor) seek(x int) {
	for c.i < len(c.pieces) && c.off+len(c.pieces[c.i].text) <= x {
		c.off += len(c.pieces[c.i].text)
		c.i++
	}
}

// origStart 는 지금 글 위치 x 를 원문 위치로 옮긴다. 자리표시 안쪽이면 그 자리표시가 가린 원문 범위의 시작이다.
func (c *cursor) origStart(x, total int) int {
	c.seek(x)
	if c.i == len(c.pieces) {
		return total
	}
	if p := c.pieces[c.i]; p.orig {
		return p.start + x - c.off
	}
	return c.pieces[c.i].start
}

// origEnd 는 지금 글의 구간 끝 y(y > 0)를 원문 위치로 옮긴다. 자리표시 안쪽이면 그 자리표시가 가린 원문 범위의 끝이다.
func (c *cursor) origEnd(y int) int {
	c.seek(y - 1)
	if p := c.pieces[c.i]; p.orig {
		return p.start + y - c.off
	}
	return c.pieces[c.i].end
}

// keep 은 지금 글 [x, y) 를 덮는 조각들을 잘라 out 에 붙인다. 커서는 x 를 담은 조각까지만 움직인다.
func (c *cursor) keep(out []piece, x, y int) []piece {
	c.seek(x)
	for i, off := c.i, c.off; i < len(c.pieces) && off < y; i++ {
		p := c.pieces[i]
		lo, hi := max(x, off)-off, min(y, off+len(p.text))-off
		if lo < hi {
			q := piece{text: p.text[lo:hi], start: p.start, end: p.end}
			if p.orig {
				q.start, q.end, q.orig = p.start+lo, p.start+hi, true
			}
			out = append(out, q)
		}
		off += len(p.text)
	}
	return out
}

// runeOffsets 는 found(Start 순)의 바이트 위치를 글자 위치로 바꿔 채운다. 원문을 한 번만 훑는다.
func runeOffsets(s string, found []Finding) {
	if len(found) == 0 {
		return
	}
	pos := make([]int, 0, 2*len(found))
	for _, f := range found {
		pos = append(pos, f.Start, f.End)
	}
	sort.Ints(pos)
	idx := make(map[int]int, len(pos))
	b, n := 0, 0
	for _, p := range pos {
		if _, ok := idx[p]; ok {
			continue
		}
		n += utf8.RuneCountInString(s[b:p])
		b = p
		idx[p] = n
	}
	for i := range found {
		found[i].RuneStart, found[i].RuneEnd = idx[found[i].Start], idx[found[i].End]
	}
}

func digits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// luhnValid 는 카드번호 체크섬(Luhn)을 확인해 우연히 16자리인 숫자열을 걸러낸다.
func luhnValid(s string) bool {
	d := digits(s)
	sum := 0
	for i := len(d) - 1; i >= 0; i-- {
		v := int(d[i] - '0')
		if (len(d)-1-i)%2 == 1 {
			v *= 2
			if v > 9 {
				v -= 9
			}
		}
		sum += v
	}
	return len(d) > 0 && sum%10 == 0
}
