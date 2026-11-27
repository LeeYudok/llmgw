// Package gateway 는 설정 파일 하나로 여러 OpenAI 호환 LLM 엔드포인트를 묶어 호출하는 게이트웨이다.
//
// 라우트(route)가 호출 순서(step 체인)를 정하고, 각 step 은 프로바이더·추론 여부·토큰 상한·재시도·
// 검증 규칙을 가진다. 프로바이더마다 분당 요청 한도·동시 처리 수·대기열을 두어, 호출이 몰리면
// 대기열에서 기다리고, 넘치거나 오래 기다리면 다음 step 으로 넘긴다(폴백).
//
// 설정은 config, provider 입구는 gate, 마스킹은 mask, 요청 클래스는 class 패키지가 맡는다.
package gateway
