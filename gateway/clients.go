package gateway

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/class"
	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gate"
	"gorm.io/gorm"
)

// clientsReloadEvery 는 clients_file 의 변경을 확인하는 최소 간격이다. 인증 요청이 올 때 이 간격이 지났으면
// 파일 상태(stat)만 보고, 바뀌었을 때만 다시 읽는다.
const clientsReloadEvery = 2 * time.Second

// clientsFileVersion 은 이 게이트웨이가 읽을 수 있는 clients_file 형식 버전이다.
const clientsFileVersion = 1

// clientsFile 은 server.clients_file(JSON) 형식이다. 관리 콘솔이 같은 디렉터리의 임시 파일에 쓴 뒤
// rename 으로 통째로 바꾼다 — 게이트웨이는 읽기만 한다.
//
//	{"version":1,"clients":[{"name":"codex-bank","key_hash":"<hex sha256(키)>","key_prefix":"llmgw_ab12cd",
//	  "routes":["*"],"passthrough":["qwen"],"rpm":60,"max_concurrency":4,"max_queue":0,"queue_timeout":"30s",
//	  "allow_external":false,"disabled":false,"created_at":"2026-10-02 18:00:00.000","note":""}]}
type clientsFile struct {
	Version int             `json:"version"`
	Clients []dynamicClient `json:"clients"`
}

// dynamicClient 는 clients_file 의 클라이언트 한 줄이다. 빠진 필드는 ClientConfig 의 0 값과 같게 본다
// (routes 가 비면 전부 허용, passthrough 가 비면 provider 직접 지정·중계 모두 불가, allow_external 이 없으면 true).
type dynamicClient struct {
	Name           string   `json:"name"`
	KeyHash        string   `json:"key_hash"`   // hex(sha256(키 전체)). 키 원문은 파일에 두지 않는다
	KeyPrefix      string   `json:"key_prefix"` // 키 앞 12자(화면 표시용, 게이트웨이는 쓰지 않는다)
	Routes         []string `json:"routes"`
	Passthrough    []string `json:"passthrough"`
	MCPServers     []string `json:"mcp_servers"`
	MCPTools       []string `json:"mcp_tools"`
	RPM            int      `json:"rpm"`
	MaxConcurrency int      `json:"max_concurrency"`
	MaxQueue       int      `json:"max_queue"`
	QueueTimeout   string   `json:"queue_timeout"` // "30s" 같은 duration. 비우면 기본 60s
	AllowExternal  *bool    `json:"allow_external"`
	Class          string   `json:"class"`    // interactive(기본) | batch (llmgw#41)
	Disabled       bool     `json:"disabled"` // true 면 키가 맞아도 401
	CreatedAt      string   `json:"created_at"`
	Note           string   `json:"note"`
	RotatedAt      string   `json:"rotated_at"` // 콘솔이 적는 재발급 시각(게이트웨이는 쓰지 않는다. DB 이관 때만 읽음)
	ExpiresAt      string   `json:"expires_at"` // KST "2006-01-02 15:04:05.000" — 이 시각부터 인증 거절(비면 만료 없음, llmgw#50)
}

// clientEntry 는 클라이언트 하나의 설정·게이트·통계다. 만든 뒤에는 고치지 않고 통째로 바꾼다
// (요청이 들고 있는 옛 항목은 그대로 일관된 값을 본다).
type clientEntry struct {
	cfg      *config.ClientConfig
	gate     *gate.Gate
	stats    *clientStats
	dynamic  bool      // clients_file 에서 온 클라이언트
	disabled bool      // 동적 클라이언트 비활성(인증 거절)
	keyHash  []byte    // 동적 클라이언트: sha256(키)
	expires  time.Time // 동적 클라이언트 만료 시각(zero = 없음). 지나면 인증 거절 — 다시 읽기를 기다리지 않는다
}

