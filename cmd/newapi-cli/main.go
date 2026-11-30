// Command newapi-cli is a standalone CLI client for a New API instance.
//
// Design constraints (see archive/2026-11-27_newapi-cli/README.md):
//   - standard library only: no cobra, no gin, no gorm. It builds in seconds and
//     can be shipped as a single binary next to the server binary.
//   - every subcommand is dry-run by default. Read commands issue GET only;
//     the two write commands (user-quota, channel-status) print the request they
//     would send and do nothing unless --yes is given explicitly.
//   - commands that need X-Security-Proof (channel key reveal, access token
//     management) are deliberately absent from this build.
//   - auth: Bearer token from --token, then $NEWAPI_TOKEN, then the login cache
//     written by `newapi-cli login` (~/.newapi/token.json, 0600).
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

const (
	defaultBase   = "http://127.0.0.1:3000"
	quotaPerUnit  = 500000.0 // common.QuotaPerUnit default
	maxCellWidth  = 48
	tokenCacheRel = ".newapi/token.json"
)

// Injected at build time:
//
//	go build -ldflags "-X main.version=cli/v0.1.0 -X main.commit=abc1234 -X main.buildDate=..."
var (
	version   = "dev"
	commit    = "unknown"
	buildDate = "unknown"
)

func versionString() string {
	return fmt.Sprintf("newapi-cli %s (commit %s, built %s)", version, commit, buildDate)
}

type client struct {
	base    string
	token   string
	jsonOut bool
	hc      *http.Client
}

type tokenCache struct {
	Base      string `json:"base"`
	Token     string `json:"token"`
	ExpiresAt int64  `json:"access_expires_at"`
	SavedAt   int64  `json:"saved_at"`
}

// ---------------------------------------------------------------- http layer

type apiEnvelope struct {
	Success bool            `json:"success"`
	Message json.RawMessage `json:"message"`
	Code    string          `json:"code"`
	Data    json.RawMessage `json:"data"`
}

func (c *client) do(method, path string, body any) (json.RawMessage, error) {
	data, _, err := c.doStatus(method, path, body)
	return data, err
}

// doStatus is do plus the HTTP status code, which the write commands print back
// to the operator ("EXECUTED <METHOD> <PATH> -> HTTP <code>").
func (c *client) doStatus(method, path string, body any) (json.RawMessage, int, error) {
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(raw)
	}
	url := strings.TrimRight(c.base, "/") + path
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}

	var env apiEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		// Non-JSON body (e.g. plain text health probe).
		if resp.StatusCode >= 400 {
			return nil, resp.StatusCode, fmt.Errorf("HTTP %d: %s", resp.StatusCode, truncate(string(raw), 200))
		}
		return raw, resp.StatusCode, nil
	}
	if resp.StatusCode >= 400 || (!env.Success && env.Code != "") {
		msg := messageText(env.Message)
		if msg == "" {
			msg = truncate(string(raw), 200)
		}
		code := env.Code
		if code == "" {
			code = "HTTP_" + strconv.Itoa(resp.StatusCode)
		}
		return nil, resp.StatusCode, &apiError{Status: resp.StatusCode, Code: code, Message: msg}
	}
	if len(env.Data) == 0 || string(env.Data) == "null" {
		return json.RawMessage("{}"), resp.StatusCode, nil
	}
	return env.Data, resp.StatusCode, nil
}

