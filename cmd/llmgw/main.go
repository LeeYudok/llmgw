// llmgw 는 설정 파일 기반 LLM 게이트웨이 CLI 다.
//
//	llmgw -config llmgw.toml call -route news-deep "요약할 내용"     # 1회 호출, 결과·시도 기록 출력
//	llmgw -config llmgw.toml call -route news-deep -file article.txt
//	llmgw -config llmgw.toml serve                                   # OpenAI 호환 서버 (model = 라우트 이름 또는 provider[/모델])
//	llmgw -config llmgw.toml burst -route fast -n 40 "질문"     # 동시 N 건으로 대기열·폴백 동작 확인
//	llmgw -config llmgw.toml import-clients clients.json           # 옛 clients.json → DB client_keys (DB 모드, 1회 이관)
//	llmgw -config llmgw.toml import-log requests.jsonl             # 옛 requests.jsonl → DB request_logs (여러 번 돌려도 안전)
//	llmgw -config llmgw.toml check                                 # 설정 검증 + provider 키 출처(DB 읽기만, 기동 안 함, 값 출력 없음)
//
// provider 키는 DB 모드면 provider_keys(LLMGW_MASTER_KEY 로 봉인)가 먼저, 없으면 각 provider 의 api_key_env 환경변수(llmgw#37).
// -env 파일은 환경변수에 없는 키만 채운다.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/leeyudok/llmgw/config"
	"github.com/leeyudok/llmgw/gateway"
)

func main() {
	home, _ := os.UserHomeDir()
	cfgPath := flag.String("config", "llmgw.toml", "설정 파일(.toml/.yaml)")
	envPath := flag.String("env", filepath.Join(home, ".llmgw.env"), "KEY=VALUE 파일(환경변수에 없는 키만 채움, 없으면 무시)")
	echoMode := flag.Bool("echo", false, "내장 에코 프로바이더 활성화(설정 파일 없이도 기동·테스트 가능)")
	addrOverride := flag.String("addr", "", "서버 바인드 주소 덮어쓰기(예: 127.0.0.1:17903)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "사용: llmgw [-config f] [-env f] [-echo] [-addr a] call|embed|serve|burst|import-clients|import-log|check ...")
		flag.PrintDefaults()
	}
	flag.Parse()
	if flag.NArg() == 0 {
		flag.Usage()
		os.Exit(2)
	}
	loadEnv(*envPath)
	configExplicit := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "config" {
			configExplicit = true
		}
	})
	var cfg *config.Config
	if *echoMode && !configExplicit {
		if _, err := os.Stat(*cfgPath); errors.Is(err, os.ErrNotExist) {
			cfg = config.NewEchoConfig(*addrOverride)
		}
	}
	if cfg == nil {
		var err error
		cfg, err = config.LoadConfig(*cfgPath)
		if err != nil {
			log.Fatal(err)
		}
		if *echoMode {
			cfg.EnableEcho()
			if err := cfg.Validate(); err != nil {
				log.Fatal(err)
			}
		}
	}
	if *addrOverride != "" {
		cfg.Server.Addr = *addrOverride
	}
	if flag.Arg(0) == "check" { // 기동하지 않는다 — DB 는 읽기만(llmgw#42)
		os.Exit(cmdCheck(cfg))
	}
	if lim := int64(cfg.Server.MemoryLimit); lim > 0 {
		debug.SetMemoryLimit(lim) // GOMEMLIMIT 과 같다: 이 근처에서 GC 를 더 돌려 OOM 킬을 피한다
	}
	gw, err := gateway.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	defer gw.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	args := flag.Args()[1:]
	switch flag.Arg(0) {
	case "call":
		os.Exit(cmdCall(ctx, gw, args))
	case "embed":
		os.Exit(cmdEmbed(ctx, gw, args))
	case "serve":
		os.Exit(cmdServe(ctx, gw, *cfgPath))
	case "burst":
		os.Exit(cmdBurst(ctx, gw, args))
	case "import-clients", "import-log":
		os.Exit(cmdImport(gw, flag.Arg(0), args))
	default:
		flag.Usage()
		os.Exit(2)
	}
}

