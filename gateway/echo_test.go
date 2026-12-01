package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/leeyudok/llmgw/config"
)

func newEchoTestGateway(t *testing.T) *Gateway {
	t.Helper()
	gw, err := New(config.NewEchoConfig("127.0.0.1:0"))
	if err != nil {
		t.Fatalf("New(NewEchoConfig): %v", err)
	}
	t.Cleanup(func() { _ = gw.Close() })
	return gw
}

func TestEchoCallAndJSON(t *testing.T) {
	gw := newEchoTestGateway(t)

	resp, err := gw.Call(context.Background(), Request{
		Route:    "echo",
		Messages: []Message{{Role: "user", Content: "안녕 에코"}},
	})
	if err != nil {
		t.Fatalf("Call echo: %v", err)
	}
	if resp.Content != "[echo] 안녕 에코" {
		t.Fatalf("got %q, want %q", resp.Content, "[echo] 안녕 에코")
	}

	jresp, err := gw.Call(context.Background(), Request{
		Route:    "echo",
		JSON:     true,
		Messages: []Message{{Role: "user", Content: "json please"}},
	})
	if err != nil {
		t.Fatalf("Call echo json: %v", err)
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(jresp.Content), &parsed); err != nil {
		t.Fatalf("invalid json response %q: %v", jresp.Content, err)
	}
	if parsed["echo"] != "json please" {
		t.Fatalf("got echo=%q, want %q", parsed["echo"], "json please")
	}
}

func TestEchoHTTPEndpoints(t *testing.T) {
	gw := newEchoTestGateway(t)
	h := gw.Handler()

	// 1. /v1/chat/completions (non-stream)
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"echo","messages":[{"role":"user","content":"hello"}]}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "[echo] hello") {
		t.Fatalf("chat completions failed: %d %s", rec.Code, rec.Body.String())
	}

	// 2. /v1/chat/completions (stream)
	sreq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(`{"model":"echo","stream":true,"messages":[{"role":"user","content":"stream me"}]}`))
	sreq.Header.Set("Content-Type", "application/json")
	srec := httptest.NewRecorder()
	h.ServeHTTP(srec, sreq)
	if srec.Code != http.StatusOK || !strings.Contains(srec.Body.String(), "data: [DONE]") {
		t.Fatalf("chat stream failed: %d %s", srec.Code, srec.Body.String())
	}

	// 3. /v1/responses
	rreq := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"echo","input":"resp hello"}`))
	rreq.Header.Set("Content-Type", "application/json")
	rrec := httptest.NewRecorder()
	h.ServeHTTP(rrec, rreq)
	if rrec.Code != http.StatusOK || !strings.Contains(rrec.Body.String(), "resp hello") {
		t.Fatalf("responses failed: %d %s", rrec.Code, rrec.Body.String())
	}

	// 4. /v1/embeddings
	ereq := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"embed","input":["a","b"]}`))
	ereq.Header.Set("Content-Type", "application/json")
	erec := httptest.NewRecorder()
	h.ServeHTTP(erec, ereq)
	if erec.Code != http.StatusOK || !strings.Contains(erec.Body.String(), `"index":1`) {
		t.Fatalf("embeddings failed: %d %s", erec.Code, erec.Body.String())
	}

	// 5. /passthrough/echo-mock/models
	preq := httptest.NewRequest(http.MethodGet, "/passthrough/echo-mock/models", nil)
	prec := httptest.NewRecorder()
	h.ServeHTTP(prec, preq)
	if prec.Code != http.StatusOK || !strings.Contains(prec.Body.String(), "echo-model") {
		t.Fatalf("passthrough failed: %d %s", prec.Code, prec.Body.String())
	}
}
