package main

// 本文件只给 newapi-cli 加测试，不改变 main.go 的对外行为。
// 所有 HTTP 交互都走 httptest.NewServer，不联网。

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

// recorder 记录服务端收到的最后一次请求，供断言使用。
type recorder struct {
	mu   sync.Mutex
	auth string
	path string
	has  bool
}

func (r *recorder) capture(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.auth = req.Header.Get("Authorization")
	_, r.has = req.Header["Authorization"]
	r.path = req.URL.Path
}

func (r *recorder) last() (auth string, has bool, path string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.auth, r.has, r.path
}

// serve 起一个只会回放固定状态码与 body 的服务端，并返回请求记录器。
func serve(t *testing.T, status int, body string) (*httptest.Server, *recorder) {
	t.Helper()
	rec := &recorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.capture(r)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func newClient(srv *httptest.Server, token string) *client {
	return &client{base: srv.URL, token: token, hc: srv.Client()}
}

// 断言 1：Authorization 头注入 —— token 非空带 "Bearer <token>"，为空不带该头。
func TestAuthorizationHeaderInjection(t *testing.T) {
	const body = `{"success":true,"data":{}}`

	t.Run("token 非空", func(t *testing.T) {
		srv, rec := serve(t, http.StatusOK, body)
		c := newClient(srv, "sk-test-123")
		if _, err := c.get("/api/user/self"); err != nil {
			t.Fatalf("get 失败: %v", err)
		}
		auth, has, _ := rec.last()
		if !has {
			t.Fatalf("token 非空时未发送 Authorization 头")
		}
		if auth != "Bearer sk-test-123" {
			t.Fatalf("Authorization = %q, 期望 %q", auth, "Bearer sk-test-123")
		}
	})

	t.Run("token 为空", func(t *testing.T) {
		srv, rec := serve(t, http.StatusOK, body)
		c := newClient(srv, "")
		if _, err := c.get("/api/user/self"); err != nil {
			t.Fatalf("get 失败: %v", err)
		}
		auth, has, _ := rec.last()
		if has {
			t.Fatalf("token 为空时不应发送 Authorization 头，实得 %q", auth)
		}
	})

	// base 末尾带 "/" 时不得拼出双斜杠。
	t.Run("base 尾斜杠归一化", func(t *testing.T) {
		srv, rec := serve(t, http.StatusOK, body)
		c := &client{base: srv.URL + "/", hc: srv.Client()}
		if _, err := c.get("/api/status"); err != nil {
			t.Fatalf("get 失败: %v", err)
		}
		if _, _, path := rec.last(); path != "/api/status" {
			t.Fatalf("请求路径 = %q, 期望 /api/status", path)
		}
	})
}

// 断言 2：401 响应 -> *apiError，Status==401，错误信息含服务端 message 文本。
func TestUnauthorizedError(t *testing.T) {
	const serverMsg = "无权进行此操作，access token 无效"
	srv, _ := serve(t, http.StatusUnauthorized, `{"success":false,"message":"`+serverMsg+`"}`)
	c := newClient(srv, "bad-token")

	_, err := c.get("/api/user/self")
	if err == nil {
		t.Fatal("期望返回错误，实得 nil")
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("错误类型 = %T, 期望 *apiError: %v", err, err)
	}
	if ae.Status != http.StatusUnauthorized {
		t.Fatalf("apiError.Status = %d, 期望 401", ae.Status)
	}
	if !strings.Contains(ae.Message, serverMsg) {
		t.Fatalf("apiError.Message = %q, 未包含服务端文本 %q", ae.Message, serverMsg)
	}
	if !strings.Contains(err.Error(), serverMsg) {
		t.Fatalf("err.Error() = %q, 未包含服务端文本 %q", err.Error(), serverMsg)
	}
}

// 断言 3：{"success":false,"code":"ACCESS_TOKEN_SCOPE_DENIED",...} -> apiError.Code 透传。
func TestErrorCodePassthrough(t *testing.T) {
	const code = "ACCESS_TOKEN_SCOPE_DENIED"
	srv, _ := serve(t, http.StatusOK,
		`{"success":false,"code":"`+code+`","message":"该令牌缺少所需权限"}`)
	c := newClient(srv, "sk-scope")

	_, err := c.get("/api/log/")
	if err == nil {
		t.Fatal("期望返回错误，实得 nil")
	}
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("错误类型 = %T, 期望 *apiError: %v", err, err)
	}
	if ae.Code != code {
		t.Fatalf("apiError.Code = %q, 期望 %q", ae.Code, code)
	}
	if !strings.Contains(ae.Message, "该令牌缺少所需权限") {
		t.Fatalf("apiError.Message = %q, 未包含服务端消息", ae.Message)
	}
}

