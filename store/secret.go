package store

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// MasterKeyEnv 는 provider 키(ProviderKey)를 봉인하는 마스터 키의 환경변수 이름이다(llmgw#37). 값은 32바이트를
// base64(표준·URL, 패딩 유무 무관) 또는 hex 64자로 — 만들기: openssl rand -base64 32. 게이트웨이와 콘솔이 같은 값을 써야 한다
// (pig 에서는 llmgw.env 한 곳 — 게이트웨이는 env 로, 콘솔은 LLMGW_ENV 파일에서 읽는다).
const MasterKeyEnv = "LLMGW_MASTER_KEY"

// ErrNoMasterKey 는 마스터 키가 설정되지 않았을 때다.
var ErrNoMasterKey = errors.New(MasterKeyEnv + " 가 없다")

// sealPrefix 는 봉인 형식의 판이다. 형식을 바꾸면 판을 올리고 옛 판도 계속 연다.
const sealPrefix = "v1."

// MasterKey 는 provider 키를 봉인·해제하는 AES-256-GCM 키다. 여러 고루틴에서 함께 써도 된다.
type MasterKey struct {
	aead cipher.AEAD
	id   string
}

// ParseMasterKey 는 마스터 키 문자열을 읽는다. 에러 메시지에 값을 넣지 않는다.
func ParseMasterKey(s string) (*MasterKey, error) {
	s = strings.Trim(strings.TrimSpace(s), `"'`)
	if s == "" {
		return nil, ErrNoMasterKey
	}
	raw, err := decodeMasterKey(s)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(raw)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte("llmgw-master-key-id:"), raw...))
	return &MasterKey{aead: aead, id: hex.EncodeToString(sum[:4])}, nil
}

func decodeMasterKey(s string) ([]byte, error) {
	decoders := []func(string) ([]byte, error){
		hex.DecodeString, base64.StdEncoding.DecodeString, base64.RawStdEncoding.DecodeString,
		base64.URLEncoding.DecodeString, base64.RawURLEncoding.DecodeString,
	}
	for _, dec := range decoders {
		if b, err := dec(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%s: 32바이트(base64 또는 hex 64자)가 아니다", MasterKeyEnv)
}

// ID 는 마스터 키 지문(8자리 hex)이다 — 어느 마스터 키로 봉인했는지 대조하는 용도이고 키를 되찾을 수는 없다.
func (m *MasterKey) ID() string { return m.id }

// aad 는 봉인을 provider 이름에 묶는다 — 암호문을 다른 provider 행에 옮겨 붙이면 풀리지 않는다.
func aad(provider string) []byte { return []byte("llmgw/provider-key/" + provider) }

// clientAAD 는 클라이언트 키 봉인을 클라이언트 이름에 묶는다(llmgw#79). provider 봉인과 영역이 달라 서로 풀리지 않는다.
func clientAAD(name string) []byte { return []byte("llmgw/client-key/" + name) }

// Seal 은 provider 키를 봉인한다(무작위 nonce, 결과 = "v1." + base64(nonce|암호문)).
func (m *MasterKey) Seal(provider, key string) (string, error) { return m.seal(aad(provider), key) }

// Open 은 Seal 의 반대다. 다른 마스터 키·다른 provider·손상된 값이면 에러.
func (m *MasterKey) Open(provider, sealed string) (string, error) {
	return m.open(aad(provider), sealed)
}

// SealClientKey 는 콘솔이 발급한 클라이언트 키 원문을 봉인한다(llmgw#79, 복사 버튼용).
func (m *MasterKey) SealClientKey(name, key string) (string, error) {
	return m.seal(clientAAD(name), key)
}

// OpenClientKey 는 SealClientKey 의 반대다.
func (m *MasterKey) OpenClientKey(name, sealed string) (string, error) {
	return m.open(clientAAD(name), sealed)
}

// SealIntegrationKey 는 외부 연동 인증키를 봉인한다(llmgw#93). provider·client 봉인과 영역이 다르다.
func (m *MasterKey) SealIntegrationKey(name, key string) (string, error) {
	return m.seal([]byte("llmgw/integration-key/"+name), key)
}

// OpenIntegrationKey 는 SealIntegrationKey 의 반대다.
func (m *MasterKey) OpenIntegrationKey(name, sealed string) (string, error) {
	return m.open([]byte("llmgw/integration-key/"+name), sealed)
}

// SealMCPKey 는 MCP 업스트림 서버 토큰을 봉인한다(llmgw#207). provider·client·integration 봉인과 영역이 다르다.
func (m *MasterKey) SealMCPKey(server, key string) (string, error) {
	return m.seal([]byte("llmgw/mcp-key/"+server), key)
}

// OpenMCPKey 는 SealMCPKey 의 반대다.
func (m *MasterKey) OpenMCPKey(server, sealed string) (string, error) {
	return m.open([]byte("llmgw/mcp-key/"+server), sealed)
}

func (m *MasterKey) seal(ad []byte, key string) (string, error) {
	nonce := make([]byte, m.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := m.aead.Seal(nonce, nonce, []byte(key), ad)
	return sealPrefix + base64.StdEncoding.EncodeToString(out), nil
}

func (m *MasterKey) open(ad []byte, sealed string) (string, error) {
	body, ok := strings.CutPrefix(sealed, sealPrefix)
	if !ok {
		return "", errors.New("봉인 형식을 모름")
	}
	raw, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return "", fmt.Errorf("봉인 값 디코드 실패: %w", err)
	}
	ns := m.aead.NonceSize()
	if len(raw) < ns+m.aead.Overhead() {
		return "", errors.New("봉인 값이 너무 짧음")
	}
	plain, err := m.aead.Open(nil, raw[:ns], raw[ns:], ad)
	if err != nil {
		return "", errors.New("봉인 해제 실패(다른 마스터 키이거나 값이 손상됨)")
	}
	return string(plain), nil
}

// KeyHint 는 키 표시용 요약이다 — 16자 이상이면 앞 6자…끝 4자, 더 짧으면 길이만(짧은 키는 일부만 보여도 추측이 쉽다).
func KeyHint(key string) string {
	n := utf8.RuneCountInString(key)
	if n < 16 {
		return fmt.Sprintf("%d자", n)
	}
	r := []rune(key)
	return string(r[:6]) + "…" + string(r[n-4:])
}
