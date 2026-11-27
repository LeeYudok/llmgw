package gateway

import (
	"context"
	"errors"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gate"
)

// errBatchNoSpill 은 혼잡으로 거절된 배치 요청이 뒤의 external step 을 건너뛴 사유다(시도 기록용).
var errBatchNoSpill = errors.New("배치 요청은 혼잡으로 외부 provider 에 넘기지 않음")

// congested 는 게이트가 혼잡(대기열 가득·대기 시간 초과·예상 대기 초과·배치 몫 대기)으로 요청을 받지 않았는지다.
// 브레이커 열림은 장애라 여기에 들지 않는다.
func congested(err error) bool {
	return errors.Is(err, gate.ErrQueueFull) || errors.Is(err, gate.ErrQueueTimeout) || errors.Is(err, gate.ErrWaitTooLong) || errors.Is(err, gate.ErrBatchWait)
}

// chainGuard 는 체인 한 번을 도는 동안의 외부 차단 상태다. 배치 요청은 혼잡으로 거절되면 그 뒤 external step 으로
// 넘어가지 않는다(외부 호출·비용·외부 한도 잠식을 막는다). 브레이커·provider 오류로 실패하면 지금처럼 폴백한다.
type chainGuard struct {
	noExternal bool // 요청·클라이언트의 외부 차단
	batch      bool // 배치 클래스
	held       bool // 배치가 혼잡으로 거절됨 → 이후 external step 을 건너뛴다
}

func newChainGuard(ctx context.Context, noExternal bool) *chainGuard {
	return &chainGuard{noExternal: noExternal, batch: class.Of(ctx) == class.Batch}
}

// skip 은 provider 를 외부 차단으로 건너뛸 사유다("" 면 시도한다).
func (c *chainGuard) skip(p *config.ProviderConfig) string {
	switch {
	case !p.External:
		return ""
	case c.noExternal:
		return ErrExternalBlocked.Error()
	case c.held:
		return errBatchNoSpill.Error()
	}
	return ""
}

// spillNoExternal 은 max_wait·spill=auto 를 볼 때 external step 을 넘길 곳에서 뺄지다. 배치는 혼잡을 피해 외부로
// 넘기지 않으므로, 뒤에 내부 step 이 없으면 max_wait 없이 queue_timeout 까지 기다린다.
func (c *chainGuard) spillNoExternal() bool { return c.noExternal || c.batch }

// rejected 는 게이트 거절을 반영한다.
func (c *chainGuard) rejected(err error) {
	if c.batch && congested(err) {
		c.held = true
	}
}

// priority 는 provider 에 priority_field 가 있을 때 요청 클래스의 업스트림 우선순위 값이다(ok=false 면 싣지 않는다).
func priority(ctx context.Context, p *config.ProviderConfig) (field string, v int, ok bool) {
	if p.PriorityField == "" {
		return "", 0, false
	}
	if class.Of(ctx) == class.Batch {
		return p.PriorityField, p.PriorityBatch, true
	}
	return p.PriorityField, p.PriorityInteractive, true
}

// setPriority 는 chat 본문에 업스트림 우선순위를 싣는다(provider extra 보다 우선).
func setPriority(ctx context.Context, p *config.ProviderConfig, body map[string]any) {
	if field, v, ok := priority(ctx, p); ok {
		body[field] = v
	}
}