// 断言 4：message 为对象形式时按 params 渲染模板。
func TestMessageObjectTemplate(t *testing.T) {
	const body = `{"success":false,"code":"ACCESS_TOKEN_SCOPE_DENIED",
		"message":{"key":"token_scope_denied","default_message":"The token lacks {{.scope}}","params":{"scope":"log:read"}}}`

	// 直接校验渲染函数。
	var env apiEnvelope
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		t.Fatalf("解析 envelope 失败: %v", err)
	}
	if got := messageText(env.Message); got != "The token lacks log:read" {
		t.Fatalf("messageText = %q, 期望 %q", got, "The token lacks log:read")
	}

	// 端到端：经 do() 返回的 apiError.Message 也必须是渲染后的文本。
	srv, _ := serve(t, http.StatusForbidden, body)
	c := newClient(srv, "sk-scope")
	_, err := c.get("/api/log/")
	var ae *apiError
	if !errors.As(err, &ae) {
		t.Fatalf("错误类型 = %T, 期望 *apiError: %v", err, err)
	}
	if !strings.Contains(ae.Message, "The token lacks log:read") {
		t.Fatalf("apiError.Message = %q, 期望包含 %q", ae.Message, "The token lacks log:read")
	}
}

// 断言 5：10 个字段的行，collectColumns 优先输出 preferredColumns 内的字段且总数 <= 8。
func TestCollectColumnsPrecedence(t *testing.T) {
	preferredOrder := map[string]int{}
	for i, k := range preferredColumns {
		preferredOrder[k] = i
	}

	t.Run("混合字段优先保留 preferred", func(t *testing.T) {
		row := map[string]any{
			"id": 1, "username": "root", "name": "渠道A", "type": 1, "status": 1,
			"quota": 500000.0, "created_at": 1795662994.0,
			"zzz_extra": "x", "aaa_extra": "y", "mmm_extra": "z",
		}
		if len(row) != 10 {
			t.Fatalf("前置条件: 行字段数 = %d, 期望 10", len(row))
		}
		cols := collectColumns([]map[string]any{row})
		if len(cols) > 8 {
			t.Fatalf("列数 = %d, 期望 <= 8: %v", len(cols), cols)
		}
		// 前 7 列必须是 preferredColumns 内的字段，且按 preferredColumns 顺序。
		wantPrefix := []string{"id", "username", "name", "type", "status", "quota", "created_at"}
		if len(cols) < len(wantPrefix) {
			t.Fatalf("列数 = %d, 少于期望前缀 %d: %v", len(cols), len(wantPrefix), cols)
		}
		for i, w := range wantPrefix {
			if cols[i] != w {
				t.Fatalf("第 %d 列 = %q, 期望 %q（实际列: %v）", i, cols[i], w, cols)
			}
		}
		// 所有 preferred 字段都必须排在非 preferred 字段之前。
		seenFree := false
		for _, c := range cols {
			if _, ok := preferredOrder[c]; ok {
				if seenFree {
					t.Fatalf("preferred 字段 %q 排在非 preferred 字段之后: %v", c, cols)
				}
			} else {
				seenFree = true
			}
		}
		if len(cols) != 8 {
			t.Fatalf("列数 = %d, 期望 8: %v", len(cols), cols)
		}
	})

	t.Run("preferred 字段超过 8 个时按优先级截断", func(t *testing.T) {
		row := map[string]any{
			"id": 1, "username": "root", "name": "n", "type": 1, "status": 1,
			"role": 1, "group": "default", "model_name": "gpt-4o", "channel_name": "c",
			"models": "gpt-4o,gpt-4o-mini", "content": "hi",
		}
		if len(row) != 11 {
			t.Fatalf("前置条件: 行字段数 = %d, 期望 11", len(row))
		}
		cols := collectColumns([]map[string]any{row})
		if len(cols) != 8 {
			t.Fatalf("列数 = %d, 期望 8: %v", len(cols), cols)
		}
		want := preferredColumns[:8]
		for i := range want {
			if cols[i] != want[i] {
				t.Fatalf("第 %d 列 = %q, 期望 %q（实际列: %v）", i, cols[i], want[i], cols)
			}
		}
	})
}

// 断言 6：quota 换算 —— 500000 quota == 1 USD。
func TestCellStringQuota(t *testing.T) {
	if got := cellString("quota", 500000.0); got != "1.0000" {
		t.Fatalf("cellString(\"quota\", 500000.0) = %q, 期望 %q", got, "1.0000")
	}
	if got := cellString("used_quota", 250000.0); got != "0.5000" {
		t.Fatalf("cellString(\"used_quota\", 250000.0) = %q, 期望 %q", got, "0.5000")
	}
	// 非额度字段不做换算，整数原样输出。
	if got := cellString("count", 500000.0); got != "500000" {
		t.Fatalf("cellString(\"count\", 500000.0) = %q, 期望 %q", got, "500000")
	}
}