// clientRegistry 는 설정(toml) 의 정적 클라이언트와 clients_file 의 동적 클라이언트를 함께 든다.
// 정적 클라이언트는 기동 때 한 번 만들고, 동적 클라이언트는 파일이 바뀌면 다시 읽어 더하거나 바꾼다.
// 같은 이름이 다시 읽혀도 통계 카운터는 이어 간다. 한도(rpm·동시·대기열·queue_timeout)가 바뀌면 게이트를
// 새로 만든다 — 진행 중인 요청은 옛 게이트에서 끝나므로 바꾼 직후 잠시 두 게이트의 몫이 겹칠 수 있다.
type clientRegistry struct {
	mu      sync.RWMutex
	entries map[string]*clientEntry

	path      string        // server.clients_file (비면 동적 클라이언트 없음). db 가 있으면 쓰지 않는다
	db        *gorm.DB      // DB 모드(llm#126): client_keys 테이블에서 읽는다
	every     time.Duration // 변경 확인 최소 간격
	lastCheck atomic.Int64  // 마지막 확인 시각(UnixNano)

	reloadMu sync.Mutex  // 다시 읽기는 한 번에 하나만
	fileInfo os.FileInfo // 마지막으로 반영한 파일 상태(reloadMu 로 보호). nil = 아직 없음
	dbStamp  dbStamp     // DB 모드: 마지막으로 반영한 테이블 상태(reloadMu 로 보호)
	lastErr  string      // 같은 에러를 2초마다 되풀이해 남기지 않게(reloadMu 로 보호)
}

// newClientGate 는 클라이언트 한도로 게이트를 만든다(브레이커 없음).
func newClientGate(c *config.ClientConfig) *gate.Gate {
	return gate.New(&config.ProviderConfig{
		RPM: c.RPM, MaxConcurrency: c.MaxConcurrency, MaxQueue: c.MaxQueue, QueueTimeout: c.QueueTimeout,
	})
}

func newClientRegistry(static map[string]*config.ClientConfig, path string, db *gorm.DB) *clientRegistry {
	if db != nil {
		path = "" // DB 가 있으면 파일은 보지 않는다
	}
	r := &clientRegistry{entries: map[string]*clientEntry{}, path: path, db: db, every: clientsReloadEvery}
	for name, c := range static {
		r.entries[name] = &clientEntry{cfg: c, gate: newClientGate(c), stats: &clientStats{}}
	}
	return r
}

// fileBacked 는 clients_file 이나 DB 를 쓰는지다. 쓰면 정적 클라이언트가 없어도 서버를 인증 없이 열지 않는다.
func (r *clientRegistry) fileBacked() bool { return r.path != "" || r.db != nil }

// source 는 동적 클라이언트를 읽는 곳의 이름이다 — 로그 문구용(DB 모드는 client_keys, 아니면 clients_file, llmgw#148).
func (r *clientRegistry) source() string {
	if r.db != nil {
		return "client_keys"
	}
	return "clients_file"
}

// get 은 클라이언트 항목을 돌려준다(없으면 nil).
func (r *clientRegistry) get(name string) *clientEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.entries[name]
}

// snapshot 은 지금 등록된 항목의 복사본이다(통계용).
func (r *clientRegistry) snapshot() map[string]*clientEntry {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make(map[string]*clientEntry, len(r.entries))
	for k, v := range r.entries {
		out[k] = v
	}
	return out
}

// authenticate 는 Bearer 키를 동적 클라이언트 이름으로 바꾼다. 키의 sha256 을 모든 활성 항목과 상수 시간으로 비교한다.
func (r *clientRegistry) authenticate(key string) (string, bool) {
	if key == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(key))
	r.mu.RLock()
	defer r.mu.RUnlock()
	name, found := "", false
	now := time.Now()
	for n, e := range r.entries {
		if !e.dynamic || e.disabled || (!e.expires.IsZero() && !now.Before(e.expires)) {
			continue
		}
		if subtle.ConstantTimeCompare(sum[:], e.keyHash) == 1 {
			name, found = n, true
		}
	}
	return name, found
}

