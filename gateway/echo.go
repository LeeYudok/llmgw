package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type echoRoutingTransport struct {
	base http.RoundTripper
}

func (e echoRoutingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.URL.Scheme, "echo") {
		return echoRoundTrip(req)
	}
	return e.base.RoundTrip(req)
}

func echoRoundTrip(req *http.Request) (*http.Response, error) {
	var raw []byte
	if req.Body != nil {
		var err error
		raw, err = io.ReadAll(req.Body)
		if err != nil {
			return echoJSONResp(req, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}}), nil
		}
	}

	path := strings.TrimPrefix(req.URL.Path, "/v1")
	switch {
	case req.Method == http.MethodGet && path == "/models":
		return echoJSONResp(req, http.StatusOK, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": "echo-model", "object": "model", "owned_by": "llmgw-echo"},
			},
		}), nil
	case req.Method == http.MethodPost && path == "/chat/completions":
		return echoChatCompletions(req, raw), nil
	case req.Method == http.MethodPost && path == "/responses":
		return echoResponses(req, raw), nil
	case req.Method == http.MethodPost && path == "/embeddings":
		return echoEmbeddings(req, raw), nil
	default:
		return echoJSONResp(req, http.StatusNotFound, map[string]any{
			"error": map[string]any{"message": "echo: unsupported endpoint " + req.Method + " " + req.URL.Path},
		}), nil
	}
}