type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// messageText accepts either a plain string or the i18n message object
// {"key": "...", "params": {...}} that newer handlers return.
func messageText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return stripTags(s)
	}
	var obj struct {
		Key     string         `json:"key"`
		Default string         `json:"default_message"`
		Params  map[string]any `json:"params"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		text := obj.Default
		if text == "" {
			text = obj.Key
		}
		for k, v := range obj.Params {
			text = strings.ReplaceAll(text, "{{."+k+"}}", fmt.Sprint(v))
			text = strings.ReplaceAll(text, "{{"+k+"}}", fmt.Sprint(v))
		}
		return stripTags(text)
	}
	return stripTags(string(raw))
}

func stripTags(s string) string {
	var b strings.Builder
	depth := 0
	for _, r := range s {
		switch r {
		case '<':
			depth++
		case '>':
			if depth > 0 {
				depth--
			}
		default:
			if depth == 0 {
				b.WriteRune(r)
			}
		}
	}
	return strings.TrimSpace(b.String())
}

func truncate(s string, n int) string {
	r := []rune(strings.ReplaceAll(s, "\n", " "))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// ------------------------------------------------------------------- output

func (c *client) print(raw json.RawMessage) error {
	if c.jsonOut {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, raw, "", "  "); err != nil {
			fmt.Println(string(raw))
			return nil
		}
		fmt.Println(pretty.String())
		return nil
	}
	renderTable(raw)
	return nil
}

// renderTable prints any JSON value as a table when it looks tabular and falls
// back to key/value output otherwise. This keeps every endpoint usable without
// hand-writing a printer per route.
func renderTable(raw json.RawMessage) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		fmt.Println(string(raw))
		return
	}
	rows, ok := findRows(v)
	if ok && len(rows) > 0 {
		printRows(rows)
		return
	}
	printKV(v, "")
}

// findRows looks for the first []map[string]any inside the payload, including
// the common {"items": [...]} wrapper.
func findRows(v any) ([]map[string]any, bool) {
	switch t := v.(type) {
	case []any:
		out := make([]map[string]any, 0, len(t))
		for _, item := range t {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			out = append(out, m)
		}
		return out, true
	case map[string]any:
		for _, key := range []string{"items", "data", "records", "list", "logs", "channels", "users"} {
			if inner, ok := t[key]; ok {
				if rows, ok := findRows(inner); ok {
					return rows, true
				}
			}
		}
	}
	return nil, false
}

// preferredColumns is the display order shared by the list endpoints. Columns
// present in the payload are emitted first; the rest fill up to 8.
var preferredColumns = []string{
	"id", "username", "name", "type", "status", "role", "group",
	"model_name", "channel_name", "models", "content",
	"quota", "used_quota", "remain_quota", "balance",
	"prompt_tokens", "completion_tokens",
	"created_at", "created_time", "expired_time", "response_time",
}

func printRows(rows []map[string]any) {
	cols := collectColumns(rows)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, strings.Join(cols, "	"))
	for _, row := range rows {
		cells := make([]string, len(cols))
		for i, col := range cols {
			cells[i] = truncate(cellString(col, row[col]), maxCellWidth)
		}
		fmt.Fprintln(w, strings.Join(cells, "	"))
	}
	w.Flush()
	fmt.Printf("\n(%d 行)\n", len(rows))
}

func collectColumns(rows []map[string]any) []string {
	present := map[string]bool{}
	for _, row := range rows {
		for k := range row {
			present[k] = true
		}
	}
	var cols []string
	for _, k := range preferredColumns {
		if present[k] {
			cols = append(cols, k)
			delete(present, k)
		}
		if len(cols) >= 8 {
			return cols
		}
	}
	rest := make([]string, 0, len(present))
	for k := range present {
		rest = append(rest, k)
	}
	sort.Strings(rest)
	for _, k := range rest {
		if len(cols) >= 8 {
			break
		}
		cols = append(cols, k)
	}
	return cols
}

// timestampFields are rendered as local time when they hold unix seconds.
var timestampFields = map[string]bool{
	"created_at": true, "created_time": true, "expired_time": true,
	"last_tested_at": true, "last_login_at": true, "updated_at": true,
	"completed_time": true, "balance_updated_time": true,
}

// quotaFields hold internal quota units (1 USD = QuotaPerUnit), not dollars.
var quotaFields = map[string]bool{
	"quota": true, "used_quota": true, "remain_quota": true,
}

func cellString(col string, v any) string {
	switch t := v.(type) {
	case nil:
		return "-"
	case string:
		if t == "" {
			return "-"
		}
		return t
	case float64:
		if timestampFields[col] && t > 1e9 && t < 1e10 {
			return time.Unix(int64(t), 0).Format("01-02 15:04")
		}
		if quotaFields[col] {
			return fmt.Sprintf("%.4f", t/quotaPerUnit)
		}
		if t == float64(int64(t)) {
			return strconv.FormatInt(int64(t), 10)
		}
		return strconv.FormatFloat(t, 'f', 4, 64)
	case bool:
		return strconv.FormatBool(t)
	default:
		b, _ := json.Marshal(t)
		return string(b)
	}
}

func printKV(v any, indent string) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			switch t[k].(type) {
			case map[string]any, []any:
				fmt.Printf("%s%s:\n", indent, k)
				printKV(t[k], indent+"  ")
			default:
				fmt.Printf("%s%-28s %s\n", indent, k+":", truncate(cellString(k, t[k]), 80))
			}
		}
	case []any:
		for i, item := range t {
			fmt.Printf("%s[%d]\n", indent, i)
			printKV(item, indent+"  ")
		}
	default:
		fmt.Printf("%s%s\n", indent, cellString("", v))
	}
}

// ---------------------------------------------------------------- token I/O

func cachePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, tokenCacheRel)
}

func loadCache() tokenCache {
	var tc tokenCache
	p := cachePath()
	if p == "" {
		return tc
	}
	raw, err := os.ReadFile(p)
	if err != nil {
		return tc
	}
	_ = json.Unmarshal(raw, &tc)
	return tc
}

func saveCache(tc tokenCache) error {
	p := cachePath()
	if p == "" {
		return errors.New("cannot resolve home dir")
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	raw, _ := json.MarshalIndent(tc, "", "  ")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		return err
	}
	return os.Chmod(p, 0o600)
}

// ---------------------------------------------------------------- commands

// valuedGlobalFlags take a value on the next argument when not written as --k=v.
var valuedGlobalFlags = map[string]bool{
	"--base": true, "-base": true,
	"--token": true, "-token": true,
	"--timeout": true, "-timeout": true,
}

// extractGlobalFlags splits args into global flags (with their values) and the
// remainder, so `newapi logs --size 2 --json` behaves like
// `newapi --json logs --size 2`. Without this, Go's flag package stops parsing
// at the first non-flag argument and reports "flag provided but not defined".
func extractGlobalFlags(args []string) (globals, rest []string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		name := a
		if eq := strings.IndexByte(a, '='); eq > 0 {
			name = a[:eq]
		}
		switch {
		case name == "--json" || name == "-json":
			globals = append(globals, a)
		case valuedGlobalFlags[name]:
			globals = append(globals, a)
			if !strings.Contains(a, "=") && i+1 < len(args) {
				globals = append(globals, args[i+1])
				i++
			}
		default:
			rest = append(rest, a)
		}
	}
	return globals, rest
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "-v") {
		fmt.Println(versionString())
		return 0
	}
	fs := flag.NewFlagSet("newapi-cli", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	base := fs.String("base", "", "服务地址，默认取缓存或 "+defaultBase)
	token := fs.String("token", "", "Bearer 令牌，优先于 $NEWAPI_TOKEN 与本地缓存")
	jsonOut := fs.Bool("json", false, "输出原始 JSON")
	timeout := fs.Duration("timeout", 20*time.Second, "单请求超时")
	fs.Usage = usage
	// 全局参数允许出现在子命令之后（`newapi logs --size 2 --json`），
	// 否则 Go 的 flag 包会在第一个非 flag 参数处停止解析，编排脚本很容易写错。
	globals, tail := extractGlobalFlags(args)
	if err := fs.Parse(append(globals, tail...)); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		usage()
		return 2
	}

	c := &client{jsonOut: *jsonOut, hc: &http.Client{Timeout: *timeout}}
	tc := loadCache()

	switch {
	case *base != "":
		c.base = *base
	case tc.Base != "":
		c.base = tc.Base
	default:
		c.base = defaultBase
	}

	switch {
	case *token != "":
		c.token = *token
	case os.Getenv("NEWAPI_TOKEN") != "":
		c.token = os.Getenv("NEWAPI_TOKEN")
	case tc.Token != "":
		c.token = tc.Token
	}

	cmd := rest[0]
	argv := rest[1:]
	switch cmd {
	case "help", "-h", "--help":
		usage()
		return 0
	case "version":
		fmt.Println(versionString())
		return 0
	case "login":
		return cmdLogin(c, argv)
	case "whoami":
		return cmdWhoami(c)
	case "health":
		return cmdHealth(c)
	case "status":
		return cmdGet(c, "/api/status")
	case "channels", "channel-list":
		return cmdList(c, "/api/channel/", argv)
	case "channel":
		if len(argv) < 1 {
			return fail("用法: newapi-cli channel <id>")
		}
		return cmdGet(c, "/api/channel/"+argv[0])
	case "users", "user-list":
		return cmdList(c, "/api/user/", argv)
	case "user":
		if len(argv) < 1 {
			return fail("用法: newapi-cli user <id>")
		}
		return cmdGet(c, "/api/user/"+argv[0])
	case "tokens", "token-list":
		return cmdList(c, "/api/token/", argv)
	case "logs":
		return cmdLogs(c, argv)
	case "pricing":
		return cmdGet(c, "/api/pricing")
	case "models":
		return cmdGet(c, "/api/models")
	case "raw":
		return cmdRaw(c, argv)
	case "user-quota":
		return cmdUserQuota(c, argv)
	case "channel-status":
		return cmdChannelStatus(c, argv)
	default:
		fmt.Fprintf(os.Stderr, "未知命令 %q\n\n", cmd)
		usage()
		return 2
	}
}

func usage() {
	fmt.Fprint(os.Stderr, `newapi-cli —— New API 命令行客户端（写命令默认 dry-run）

用法: newapi-cli [全局参数] <命令> [参数...]

全局参数:
  --base URL        服务地址（默认取缓存或 `+defaultBase+`）
  --token TOKEN     Bearer 令牌（优先于 $NEWAPI_TOKEN 与本地缓存）
  --json            输出原始 JSON
  --timeout 20s     单请求超时

命令:
  version                               打印版本、commit 与构建时间
  login [--user U] [--password-stdin]   登录取令牌并缓存到 ~/.newapi/token.json
  whoami                                当前身份与余额
  health                                健康探针 /api/healthz 与 /api/readyz
  status                                /api/status 公共配置摘要
  channels [--page N] [--size N]        渠道列表（需 channel:read）
  channel <id>                          渠道详情
  users [--page N] [--size N]           用户列表（需 user:read）
  user <id>                             用户详情
  tokens [--page N] [--size N]          令牌列表
  logs [--page N] [--size N] [--type T] [--model M]   消费日志（需 log:read）
  pricing                               模型计价
  models                                可用模型清单
  raw <METHOD> <PATH> [--body JSON]     任意请求兜底

写命令（默认 dry-run，只有给 --yes 才真正发送）:
  user-quota <user_id> --delta <int> [--remark TEXT] [--yes]
                                        POST /api/user/manage
                                        body {"id":<id>,"action":"add_quota","value":<delta>}
  channel-status <id> --enable|--disable [--yes]
                                        POST /api/channel/
                                        body {"id":<id>,"status":1|2}

  不给 --yes 时只打印 "DRY-RUN <METHOD> <PATH>" 与格式化后的 body，不发任何请求；
  参数缺失或冲突（--delta 与 --remark 同时缺省、--enable 与 --disable 同时给或都不给）
  报错并退出码 2。

示例:
  newapi-cli --base http://127.0.0.1:3000 login --user root --password-stdin
  newapi-cli channels --size 5
  newapi-cli logs --type 2 --size 5 --json
  newapi-cli user-quota 1 --delta 500              # 仅打印将要发送的请求
  newapi-cli user-quota 1 --delta 500 --yes        # 真正发送
  newapi-cli channel-status 1 --disable            # 仅打印，不改状态
`)
}

func fail(format string, a ...any) int {
	fmt.Fprintf(os.Stderr, format+"\n", a...)
	return 1
}

func (c *client) get(path string) (json.RawMessage, error) {
	return c.do(http.MethodGet, path, nil)
}

func cmdLogin(c *client, argv []string) int {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	user := fs.String("user", "", "用户名")
	stdin := fs.Bool("password-stdin", false, "从标准输入读取密码（推荐，避免进 ps/history）")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	if *user == "" {
		return fail("需要 --user")
	}
	var pw string
	if *stdin {
		raw, err := io.ReadAll(os.Stdin)
		if err != nil {
			return fail("读取标准输入失败: %v", err)
		}
		pw = strings.TrimRight(string(raw), "\r\n")
	} else {
		pw = os.Getenv("NEWAPI_PASSWORD")
		if pw == "" {
			return fail("需要 --password-stdin 或环境变量 NEWAPI_PASSWORD")
		}
	}

	data, err := c.do(http.MethodPost, "/api/user/login", map[string]string{"username": *user, "password": pw})
	if err != nil {
		return fail("登录失败: %v", err)
	}
	var out struct {
		AccessToken     string `json:"access_token"`
		AccessExpiresAt int64  `json:"access_expires_at"`
		User            struct {
			Username string `json:"username"`
			Role     int    `json:"role"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return fail("解析登录响应失败: %v", err)
	}
	tc := tokenCache{Base: c.base, Token: out.AccessToken, ExpiresAt: out.AccessExpiresAt, SavedAt: time.Now().Unix()}
	if err := saveCache(tc); err != nil {
		return fail("写缓存失败: %v", err)
	}
	fmt.Printf("登录成功: %s (role=%d)，令牌已缓存到 %s\n", out.User.Username, out.User.Role, cachePath())
	if out.AccessExpiresAt > 0 {
		fmt.Printf("令牌到期: %s\n", time.Unix(out.AccessExpiresAt, 0).Format("2006-01-02 15:04:05"))
	}
	return 0
}

