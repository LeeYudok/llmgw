package gateway

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// 요청 로그의 세션 식별자와 도구 호출 이름(llmgw#89).

// SessionHeader 는 앱이 대화·케이스 단위 식별자를 실어 보내는 요청 헤더다. request_logs.session 에 남는다.
const SessionHeader = "X-Session-Id"

// CodexSessionHeader 는 Codex 가 대화(thread) 식별자를 싣는 요청 헤더다(codex 0.166 `session-id`). SessionHeader 가
// 없을 때만 세션으로 쓴다(llmgw#107).
const CodexSessionHeader = "Session-Id"

// sessionOf 는 요청 헤더의 세션 식별자다 — SessionHeader 가 먼저, 없으면 CodexSessionHeader.
func sessionOf(h http.Header) string {
	if v := cleanSession(h.Get(SessionHeader)); v != "" {
		return v
	}
	return cleanSession(h.Get(CodexSessionHeader))
}

// sessionMax 는 세션 식별자 최대 바이트다(store.RequestLog.Session 컬럼 크기).
const sessionMax = 128

// toolCallsMax 는 도구 호출 이름 목록 최대 바이트다(store.RequestLog.ToolCalls 컬럼 크기).
const toolCallsMax = 512

// cleanSession 은 헤더 값을 로그에 남길 모양으로 다듬는다 — 앞뒤 공백·제어 문자 제거, UTF-8 경계에서 sessionMax 바이트로 자름.
func cleanSession(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(v, ""))
	v = strings.TrimSpace(v)
	if len(v) <= sessionMax {
		return v
	}
	n := sessionMax
	for n > 0 && !utf8.ValidString(v[:n]) {
		n--
	}
	return strings.TrimSpace(v[:n])
}

// chatToolNames 는 chat 요청 tools 배열의 도구 이름이다. function 은 function.name, 그 밖은 name 또는 type 을 쓴다.
func chatToolNames(raw json.RawMessage) []string {
	var tools []struct {
		Type     string `json:"type"`
		Name     string `json:"name"`
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &tools) != nil {
		return nil
	}
	names := make([]string, 0, len(tools))
	for _, t := range tools {
		n := strings.TrimSpace(t.Function.Name)
		if n == "" {
			n = strings.TrimSpace(t.Name)
		}
		if n == "" {
			n = strings.TrimSpace(t.Type)
		}
		if n != "" {
			names = append(names, n)
		}
	}
	return names
}

var (
	// textToolTag 는 본문에 도구 호출을 텍스트로 싣는 앱(예: aitop100 `<tool>{"name":"api",…}</tool>`)의 태그다.
	textToolTag = regexp.MustCompile(`(?s)<tool>\s*(\{.*?\})\s*</tool>`)
	// responsesToolLine 은 /v1/responses 출력의 function_call 을 요청 로그 본문으로 옮길 때 쓰는 머리줄이다(parseResponsesOutputItems).
	// responsesToolLine 의 둘째 묶음은 바로 다음 줄의 인자 JSON 이다.
	responsesToolLine = regexp.MustCompile(`\[도구 호출: ([^\]\n]+)\](?:\n([^\n]*))?`)
)

// toolCall 은 응답 안 도구 호출 하나 — 이름과 인자 원문(JSON 문자열, 없으면 빈 값)이다.
type toolCall struct {
	Name string
	Args string
}

// parseToolCalls 는 응답이 부른 도구 호출을 순서대로 꺼낸다. 네이티브 tool_calls 가 있으면 그것을 쓰고,
// 없으면 본문의 텍스트 태그(<tool>{…}</tool>, 객체 전체가 인자)·Responses 도구 호출 머리줄을 찾는다.
// 요청 로그(tool_calls·commands·policy)와 도구 정책 막기(blockChatResponse·chatBlockFilter)가 같은 이 결과를 본다(llmgw#153).
func parseToolCalls(resp *Response) []toolCall {
	if resp == nil {
		return nil
	}
	if out := nativeToolCalls(resp.ToolCalls); len(out) > 0 {
		return out
	}
	return contentToolCalls(resp.Content)
}

