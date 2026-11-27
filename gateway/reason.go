package gateway

import (
	"context"
	"errors"
	"strings"

	"github.com/leeyudok/llmgw/gate"
)

// 실패 원인 코드(llmgw#25). 요청 로그 reason 에 남기고 콘솔이 원인별로 묶는다. 이름은 바꾸지 않는다(콘솔·과거 로그가 같은 코드를 쓴다).
const (
	ReasonUpstream4xx     = "upstream_4xx"     // 공급자가 요청을 거부(400·401·403·404·422 …)
	ReasonUpstream5xx     = "upstream_5xx"     // 공급자 서버 오류(5xx)
	ReasonRateLimited     = "rate_limited"     // 공급자 한도(429)
	ReasonTimeout         = "timeout"          // 응답 시간 초과(408 포함)
	ReasonNetwork         = "network"          // 연결 실패
	ReasonValidation      = "validation"       // 응답 검증 실패(JSON 아님·빈 응답·필수 문구 없음 …)
	ReasonBreaker         = "breaker"          // 서킷 브레이커가 열려 건너뜀
	ReasonQueue           = "queue"            // 대기열 가득·대기 시간 초과
	ReasonExternalBlocked = "external_blocked" // 외부 provider 차단으로 건너뜀
	ReasonNoKey           = "no_key"           // 공급자 키가 없어 건너뜀(llmgw#45)
	ReasonDisabled        = "disabled"         // 운영자가 콘솔에서 끈 공급자라 건너뜀(llmgw#1)
	ReasonRoute           = "route"            // 없는 라우트·종류가 다른 라우트·모델 없음
	ReasonForbidden       = "forbidden"        // 클라이언트에 허용되지 않은 라우트·provider
	ReasonClientLimit     = "client_limit"     // 클라이언트 한도 초과
	ReasonCanceled        = "canceled"         // 호출자가 끊음
	ReasonIPBlocked       = "ip_blocked"       // IP 차단(거절)
	ReasonAuth            = "auth"             // 인증 실패(거절)
	ReasonOther           = "other"
)

// FailReason 은 호출 실패 err 의 원인 코드다(nil 이면 ""). 체인 실패(*ChainError)는 실제로 호출해서 실패한 마지막 시도를 본다 —
// 브레이커·대기열·외부 차단으로 건너뛴 step 은 그런 시도가 하나도 없을 때만 원인이 된다.
func FailReason(err error) string {
	if err == nil {
		return ""
	}
	var ce *ChainError
	if errors.As(err, &ce) {
		return chainReason(ce.Attempts)
	}
	switch {
	case errors.Is(err, context.Canceled):
		return ReasonCanceled
	case errors.Is(err, context.DeadlineExceeded):
		return ReasonTimeout
	case errors.Is(err, ErrUnknownRoute), errors.Is(err, ErrRouteKind), errors.Is(err, ErrNoModel), errors.Is(err, ErrNoImageStep):
		return ReasonRoute
	case errors.Is(err, ErrRouteNotAllowed), errors.Is(err, ErrUnknownClient), errors.Is(err, ErrModelNotAllowed):
		return ReasonForbidden
	case errors.Is(err, ErrClientLimited):
		return ReasonClientLimit
	case errors.Is(err, ErrExternalBlocked):
		return ReasonExternalBlocked
	case errors.Is(err, errNoKey):
		return ReasonNoKey
	case errors.Is(err, gate.ErrBreakerOpen):
		return ReasonBreaker
	case errors.Is(err, gate.ErrProviderDisabled):
		return ReasonDisabled
	case errors.Is(err, gate.ErrQueueFull), errors.Is(err, gate.ErrQueueTimeout), errors.Is(err, gate.ErrWaitTooLong), errors.Is(err, gate.ErrBatchWait):
		return ReasonQueue
	}
	var cerr *callError
	if errors.As(err, &cerr) {
		return attemptReason(Attempt{Status: cerr.status, Error: cerr.public()})
	}
	return ReasonOther
}

// skippedAttempt 는 provider 를 부르지 않고 넘긴 시도인지다(브레이커·대기열·외부 차단·responses 미지원·모델 없음).
func skippedAttempt(a Attempt, r string) bool {
	return r == ReasonBreaker || r == ReasonQueue || r == ReasonExternalBlocked || r == ReasonNoKey || r == ReasonDisabled ||
		strings.HasPrefix(a.Error, msgResponsesUnsupported) || strings.HasPrefix(a.Error, ErrNoModel.Error()) || strings.HasPrefix(a.Error, msgImagesUnsupported)
}

func chainReason(attempts []Attempt) string {
	r, _ := decisiveAttempt(attempts)
	return r
}

// decisiveAttempt 는 체인 실패의 원인이 된 시도와 그 원인이다 — 실제로 부른 마지막 시도, 없으면 마지막 시도(i = -1 이면 시도 없음).
func decisiveAttempt(attempts []Attempt) (string, int) {
	last, at := ReasonOther, -1
	for i := len(attempts) - 1; i >= 0; i-- {
		r := attemptReason(attempts[i])
		if i == len(attempts)-1 {
			last, at = r, i
		}
		if !skippedAttempt(attempts[i], r) {
			return r, i
		}
	}
	return last, at
}

// failedAt 은 체인 실패의 원인이 된 시도의 provider·model 이다 — 실패 행에도 어느 provider 에서 실패했는지 남긴다.
func (e *ChainError) failedAt() (provider, model string) {
	if _, i := decisiveAttempt(e.Attempts); i >= 0 {
		return e.Attempts[i].Provider, e.Attempts[i].Model
	}
	return "", ""
}

// attemptReason 은 시도 1회의 실패 원인이다. Status 가 있으면 그것으로, 없으면 Attempt.Error 의 분류 문구로 정한다.
func attemptReason(a Attempt) string {
	switch s := a.Status; {
	case s == 429:
		return ReasonRateLimited
	case s == 408:
		return ReasonTimeout
	case s >= 500:
		return ReasonUpstream5xx
	case s >= 400:
		return ReasonUpstream4xx
	}
	e := a.Error
	switch {
	case e == "타임아웃":
		return ReasonTimeout
	case e == "연결 실패":
		return ReasonNetwork
	case e == "호출자 취소", e == "호출자 전달 실패":
		return ReasonCanceled
	case strings.HasPrefix(e, "검증 실패"):
		return ReasonValidation
	case strings.HasPrefix(e, gate.ErrBreakerOpen.Error()):
		return ReasonBreaker
	case strings.HasPrefix(e, gate.ErrProviderDisabled.Error()):
		return ReasonDisabled
	case strings.HasPrefix(e, gate.ErrQueueFull.Error()), strings.HasPrefix(e, gate.ErrQueueTimeout.Error()), strings.HasPrefix(e, gate.ErrWaitTooLong.Error()),
		strings.HasPrefix(e, gate.ErrBatchWait.Error()), strings.HasPrefix(e, errBatchNoSpill.Error()):
		return ReasonQueue // 배치가 혼잡으로 외부 step 을 건너뛴 것도 대기열 사유로 본다(llmgw#41)
	case strings.HasPrefix(e, ErrExternalBlocked.Error()):
		return ReasonExternalBlocked
	case strings.HasPrefix(e, errNoKey.Error()):
		return ReasonNoKey
	case strings.HasPrefix(e, ErrNoModel.Error()), strings.HasPrefix(e, msgResponsesUnsupported), strings.HasPrefix(e, msgImagesUnsupported):
		return ReasonRoute
	}
	return ReasonOther
}