func cmdWhoami(c *client) int {
	data, err := c.get("/api/user/self")
	if err != nil {
		return fail("查询失败: %v", err)
	}
	if c.jsonOut {
		return printAndDone(c, data)
	}
	var u struct {
		Id           int     `json:"id"`
		Username     string  `json:"username"`
		DisplayName  string  `json:"display_name"`
		Role         int     `json:"role"`
		Status       int     `json:"status"`
		Quota        float64 `json:"quota"`
		UsedQuota    float64 `json:"used_quota"`
		RequestCount int     `json:"request_count"`
		Group        string  `json:"group"`
	}
	if err := json.Unmarshal(data, &u); err != nil {
		return fail("解析失败: %v", err)
	}
	fmt.Printf("用户      %s (id=%d, role=%d)\n", u.Username, u.Id, u.Role)
	if u.DisplayName != "" {
		fmt.Printf("显示名    %s\n", u.DisplayName)
	}
	fmt.Printf("分组      %s\n", u.Group)
	fmt.Printf("余额      %.6f USD  (quota=%s)\n", u.Quota/quotaPerUnit, cellString("", u.Quota))
	fmt.Printf("已用      %.6f USD\n", u.UsedQuota/quotaPerUnit)
	fmt.Printf("请求数    %d\n", u.RequestCount)
	return 0
}

