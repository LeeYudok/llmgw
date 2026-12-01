# llmgw 사용자 매뉴얼

llmgw는 Go 1.26+로 만든 OpenAI 호환 게이트웨이입니다. 여러 업스트림 프로바이더를
라우트 별로 묶어 순서대로 시도(fallback)하고, 호출자 인증과 동시성 제한을 한 곳에서
처리합니다.

---

## 1. 빠른 시작 (5단계)

### 1) 빌드

```bash
go build -o llmgw ./cmd/llmgw
```

### 2) 설정 파일 준비

```bash
cp llmgw.example.toml llmgw.local.toml
```

예제 설정 기준 값:

| 항목 | 값 |
| --- | --- |
| 게이트웨이 주소 | `127.0.0.1:17902` |
| 프로바이더 이름 | `local` |
| 업스트림 base_url | `http://127.0.0.1:8000/v1` |
| 업스트림 모델 | `local-model` |
| 라우트 이름 | `chat` → `local` |

업스트림(OpenAI 호환 서버)이 `http://127.0.0.1:8000/v1` 에서 실제로 떠 있어야
합니다.

### 3) 업스트림 인증 여부 결정

**(a) 업스트림이 인증을 요구하지 않는 경우**

`providers.local` 에서 `api_key_env` 와 `key_optional` 두 항목을 **모두 삭제**합니다.

**(b) 업스트림 API 키가 필요한 경우**

`api_key_env = "LLMGW_UPSTREAM_KEY"` 를 유지하고 `key_optional` 을 삭제한 뒤,
쉘 환경변수에 키를 넣습니다.

```bash
export LLMGW_UPSTREAM_KEY="<업스트림 키>"
```

> `key_optional = true` 는 키가 없어도 기동은 되지만, **키가 설정되지 않은
> 프로바이더 단계는 건너뛰게** 됩니다. 라우트의 모든 단계가 건너뛰어지면 요청은
> `502` 로 실패합니다. 필수 키가 빠진 상태를 기동 전에 잡으려면 `key_optional`을 생략합니다.

### 4) 설정 검증

```bash
./llmgw -config llmgw.local.toml check
```

설정과 공급자 키를 검증합니다. 공급자마다 `env`, `db`, 또는 키가 없음을 뜻하는 `-`를 표시합니다. env 파일에서 불러온 키도 `env`로 표시합니다. 출력에는 키 값이 포함되지 않습니다. 서버의 클라이언트 키는 `serve` 시작 시 확인합니다.

### 5) 기동

```bash
./llmgw -config llmgw.local.toml serve
```

업스트림 서버나 설정 파일 없이 더미 응답으로 테스트하려면 `-echo` 옵션을 사용합니다.

```bash
./llmgw -echo -addr 127.0.0.1:17903 serve
./llmgw -echo call -route echo "테스트 질문"
```

### 플래그 규칙

- `-config`, `-env` 는 **서브커맨드 앞**에 위치해야 합니다.
  (`./llmgw -config <파일> check`)
- `-config` 기본값: `llmgw.toml`
- `-env` 기본값: `~/.llmgw.env`
- **쉘 환경변수가 env 파일보다 우선**합니다.

---

## 2. 설정 파일 구조

설정은 TOML 또는 YAML로 작성합니다. 기본 구성은 `server`, `providers`, `routes`이며, 호출자 인증이 필요하면 `clients`를 추가합니다.

- **provider**: `base_url`, `model`, 키를 담을 환경변수 이름
- **route**: `steps` 배열. 각 단계는 `provider` 와 선택적 `model` 을 가집니다.
  순서가 곧 fallback 순서입니다.
- **요청의 `model` 값**은 보통 라우트 별칭입니다. 권한이 있으면 Chat Completions와 Responses에서 공급자나 `공급자/모델`도 직접 지정할 수 있습니다.

### 호출자 인증 (게이트웨이 ↔ 클라이언트)

업스트림 키와 **별개**입니다.

```toml
[clients.app]
api_key_env = "LLMGW_CLIENT_KEY"
```