// cmdCheck 는 설정(이미 LoadConfig 에서 검증)과 provider 키 출처를 확인한다. 값은 출력하지 않는다.
func cmdCheck(cfg *config.Config) int {
	src, err := gateway.CheckProviderKeys(cfg)
	names := make([]string, 0, len(src))
	for n := range src {
		names = append(names, n)
	}
	sort.Strings(names)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		s := src[n]
		if s == "" {
			s = "-"
		}
		parts = append(parts, n+"="+s)
	}
	fmt.Println("키 출처: " + strings.Join(parts, " "))
	if err != nil {
		log.Print(err)
		return 1
	}
	fmt.Println("config OK")
	return 0
}

func cmdCall(ctx context.Context, gw *gateway.Gateway, args []string) int {
	fs := flag.NewFlagSet("call", flag.ExitOnError)
	route := fs.String("route", "", "라우트 이름")
	file := fs.String("file", "", "프롬프트를 파일에서 읽기")
	system := fs.String("system", "", "system 메시지")
	asJSON := fs.Bool("json", false, "JSON 응답 강제")
	fs.Parse(args)
	prompt := strings.Join(fs.Args(), " ")
	if *file != "" {
		b, err := os.ReadFile(*file)
		if err != nil {
			log.Print(err)
			return 1
		}
		prompt = strings.TrimSpace(prompt + "\n\n" + string(b))
	}
	if *route == "" || prompt == "" {
		log.Print("-route 와 프롬프트가 필요하다")
		return 2
	}
	req := gateway.Request{Route: *route, JSON: *asJSON}
	if *system != "" {
		req.Messages = append(req.Messages, gateway.Message{Role: "system", Content: *system})
	}
	req.Messages = append(req.Messages, gateway.Message{Role: "user", Content: prompt})

	resp, err := gw.Call(ctx, req)
	if err != nil {
		var ce *gateway.ChainError
		if errors.As(err, &ce) {
			err = errors.New(ce.Detail())
		}
		log.Print(err)
		return 1
	}
	fmt.Println(resp.Content)
	fmt.Fprintf(os.Stderr, "\n--- provider=%s model=%s latency=%s tokens=%d/%d(reasoning %d)\n",
		resp.Provider, resp.Model, resp.Latency.Round(time.Millisecond), resp.Usage.PromptTokens,
		resp.Usage.CompletionTokens, resp.Usage.ReasoningTokens)
	for _, a := range resp.Attempts {
		status := "ok"
		if a.Error != "" {
			status = a.Error
			if a.Detail != "" && a.Detail != a.Error {
				status += " — " + a.Detail // CLI 는 운영자용이라 upstream 원문까지 보여준다
			}
		}
		fmt.Fprintf(os.Stderr, "    step%d %-10s %-6s wait=%dms call=%dms %s\n", a.Step, a.Provider, a.Reasoning, a.WaitedMS, a.LatencyMS, status)
	}
	return 0
}

// cmdEmbed 는 embeddings 라우트를 한 번 부르고 벡터 수·차원·처리 provider 를 보여준다(벡터 값은 출력하지 않는다).
func cmdEmbed(ctx context.Context, gw *gateway.Gateway, args []string) int {
	fs := flag.NewFlagSet("embed", flag.ExitOnError)
	route := fs.String("route", "", "라우트 이름(kind = embeddings)")
	fs.Parse(args)
	if *route == "" || fs.NArg() == 0 {
		log.Print("-route 와 텍스트 1개 이상이 필요하다")
		return 2
	}
	input, _ := json.Marshal(fs.Args())
	resp, err := gw.Embed(ctx, gateway.EmbedRequest{Route: *route, Input: input})
	if err != nil {
		var ce *gateway.ChainError
		if errors.As(err, &ce) {
			err = errors.New(ce.Detail())
		}
		log.Print(err)
		return 1
	}
	var data []struct {
		Embedding []float64 `json:"embedding"`
	}
	json.Unmarshal(resp.Data, &data)
	dims := 0
	if len(data) > 0 {
		dims = len(data[0].Embedding)
	}
	fmt.Printf("vectors=%d dims=%d provider=%s model=%s latency=%s prompt_tokens=%d\n",
		len(data), dims, resp.Provider, resp.Model, resp.Latency.Round(time.Millisecond), resp.Usage.PromptTokens)
	for _, a := range resp.Attempts {
		status := "ok"
		if a.Error != "" {
			status = a.Error
			if a.Detail != "" && a.Detail != a.Error {
				status += " — " + a.Detail
			}
		}
		fmt.Fprintf(os.Stderr, "    step%d %-10s wait=%dms call=%dms %s\n", a.Step, a.Provider, a.WaitedMS, a.LatencyMS, status)
	}
	return 0
}

