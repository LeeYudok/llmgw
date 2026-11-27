package config

import (
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// 설정 파일 공급자 덮어쓰기·삭제 표시(llmgw#156). 콘솔이 DB provider_overrides 에 둔 행을 게이트웨이가 기동·설정 다시 읽기 때
// 설정 파일 위에 얹는다(순서: 설정 파일 → 덮어쓰기·삭제 표시 → 콘솔 공급자(#149) → 라우트 순서(#82)).
//   - 덮어쓰기: 행의 본문(설정 파일 [providers."<이름>"] 표 본문 TOML 중 바꾼 필드만)을 설정 파일 정의 위에 뿌리 키 단위로 덮는다.
//     설정 파일과 같은 엄격한 읽기(모르는 키 오류)이고, 키 연결(api_key_env·key_optional)은 어느 대소문자로도 바꿀 수 없다.
//     base_url 을 바꾼 공급자는 자기 이름의 DB 키(provider_keys)가 있어야 쓰고, 그 뒤로는 그 키만 쓴다(env·공유 키를 새 주소로 보내지 않게).
//   - 삭제 표시: 그 공급자를 설정에서 뺀다. 라우트·클라이언트가 가리켜 검증에 걸리거나 DB(라우트 순서·발급 키)가 가리키면 빼지 않는다.
// 행 하나가 걸리면 그 행만 건너뛰고(설정 파일 값 유지) 사유를 돌려준다 — 행 하나 때문에 기동·다시 읽기가 막히지 않게.

// providerFieldIndex 는 provider 필드 이름(설정 파일 키) → ProviderConfig 필드 번호다.
var providerFieldIndex = func() map[string]int {
	t := reflect.TypeOf(ProviderConfig{})
	out := make(map[string]int, t.NumField())
	for i := range t.NumField() {
		tag, _, _ := strings.Cut(t.Field(i).Tag.Get("toml"), ",")
		if tag != "" && tag != "-" {
			out[tag] = i
		}
	}
	return out
}()

// ProviderFieldName 은 TOML 뿌리 키 key 가 들어가는 provider 필드 이름(설정 파일 키)이다. 읽기와 같이 같은 이름이 먼저이고
// 없으면 대소문자를 무시한다. 모르는 키면 "".
func ProviderFieldName(key string) string {
	if _, ok := providerFieldIndex[key]; ok {
		return key
	}
	for tag := range providerFieldIndex {
		if strings.EqualFold(tag, key) {
			return tag
		}
	}
	return ""
}

// CanonicalProviderFields 는 provider 표(map)의 뿌리 키를 설정 파일 키 이름으로 맞춘 사본이다(모르는 키는 그대로, 값은 공유).
func CanonicalProviderFields(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		if tag := ProviderFieldName(k); tag != "" {
			k = tag
		}
		out[k] = v
	}
	return out
}

var errOverrideKeyField = errors.New("설정 파일 공급자 덮어쓰기는 api_key_env·key_optional 을 바꾸지 않는다 — 키 연결은 설정 파일 그대로이고, 키는 공급자 키(DB provider_keys)에 넣는다")

