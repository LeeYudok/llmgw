package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/BurntSushi/toml"
)

// 콘솔 공급자(llmgw#149) — 콘솔에서 더한 단독 공급자. DB console_providers 에 [providers."<이름>"] 표의 본문(TOML)으로 두고,
// 게이트웨이가 기동·설정 다시 읽기 때 설정 파일 공급자 위에 얹는다(route_overrides 보다 먼저 — 라우트 순서가 콘솔 공급자를 가리킬 수 있게).
// 본문은 설정 파일과 같은 엄격한 규칙으로 읽는다(모르는 키는 오류). 키는 본문에 두지 않는다 — DB provider_keys 에 같은 이름으로 봉인한다.

// consoleProviderNameRe 는 콘솔 공급자 이름 규칙이다 — 소문자·숫자로 시작하고 소문자·숫자·- 로 41자 이하. '/'(묶음 멤버)는 없다.
var consoleProviderNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)

// ValidConsoleProviderName 은 콘솔 공급자 이름으로 쓸 수 있는지다.
func ValidConsoleProviderName(name string) bool { return consoleProviderNameRe.MatchString(name) }

// errConsoleKeyField 는 콘솔 공급자 본문에 키 출처 필드를 적었을 때다 — 게이트웨이 환경변수(마스터 키·DB 접속 문자열 등)를
// 콘솔이 고른 주소로 보내지 못하게 막는다.
var errConsoleKeyField = errors.New("콘솔 공급자는 api_key_env·key_optional 을 쓰지 않는다 — 키는 공급자 키(DB provider_keys)에 넣는다")

// DecodeProviderBody 는 콘솔 공급자 정의(설정 파일 [providers."<이름>"] 표의 본문 — 뿌리 키가 곧 provider 키인 TOML 문서)를 읽는다.
// 설정 파일처럼 모르는 키는 오류다. 하위 표는 본문 기준이다([extra] 또는 extra = { … }). 기본값은 채우지 않는다.
func DecodeProviderBody(body string) (*ProviderConfig, error) {
	var p ProviderConfig
	md, err := toml.Decode(body, &p)
	if err != nil {
		return nil, fmt.Errorf("정의 TOML: %w", err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return nil, fmt.Errorf("정의 TOML: 모르는 키 %s", strings.Join(keys, ", "))
	}
	// 이름(IsDefined)만 보면 대소문자를 바꾼 키(API_KEY_ENV)가 지나간다 — 필드 채우기는 대소문자를 무시하므로 읽은 값으로도 막는다(llmgw#157).
	// 빈 값(API_KEY_ENV = "")은 값으로 보이지 않으므로 뿌리 키 이름도 대소문자 무시로 본다(llmgw#156).
	if md.IsDefined("api_key_env") || md.IsDefined("key_optional") || p.APIKeyEnv != "" || p.KeyOptional || hasKeyWiringKey(md) {
		return nil, errConsoleKeyField
	}
	return &p, nil
}

// keyWiringField 는 TOML 키 key 가 키 출처 필드(api_key_env·key_optional)로 들어가는지다 — 읽기가 필드 이름을 대소문자 무시로 맞추므로 같은 규칙으로 본다.
func keyWiringField(key string) bool {
	return strings.EqualFold(key, "api_key_env") || strings.EqualFold(key, "key_optional")
}

func hasKeyWiringKey(md toml.MetaData) bool {
	for _, k := range md.Keys() {
		if len(k) == 1 && keyWiringField(k[0]) {
			return true
		}
	}
	return false
}

// AddConsoleProvider 는 콘솔 공급자 name 을 본문 body 로 읽어(기본값 채움) 설정에 더하고 설정 전체를 다시 검증한다.
// 이름 규칙에 어긋나거나, 이미 있는 provider(설정 파일 또는 먼저 더한 콘솔 공급자)·라우트와 이름이 겹치거나,
// base_url 이 http(s) 주소가 아니거나, 읽기·검증에 걸리면 더하지 않고 에러다(설정은 그대로).
func (c *Config) AddConsoleProvider(name, body string) error {
	if !ValidConsoleProviderName(name) {
		return fmt.Errorf("provider %s: 콘솔 공급자 이름은 영문 소문자·숫자로 시작하고 소문자·숫자·- 로 41자 이하('/' 없음)", name)
	}
	if _, ok := c.Providers[name]; ok {
		return fmt.Errorf("provider %s: 같은 이름의 공급자가 이미 있다", name)
	}
	if c.ProviderHidden(name) { // 삭제 표시한 설정 파일 공급자(llmgw#156) — 되살리면 다시 그 이름이 된다
		return fmt.Errorf("provider %s: 같은 이름의 설정 파일 공급자가 있다(삭제 표시됨)", name)
	}
	if _, ok := c.Routes[name]; ok {
		return fmt.Errorf("provider %s: 같은 이름의 라우트가 있다", name)
	}
	p, err := DecodeProviderBody(body)
	if err != nil {
		return fmt.Errorf("provider %s: %w", name, err)
	}
	applyProviderDefaults(p)
	if err := checkBaseURL(name, p.BaseURL); err != nil {
		return err
	}
	if c.Providers == nil {
		c.Providers = map[string]*ProviderConfig{}
	}
	c.Providers[name] = p
	if err := c.Validate(); err != nil {
		delete(c.Providers, name)
		return err
	}
	return nil
}
