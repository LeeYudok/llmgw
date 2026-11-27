# llmgw

A Go gateway for OpenAI-compatible providers. Configure routes and provider fallback in TOML, then run the gateway locally with Go 1.26 or later.

```sh
go build -o llmgw ./cmd/llmgw
./llmgw -config llmgw.example.toml serve
curl http://127.0.0.1:17902/healthz
```

The example uses a loopback upstream. Set its URL and model to match your provider. If the provider requires authentication, remove `key_optional` and set `LLMGW_UPSTREAM_KEY` in your environment. The example gateway listens on loopback.

Chat Completions, Responses, Embeddings, model discovery, and passthrough are implemented. Anthropic Messages and MCP have mock handler functions for future integration and are not routed.
