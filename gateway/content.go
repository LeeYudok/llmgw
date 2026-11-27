package gateway

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/leeyudok/llmgw/mask"
)

// 멀티모달 content 배열(llmgw#100).
//
// OpenAI chat 메시지의 content 는 문자열이거나 파트 배열이다:
//
//	[{"type":"text","text":"이 영수증 읽어줘"},{"type":"image_url","image_url":{"url":"data:image/jpeg;base64,..."}}]
//
// 배열이면 파트 원문을 Message.Parts 에 두고 provider 로는 그 원문을 그대로 보낸다. 텍스트 파트만 마스킹으로 고칠 수 있다.
// Message.Content 에는 텍스트 파트를 줄바꿈으로 이은 글과 자리표시([image] 등)를 둔다 — 요청 로그·콘솔처럼 글만 보는 곳이 쓰며,
// base64 원문은 들어가지 않는다.

// ContentPart 는 content 배열의 파트 하나다. Raw 는 호출자가 보낸 원문이고 provider 에는 이것을 보낸다.
// Text 는 type 이 "text" 인 파트의 글이다(다른 파트는 비어 있다).
type ContentPart struct {
	Type string
	Text string
	Raw  json.RawMessage
}

// MarshalJSON 은 원문을 그대로 낸다. 원문이 없으면(코드에서 만든 파트) type·text 만으로 만든다.
func (p ContentPart) MarshalJSON() ([]byte, error) {
	if len(p.Raw) > 0 {
		return p.Raw, nil
	}
	return json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{p.Type, p.Text})
}

// withText 는 텍스트 파트의 글을 s 로 바꾼 사본이다. 원문의 다른 키(cache_control 등)는 남긴다.
func (p ContentPart) withText(s string) ContentPart {
	obj := map[string]json.RawMessage{}
	if json.Unmarshal(p.Raw, &obj) != nil || obj == nil {
		obj = map[string]json.RawMessage{}
	}
	t, _ := json.Marshal(p.Type)
	obj["type"] = t
	txt, _ := json.Marshal(s)
	obj["text"] = txt
	raw, err := json.Marshal(obj)
	if err != nil {
		raw = nil // MarshalJSON 이 type·text 로 다시 만든다
	}
	return ContentPart{Type: p.Type, Text: s, Raw: raw}
}

