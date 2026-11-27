package gateway

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"

	"github.com/leeyudok/llmgw/toolpolicy"
)

// 도구 호출 인자에서 실제로 실행하려는 셸 명령 이름을 뽑는다(에이전트 툴 관제, llmgw#91).
// 목적은 "에이전트가 어떤 CLI 를 쓰려 하나" 집계라서 셸 문법을 완전히 해석하지 않는다 — 따옴표 안은 건너뛰고,
// 파이프·&&·||·;·& ·줄바꿈·$( )·백틱·<( ) 로 나눈 각 조각의 첫 실행 명령만 본다. heredoc 본문은 명령이 아니다.

// commandsMax 는 명령 이름 목록 최대 바이트다(store.RequestLog.Commands 컬럼 크기).
const commandsMax = 512

// shellToolNames 는 인자 키와 상관없이 셸 실행 도구로 보는 이름(소문자)이다. 그 밖의 도구도 인자에 command·cmd·script 가 있으면 본다.
var shellToolNames = map[string]bool{
	"bash": true, "shell": true, "sh": true, "exec_command": true, "local_shell": true, "run_command": true,
	"run_shell_command": true, "execute_command": true, "terminal": true, "run_terminal_cmd": true, "exec": true,
}

// commandPrefixes 는 뒤에 오는 명령을 실행하는 앞머리다 — 앞머리는 건너뛰고 그 다음 명령을 센다.
var commandPrefixes = map[string]bool{
	"sudo": true, "env": true, "time": true, "nohup": true, "nice": true, "ionice": true, "timeout": true, "exec": true,
	"command": true, "builtin": true, "stdbuf": true, "xargs": true, "setsid": true, "unbuffer": true, "doas": true, "then": true,
	"do": true, "else": true, "elif": true, "if": true, "while": true, "until": true, "!": true, "{": true, "(": true,
}

// prefixArgOpts 는 앞머리 옵션 중 값을 따로 받는 것이다(sudo -u root, xargs -n 1) — 옵션과 그 값을 함께 건너뛴다.
var prefixArgOpts = map[string]map[string]bool{
	"sudo":   {"-u": true, "-g": true, "-C": true, "-p": true, "-U": true, "-h": true, "-r": true, "-t": true, "-D": true},
	"doas":   {"-u": true, "-C": true},
	"env":    {"-u": true, "-C": true, "-S": true},
	"nice":   {"-n": true},
	"ionice": {"-c": true, "-n": true, "-p": true},
	"xargs":  {"-n": true, "-I": true, "-L": true, "-P": true, "-d": true, "-s": true, "-E": true, "-a": true},
	"stdbuf": {"-i": true, "-o": true, "-e": true},
}

// shellBuiltins 는 외부 도구가 아닌 셸 내장·문법어다(집계에서 뺀다).
var shellBuiltins = map[string]bool{
	"cd": true, "echo": true, "printf": true, "export": true, "set": true, "unset": true, "source": true, ".": true,
	"true": true, "false": true, "exit": true, "return": true, "test": true, "[": true, "[[": true, "]]": true, "read": true,
	"local": true, "eval": true, "fi": true, "for": true, "done": true, "case": true, "esac": true, "in": true,
	"function": true, "}": true, ")": true, "declare": true, "shift": true, "wait": true, "trap": true, "alias": true,
	"type": true, ":": true, "pwd": true, "pushd": true, "popd": true, "umask": true, "ulimit": true, "readonly": true,
	"break": true, "continue": true, "let": true, "hash": true, "shopt": true, "jobs": true, "fg": true, "bg": true,
	"disown": true, "select": true, "typeset": true, "getopts": true, "history": true,
}