func cmdHealth(c *client) int {
	for _, p := range []string{"/api/healthz", "/api/readyz"} {
		raw, err := c.get(p)
		if err != nil {
			fmt.Printf("%-14s FAIL  %v\n", p, err)
			continue
		}
		fmt.Printf("%-14s OK    %s\n", p, truncate(string(raw), 120))
	}
	return 0
}

func cmdGet(c *client, path string) int {
	data, err := c.get(path)
	if err != nil {
		return fail("查询失败: %v", err)
	}
	return printAndDone(c, data)
}

func printAndDone(c *client, data json.RawMessage) int {
	if err := c.print(data); err != nil {
		return fail("输出失败: %v", err)
	}
	return 0
}

// cmdList builds "<path>?p=&page_size=" for the paged list endpoints.
func cmdList(c *client, path string, argv []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	page := fs.Int("page", 1, "页码")
	size := fs.Int("size", 20, "每页条数")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	q := fmt.Sprintf("%s?p=%d&page_size=%d", path, *page, *size)
	data, err := c.get(q)
	if err != nil {
		return fail("查询失败: %v", err)
	}
	return printAndDone(c, data)
}

func cmdLogs(c *client, argv []string) int {
	fs := flag.NewFlagSet("logs", flag.ContinueOnError)
	page := fs.Int("page", 1, "页码")
	size := fs.Int("size", 20, "每页条数")
	logType := fs.Int("type", 0, "日志类型：0=全部 1=充值 2=消费 3=管理 4=系统")
	model := fs.String("model", "", "按模型名过滤")
	fs.SetOutput(os.Stderr)
	if err := fs.Parse(argv); err != nil {
		return 2
	}
	q := fmt.Sprintf("/api/log/?p=%d&page_size=%d", *page, *size)
	if *logType > 0 {
		q += "&type=" + strconv.Itoa(*logType)
	}
	if *model != "" {
		q += "&model_name=" + *model
	}
	data, err := c.get(q)
	if err != nil {
		return fail("查询失败: %v", err)
	}
	return printAndDone(c, data)
}