// messageText 는 문자열 content 메시지의 직렬화 모양이다. 필드·순서·태그가 바뀌면 provider 로 가는 본문과 캐시 키가 바뀐다.
type messageText struct {
	Role       string          `json:"role"`
	Content    string          `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// messageParts 는 파트 배열 content 메시지의 직렬화 모양이다.
type messageParts struct {
	Role       string          `json:"role"`
	Content    []ContentPart   `json:"content"`
	ToolCalls  json.RawMessage `json:"tool_calls,omitempty"`
	ToolCallID string          `json:"tool_call_id,omitempty"`
	Name       string          `json:"name,omitempty"`
}

// MarshalJSON 은 Parts 가 있으면 content 를 파트 배열로, 없으면 지금까지처럼 문자열로 낸다.
// 안쪽은 HTML 이스케이프 없이 만든다 — 바깥 인코더가 자기 설정(json.Marshal 은 이스케이프, SetEscapeHTML(false) 는 그대로)대로
// 다시 다듬으므로, 어느 쪽에서 불러도 예전 구조체 직렬화와 같은 바이트가 나온다.
func (m Message) MarshalJSON() ([]byte, error) {
	var v any
	if m.Parts != nil {
		v = messageParts{Role: m.Role, Content: m.Parts, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Name: m.Name}
	} else {
		v = messageText{Role: m.Role, Content: m.Content, ToolCalls: m.ToolCalls, ToolCallID: m.ToolCallID, Name: m.Name}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// UnmarshalJSON 은 content 가 문자열·null·누락이면 Content 에, 파트 배열이면 Parts 에 담는다. 그 밖의 모양은 거절한다.
func (m *Message) UnmarshalJSON(b []byte) error {
	if string(bytes.TrimSpace(b)) == "null" {
		return nil
	}
	var w struct {
		Role       string          `json:"role"`
		Content    json.RawMessage `json:"content"`
		ToolCalls  json.RawMessage `json:"tool_calls"`
		ToolCallID string          `json:"tool_call_id"`
		Name       string          `json:"name"`
	}
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	*m = Message{Role: w.Role, ToolCalls: w.ToolCalls, ToolCallID: w.ToolCallID, Name: w.Name}
	c := bytes.TrimSpace(w.Content)
	switch {
	case len(c) == 0 || string(c) == "null":
		return nil
	case c[0] == '"':
		return json.Unmarshal(c, &m.Content)
	case c[0] == '[':
		parts, err := parseParts(c)
		if err != nil {
			return err
		}
		m.setParts(parts)
		return nil
	}
	return fmt.Errorf("messages.content 는 문자열·null·파트 배열이어야 함")
}

// parseParts 는 content 배열을 파트로 읽는다. 파트마다 객체여야 하고 type 이 있어야 하며, text 파트는 text 가 문자열이어야 한다.
func parseParts(raw []byte) ([]ContentPart, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, err
	}
	parts := make([]ContentPart, 0, len(items))
	for i, it := range items {
		it = bytes.TrimSpace(it)
		if len(it) == 0 || it[0] != '{' {
			return nil, fmt.Errorf("messages.content[%d] 는 객체여야 함", i)
		}
		var p struct {
			Type string          `json:"type"`
			Text json.RawMessage `json:"text"`
		}
		if err := json.Unmarshal(it, &p); err != nil {
			return nil, fmt.Errorf("messages.content[%d]: %v", i, err)
		}
		if p.Type == "" {
			return nil, fmt.Errorf("messages.content[%d].type 이 없음", i)
		}
		part := ContentPart{Type: p.Type, Raw: it}
		if p.Type == "text" {
			if err := json.Unmarshal(p.Text, &part.Text); err != nil || len(bytes.TrimSpace(p.Text)) == 0 || p.Text[0] != '"' {
				return nil, fmt.Errorf("messages.content[%d].text 는 문자열이어야 함", i)
			}
		}
		parts = append(parts, part)
	}
	return parts, nil
}

// setParts 는 파트를 넣고 Content 를 그 글 요약으로 맞춘다.
func (m *Message) setParts(parts []ContentPart) {
	m.Parts = parts
	m.Content = partsText(parts)
}

// partsText 는 파트를 글로 잇는다. 텍스트 파트는 글 그대로, 다른 파트는 자리표시([image] 등)다.
func partsText(parts []ContentPart) string {
	var sb strings.Builder
	for i, p := range parts {
		if i > 0 {
			sb.WriteByte('\n')
		}
		if p.Type == "text" {
			sb.WriteString(p.Text)
			continue
		}
		if ph := mediaPlaceholder(p.Type); ph != "" {
			sb.WriteString(ph)
			continue
		}
		typ := p.Type
		if len(typ) > 32 {
			typ = typ[:32]
		}
		sb.WriteString("[" + typ + "]")
	}
	return sb.String()
}

// mediaPlaceholder 는 이미지·음성·파일 파트(chat·Responses 이름 모두)의 자리표시다. 그 밖이면 "".
func mediaPlaceholder(typ string) string {
	switch typ {
	case "image_url", "input_image", "image":
		return "[image]"
	case "input_audio", "audio":
		return "[audio]"
	case "file", "input_file":
		return "[file]"
	}
	return ""
}

// maskParts 는 텍스트 파트만 가린다. 바뀐 파트가 있을 때만 새 slice 를 만든다(호출자의 원본은 건드리지 않는다).
func maskParts(m *mask.Masker, parts []ContentPart) ([]ContentPart, int) {
	var out []ContentPart
	total := 0
	for i, p := range parts {
		if p.Type != "text" {
			continue
		}
		c, n := m.Mask(p.Text)
		if c == p.Text {
			continue
		}
		if out == nil {
			out = append([]ContentPart(nil), parts...)
		}
		out[i] = p.withText(c)
		total += n
	}
	if out == nil {
		return parts, 0
	}
	return out, total
}

// logMessages 는 파트 배열 메시지를 글 요약(Content)만 남긴 사본으로 바꾼다 — 요청 로그에 base64 원문을 남기지 않는다.
func logMessages(msgs []Message) []Message {
	var out []Message
	for i, m := range msgs {
		if m.Parts == nil {
			continue
		}
		if out == nil {
			out = append([]Message(nil), msgs...)
		}
		m.Parts = nil
		out[i] = m
	}
	if out == nil {
		return msgs
	}
	return out
}

// dataURL 은 base64 data URL 이다. JSON 문자열 안의 이스케이프(\/·\n)까지 포함해 끝까지 잡는다.
var dataURL = regexp.MustCompile(`data:([A-Za-z0-9.+-]+\\?/[A-Za-z0-9.+-]+)?(;[A-Za-z0-9.+=-]+)*;base64,[A-Za-z0-9+/=\\]+`)

// redactDataURLs 는 로그에 남길 글에서 base64 data URL 을 자리표시로 바꾼다(이미지면 [image], 그 밖은 [data]).
// 파트 배열은 logMessages 가 먼저 걸러 내므로, 이것은 원문을 그대로 남기는 경로(Responses 입력 등)를 위한 안전망이다.
func redactDataURLs(s string) string {
	if !strings.Contains(s, ";base64,") {
		return s
	}
	return dataURL.ReplaceAllStringFunc(s, func(v string) string {
		if strings.HasPrefix(v, "data:image/") || strings.HasPrefix(v, `data:image\/`) {
			return "[image]"
		}
		return "[data]"
	})
}

// imagesLog 는 응답 이미지 목록(message.images)을 요청 로그용 한 줄씩으로 바꾼다 — base64 원문 대신
// "[image image/png 1532KB sha256:1a2b3c4d]" 처럼 형식·바이트 수·해시 앞 8자리만 남긴다(llmgw#101). 없으면 "".
func imagesLog(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var items []struct {
		ImageURL struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if json.Unmarshal(raw, &items) != nil {
		return "[image]"
	}
	lines := make([]string, 0, len(items))
	for _, it := range items {
		lines = append(lines, imageSummary(it.ImageURL.URL))
	}
	return strings.Join(lines, "\n")
}

// imageSummary 는 이미지 URL 한 개의 요약이다. data URL 이면 형식·디코드한 바이트 수·sha256 앞 8자리, 아니면 [image <URL 앞 200자>].
func imageSummary(u string) string {
	head, data, ok := strings.Cut(u, ";base64,")
	if !ok || !strings.HasPrefix(head, "data:") {
		return "[image " + truncateUTF8(u, 200) + "]"
	}
	mime := strings.TrimPrefix(head, "data:")
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = mime[:i]
	}
	b, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return fmt.Sprintf("[image %s base64 %d자]", mime, len(data))
	}
	h := sha256.Sum256(b)
	return fmt.Sprintf("[image %s %dKB sha256:%s]", mime, (len(b)+1023)/1024, hex.EncodeToString(h[:4]))
}