func cmdServe(ctx context.Context, gw *gateway.Gateway, cfgPath string) int {
	if err := gw.CheckClientKeys(); err != nil {
		log.Print(err)
		return 1
	}
	addr := gw.ServerAddr()
	sw := &swapHandler{}
	sw.set(gw)
	gw.SetReloader(sw.reloader(cfgPath, addr))
	srv := &http.Server{Addr: addr, Handler: sw, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
		sw.closeCurrent(gw) // 기동 때 만든 gw 는 main 의 defer 가 닫는다
	}()
	log.Printf("llmgw listening on %s (routes: %s)", addr, strings.Join(sortedRoutes(gw), ", "))
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Print(err)
		return 1
	}
	return 0
}

// swapHandler 는 설정 다시 읽기(POST /admin/reload, llmgw#1)로 게이트웨이를 무중단으로 갈아 끼운다.
// 새 요청은 새 게이트웨이로 가고, 옛 게이트웨이는 진행 중 요청이 끝나면(최대 reloadDrain) 닫힌다.
// listen 주소는 바꿀 수 없어 경고만 돌려준다.
type swapHandler struct {
	mu  sync.Mutex // 다시 읽기는 한 번에 하나
	cur atomic.Pointer[swapTarget]
}

type swapTarget struct {
	gw *gateway.Gateway
	h  http.Handler
}

const reloadDrain = 10 * time.Minute

func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.cur.Load().h.ServeHTTP(w, r)
}

func (s *swapHandler) set(gw *gateway.Gateway) *swapTarget {
	return s.cur.Swap(&swapTarget{gw: gw, h: gw.Handler()})
}

// closeCurrent 는 종료 때 지금 게이트웨이를 닫는다. 기동 때 만든 것(first)이면 main 이 닫으므로 건너뛴다.
func (s *swapHandler) closeCurrent(first *gateway.Gateway) {
	if t := s.cur.Load(); t != nil && t.gw != first {
		t.gw.Close()
	}
}

func (s *swapHandler) reloader(cfgPath, addr string) func() (*gateway.ReloadResult, error) {
	var self func() (*gateway.ReloadResult, error)
	self = func() (*gateway.ReloadResult, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		cfg, err := config.LoadConfig(cfgPath)
		if err != nil {
			return nil, err
		}
		next, err := gateway.New(cfg)
		if err != nil {
			return nil, err
		}
		if err := next.CheckClientKeys(); err != nil {
			next.Close()
			return nil, err
		}
		old := s.cur.Load().gw
		next.CarryRuntime(old)
		next.SetReloader(self)
		s.set(next)
		res := next.ConfigSummary()
		if next.ServerAddr() != addr {
			res.Warnings = append(res.Warnings, fmt.Sprintf("server.addr 변경(%s → %s)은 재시작해야 반영된다", addr, next.ServerAddr()))
		}
		log.Printf("llmgw: 설정 다시 읽음 — provider %d · route %d (routes: %s)", res.Providers, res.Routes, strings.Join(sortedRoutes(next), ", "))
		old.DrainAndClose(reloadDrain)
		return res, nil
	}
	return self
}

