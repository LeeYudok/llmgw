package gateway

import (
	"encoding/json"
	"strings"
)

// toolCallOutputs 는 Responses input 의 도구 호출 항목 type 과 그 결과 항목 type 이다.
var toolCallOutputs = map[string]string{
	"function_call":    "function_call_output",
	"custom_tool_call": "custom_tool_call_output",
}

// maxToolNameLen 은 chat 규칙의 함수 이름 길이 상한이다.
const maxToolNameLen = 64

// strictToolInput 은 responses_strict_tools provider 로 보낼 Responses input 배열을 chat 규칙에 맞춘다(llmgw#75).
// Upstage 는 input 을 chat 메시지로 바꿔 검증해서, OpenAI 는 받는 Codex 히스토리를 400 으로 거절한다.
//
//   - 도구 호출 이름의 [A-Za-z0-9_-] 밖 문자를 _ 로, 64자로 자른다(solar-pro4 가 지어낸 multi_tool_use.parallel).
//   - 연속된 도구 호출 묶음 바로 뒤에 각 호출의 output 을 모은다. 그 사이에 있던 메시지 등은 output 뒤로 밀린다.
//   - output 이 없는 호출은 "aborted" output 을 채운다.
//
// input 이 배열이 아니거나 고칠 것이 없으면 ok=false 로 원본을 그대로 쓰게 한다.
func strictToolInput(raw json.RawMessage) (json.RawMessage, bool) {
	var items []json.RawMessage
	if json.Unmarshal(raw, &items) != nil || len(items) == 0 {
		return nil, false
	}
	type head struct {
		Type   string `json:"type"`
		CallID string `json:"call_id"`
		Name   string `json:"name"`
	}
	heads := make([]head, len(items))
	outputAt := map[string]int{} // "<output type>\x00<call_id>" → 첫 output 위치
	for i, it := range items {
		json.Unmarshal(it, &heads[i])
		for _, ot := range toolCallOutputs {
			if heads[i].Type == ot {
				if _, dup := outputAt[ot+"\x00"+heads[i].CallID]; !dup {
					outputAt[ot+"\x00"+heads[i].CallID] = i
				}
			}
		}
	}
	isCall := func(i int) bool { _, ok := toolCallOutputs[heads[i].Type]; return ok }

	out := make([]json.RawMessage, 0, len(items))
	used := make([]bool, len(items))
	changed := false
	for i := 0; i < len(items); i++ {
		if used[i] {
			continue
		}
		if !isCall(i) {
			out = append(out, items[i])
			continue
		}
		j := i
		for j < len(items) && isCall(j) {
			j++
		}
		for k := i; k < j; k++ {
			it := items[k]
			if name := toolName(heads[k].Name); name != heads[k].Name {
				it = setField(it, "name", name)
				changed = true
			}
			out = append(out, it)
		}
		next := j // 원래 순서상 output 이 와야 할 자리
		for k := i; k < j; k++ {
			ot := toolCallOutputs[heads[k].Type]
			if at, ok := outputAt[ot+"\x00"+heads[k].CallID]; ok && !used[at] && at >= j {
				used[at] = true
				out = append(out, items[at])
				if at != next {
					changed = true
				}
				next++
				continue
			}
			out = append(out, mustJSON(map[string]string{"type": ot, "call_id": heads[k].CallID, "output": "aborted"}))
			changed = true
		}
		i = j - 1
	}
	if !changed {
		return nil, false
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, false
	}
	return b, true
}

// toolName 은 chat 규칙([A-Za-z0-9_-]{1,64})에 맞춘 도구 이름이다.
func toolName(name string) string {
	var b strings.Builder
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
		if b.Len() >= maxToolNameLen {
			break
		}
	}
	if b.Len() == 0 {
		return "_"
	}
	return b.String()
}

// setField 는 JSON 객체 하나의 key 를 v 로 바꾼 사본이다(객체가 아니면 그대로).
func setField(raw json.RawMessage, key string, v any) json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return raw
	}
	m[key] = mustJSON(v)
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return b
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