// DecodeProviderOverride 는 설정 파일 공급자 덮어쓰기 본문을 읽는다 — 읽은 값과 덮어쓸 필드 이름(설정 파일 키, 이름순).
// 모르는 키, 키 연결 필드(api_key_env·key_optional — 대소문자 무관, 빈 값도), 대소문자만 다른 같은 필드를 두 번 적은 본문은 오류다.
func DecodeProviderOverride(body string) (*ProviderConfig, []string, error) {
	var p ProviderConfig
	md, err := toml.Decode(body, &p)
	if err != nil {
		return nil, nil, fmt.Errorf("덮어쓰기 TOML: %w", err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return nil, nil, fmt.Errorf("덮어쓰기 TOML: 모르는 키 %s", strings.Join(keys, ", "))
	}
	seen := map[string]string{}
	var fields []string
	for _, k := range md.Keys() {
		if len(k) != 1 {
			continue
		}
		if keyWiringField(k[0]) {
			return nil, nil, errOverrideKeyField
		}
		tag := ProviderFieldName(k[0])
		if tag == "" {
			return nil, nil, fmt.Errorf("덮어쓰기 TOML: 모르는 키 %s", k[0])
		}
		if prev, dup := seen[tag]; dup {
			return nil, nil, fmt.Errorf("덮어쓰기 TOML: %s 와 %s 는 같은 필드 %s 다", prev, k[0], tag)
		}
		seen[tag] = k[0]
		fields = append(fields, tag)
	}
	if p.APIKeyEnv != "" || p.KeyOptional {
		return nil, nil, errOverrideKeyField
	}
	sort.Strings(fields)
	return &p, fields, nil
}

// ProviderOverrideFields 는 덮어쓰기 본문을 필드 이름(설정 파일 키) → 값으로 읽는다(콘솔 화면용). DecodeProviderOverride 와 같은 규칙으로 거른다.
func ProviderOverrideFields(body string) (map[string]any, error) {
	if _, _, err := DecodeProviderOverride(body); err != nil {
		return nil, err
	}
	raw := map[string]any{}
	if _, err := toml.Decode(body, &raw); err != nil {
		return nil, fmt.Errorf("덮어쓰기 TOML: %w", err)
	}
	return CanonicalProviderFields(raw), nil
}

// checkBaseURL 은 콘솔이 정한 base_url 이 http(s) 주소인지다(콘솔 공급자·설정 파일 공급자 덮어쓰기 공통).
func checkBaseURL(name, base string) error {
	if u, err := url.Parse(base); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("provider %s: base_url %q — http(s):// 주소", name, base)
	}
	return nil
}

// fileProvider 는 덮어쓰거나 삭제 표시할 수 있는 설정 파일 공급자 name 이다(묶음 멤버·삭제 표시·없는 이름은 에러).
func (c *Config) fileProvider(name string) (*ProviderConfig, error) {
	if strings.Contains(name, "/") {
		return nil, fmt.Errorf("provider %s: 묶음 멤버는 콘솔에서 고치지 않는다 — 설정 파일에서", name)
	}
	if c.ProviderHidden(name) {
		return nil, fmt.Errorf("provider %s: 삭제 표시됨", name)
	}
	p, ok := c.Providers[name]
	if !ok {
		return nil, fmt.Errorf("provider %s: 설정 파일에 없다", name)
	}
	return p, nil
}

// OverrideProvider 는 설정 파일 공급자 name 의 정의 위에 덮어쓰기 본문 body 를 뿌리 키 단위로 덮고(기본값 채움) 설정 전체를 다시
// 검증한다. 덮은 필드 이름(이름순)을 돌려준다. 읽기·주소·검증에 걸리면 원래 정의로 두고 에러다. 키 연결은 바꾸지 않는다.
func (c *Config) OverrideProvider(name, body string) ([]string, error) {
	file, err := c.fileProvider(name)
	if err != nil {
		return nil, err
	}
	o, fields, err := DecodeProviderOverride(body)
	if err != nil {
		return nil, fmt.Errorf("provider %s: %w", name, err)
	}
	if len(fields) == 0 {
		return nil, fmt.Errorf("provider %s: 덮어쓸 필드가 없다", name)
	}
	merged := *file // 덮지 않은 필드의 map·slice 는 설정 파일 값과 같이 쓴다 — 고치지 않는다
	dst, src := reflect.ValueOf(&merged).Elem(), reflect.ValueOf(o).Elem()
	for _, f := range fields {
		i := providerFieldIndex[f]
		dst.Field(i).Set(src.Field(i))
	}
	merged.APIKeyEnv, merged.KeyOptional = file.APIKeyEnv, file.KeyOptional
	applyProviderDefaults(&merged)
	if err := checkBaseURL(name, merged.BaseURL); err != nil {
		return nil, err
	}
	c.Providers[name] = &merged
	if err := c.Validate(); err != nil {
		c.Providers[name] = file
		return nil, err
	}
	return fields, nil
}