var (
	envAssign    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	commandName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+-]{0,63}$`) // 7z·7zz 같은 숫자 시작 이름 포함
	hasLetter    = regexp.MustCompile(`[A-Za-z]`)
	redirectOnly = regexp.MustCompile(`^[0-9&]?(>>?|<<?<?|>\|)$`)
	heredocMark  = regexp.MustCompile(`^<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`) // 따옴표·주석 밖 << 자리에서만 맞춘다(heredocMarks)
)

// toolCallCommands 는 응답의 셸 도구 호출에서 뽑은 명령 이름을 처음 나온 순서대로(요청 안 중복 제거) 쉼표로 이은 것이다.
func toolCallCommands(resp *Response) string {
	return joinNames(callsCommands(parseToolCalls(resp)), commandsMax)
}

// callsInvocations 는 도구 호출들의 셸 명령 조각(명령 이름 + 인자)이다(나온 순서, 같은 조각은 한 번). 위험 인자 판정용(llmgw#110).
func callsInvocations(calls []toolCall) []toolpolicy.Invocation {
	var out []toolpolicy.Invocation
	seen := map[string]bool{}
	for _, c := range calls {
		for _, script := range shellScripts(c) {
			for _, seg := range splitSegments(stripHeredocs(script)) {
				name, args := segmentInvocation(seg)
				if name == "" {
					continue
				}
				key := name + "\x00" + strings.Join(args, "\x00")
				if !seen[key] {
					seen[key] = true
					out = append(out, toolpolicy.Invocation{Name: name, Args: args})
				}
			}
		}
	}
	return out
}

// callsCommands 는 도구 호출들의 셸 명령 이름이다(처음 나온 순서, 중복 제거).
func callsCommands(calls []toolCall) []string {
	var names []string
	seen := map[string]bool{}
	for _, c := range calls {
		for _, script := range shellScripts(c) {
			for _, n := range scriptCommands(script) {
				if !seen[n] {
					seen[n] = true
					names = append(names, n)
				}
			}
		}
	}
	return names
}

// shellScripts 는 도구 호출 하나에서 실행할 셸 스크립트 문자열을 꺼낸다. 인자가 JSON 객체가 아니면 없다.
// cmd·command 가 배열이면 ["bash","-lc","…"] 꼴은 마지막 문자열을 스크립트로, 그 밖은 원소를 공백으로 이어 한 명령으로 본다.
func shellScripts(c toolCall) []string {
	var args map[string]json.RawMessage
	if json.Unmarshal([]byte(strings.TrimSpace(c.Args)), &args) != nil {
		return nil
	}
	keys := []string{"cmd", "command", "script"}
	if !shellToolNames[strings.ToLower(c.Name)] {
		found := false
		for _, k := range keys {
			if _, ok := args[k]; ok {
				found = true
			}
		}
		if !found {
			return nil
		}
	}
	var out []string
	for _, k := range keys {
		raw, ok := args[k]
		if !ok {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			out = append(out, s)
			continue
		}
		var arr []string
		if json.Unmarshal(raw, &arr) == nil && len(arr) > 0 {
			if len(arr) >= 3 && isShell(arr[0]) && strings.HasPrefix(arr[len(arr)-2], "-") && strings.Contains(arr[len(arr)-2], "c") {
				out = append(out, arr[len(arr)-1])
			} else {
				out = append(out, quoteJoin(arr))
			}
		}
	}
	return out
}

func isShell(s string) bool {
	switch path.Base(s) {
	case "bash", "sh", "zsh", "dash", "ksh":
		return true
	}
	return false
}

// quoteJoin 은 argv 를 셸 문자열로 되돌린다(공백·특수 문자가 든 원소는 작은따옴표).
func quoteJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		if a == "" || strings.ContainsAny(a, " \t\n'\"|&;<>()$`\\*?") {
			parts[i] = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		} else {
			parts[i] = a
		}
	}
	return strings.Join(parts, " ")
}

