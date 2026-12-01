# llmgw

llmgw is a Go gateway for OpenAI-compatible providers. Clients send a route name as `model`. A TOML or YAML configuration defines the ordered provider steps for each route, along with retry, fallback, concurrency, and queue limits.

## Run locally

Use Go 1.26 or later. Start an OpenAI-compatible upstream on `127.0.0.1:8000`, or set `base_url` and `model` in [llmgw.example.toml](llmgw.example.toml) to match your upstream. For an authenticated upstream, remove `key_optional` and set `LLMGW_UPSTREAM_KEY` in your environment.

```sh
go build -o llmgw ./cmd/llmgw
./llmgw -config llmgw.example.toml check
./llmgw -config llmgw.example.toml serve
```

To test locally without an upstream LLM server or config file, use `-echo`:

```sh
./llmgw -echo -addr 127.0.0.1:17903 serve
./llmgw -echo call -route echo "hello echo"
```

In another terminal, check the gateway and send a request.

```sh
curl --fail http://127.0.0.1:17902/healthz
curl --fail http://127.0.0.1:17902/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"chat","messages":[{"role":"user","content":"Hello"}]}'
```

The example listens on loopback and accepts local requests without a client key. Configure `[clients.<name>]` with an `api_key_env` before granting network access. Configured clients send their key as a Bearer token.

## HTTP endpoints

| Endpoint | Behavior |
| --- | --- |
| `POST /v1/chat/completions` | Chat with ordered provider fallback and optional SSE streaming. |
| `POST /v1/responses` | Responses API forwarding through providers that support it. |
| `POST /v1/embeddings` | Embeddings through a route with `kind = "embeddings"`. |
| `GET /v1/models` | Routes and direct provider models available to the caller. |
| `/passthrough/{provider}/{path...}` | Forward requests to a provider with passthrough enabled. |
| `GET /stats` | Runtime statistics. Authenticated callers see their own client statistics and providers they can reach. |
| `GET /healthz` | Gateway liveness. |

For Chat Completions streams, fallback can occur before the first SSE line. Once a stream starts, it stays on that provider. The gateway assigns `X-LLMGW-Request-Id` to Chat Completions responses and returns `X-LLMGW-Wait-Ms` once a provider starts responding. With request logging enabled, the same values appear as `request_id` and `wait_ms`.

Anthropic Messages, token counting, and MCP are mock functions in the Go source. Their HTTP routes are pending.

## Tools

- [`tools/onprem-llm-testbed/`](tools/onprem-llm-testbed/README.md): on-premises LLM test bed (benchmark harness and air-gapped deployment bundle). Moved from `LeeYudok/onprem-llm-testbed` with its history (#3).

## Go packages

Use `github.com/leeyudok/llmgw/gateway` to embed the gateway and `github.com/leeyudok/llmgw/config` to load its configuration. Older published revisions exposed the gateway directly at the module root. On the current branch it lives in the `gateway` package.
