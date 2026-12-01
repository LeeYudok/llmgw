package gateway

import (
	"net/http"
	"time"
)

// provider 호출 연결 재사용 한도(llmgw#119).
//
// http.DefaultTransport 는 호스트당 유휴 연결을 2개(MaxIdleConnsPerHost)만 남긴다. 같은 provider 로 동시 요청이
// 2개를 넘으면 끝난 연결 대부분을 닫고 다음 요청에서 새로 열어, TLS 핸드셰이크가 매번 붙고 TIME_WAIT 가 쌓인다
// (gateway-rs/bench 실측: 동시성 16 에서 요청 1k 당 새 연결 771개, 업스트림 지연 0 이면 로컬 포트 고갈).
const (
	upstreamMaxIdleConns        = 1024
	upstreamMaxIdleConnsPerHost = 256
	upstreamIdleConnTimeout     = 90 * time.Second
)

// newUpstreamClient 는 provider 호출용 클라이언트다. DefaultTransport 를 복제해 프록시·다이얼·TLS·HTTP/2 기본값은
// 그대로 두고 유휴 연결 한도만 올린다. 요청 시간 제한은 호출마다 ctx 로 건다(Client.Timeout 을 두지 않는다 — 스트림).
func newUpstreamClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = upstreamMaxIdleConns
	t.MaxIdleConnsPerHost = upstreamMaxIdleConnsPerHost
	t.IdleConnTimeout = upstreamIdleConnTimeout
	return &http.Client{Transport: echoRoutingTransport{base: t}}
}