// scriptCommands 는 셸 스크립트에서 각 명령 조각의 실행 명령 이름을 순서대로 꺼낸다(중복 포함).
func scriptCommands(script string) []string {
	var out []string
	for _, seg := range splitSegments(stripHeredocs(script)) {
		if n := segmentCommand(seg); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// stripHeredocs 는 heredoc 본문 줄(<<EOF 다음 줄부터 EOF 줄까지)을 지운다.
// heredoc 시작은 따옴표·주석 밖의 << 만 본다 — here-string(<<<)·따옴표 안의 "<<EOF"·주석 속 <<EOF 는 heredoc 이 아니어서,
// 그렇게 읽으면 다음 줄의 명령을 본문으로 버려 도구 정책 막기를 지나간다(llmgw#146).
func stripHeredocs(s string) string {
	lines := strings.Split(s, "\n")
	var out []string
	var end []string
	var quote byte // 줄을 넘어 이어지는 따옴표 상태(0 · '\'' · '"')
	for _, ln := range lines {
		if len(end) > 0 {
			if strings.TrimSpace(ln) == end[0] {
				end = end[1:]
			}
			continue
		}
		out = append(out, ln)
		end = append(end, heredocMarks(ln, &quote)...)
	}
	return strings.Join(out, "\n")
}

// heredocMarks 는 한 줄에서 따옴표·주석 밖 heredoc 시작(<<WORD·<<-WORD·<<'WORD'·<<"WORD")의 끝 표시를 차례로 돌려준다.
// quote 는 앞 줄에서 이어지는 따옴표 상태이고, 이 줄 끝의 상태로 바꿔 둔다. 주석은 splitSegments 와 같이 공백·구분자 뒤 # 부터 줄 끝까지다.
func heredocMarks(ln string, quote *byte) []string {
	var marks []string
	for i := 0; i < len(ln); i++ {
		ch := ln[i]
		switch {
		case *quote == '\'':
			if ch == '\'' {
				*quote = 0
			}
		case *quote == '"':
			if ch == '\\' {
				i++
			} else if ch == '"' {
				*quote = 0
			}
		case ch == '\\':
			i++
		case ch == '\'' || ch == '"':
			*quote = ch
		case ch == '#' && (i == 0 || isSpace(ln[i-1]) || strings.IndexByte(";&|(", ln[i-1]) >= 0):
			return marks
		case strings.HasPrefix(ln[i:], "<<<"): // here-string — 본문 줄이 없다
			i += 2
		case strings.HasPrefix(ln[i:], "<<"):
			if m := heredocMark.FindStringSubmatchIndex(ln[i:]); m != nil {
				marks = append(marks, ln[i+m[2]:i+m[3]])
				i += m[1] - 1
			} else {
				i++ // $((1<<2)) 같은 산술 자리이동
			}
		}
	}
	return marks
}

// splitSegments 는 따옴표 밖의 명령 구분자로 스크립트를 조각낸다. $( · 백틱 · <( 안쪽도 별도 조각이 된다.
func splitSegments(s string) []string {
	var segs []string
	var cur strings.Builder
	flush := func() {
		if t := strings.TrimSpace(cur.String()); t != "" {
			segs = append(segs, t)
		}
		cur.Reset()
	}
	var quote byte // 0 · '\'' · '"'
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case quote == '\'':
			if ch == '\'' {
				quote = 0
			}
			cur.WriteByte(ch)
		case quote == '"':
			switch {
			case ch == '\\' && i+1 < len(s):
				cur.WriteByte(ch)
				i++
				cur.WriteByte(s[i])
			case ch == '"':
				quote = 0
				cur.WriteByte(ch)
			case ch == '$' && i+1 < len(s) && s[i+1] == '(': // 큰따옴표 안 명령 치환도 명령이다
				flush()
				i++
			case ch == '`':
				flush()
			default:
				cur.WriteByte(ch)
			}
		case ch == '\\' && i+1 < len(s):
			if s[i+1] == '\n' { // 줄 이음
				i++
				cur.WriteByte(' ')
				continue
			}
			cur.WriteByte(ch)
			i++
			cur.WriteByte(s[i])
		case ch == '\'' || ch == '"':
			quote = ch
			cur.WriteByte(ch)
		case ch == '#' && (cur.Len() == 0 || isSpace(s[i-1])): // 주석은 줄 끝까지 버린다
			for i+1 < len(s) && s[i+1] != '\n' {
				i++
			}
		case ch == '|' || ch == ';' || ch == '\n' || ch == '`' || ch == ')' || ch == '(':
			flush()
		case ch == '&':
			if i+1 < len(s) && s[i+1] == '>' { // &> 리다이렉션
				cur.WriteByte(ch)
				continue
			}
			if i > 0 && (s[i-1] == '>' || s[i-1] == '<') { // 2>&1
				cur.WriteByte(ch)
				continue
			}
			flush()
		case ch == '$' && i+1 < len(s) && s[i+1] == '(':
			flush()
			i++
		case ch == '<' && i+1 < len(s) && s[i+1] == '(':
			flush()
			i++
		default:
			cur.WriteByte(ch)
		}
	}
	flush()
	return segs
}

