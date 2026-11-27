// Package class 는 클라이언트 클래스(interactive·batch, llmgw#41)와 요청 ctx 에 싣는 admission 정보다.
package class

import (
	"context"
	"time"
)

// 클라이언트 클래스(llmgw#41). 대화형(interactive)은 사람이 응답을 기다리는 호출, 배치(batch)는 백필·스윕처럼 처리량만
// 중요한 호출이다. 같은 GPU 를 함께 쓰면 배치가 대화형 지연을 몇 배로 늘리므로, 배치는 provider 의 배치 몫
// (batch_max_concurrency) 안에서만 동시에 돌고, 혼잡하다고 외부 provider 로 넘어가지 않는다. 비우면 대화형이다.
const (
	Interactive = "interactive"
	Batch       = "batch"
)

// Valid 는 설정 값 c 가 클래스로 쓸 수 있는 값인지다(비우면 대화형).
func Valid(c string) bool { return c == "" || c == Interactive || c == Batch }

// Admission 은 클라이언트 게이트를 통과한 요청의 정보다 — 클래스와 클라이언트 게이트에서 기다린 시간.
type Admission struct {
	Class  string
	Waited time.Duration
}

type admissionKey struct{}

// With 는 a 를 실은 ctx 를 돌려준다.
func With(ctx context.Context, a Admission) context.Context {
	return context.WithValue(ctx, admissionKey{}, a)
}

// FromContext 는 ctx 에 실린 admission 정보다(없으면 빈 값).
func FromContext(ctx context.Context) Admission {
	a, _ := ctx.Value(admissionKey{}).(Admission)
	return a
}

// Of 는 ctx 의 요청 클래스다(클라이언트가 없거나 지정하지 않았으면 대화형).
func Of(ctx context.Context) string {
	if FromContext(ctx).Class == Batch {
		return Batch
	}
	return Interactive
}