// nativeToolCalls 는 응답 tool_calls 원문(OpenAI 배열)의 도구 호출이다. 이름이 비면 type 을 쓴다. 읽을 수 없으면 없다.
func nativeToolCalls(raw json.RawMessage) []toolCall {
	if len(raw) == 0 {
		return nil
	}
	var calls []struct {
		Type     string `json:"type"`
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &calls) != nil {
		return nil
	}
	var out []toolCall
	for _, c := range calls {
		n := c.Function.Name
		if n == "" {
			n = c.Type
		}
		out = append(out, toolCall{Name: n, Args: c.Function.Arguments})
	}
	return out
}

// contentToolCalls 는 본문의 텍스트 태그(<tool>{…}</tool>) 호출을 모두 찾은 뒤 Responses 도구 호출 머리줄을 찾는다.
func contentToolCalls(content string) []toolCall {
	if content == "" {
		return nil
	}
	var out []toolCall
	for _, m := range textToolTag.FindAllStringSubmatch(content, -1) {
		var t struct {
			Name string `json:"name"`
		}
		if json.Unmarshal([]byte(m[1]), &t) == nil {
			out = append(out, toolCall{Name: t.Name, Args: m[1]})
		}
	}
	for _, m := range responsesToolLine.FindAllStringSubmatch(content, -1) {
		out = append(out, toolCall{Name: m[1], Args: m[2]})
	}
	return out
}

// contentToolMarkers 는 contentToolCalls 가 읽는 두 모양의 고정 머리다 — 이 글이 없으면 본문 도구 호출도 없다.
// 막기는 첫 머리부터 지우고(비스트림), 스트림은 모은 본문에 머리가 나타난 줄부터 모아 판정한다(llmgw#153).
var contentToolMarkers = []string{"<tool>", "[도구 호출: "}

// contentToolMarkerMax 는 contentToolMarkers 중 가장 긴 머리의 바이트 수다(조각 경계에 걸친 머리를 찾을 때 겹쳐 볼 길이).
const contentToolMarkerMax = len("[도구 호출: ")

// contentToolStart 는 본문에서 첫 도구 호출 머리의 자리다(없으면 -1).
func contentToolStart(content string) int {
	start := -1
	for _, m := range contentToolMarkers {
		if i := strings.Index(content, m); i >= 0 && (start < 0 || i < start) {
			start = i
		}
	}
	return start
}

// toolCallNames 는 응답이 부른 도구 이름을 호출 순서대로 쉼표로 이은 것이다(같은 도구를 두 번 부르면 두 번 적는다).
// 이름 안의 쉼표·공백은 지우고, 전체는 toolCallsMax 안에 들어가는 이름까지만 남긴다.
func toolCallNames(resp *Response) string {
	calls := parseToolCalls(resp)
	names := make([]string, 0, len(calls))
	for _, c := range calls {
		names = append(names, c.Name)
	}
	return joinNames(names, toolCallsMax)
}

// joinNames 는 이름들을 쉼표로 잇는다. 이름 안의 쉼표·공백·제어 문자는 지우고 max 바이트 안에 들어가는 것까지만 남긴다.
func joinNames(names []string, max int) string {
	var b strings.Builder
	for _, n := range names {
		n = strings.Map(func(r rune) rune {
			if r == ',' || unicode.IsSpace(r) || unicode.IsControl(r) {
				return -1
			}
			return r
		}, strings.ToValidUTF8(n, ""))
		if n == "" {
			continue
		}
		if b.Len() > 0 {
			if b.Len()+1+len(n) > max {
				break
			}
			b.WriteByte(',')
		} else if len(n) > max {
			break
		}
		b.WriteString(n)
	}
	return b.String()
}