클라이언트는 게이트웨이에 `Authorization: Bearer <키>` 로 접근합니다.

- `clients`, `server.clients_file`이 **모두 없으면** 예제 설정은 로컬 비인증 트래픽을
  허용합니다.
- **네트워크에 노출하기 전에는 반드시 클라이언트 인증을 켜세요.**

### 키 관리 원칙

- 실제 키는 env 파일이나 쉘 환경변수에만 두고, 설정 파일에는 **환경변수 이름만**
  적습니다.
- env 파일 권한을 제한하세요 (`chmod 600`).
- 문서·이슈·로그에 실제 키를 붙여넣지 마세요. 자리표시자(`<업스트림 키>`)를
  사용하세요.

---

## 3. 동작 확인 (curl)

### 헬스 체크

```bash
curl -s http://127.0.0.1:17902/healthz
```

### 모델 목록

```bash
curl -s http://127.0.0.1:17902/v1/models
```

### 채팅 (라우트 `chat`)

```bash
curl -s http://127.0.0.1:17902/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "chat",
    "messages": [{"role": "user", "content": "안녕하세요"}]
  }'
```

클라이언트 인증을 켰다면 `-H "Authorization: Bearer $LLMGW_CLIENT_KEY"` 를
추가합니다.

`model` 에는 업스트림 모델명이 아니라 **라우트 별칭**(`chat`)을 넣습니다.

### 스트리밍 (SSE)

```bash
curl -N -s http://127.0.0.1:17902/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "chat",
    "stream": true,
    "messages": [{"role": "user", "content": "안녕하세요"}]
  }'
```

`stream: true` 와 `curl -N` 을 함께 써야 출력이 버퍼링되지 않고 흘러나옵니다.

### 응답 헤더

- `X-LLMGW-Request-Id` — 채팅 요청 접수 시 발급하는 추적 ID
- `X-LLMGW-Wait-Ms` — 공급자가 응답하기까지 누적된 큐 대기 시간(밀리초)

```bash
curl -s -D - -o /dev/null http://127.0.0.1:17902/v1/chat/completions \
  -H 'Content-Type: application/json' \
  -d '{"model":"chat","messages":[{"role":"user","content":"hi"}]}'
```

### Responses API

```bash
curl -s http://127.0.0.1:17902/v1/responses \
  -H 'Content-Type: application/json' \
  -d '{"model": "chat", "input": "안녕하세요"}'
```

**업스트림이 Responses API를 지원해야** 동작합니다.

### 임베딩

```bash
curl -s http://127.0.0.1:17902/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model": "embeddings", "input": "hello"}'
```

`embeddings` 는 **route kind 가 embeddings 인 라우트**여야 합니다. 이를 정의하지
않았다면 동작하지 않습니다.

### 통계

```bash
curl -s http://127.0.0.1:17902/stats
```

### Passthrough

```bash
curl --fail http://127.0.0.1:17902/passthrough/local/models
```

이 예제는 공급자의 `passthrough = true`와 업스트림의 `GET /v1/models` 지원이 필요합니다. 인증된 호출자는 클라이언트 설정에서도 해당 공급자의 passthrough 권한을 받아야 합니다.

### MCP (JSON-RPC)

```bash
curl -s http://127.0.0.1:17902/mcp \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}'
```

- `POST /mcp` 의 `initialize` 는 동작이 확인되었습니다.
- `GET /mcp` 는 `405` 를 반환합니다. **POST 를 사용하세요.**

### 제공되지 않는 엔드포인트

- Anthropic Messages HTTP 엔드포인트: 없음
- 토큰 카운팅 HTTP 엔드포인트: 없음

---

## 4. 재시도 · fallback · 동시성

### 프로바이더 단계 내 재시도

일시적인 오류는 해당 단계의 재시도 정책을 따릅니다. 재시도 횟수를 다 쓰거나 오류가 재시도 대상이 아니면 다음 단계로 넘어갈 수 있습니다.

### 순서 있는 fallback