// cmdBurst 는 같은 라우트에 동시 N 건을 쏴서 프로바이더별 처리 분포·대기·폴백을 요약한다.
// 요청마다 번호를 붙여 동일 요청 합치기(singleflight)에 걸리지 않게 한다.
func cmdBurst(ctx context.Context, gw *gateway.Gateway, args []string) int {
	fs := flag.NewFlagSet("burst", flag.ExitOnError)
	route := fs.String("route", "", "라우트 이름")
	n := fs.Int("n", 20, "동시 요청 수")
	fs.Parse(args)
	prompt := strings.Join(fs.Args(), " ")
	if *route == "" || prompt == "" {
		log.Print("-route 와 프롬프트가 필요하다")
		return 2
	}
	type row struct {
		provider string
		lat      time.Duration
		steps    int
		err      error
	}
	rows := make([]row, *n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range *n {
		wg.Go(func() {
			t := time.Now()
			req := gateway.Request{Route: *route, Messages: []gateway.Message{{Role: "user", Content: fmt.Sprintf("[%d] %s", i, prompt)}}}
			resp, err := gw.Call(ctx, req)
			r := row{lat: time.Since(t), err: err}
			if err == nil {
				r.provider, r.steps = resp.Provider, len(resp.Attempts)
			}
			rows[i] = r
		})
	}
	wg.Wait()
	byProv := map[string][]time.Duration{}
	fails, fell := 0, 0
	for _, r := range rows {
		if r.err != nil {
			fails++
			continue
		}
		byProv[r.provider] = append(byProv[r.provider], r.lat)
		if r.steps > 1 {
			fell++
		}
	}
	fmt.Printf("burst route=%s n=%d wall=%s 실패=%d 폴백거친요청=%d\n", *route, *n, time.Since(start).Round(time.Millisecond), fails, fell)
	for p, ls := range byProv {
		slices.Sort(ls)
		fmt.Printf("  %-12s %3d건  p50=%s  max=%s\n", p, len(ls), ls[len(ls)/2].Round(time.Millisecond), ls[len(ls)-1].Round(time.Millisecond))
	}
	st, _ := json.Marshal(gw.Stats())
	fmt.Printf("  stats %s\n", st)
	if fails > 0 {
		return 1
	}
	return 0
}

// cmdImport 는 옛 파일 저장소(clients.json·requests.jsonl)를 DB 로 옮긴다. DB 모드(server.database_url_env 의 환경변수)가 아니면 실패.
func cmdImport(gw *gateway.Gateway, what string, args []string) int {
	if gw.DB() == nil {
		log.Print("DB 모드가 아니다 — server.database_url_env 가 가리키는 환경변수(기본 LLMGW_DATABASE_URL)에 DSN 을 둔다")
		return 2
	}
	if len(args) != 1 {
		log.Printf("사용: llmgw %s <파일>", what)
		return 2
	}
	switch what {
	case "import-clients":
		added, skipped, err := gateway.ImportClientsFile(gw.DB(), args[0])
		if err != nil {
			log.Printf("import-clients: %v (넣음 %d, 건너뜀 %d)", err, added, skipped)
			return 1
		}
		fmt.Printf("import-clients: 넣음 %d, 이미 있어 건너뜀 %d\n", added, skipped)
	case "import-log":
		added, skipped, bad, err := gateway.ImportLogFile(gw.DB(), args[0])
		if err != nil {
			log.Printf("import-log: %v", err)
			return 1
		}
		fmt.Printf("import-log: 넣음 %d, 이미 있어 건너뜀 %d, 파싱 실패 %d\n", added, skipped, bad)
	}
	return 0
}

func sortedRoutes(gw *gateway.Gateway) []string {
	r := gw.Routes()
	sort.Strings(r)
	return r
}

// loadEnv 는 KEY=VALUE 파일에서 아직 환경변수에 없는 키만 채운다. 값은 출력하지 않는다.
func loadEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.Trim(strings.TrimSpace(v), `"'`)
		if _, set := os.LookupEnv(k); !set {
			os.Setenv(k, v)
		}
	}
	if err := sc.Err(); err != nil {
		log.Printf("env 파일 읽기: %v", err)
	}
}