func cmdRaw(c *client, argv []string) int {
	// --body 可以写在 METHOD/PATH 前后任意位置：Go 的 flag 包在第 1 个非 flag
	// 参数处停止解析，直接 fs.Parse(argv) 会漏掉 `raw POST /x --body {...}` 这种写法。
	var body string
	var pos []string
	for i := 0; i < len(argv); i++ {
		a := argv[i]
		switch {
		case a == "--body" || a == "-body":
			if i+1 < len(argv) {
				body = argv[i+1]
				i++
			}
		case strings.HasPrefix(a, "--body="):
			body = strings.TrimPrefix(a, "--body=")
		case strings.HasPrefix(a, "-body="):
			body = strings.TrimPrefix(a, "-body=")
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) < 2 {
		return fail("用法: newapi-cli raw <METHOD> <PATH> [--body JSON]")
	}
	method := strings.ToUpper(pos[0])
	if method != http.MethodGet && method != http.MethodPost {
		return fail("本版本只允许 GET / POST（写操作需评审后再放行）")
	}
	var payload any
	if body != "" {
		if err := json.Unmarshal([]byte(body), &payload); err != nil {
			return fail("--body 不是合法 JSON: %v", err)
		}
	}
	data, err := c.do(method, pos[1], payload)
	if err != nil {
		return fail("请求失败: %v", err)
	}
	return printAndDone(c, data)
}

// ------------------------------------------------------------ write commands
//
// Write commands are double-gated: without --yes they only render the request
// they would send (DRY-RUN) and exit 0; with --yes they send it and print the
// HTTP status code. Nothing here mutates state at dry-run time.

// writeRequest is a mutating call rendered by execWrite so the dry-run output
// and the real request can never drift apart.
type writeRequest struct {
	Method string
	Path   string
	Body   any
}

// execWrite prints "DRY-RUN <METHOD> <PATH>" plus the pretty-printed body when
// yes is false, and otherwise sends the request and prints
// "EXECUTED <METHOD> <PATH> -> HTTP <code>".
func (c *client) execWrite(w writeRequest, yes bool) int {
	body, err := json.MarshalIndent(w.Body, "", "  ")
	if err != nil {
		return fail("序列化请求体失败: %v", err)
	}
	if !yes {
		fmt.Printf("DRY-RUN %s %s\n", w.Method, w.Path)
		fmt.Printf("%s\n", body)
		return 0
	}

	data, status, err := c.doStatus(w.Method, w.Path, w.Body)
	if status > 0 {
		fmt.Printf("EXECUTED %s %s -> HTTP %d\n", w.Method, w.Path, status)
	} else {
		fmt.Printf("EXECUTED %s %s -> 未建立连接\n", w.Method, w.Path)
	}
	if err != nil {
		return fail("执行失败: %v", err)
	}
	return printAndDone(c, data)
}

// parseInterspersed splits argv into flags and positional arguments and parses
// the flags, so "cmd <id> --flag value" works even though the standard flag
// package stops at the first non-flag token. Unknown flags are forwarded to
// fs.Parse so they still produce the usual "flag provided but not defined".
func parseInterspersed(fs *flag.FlagSet, argv []string) error {
	var flags, pos []string
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		if arg == "--" {
			pos = append(pos, argv[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			flags = append(flags, arg)
			if strings.Contains(arg, "=") {
				continue
			}
			f := fs.Lookup(strings.TrimLeft(arg, "-"))
			if f == nil {
				continue // let Parse report it
			}
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
				continue
			}
			if i+1 < len(argv) {
				flags = append(flags, argv[i+1])
				i++
			}
			continue
		}
		pos = append(pos, arg)
	}
	return fs.Parse(append(flags, pos...))
}

// parseWriteArgs parses argv for a write command, requiring exactly one
// positional id and printing usage on any parameter problem (exit code 2).
func parseWriteArgs(fs *flag.FlagSet, argv []string, usageLine string) (int, int) {
	fs.SetOutput(os.Stderr)
	if err := parseInterspersed(fs, argv); err != nil {
		return 0, 2
	}
	rest := fs.Args()
	if len(rest) != 1 {
		fmt.Fprintf(os.Stderr, "用法: %s\n", usageLine)
		return 0, 2
	}
	id, err := strconv.Atoi(rest[0])
	if err != nil {
		fmt.Fprintf(os.Stderr, "id 必须是整数: %q\n用法: %s\n", rest[0], usageLine)
		return 0, 2
	}
	return id, 0
}

const (
	userQuotaUsage     = "newapi-cli user-quota <user_id> --delta <int> [--remark TEXT] [--yes]"
	channelStatusUsage = "newapi-cli channel-status <id> --enable|--disable [--yes]"
)

// userQuotaBody is the /api/user/manage payload. Field order is the order the
// server docs list them in, so dry-run output reads like the spec.
type userQuotaBody struct {
	Id     int    `json:"id"`
	Action string `json:"action"`
	Value  *int   `json:"value,omitempty"`
	Remark string `json:"remark,omitempty"`
}

// channelStatusBody is the /api/channel/ payload; 1=启用, 2=禁用.
type channelStatusBody struct {
	Id     int `json:"id"`
	Status int `json:"status"`
}

// cmdUserQuota POSTs /api/user/manage with action=add_quota.
// --delta and --remark may not be missing at the same time.
func cmdUserQuota(c *client, argv []string) int {
	fs := flag.NewFlagSet("user-quota", flag.ContinueOnError)
	delta := fs.Int("delta", 0, "增加的额度（内部 quota 单位，可为负数）")
	remark := fs.String("remark", "", "备注文案（可选）")
	yes := fs.Bool("yes", false, "真正发送请求；缺省只做 dry-run")
	id, code := parseWriteArgs(fs, argv, userQuotaUsage)
	if code != 0 {
		return code
	}

	deltaSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "delta" {
			deltaSet = true
		}
	})
	if !deltaSet && *remark == "" {
		fmt.Fprintf(os.Stderr, "--delta 与 --remark 不能同时缺省\n用法: %s\n", userQuotaUsage)
		return 2
	}

	body := userQuotaBody{Id: id, Action: "add_quota", Remark: *remark}
	if deltaSet {
		body.Value = delta
	}
	return c.execWrite(writeRequest{Method: http.MethodPost, Path: "/api/user/manage", Body: body}, *yes)
}

// cmdChannelStatus POSTs /api/channel/ with status=1 (enable) or 2 (disable).
// --enable and --disable are mutually exclusive and one of them is required.
func cmdChannelStatus(c *client, argv []string) int {
	fs := flag.NewFlagSet("channel-status", flag.ContinueOnError)
	enable := fs.Bool("enable", false, "启用渠道（status=1）")
	disable := fs.Bool("disable", false, "禁用渠道（status=2）")
	yes := fs.Bool("yes", false, "真正发送请求；缺省只做 dry-run")
	id, code := parseWriteArgs(fs, argv, channelStatusUsage)
	if code != 0 {
		return code
	}

	if *enable == *disable {
		fmt.Fprintf(os.Stderr, "--enable 与 --disable 必须且只能给一个\n用法: %s\n", channelStatusUsage)
		return 2
	}
	status := 2
	if *enable {
		status = 1
	}
	return c.execWrite(writeRequest{Method: http.MethodPost, Path: "/api/channel/", Body: channelStatusBody{Id: id, Status: status}}, *yes)
}