라우트의 `steps` 는 **배열 순서대로** 시도됩니다. 앞 단계가 실패하면 다음 단계로
넘어가며, 성공하는 첫 단계의 응답이 반환됩니다.

### 스트리밍과 fallback의 경계

- fallback 은 **첫 SSE 라인이 나오기 전까지**의 실패에만 적용됩니다.
- 이미 SSE 데이터가 흘러나온 뒤에는 다른 프로바이더로 전환하지 않습니다.
  (클라이언트가 이미 부분 응답을 받았기 때문입니다.)

### 큐와 동시성 제한

- 프로바이더 단위와 클라이언트 단위로 큐/동시성이 걸립니다.
- `server.max_inflight` 는 게이트웨이 전체의 동시 처리 상한입니다.
- 공급자·클라이언트 대기열은 각 설정에 따릅니다. 전체 `server.max_inflight`를 넘으면 요청 본문을 읽기 전에 `503`을 반환합니다.

---

## 5. 문제 해결

### `401` — 인증 실패

호출자 인증이 켜져 있는데 키가 없거나 틀렸습니다.

- `[clients.*]`의 `api_key_env`에 지정한 환경변수가 서버 프로세스에 전달됐는지 확인합니다.
- 요청 헤더 확인: `Authorization: Bearer <LLMGW_CLIENT_KEY 값>`
- 쉘 환경변수가 env 파일보다 우선하므로, 이전 값이 남아 있지 않은지 확인

### `502` — 모든 단계 실패

라우트의 **모든 스텝이 실패하거나 건너뛰어졌다**는 뜻입니다.

1. 업스트림이 실제로 떠 있는지 확인 — `base_url` 의 주소로 직접 요청
   (예: `curl http://127.0.0.1:8000/v1/models`)
2. 업스트림 키: `api_key_env` 가 가리키는 변수가 설정되어 있는지, 값이 맞는지 확인
3. 실패 응답의 `attempts`에서 `공급자 키 없음`을 확인합니다. 인증이 필요한 공급자는 키를 설정합니다. 무인증 로컬 공급자는 `api_key_env`와 `key_optional`을 모두 제거합니다.
4. 라우트 설정 확인: 요청의 `model` 이 라우트 별칭과 일치하는가,
   `steps` 의 프로바이더 이름이 `providers` 에 정의되어 있는가,
   `route kind` 가 엔드포인트에 맞는가(임베딩은 embeddings kind)
5. 응답의 `attempts`에서 실패 단계를 확인하고, `/stats`에서 공급자 상태를 확인합니다.

### `429` 또는 `503` — 요청 한도

채팅에서 클라이언트 요청 한도에 걸리면 `429`가 반환될 수 있습니다. `server.max_inflight`를 넘으면 `503`이 반환됩니다. `Retry-After` 헤더와 재시도 빈도, 스트리밍 연결의 점유 시간을 확인합니다.

### `405` on `GET /mcp`

정상 동작입니다. MCP 는 `POST /mcp` 만 받습니다.

### 스트리밍이 한 번에 몰려서 출력된다

`curl -N` 을 붙였는지, 요청에 `"stream": true` 를 넣었는지 확인하세요.

### Responses / 임베딩이 실패한다

- `/v1/responses`: 업스트림이 Responses API를 지원해야 합니다.
- `/v1/embeddings`: `kind` 가 embeddings 인 라우트를 별도로 정의해야 하며, 요청의
  `model` 은 그 라우트 별칭이어야 합니다.

---

## 6. 운영 체크리스트

- [ ] `./llmgw -config <파일> check` 통과 및 키 출처 확인
- [ ] env 파일 권한 제한 (`chmod 600`), 실제 키는 파일/문서에 노출 금지
- [ ] 네트워크 노출 시 `[clients.*]` 로 호출자 인증 **필수** 활성화
- [ ] `key_optional` 을 남겨둔 경우, 의도한 것인지 확인 (누락 시 502)
- [ ] `/healthz`, `/stats` 모니터링 연결
- [ ] `server.max_inflight` 를 실제 트래픽 규모에 맞게 조정