// maybeReload 는 마지막 확인 뒤 every 가 지났으면 파일 상태를 보고, 바뀌었으면 다시 읽는다.
// 인증 요청마다 부르지만 실제 stat 은 간격당 한 번, 한 고루틴만 한다.
func (r *clientRegistry) maybeReload() {
	if r.path == "" && r.db == nil {
		return
	}
	now := time.Now().UnixNano()
	last := r.lastCheck.Load()
	if now-last < int64(r.every) || !r.lastCheck.CompareAndSwap(last, now) {
		return
	}
	r.reload(false)
}

// reload 는 clients_file 을 확인해 바뀌었으면(또는 force) 다시 읽어 반영한다.
//   - 파일이 없으면 동적 클라이언트를 모두 뺀다(닫힌 쪽으로 실패).
//   - 읽기·해석 실패면 이전 목록을 그대로 두고 stderr 에 남긴다.
func (r *clientRegistry) reload(force bool) {
	if r.db != nil {
		r.reloadDB(force)
		return
	}
	if r.path == "" {
		return
	}
	r.reloadMu.Lock()
	defer r.reloadMu.Unlock()
	fi, err := os.Stat(r.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			if force || r.fileInfo != nil {
				r.apply(nil)
				log.Printf("llmgw: clients_file %s 없음 — 동적 클라이언트 0개", r.path)
			}
			r.fileInfo, r.lastErr = nil, ""
			return
		}
		r.logOnce(fmt.Sprintf("llmgw: clients_file %s 확인 실패 — 이전 목록 유지: %v", r.path, err))
		return
	}
	if !force && r.fileInfo != nil && os.SameFile(r.fileInfo, fi) &&
		fi.ModTime().Equal(r.fileInfo.ModTime()) && fi.Size() == r.fileInfo.Size() {
		return
	}
	list, err := readClientsFile(r.path)
	r.fileInfo = fi // 실패해도 같은 파일을 2초마다 다시 읽지 않는다(고치면 mtime 이 바뀌어 다시 읽힌다)
	if err != nil {
		r.logOnce(fmt.Sprintf("llmgw: clients_file %s 읽기 실패 — 이전 목록 유지: %v", r.path, err))
		return
	}
	r.lastErr = ""
	n, disabled := r.apply(list)
	log.Printf("llmgw: clients_file %s 반영 — 동적 클라이언트 %d개(비활성 %d)", r.path, n, disabled)
}

func (r *clientRegistry) logOnce(msg string) {
	if msg != r.lastErr {
		log.Print(msg)
		r.lastErr = msg
	}
}

// loadedClient 는 검증을 마친 동적 클라이언트다.
type loadedClient struct {
	name     string
	cfg      *config.ClientConfig
	hash     []byte
	disabled bool
	expires  time.Time
}

// readClientsFile 은 clients_file 을 읽어 검증한다. 파일 전체가 깨졌으면 에러, 항목 하나가 잘못됐으면
// 그 항목만 빼고 stderr 에 남긴다(빠진 클라이언트는 인증되지 않는다).
func readClientsFile(path string) ([]loadedClient, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var f clientsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("JSON: %w", err)
	}
	if f.Version > clientsFileVersion {
		return nil, fmt.Errorf("version %d 는 지원하지 않음(최대 %d)", f.Version, clientsFileVersion)
	}
	out := make([]loadedClient, 0, len(f.Clients))
	names, hashes := map[string]bool{}, map[string]string{}
	for i, d := range f.Clients {
		lc, err := d.load()
		if err == nil && names[lc.name] {
			err = errors.New("이름 중복")
		}
		if err == nil && hashes[string(lc.hash)] != "" {
			err = fmt.Errorf("key_hash 가 %q 와 같음", hashes[string(lc.hash)])
		}
		if err != nil {
			log.Printf("llmgw: clients_file %s 항목 %d(%q) 건너뜀: %v", path, i, d.Name, err)
			continue
		}
		names[lc.name], hashes[string(lc.hash)] = true, lc.name
		out = append(out, lc)
	}
	return out, nil
}