func echoChatCompletions(req *http.Request, raw []byte) *http.Response {
	var body struct {
		Model          string          `json:"model"`
		Messages       []Message       `json:"messages"`
		Stream         bool            `json:"stream"`
		StreamOptions  map[string]any  `json:"stream_options"`
		ResponseFormat json.RawMessage `json:"response_format"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return echoJSONResp(req, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
	}
	if body.Model == "" {
		body.Model = "echo-model"
	}

	last := echoLastUserText(body.Messages)
	reply := "[echo] " + last
	if last == "" {
		reply = "[echo] ok"
	}
	if echoWantsJSON(body.ResponseFormat) {
		b, _ := json.Marshal(map[string]string{"echo": last, "model": body.Model})
		reply = string(b)
	}

	promptTokens := max(1, len(raw)/4)
	compTokens := max(1, len(reply)/4)
	usage := map[string]any{
		"prompt_tokens":     promptTokens,
		"completion_tokens": compTokens,
		"total_tokens":      promptTokens + compTokens,
	}

	if !body.Stream {
		return echoJSONResp(req, http.StatusOK, map[string]any{
			"id":    "echo-chat",
			"model": body.Model,
			"choices": []map[string]any{
				{
					"index":         0,
					"message":       map[string]any{"role": "assistant", "content": reply},
					"finish_reason": "stop",
				},
			},
			"usage": usage,
		})
	}

	includeUsage, _ := body.StreamOptions["include_usage"].(bool)
	return echoSSEResp(req, func(ctx context.Context, write func(string) error) {
		mid := len(reply) / 2
		chunks := []string{reply}
		if mid > 0 && mid < len(reply) {
			chunks = []string{reply[:mid], reply[mid:]}
		}
		for _, part := range chunks {
			if ctx.Err() != nil {
				return
			}
			line, _ := json.Marshal(map[string]any{
				"id":    "echo-chat",
				"model": body.Model,
				"choices": []map[string]any{
					{"index": 0, "delta": map[string]any{"content": part}},
				},
			})
			if err := write("data: " + string(line) + "\n\n"); err != nil {
				return
			}
		}
		stopLine, _ := json.Marshal(map[string]any{
			"id":    "echo-chat",
			"model": body.Model,
			"choices": []map[string]any{
				{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"},
			},
		})
		if err := write("data: " + string(stopLine) + "\n\n"); err != nil {
			return
		}
		if includeUsage {
			uLine, _ := json.Marshal(map[string]any{
				"id":      "echo-chat",
				"model":   body.Model,
				"choices": []any{},
				"usage":   usage,
			})
			if err := write("data: " + string(uLine) + "\n\n"); err != nil {
				return
			}
		}
		_ = write("data: [DONE]\n\n")
	})
}

func echoResponses(req *http.Request, raw []byte) *http.Response {
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return echoJSONResp(req, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
	}
	var model string
	_ = json.Unmarshal(body["model"], &model)
	if model == "" {
		model = "echo-model"
	}
	var stream bool
	_ = json.Unmarshal(body["stream"], &stream)

	inputText := strings.TrimSpace(responsesInputLog(body))
	reply := "[echo] " + inputText
	if inputText == "" {
		reply = "[echo] ok"
	}

	inTokens := max(1, len(raw)/4)
	outTokens := max(1, len(reply)/4)
	respObj := map[string]any{
		"id":     "echo-resp",
		"object": "response",
		"status": "completed",
		"model":  model,
		"output": []map[string]any{
			{
				"type": "message",
				"role": "assistant",
				"content": []map[string]any{
					{"type": "output_text", "text": reply},
				},
			},
		},
		"usage": map[string]any{
			"input_tokens":  inTokens,
			"output_tokens": outTokens,
			"total_tokens":  inTokens + outTokens,
		},
	}
	if !stream {
		return echoJSONResp(req, http.StatusOK, respObj)
	}

	return echoSSEResp(req, func(ctx context.Context, write func(string) error) {
		if ctx.Err() != nil {
			return
		}
		deltaEv, _ := json.Marshal(map[string]any{
			"type":  "response.output_text.delta",
			"delta": reply,
		})
		if err := write("data: " + string(deltaEv) + "\n\n"); err != nil {
			return
		}
		doneEv, _ := json.Marshal(map[string]any{
			"type":     "response.completed",
			"response": respObj,
		})
		if err := write("data: " + string(doneEv) + "\n\n"); err != nil {
			return
		}
		_ = write("data: [DONE]\n\n")
	})
}

func echoEmbeddings(req *http.Request, raw []byte) *http.Response {
	var body struct {
		Model string          `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return echoJSONResp(req, http.StatusBadRequest, map[string]any{"error": map[string]any{"message": err.Error()}})
	}
	if body.Model == "" {
		body.Model = "echo-model"
	}

	count := 1
	var many []json.RawMessage
	if json.Unmarshal(body.Input, &many) == nil && len(many) > 0 {
		count = len(many)
	}
	data := make([]map[string]any, 0, count)
	vec := []float64{0.125, 0.25, 0.375, 0.5, 0.125, 0.25, 0.375, 0.5}
	for i := range count {
		data = append(data, map[string]any{
			"object":    "embedding",
			"index":     i,
			"embedding": vec,
		})
	}
	pt := max(1, len(raw)/4)
	return echoJSONResp(req, http.StatusOK, map[string]any{
		"object": "list",
		"model":  body.Model,
		"data":   data,
		"usage": map[string]any{
			"prompt_tokens": pt,
			"total_tokens":  pt,
		},
	})
}

func echoLastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == "user" {
			return strings.TrimSpace(msgs[i].Content)
		}
	}
	if len(msgs) > 0 {
		return strings.TrimSpace(msgs[len(msgs)-1].Content)
	}
	return ""
}

func echoWantsJSON(raw json.RawMessage) bool {
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var rf struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &rf) == nil && strings.HasPrefix(rf.Type, "json")
}

func echoJSONResp(req *http.Request, status int, payload any) *http.Response {
	b, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
		Request:    req,
	}
}

func echoSSEResp(req *http.Request, emit func(ctx context.Context, write func(string) error)) *http.Response {
	pr, pw := io.Pipe()
	ctx := req.Context()
	go func() {
		defer pw.Close()
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-ctx.Done():
				_ = pw.CloseWithError(ctx.Err())
			case <-done:
			}
		}()
		emit(ctx, func(s string) error {
			_, err := io.WriteString(pw, s)
			return err
		})
	}()
	return &http.Response{
		StatusCode: http.StatusOK,
		Status:     "200 OK",
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       pr,
		Request:    req,
	}
}
