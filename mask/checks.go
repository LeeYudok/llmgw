package mask

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// 기본 규칙의 일치 검사와 공개 연락처 표시(llmgw#134). 운영 요청 로그 실측(2026-11-13~14, 5,000행)에서 본 오탐을 줄인다 —
// 임베딩 벡터의 소수 자리가 카드번호로, 사업자등록번호가 계좌번호로, 분기보고서 법인등록번호가 주민번호로 잡혔고,
// 전화·이메일 대부분은 대표 전화·기자 이메일 같은 공개 연락처였다.
// 검사는 지금 글(text, 앞 규칙이 가린 자리는 자리표시)과 일치 위치를 받아 앞뒤 문맥까지 본다.

const (
	corpCueWindow   = 60 // 주민번호 일치 앞에서 법인 단서를 찾는 글자 수
	publicCueWindow = 30 // 전화·이메일 일치 앞에서 공개 연락처 단서를 찾는 글자 수
)

// cardCheck 는 Luhn 이 맞고, 바로 앞 글자가 '.'·숫자가 아니며, 바로 뒤 글자가 숫자가 아닐 때만 카드번호로 본다 —
// 임베딩 벡터의 소수 자리(0.0123456789012347)나 더 긴 숫자열의 일부는 가리지 않는다.
func cardCheck(text string, start, end int) bool {
	if start > 0 {
		if c := text[start-1]; c == '.' || isDigit(c) {
			return false
		}
	}
	if end < len(text) && isDigit(text[end]) {
		return false
	}
	return luhnValid(text[start:end])
}

// accountCheck 는 숫자 합계가 10~16자리일 때 계좌번호로 본다. 다만 정확히 3-2-5 자리이고 사업자등록번호 검증식이 맞으면
// 사업자등록번호로 보고 가리지 않는다(검증식이 틀린 3-2-5 는 계좌와 구분할 수 없어 그대로 가린다).
func accountCheck(text string, start, end int) bool {
	v := text[start:end]
	d := digits(v)
	if len(d) < 10 || len(d) > 16 {
		return false
	}
	return !(hyphenGroups(v, 3, 2, 5) && bizRegValid(d))
}

// rrnCheck 는 13자리가 법인등록번호 검증식은 맞고 주민·외국인등록번호 검증식은 틀리며, 일치 앞 60자 안에 법인 단서가 있으면
// 법인등록번호로 보고 가리지 않는다(분기보고서 계열회사 표 등). 단서 없이 검증식만으로는 빼지 않는다 — 2020-10 이후
// 발급한 주민번호는 뒷자리가 임의라 법인 검증식이 우연히 맞을 수 있다(놓침을 오탐보다 무겁게 본다).
func rrnCheck(text string, start, end int) bool {
	d := digits(text[start:end])
	if len(d) != 13 || !corpRegValid(d) || rrnValid(d) {
		return true
	}
	return !corpCue(tailRunes(text[:start], corpCueWindow))
}

// corpCues 는 법인등록번호 앞에 오는 법인·회사 단서다. "회사" 는 주식회사·유한회사·계열회사를 함께 맞춘다.
var corpCues = []string{"법인", "회사", "(주)", "㈜"}

// ynCell 은 공시 표의 Y/N 칸(상장 여부 등) 바로 뒤에 번호가 오는 모양이다 — "… 주식회사 3 Y 1101111234569".
var ynCell = regexp.MustCompile(`(?:^|[\s|,])[YN][\s|,]*$`)

func corpCue(before string) bool {
	for _, c := range corpCues {
		if strings.Contains(before, c) {
			return true
		}
	}
	return ynCell.MatchString(before)
}

// publicCues 는 공개 연락처 앞에 오는 단서다. 공백을 뺀 소문자로 비교한다 — "대표 전화"·"대표전화"·"FAX" 가 모두 맞는다.
var publicCues = []string{"대표전화", "대표번호", "대표연락처", "대표이메일", "대표메일", "고객센터", "콜센터", "문의", "팩스", "fax", "기자", "제보"}