// HideProvider 는 설정 파일 공급자 name 을 설정에서 빼고 삭제 표시를 남긴다. 빼면 검증에 걸리면(라우트 step·클라이언트 passthrough 가
// 가리킴, 마지막 공급자 등) 그대로 두고 에러다.
func (c *Config) HideProvider(name string) error {
	p, err := c.fileProvider(name)
	if err != nil {
		return err
	}
	delete(c.Providers, name)
	if err := c.Validate(); err != nil {
		c.Providers[name] = p
		return fmt.Errorf("provider %s 를 빼면 설정 검증에 걸린다: %w", name, err)
	}
	if c.hidden == nil {
		c.hidden = map[string]struct{}{}
	}
	c.hidden[name] = struct{}{}
	return nil
}

// ProviderHidden 은 name 이 삭제 표시한 설정 파일 공급자인지다.
func (c *Config) ProviderHidden(name string) bool {
	_, ok := c.hidden[name]
	return ok
}

// ProviderOverrideRow 는 DB provider_overrides 한 행이다(게이트웨이·콘솔이 같은 규칙으로 얹으려고 config 가 받는 모양).
type ProviderOverrideRow struct {
	Name       string
	Definition string // 바꾼 필드만 — [providers."<이름>"] 표 본문 TOML
	Hidden     bool   // 삭제 표시 — 있으면 Definition 은 보지 않는다
}

// ProviderOverrideResult 는 ApplyProviderOverrides 결과다.
type ProviderOverrideResult struct {
	Overridden []string            // 덮어쓴 공급자(이름순)
	Fields     map[string][]string // 덮어쓴 공급자 → 덮은 필드(이름순)
	Hidden     []string            // 뺀 공급자(이름순)
	// OwnKeyOnly — base_url 을 바꾼 공급자. 키는 자기 이름의 DB 키만 쓴다(env·같은 api_key_env 공유 키 없음).
	OwnKeyOnly map[string]bool
	Skipped    map[string]string // 쓰지 않은 행 → 사유
}

// ApplyProviderOverrides 는 덮어쓰기·삭제 표시 행을 이름순으로 설정에 얹는다. 콘솔 공급자·라우트 순서보다 먼저 부른다.
// hasOwnKey(name) 은 provider_keys 에 그 이름의 행이 있는지, refs(name) 은 설정 밖(DB 라우트 순서·발급 키)에서 그 공급자를
// 가리키는 곳이다 — 있으면 빼지 않는다. 둘 다 nil 이면 없는 것으로 본다. 걸린 행은 그 행만 건너뛰고 Skipped 에 사유를 둔다.
func (c *Config) ApplyProviderOverrides(rows []ProviderOverrideRow, hasOwnKey func(string) bool, refs func(string) []string) ProviderOverrideResult {
	res := ProviderOverrideResult{Fields: map[string][]string{}, OwnKeyOnly: map[string]bool{}, Skipped: map[string]string{}}
	sorted := append([]ProviderOverrideRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Name < sorted[j].Name })
	for _, row := range sorted {
		if row.Hidden {
			if r := callRefs(refs, row.Name); len(r) > 0 {
				res.Skipped[row.Name] = "가리키는 곳이 있어 빼지 않음: " + strings.Join(r, ", ")
				continue
			}
			if err := c.HideProvider(row.Name); err != nil {
				res.Skipped[row.Name] = err.Error()
				continue
			}
			res.Hidden = append(res.Hidden, row.Name)
			continue
		}
		file := c.Providers[row.Name]
		fields, err := c.OverrideProvider(row.Name, row.Definition)
		if err != nil {
			res.Skipped[row.Name] = err.Error()
			continue
		}
		if c.Providers[row.Name].BaseURL != file.BaseURL {
			if hasOwnKey == nil || !hasOwnKey(row.Name) {
				c.Providers[row.Name] = file
				res.Skipped[row.Name] = "base_url 을 바꾼 덮어쓰기는 이 공급자 이름의 DB 키가 있어야 쓴다 — env·공유 키를 새 주소로 보내지 않는다"
				continue
			}
			res.OwnKeyOnly[row.Name] = true
		}
		res.Overridden = append(res.Overridden, row.Name)
		res.Fields[row.Name] = fields
	}
	return res
}

func callRefs(refs func(string) []string, name string) []string {
	if refs == nil {
		return nil
	}
	return refs(name)
}
