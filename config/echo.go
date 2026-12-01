package config

import "strings"

// EchoBaseURL 은 내장 인메모리 에코 업스트림 주소다.
const EchoBaseURL = "echo://mock"

// IsEchoURL 은 raw 가 내장 에코 업스트림(echo://...)인지 반환한다.
func IsEchoURL(raw string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(raw)), "echo://")
}

// NewEchoConfig 는 설정 파일 없이 -echo 모드로 즉시 기동·테스트할 때 쓰는 기본 설정이다.
func NewEchoConfig(addr string) *Config {
	c := &Config{
		Providers: map[string]*ProviderConfig{},
		Routes:    map[string]*RouteConfig{},
	}
	if addr != "" {
		c.Server.Addr = addr
	}
	c.EnableEcho()
	return c
}

// EnableEcho 는 설정에 echo 프로바이더와 기본 테스트 라우트(echo·chat·embed)를 채운다.
// 이미 같은 이름의 프로바이더나 라우트가 있으면 덮어쓰지 않는다.
func (c *Config) EnableEcho() {
	if c.Providers == nil {
		c.Providers = map[string]*ProviderConfig{}
	}
	if c.Routes == nil {
		c.Routes = map[string]*RouteConfig{}
	}
	if _, ok := c.Providers["echo-mock"]; !ok {
		c.Providers["echo-mock"] = &ProviderConfig{
			BaseURL:     EchoBaseURL,
			Model:       "echo-model",
			Passthrough: true,
			StreamUsage: true,
		}
	}
	if _, ok := c.Routes["echo"]; !ok {
		c.Routes["echo"] = &RouteConfig{
			Kind:  RouteChat,
			Steps: []StepConfig{{Provider: "echo-mock"}},
		}
	}
	if _, ok := c.Routes["chat"]; !ok {
		c.Routes["chat"] = &RouteConfig{
			Kind:  RouteChat,
			Steps: []StepConfig{{Provider: "echo-mock"}},
		}
	}
	if _, ok := c.Routes["embed"]; !ok {
		c.Routes["embed"] = &RouteConfig{
			Kind:  RouteEmbeddings,
			Steps: []StepConfig{{Provider: "echo-mock"}},
		}
	}
	c.ApplyDefaults()
}
