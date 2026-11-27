package gateway

import (
	"errors"
	"fmt"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/store"
	"gorm.io/gorm"
)

// 키 출처(KeySources·/admin/state).
const (
	KeySourceDB  = "db"
	KeySourceEnv = "env"
)

// providerKeys 는 provider 원래 키다(llmgw#37). DB provider_keys(콘솔이 관리, 마스터 키로 봉인)가 먼저이고, 없으면
// api_key_env 환경변수(기동 때 읽음)로 폴백한다. DB 는 요청이 올 때 최대 every 에 한 번 건수·최신 updated_at 을 보고
// 바뀌었으면 다시 읽는다(콘솔에서 바꾸면 재시작 없이 반영). 읽기 실패면 이전 값을 유지한다 — DB 가 잠깐 끊겼다고
// 키가 사라져 모든 호출이 401 이 되지 않게.
//
// 같은 api_key_env 를 쓰는 provider 는 DB 키도 공유한다(llmgw#46) — env 폴백이 이미 이름으로 공유되므로 같은 뜻이다.
// 자기 행이 없으면 같은 api_key_env 를 쓰는 다른 provider 의 행(이름순 첫 행)을 쓴다. 같은 계정 키로 provider 를 나눠
// 게이트·브레이커를 따로 둘 때(예: openrouter 유료 폴백과 openrouter-free 무료 모델) 키 행을 두 벌 두지 않게.
type providerKeys struct {
	env    map[string]string // provider → api_key_env 값
	keyEnv map[string]string // provider → api_key_env 이름(DB 키 공유 판단)
	db     *gorm.DB
	master *store.MasterKey // nil 이면 DB 키를 쓰지 않는다(마스터 키 없음)
	every  time.Duration

	lastCheck atomic.Int64
	mu        sync.RWMutex
	fromDB    map[string]string // provider → DB 키
	sharedDB  map[string]string // api_key_env 이름 → 그 이름을 쓰는 provider 중 이름순 첫 DB 키(llmgw#46)

	reloadMu sync.Mutex
	stamp    dbStamp // reloadMu 로 보호
	lastErr  string
}

// newProviderKeys 는 env 키를 읽고 DB 키를 처음 한 번 읽는다. 마스터 키가 잘못됐으면 에러(조용히 env 로 떨어지지 않게).
// ownOnly 는 자기 이름의 DB 키만 쓰는 provider 다 — 콘솔이 base_url 을 바꾼 설정 파일 공급자(llmgw#156). api_key_env 가 있어도
// env 로 폴백하지 않고, 같은 api_key_env 의 DB 키를 공유하지도 주지도 않는다(그 키를 새 주소로, 새 키를 옛 주소로 보내지 않게).
func newProviderKeys(providers map[string]*config.ProviderConfig, db *gorm.DB, ownOnly map[string]bool) (*providerKeys, error) {
	k := &providerKeys{env: map[string]string{}, keyEnv: map[string]string{}, db: db, every: 5 * time.Second, fromDB: map[string]string{}}
	for name, p := range providers {
		if p.APIKeyEnv != "" && !ownOnly[name] {
			k.keyEnv[name] = p.APIKeyEnv
			if v := os.Getenv(p.APIKeyEnv); v != "" {
				k.env[name] = v
			}
		}
	}
	if db != nil {
		m, err := store.ParseMasterKey(os.Getenv(store.MasterKeyEnv))
		switch {
		case errors.Is(err, store.ErrNoMasterKey):
			log.Printf("llmgw: %s 없음 — provider_keys(DB) 를 쓰지 않고 api_key_env 만 본다", store.MasterKeyEnv)
		case err != nil:
			return nil, err
		default:
			k.master = m
			k.reload()
		}
	}
	return k, nil
}

// get 은 provider 의 키다(DB → env). 없으면 빈 문자열.
func (k *providerKeys) get(name string) string {
	v, _ := k.lookup(name)
	return v
}

// lookup 은 키와 출처(KeySourceDB·KeySourceEnv, 없으면 빈 값)다. 자기 DB 행 → 같은 api_key_env 의 DB 행 → env 순.
func (k *providerKeys) lookup(name string) (string, string) {
	k.maybeReload()
	k.mu.RLock()
	v := k.fromDB[name]
	if v == "" {
		if env := k.keyEnv[name]; env != "" {
			v = k.sharedDB[env]
		}
	}
	k.mu.RUnlock()
	if v != "" {
		return v, KeySourceDB
	}
	if v := k.env[name]; v != "" {
		return v, KeySourceEnv
	}
	return "", ""
}

func (k *providerKeys) maybeReload() {
	if k.master == nil {
		return
	}
	now := time.Now().UnixNano()
	if last := k.lastCheck.Load(); now-last >= int64(k.every) && k.lastCheck.CompareAndSwap(last, now) {
		k.reload()
	}
}