// publicContact 는 전화·이메일 일치 앞 30자 안에 공개 연락처 단서가 있는지 본다. 표시만 한다 — 가리기는 그대로다.
// before 는 같은 규칙의 앞 일치 뒤부터의 글이고, 그 안에 앞 규칙의 자리표시([REDACTED:…])가 있으면 그 뒤만 본다 —
// 단서는 바로 뒤 연락처 하나에만 붙는다("대표 전화 : 02-… 담당 010-…" 의 담당 번호는 공개가 아니다).
func publicContact(before string) bool {
	ctx := tailRunes(before, publicCueWindow)
	if i := strings.LastIndex(ctx, "[REDACTED:"); i >= 0 {
		j := strings.IndexByte(ctx[i:], ']')
		if j < 0 {
			return false
		}
		ctx = ctx[i+j+1:]
	}
	ctx = strings.ToLower(strings.Join(strings.Fields(ctx), ""))
	for _, c := range publicCues {
		if strings.Contains(ctx, c) {
			return true
		}
	}
	return false
}

// bizRegValid 는 사업자등록번호(10자리) 검증식이다 — 앞 9자리에 가중치 1,3,7,1,3,7,1,3,5 를 곱해 더하고, 9번째 자리×5 의
// 십의 자리(⌊d9×5/10⌋)를 한 번 더 더한 합의 10 보수((10 - 합%10) % 10)가 10번째 자리다.
func bizRegValid(d string) bool {
	if len(d) != 10 {
		return false
	}
	w := [9]int{1, 3, 7, 1, 3, 7, 1, 3, 5}
	sum := 0
	for i, x := range w {
		sum += int(d[i]-'0') * x
	}
	sum += int(d[8]-'0') * 5 / 10
	return (10-sum%10)%10 == int(d[9]-'0')
}

// corpRegValid 는 법인등록번호(13자리) 검증식이다 — 앞 12자리에 가중치 1,2 를 번갈아 곱해 더한 합의 10 보수가 13번째 자리다.
func corpRegValid(d string) bool {
	if len(d) != 13 {
		return false
	}
	sum := 0
	for i := 0; i < 12; i++ {
		sum += int(d[i]-'0') * (1 + i%2)
	}
	return (10-sum%10)%10 == int(d[12]-'0')
}

// rrnValid 는 주민등록번호(13자리) 검증식이다 — 앞 12자리에 가중치 2,3,4,5,6,7,8,9,2,3,4,5 를 곱해 더한 합으로
// (11 - 합%11) % 10 이 13번째 자리다. 7번째 자리가 5~8(외국인)이면 외국인등록번호의 옛 검증식 (13 - 합%11) % 10 도 받는다.
// 2020-10 이후 발급한 주민번호는 검증식이 없다 — 거짓이어도 주민번호일 수 있다.
func rrnValid(d string) bool {
	if len(d) != 13 {
		return false
	}
	w := [12]int{2, 3, 4, 5, 6, 7, 8, 9, 2, 3, 4, 5}
	sum := 0
	for i, x := range w {
		sum += int(d[i]-'0') * x
	}
	last := int(d[12] - '0')
	if (11-sum%11)%10 == last {
		return true
	}
	return d[6] >= '5' && d[6] <= '8' && (13-sum%11)%10 == last
}

// hyphenGroups 는 v 가 하이픈으로만 나뉜 묶음이고 묶음 길이가 차례로 lens 와 같은지 본다.
func hyphenGroups(v string, lens ...int) bool {
	parts := strings.Split(v, "-")
	if len(parts) != len(lens) {
		return false
	}
	for i, p := range parts {
		if len(p) != lens[i] {
			return false
		}
	}
	return true
}

// tailRunes 는 s 의 끝 n 글자다.
func tailRunes(s string, n int) string {
	i := len(s)
	for ; n > 0 && i > 0; n-- {
		_, size := utf8.DecodeLastRuneInString(s[:i])
		i -= size
	}
	return s[i:]
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }
