package gateway

import (
	"encoding/json"

	"github.com/leeyudok/llmgw/mask"
)

// maskMessages 는 메시지를 복사해 가린다(호출자의 원본 slice 는 건드리지 않는다).
// 본문 외 필드(tool_calls·tool_call_id·name)는 보존하고, 도구 호출 인자(function.arguments)도 가린다(llmgw#86).
// content 가 파트 배열이면 텍스트 파트만 가리고 이미지 등 다른 파트는 원문 그대로 둔다(llmgw#100).
func maskMessages(m *mask.Masker, msgs []Message) ([]Message, int) {
	out := make([]Message, len(msgs))
	total := 0
	for i, msg := range msgs {
		if msg.Parts != nil {
			parts, n := maskParts(m, msg.Parts)
			msg.setParts(parts)
			total += n
		} else {
			c, n := m.Mask(msg.Content)
			msg.Content = c
			total += n
		}
		if len(msg.ToolCalls) > 0 {
			tc, k := maskToolCalls(m, msg.ToolCalls)
			msg.ToolCalls = tc
			total += k
		}
		out[i] = msg
	}
	return out, total
}

// maskToolCalls 는 tool_calls 배열의 function.arguments 문자열을 가린다. 형식을 모르면 원문을 그대로 둔다.
func maskToolCalls(m *mask.Masker, raw json.RawMessage) (json.RawMessage, int) {
	var calls []map[string]any
	if json.Unmarshal(raw, &calls) != nil {
		return raw, 0
	}
	total := 0
	for _, c := range calls {
		fn, _ := c["function"].(map[string]any)
		if args, ok := fn["arguments"].(string); ok {
			masked, n := m.Mask(args)
			fn["arguments"] = masked
			total += n
		}
	}
	if total == 0 {
		return raw, 0
	}
	b, err := json.Marshal(calls)
	if err != nil {
		return raw, 0
	}
	return b, total
}