func isSpace(b byte) bool { return b == ' ' || b == '\t' || b == '\n' }

// segmentCommand 는 명령 조각 하나의 실행 명령 이름이다. 환경변수 대입·앞머리·옵션(앞머리 뒤)·리다이렉션은 건너뛴다.
// 변수 확장으로 시작하는 명령과 셸 내장은 빈 값, 상대·홈 경로 실행은 "./이름"(로컬 스크립트).
func segmentCommand(seg string) string {
	name, _ := segmentInvocation(seg)
	return name
}

// invocationArgs 는 명령 뒤 필드에서 리다이렉션("> out", "2>/dev/null")을 뺀 인자들이다.
func invocationArgs(fields []string) []string {
	var out []string
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case redirectOnly.MatchString(f):
			i++
			continue
		case strings.ContainsAny(f[:1], "<>0123456789&") && strings.ContainsAny(f, "<>"):
			continue
		}
		out = append(out, f)
	}
	return out
}

// segmentInvocation 은 segmentCommand 의 명령 이름과 그 뒤 인자들(리다이렉션 제외)이다.
func segmentInvocation(seg string) (string, []string) {
	fields := strings.Fields(seg)
	prefix := "" // 마지막으로 지난 앞머리
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		switch {
		case envAssign.MatchString(f):
			continue
		case commandPrefixes[f]:
			prefix = f
			if f == "timeout" && i+1 < len(fields) { // timeout 30 cmd
				i++
			}
			continue
		case prefix != "" && strings.HasPrefix(f, "-"):
			if prefixArgOpts[prefix][f] && i+1 < len(fields) {
				i++
			}
			continue
		case redirectOnly.MatchString(f): // "> out", "2> err" — 대상까지 건너뛴다
			i++
			continue
		case strings.ContainsAny(f[:1], "<>0123456789&") && strings.ContainsAny(f, "<>"): // 2>/dev/null, >out, &>log
			continue
		}
		f = strings.Trim(f, `"'`)
		if f == "" || strings.HasPrefix(f, "$") {
			return "", nil
		}
		name := path.Base(f)
		if !commandName.MatchString(name) || !hasLetter.MatchString(name) {
			return "", nil
		}
		// 상대 경로·홈 경로 실행(./scripts/x.sh, .aicoder/bin/src, ~/bin/x)은 레포·사용자 로컬 스크립트 — "./이름" 으로 구분해 남긴다.
		if strings.Contains(f, "/") && !strings.HasPrefix(f, "/") {
			return "./" + name, invocationArgs(fields[i+1:])
		}
		if shellBuiltins[name] {
			return "", nil
		}
		return name, invocationArgs(fields[i+1:])
	}
	return "", nil
}