func (k *providerKeys) reload() {
	k.reloadMu.Lock()
	defer k.reloadMu.Unlock()
	var n int64
	if err := k.db.Model(&store.ProviderKey{}).Count(&n).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: provider_keys 확인 실패 — 이전 키 유지: %v", err))
		return
	}
	// max(updated_at) 집계는 sqlite 가 문자열로 돌려줘 시각으로 못 읽는다 → 최신 행 하나를 모델로 읽는다(clients_db.go 와 같은 방식).
	var latest []store.ProviderKey
	if err := k.db.Select("provider", "updated_at").Order("updated_at desc").Limit(1).Find(&latest).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: provider_keys 확인 실패 — 이전 키 유지: %v", err))
		return
	}
	cur := dbStamp{n: n, set: true}
	if len(latest) == 1 {
		cur.max = latest[0].UpdatedAt
	}
	if k.stamp.set && k.stamp.n == cur.n && k.stamp.max.Equal(cur.max) {
		return
	}
	var rows []store.ProviderKey
	if err := k.db.Order("provider").Find(&rows).Error; err != nil {
		k.logOnce(fmt.Sprintf("llmgw: provider_keys 읽기 실패 — 이전 키 유지: %v", err))
		return
	}
	next := make(map[string]string, len(rows))
	shared := map[string]string{}
	for _, r := range rows { // provider 이름순 — 공유는 첫 행이 이긴다
		v, err := k.master.Open(r.Provider, r.Cipher)
		if err != nil || v == "" {
			// 값은 남기지 않는다. 이 provider 는 env 로 폴백한다.
			log.Printf("llmgw: provider_keys %s 건너뜀(마스터 키 지문 %s, 지금 %s): %v", r.Provider, r.KeyID, k.master.ID(), err)
			continue
		}
		next[r.Provider] = v
		if env := k.keyEnv[r.Provider]; env != "" && shared[env] == "" {
			shared[env] = v
		}
	}
	k.mu.Lock()
	k.fromDB, k.sharedDB = next, shared
	k.mu.Unlock()
	k.stamp, k.lastErr = cur, ""
	log.Printf("llmgw: provider_keys 반영 — DB 키 %d개", len(next))
}

func (k *providerKeys) logOnce(msg string) {
	if msg != k.lastErr {
		log.Print(msg)
		k.lastErr = msg
	}
}

// CheckProviderKeys 는 기동하지 않고 provider 키가 다 있는지 본다(배포 전 검증, llmgw#42). DB 모드면 provider_keys 를 읽기만 한다 —
// 스키마·요청 로그를 건드리지 않는다. 돌려주는 map 은 provider → 출처(db·env, 없으면 ""). api_key_env 가 있는 provider 에 키가 없으면 에러.
// DB 모드면 콘솔 공급자(llmgw#149)도 cfg 에 더해 출처를 보인다 — 콘솔 공급자의 키 없음은 key_optional 처럼 에러가 아니다.
func CheckProviderKeys(cfg *config.Config) (map[string]string, error) {
	var db *gorm.DB
	var ownOnly map[string]bool
	if dsn := os.Getenv(cfg.Server.DatabaseURLEnv); dsn != "" {
		d, err := store.Open(dsn)
		if err != nil {
			return nil, err
		}
		if sqlDB, err := d.DB(); err == nil {
			defer sqlDB.Close()
		}
		db = d
		if db.Migrator().HasTable(&store.ProviderOverride{}) { // 스키마를 만들지 않는다 — 아직 없으면 덮어쓰기도 없다(llmgw#156)
			ownOnly = applyProviderOverrides(cfg, db).OwnKeyOnly
		}
		if db.Migrator().HasTable(&store.ConsoleProvider{}) { // 스키마를 만들지 않는다 — 아직 없으면 콘솔 공급자도 없다
			applyConsoleProviders(cfg, db)
		}
	}
	keys, err := newProviderKeys(cfg.Providers, db, ownOnly)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(cfg.Providers))
	var missing []string
	for name, p := range cfg.Providers {
		_, out[name] = keys.lookup(name)
		// key_optional 은 키 없이도 뜬다(llmgw#45). 주소를 바꾼 덮어쓰기(llmgw#156)는 콘솔 공급자처럼 키 없으면 건너뛴다.
		if p.APIKeyEnv != "" && out[name] == "" && !p.KeyOptional && !ownOnly[name] {
			missing = append(missing, name+"("+p.APIKeyEnv+")")
		}
	}
	if len(missing) > 0 {
		sort.Strings(missing)
		return out, fmt.Errorf("키 없음 — DB provider_keys 에도 환경변수에도 없다: %s", strings.Join(missing, ", "))
	}
	return out, nil
}

// KeySources 는 provider 별 키 출처다(db·env, 키가 없으면 빈 값). 값은 싣지 않는다(/admin/state, llmgw#37).
func (g *Gateway) KeySources() map[string]string {
	out := make(map[string]string, len(g.cfg.Providers))
	for name := range g.cfg.Providers {
		_, out[name] = g.keys.lookup(name)
	}
	return out
}

// errNoKey 는 키가 필요한 provider 에 키가 없어 그 step 을 건너뛴 사유다(llmgw#45 — key_optional provider 의 콘솔 등록 전, 또는 키를 지운 뒤).
var errNoKey = errors.New("공급자 키 없음")

// keyMissing 은 provider 에 키가 필요한데(api_key_env 가 있거나 콘솔 공급자·주소를 바꾼 덮어쓰기인데, llmgw#149·#156) 쓸 키가 없는지다.
func (g *Gateway) keyMissing(name string) bool {
	return (g.cfg.Providers[name].APIKeyEnv != "" || g.dbKeyOnly(name)) && g.keys.get(name) == ""
}

// stepSkip 은 step 의 provider 를 부르지 않고 건너뛸 사유다("" 면 시도한다) — 외부 차단(chainGuard)과 키 없음.
func (g *Gateway) stepSkip(guard *chainGuard, name string) string {
	if why := guard.skip(g.cfg.Providers[name]); why != "" {
		return why
	}
	if g.keyMissing(name) {
		return errNoKey.Error()
	}
	return ""
}