// 断言 7：created_at 时间戳格式化为 "MM-DD HH:MM"。
// 说明：卡片里写的「5 字符」与 "MM-DD HH:MM" 自相矛盾 —— 后者固定 11 字符
// （"01-02 15:04"），其中时间部分 "HH:MM" 才是 5 字符。此处按格式本义断言：
// 整体匹配 ^\d{2}-\d{2} \d{2}:\d{2}$（11 字符），末 5 字符为 "HH:MM" 且含 ":"。
func TestCellStringTimestamp(t *testing.T) {
	const ts = 1795662994.0
	got := cellString("created_at", ts)
	t.Logf("cellString(\"created_at\", %v) = %q (len=%d)", ts, got, len(got))

	if !regexp.MustCompile(`^\d{2}-\d{2} \d{2}:\d{2}$`).MatchString(got) {
		t.Fatalf("输出 %q 不匹配 MM-DD HH:MM 格式", got)
	}
	if !strings.Contains(got, ":") {
		t.Fatalf("输出 %q 不含 \":\"", got)
	}
	clock := got[len(got)-5:]
	if len(clock) != 5 || !strings.Contains(clock, ":") {
		t.Fatalf("时间部分 %q 不是 5 字符的 HH:MM", clock)
	}
	// 非时间戳字段即便值域相同也不做时间格式化。
	if got := cellString("count", ts); got != "1795662994" {
		t.Fatalf("cellString(\"count\", %v) = %q, 期望 %q", ts, got, "1795662994")
	}
}

// 断言 8：token 优先级 —— flag > $NEWAPI_TOKEN > 缓存文件。
func TestTokenPrecedence(t *testing.T) {
	const okBody = `{"success":true,"data":{"id":1,"username":"root","quota":0,"used_quota":0,"request_count":0,"group":"default"}}`

	// 起一个会把请求头回填到 channel 的服务端，供 run() 端到端断言。
	type authCapture struct {
		sync.Mutex
		auth string
		base string
	}
	cap := &authCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cap.Lock()
		cap.auth = r.Header.Get("Authorization")
		cap.base = r.Host
		cap.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, okBody)
	}))
	defer srv.Close()

	lastAuth := func() string {
		cap.Lock()
		defer cap.Unlock()
		return cap.auth
	}
	lastHost := func() string {
		cap.Lock()
		defer cap.Unlock()
		return cap.base
	}
	wantHost := strings.TrimPrefix(srv.URL, "http://")

	writeCache := func(t *testing.T, home, base, token string) {
		t.Helper()
		p := filepath.Join(home, tokenCacheRel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatalf("建缓存目录失败: %v", err)
		}
		raw, _ := json.Marshal(tokenCache{Base: base, Token: token, SavedAt: 1})
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatalf("写缓存失败: %v", err)
		}
	}

	newHome := func(t *testing.T) string {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		return home
	}

	t.Run("flag 优先于环境变量与缓存", func(t *testing.T) {
		home := newHome(t)
		writeCache(t, home, srv.URL, "cache-token")
		t.Setenv("NEWAPI_TOKEN", "env-token")

		if code := run([]string{"--base", srv.URL, "--token", "flag-token", "whoami"}); code != 0 {
			t.Fatalf("run 退出码 = %d, 期望 0", code)
		}
		if got, want := lastAuth(), "Bearer flag-token"; got != want {
			t.Fatalf("Authorization = %q, 期望 %q", got, want)
		}
	})

	t.Run("环境变量优先于缓存", func(t *testing.T) {
		home := newHome(t)
		writeCache(t, home, srv.URL, "cache-token")
		t.Setenv("NEWAPI_TOKEN", "env-token")

		if code := run([]string{"--base", srv.URL, "whoami"}); code != 0 {
			t.Fatalf("run 退出码 = %d, 期望 0", code)
		}
		if got, want := lastAuth(), "Bearer env-token"; got != want {
			t.Fatalf("Authorization = %q, 期望 %q", got, want)
		}
	})

	t.Run("无 flag 与环境变量时用缓存（含缓存 base）", func(t *testing.T) {
		home := newHome(t)
		writeCache(t, home, srv.URL, "cache-token")
		t.Setenv("NEWAPI_TOKEN", "")

		// 不传 --base，靠缓存里的 base 指向测试服务端。
		if code := run([]string{"whoami"}); code != 0 {
			t.Fatalf("run 退出码 = %d, 期望 0", code)
		}
		if got, want := lastAuth(), "Bearer cache-token"; got != want {
			t.Fatalf("Authorization = %q, 期望 %q", got, want)
		}
		if got := lastHost(); got != wantHost {
			t.Fatalf("请求落在 %q, 期望缓存里的 base %q", got, wantHost)
		}
	})

	t.Run("三者皆空时不带 Authorization", func(t *testing.T) {
		newHome(t) // 空 HOME，无缓存
		t.Setenv("NEWAPI_TOKEN", "")

		if code := run([]string{"--base", srv.URL, "whoami"}); code != 0 {
			t.Fatalf("run 退出码 = %d, 期望 0", code)
		}
		if got := lastAuth(); got != "" {
			t.Fatalf("Authorization = %q, 期望空", got)
		}
	})
}