// load 는 파일 항목을 ClientConfig 로 바꾼다. 기본값은 정적 클라이언트와 같다(queue_timeout 60s).
func (d *dynamicClient) load() (loadedClient, error) {
	name := strings.TrimSpace(d.Name)
	if name == "" {
		return loadedClient{}, errors.New("name 없음")
	}
	hash, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(d.KeyHash)))
	if err != nil || len(hash) != sha256.Size {
		return loadedClient{}, errors.New("key_hash 는 sha256 hex 64자여야 함")
	}
	if !class.Valid(d.Class) {
		return loadedClient{}, fmt.Errorf("class %q (interactive|batch)", d.Class)
	}
	c := &config.ClientConfig{
		Routes: d.Routes, Passthrough: d.Passthrough, MCPServers: d.MCPServers, MCPTools: d.MCPTools,
		RPM: d.RPM, MaxConcurrency: d.MaxConcurrency, MaxQueue: d.MaxQueue, AllowExternal: d.AllowExternal, Class: d.Class,
	}
	if s := strings.TrimSpace(d.QueueTimeout); s != "" {
		if err := c.QueueTimeout.UnmarshalText([]byte(s)); err != nil {
			return loadedClient{}, fmt.Errorf("queue_timeout: %w", err)
		}
	}
	if c.QueueTimeout.Duration <= 0 {
		c.QueueTimeout.Duration = 60 * time.Second
	}
	lc := loadedClient{name: name, cfg: c, hash: hash, disabled: d.Disabled}
	if s := strings.TrimSpace(d.ExpiresAt); s != "" {
		t, err := time.ParseInLocation(logTSLayout, s, kstLoc)
		if err != nil {
			return loadedClient{}, fmt.Errorf("expires_at %q (KST %s)", s, logTSLayout)
		}
		lc.expires = t
	}
	return lc, nil
}

// sameLimits 는 게이트를 다시 만들어야 하는 한도가 그대로인지다.
func sameLimits(a, b *config.ClientConfig) bool {
	return a.RPM == b.RPM && a.MaxConcurrency == b.MaxConcurrency && a.MaxQueue == b.MaxQueue &&
		a.QueueTimeout.Duration == b.QueueTimeout.Duration
}

// apply 는 새 동적 클라이언트 목록을 반영한다. 정적 클라이언트와 이름이 같으면 정적(toml)이 이기고 경고를 남긴다.
// 목록에서 빠진 동적 클라이언트는 설정·게이트·통계를 모두 지운다. 반영한 수와 그중 비활성 수를 돌려준다.
func (r *clientRegistry) apply(list []loadedClient) (n, disabled int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	seen := make(map[string]bool, len(list))
	for _, lc := range list {
		old := r.entries[lc.name]
		if old != nil && !old.dynamic {
			log.Printf("llmgw: %s 의 client %q 는 설정 파일(toml) client 와 이름이 같아 무시함 — 설정 파일이 우선", r.source(), lc.name)
			continue
		}
		seen[lc.name] = true
		e := &clientEntry{cfg: lc.cfg, dynamic: true, disabled: lc.disabled, keyHash: lc.hash, expires: lc.expires}
		if old != nil {
			e.stats = old.stats // 같은 이름이면 카운터를 이어 간다
			if sameLimits(old.cfg, lc.cfg) {
				e.gate = old.gate // 한도가 같으면 진행 중인 요청 수·대기열도 이어 간다
			}
		}
		if e.stats == nil {
			e.stats = &clientStats{}
		}
		if e.gate == nil {
			e.gate = newClientGate(lc.cfg)
		}
		if lc.disabled {
			disabled++
		}
		r.entries[lc.name] = e
	}
	for name, e := range r.entries {
		if e.dynamic && !seen[name] {
			delete(r.entries, name)
		}
	}
	return len(seen), disabled
}

// dynamicNames 는 지금 등록된 동적 클라이언트 이름이다(정렬).
func (r *clientRegistry) dynamicNames() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []string
	for n, e := range r.entries {
		if e.dynamic {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}
