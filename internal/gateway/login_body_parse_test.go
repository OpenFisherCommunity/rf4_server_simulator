package gateway

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"

	"rf4server/internal/store"
)

func newTestLogger(w io.Writer) *slog.Logger {
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// 这组用例钉住 handleLogin 的「静默退化」不再回来：凭据解析不到时
// 必须落拒绝或至少留痕，而不是无声退回按来源 IP 分配 UID。

// captureWarns 把网关 logger 的输出收集起来，用断言 warn 是否触发。
type captureWarns struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureWarns) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, string(p))
	return len(p), nil
}

func (c *captureWarns) all() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	joined := strings.Join(c.lines, " | ")
	if len(joined) > 600 {
		return joined[:600] + "..."
	}
	return joined
}

func (c *captureWarns) contains(sub string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, line := range c.lines {
		if strings.Contains(line, sub) {
			return true
		}
	}
	return false
}

// TestGameLoginBodyTooLargeIsLogged 超过 8KB 的表单体不能静默丢弃凭据：
// ParseForm 会返回 "request body too large"，必须留下 warn。
func TestGameLoginBodyTooLargeIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	var buf captureWarns
	srv.log = newTestLogger(&buf)

	// 用超长 unused 字段把 body 撑过 maxLoginBody，凭据本身仍在 body 里。
	body := url.Values{
		"login":    {"123"},
		"password": {sha1Hex("pass123")},
		"unused":   {strings.Repeat("x", maxLoginBody)},
	}
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", body)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("未解析出表单字段") {
		t.Fatal("body 超限导致字段丢失时必须记录 warn，否则静默退化无法排查")
	}
}

// TestGameLoginJSONBodyIsLogged Content-Type 不是 form-urlencoded 时
// ParseForm 拿不到字段，必须留 warn，否则凭据被静默丢弃。
func TestGameLoginJSONBodyIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	var buf captureWarns
	srv.log = newTestLogger(&buf)

	body := `{"login":"123","password":"` + sha1Hex("pass123") + `"}`
	resp, err := joinTestClient().Post(
		"https://"+srv.Addr()+"/login.php",
		"application/json",
		strings.NewReader(body),
	)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("未解析出表单字段") {
		t.Fatal("body 非 form-urlencoded 时必须记录 warn，否则静默退化无法排查")
	}
}

// TestGameLoginEmptyQueryFallsBackToBody 显式传空 query（?login=&password=X）
// 时 body 里的值仍要生效：有的封装会先拼空 query 再把真实凭据放进 body，
// 若把空值当成「query 已指定」，凭据会被丢弃、退回按 IP 分号。
func TestGameLoginEmptyQueryFallsBackToBody(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	acc, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1000002)
	if err != nil {
		t.Fatal(err)
	}

	uid, raw := postLoginXML(t, srv.Addr(), "/login.php",
		url.Values{"login": {""}, "password": {""}},
		url.Values{"login": {"234"}, "password": {sha1Hex("pass234")}})
	if uid != acc.Userid {
		t.Fatalf("query 为空串时应回退 body 账号，期望 %d，实得 %d；响应=%s", acc.Userid, uid, raw)
	}
}

// TestGameLoginBlankQueryFallsBackToBody query 值是纯空白（?login=%20）时
// 不能当作「已指定」：否则 body 里的真实凭据永远读不到，结果是 200 +
// 按来源 IP 分配的 UID，且旧实现零日志。
func TestGameLoginBlankQueryFallsBackToBody(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	acc, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1000002)
	if err != nil {
		t.Fatal(err)
	}

	uid, raw := postLoginXML(t, srv.Addr(), "/login.php",
		url.Values{"login": {"   "}},
		url.Values{"login": {"234"}, "password": {sha1Hex("pass234")}})
	if uid != acc.Userid {
		t.Fatalf("query 只有空白时应回退 body 账号，期望 %d，实得 %d；响应=%s",
			acc.Userid, uid, raw)
	}
}

// TestGameLoginChunkedBodyIsLogged chunked 请求的 ContentLength 为 -1，
// 「有没有 body」必须靠 TransferEncoding 判断，否则整条 warn 分支永不触发。
func TestGameLoginChunkedBodyIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	var buf captureWarns
	srv.log = newTestLogger(&buf)

	pr, pw := io.Pipe()
	go func() {
		_, _ = pw.Write([]byte(`{"login":"123","password":"x"}`))
		_ = pw.Close()
	}()
	req, err := http.NewRequest(http.MethodPost, "https://"+srv.Addr()+"/login.php", pr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.ContentLength = -1
	resp, err := joinTestClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("未解析出表单字段") {
		t.Fatal("chunked body 解析失败时必须记录 warn")
	}
}

// TestGameLoginWrongFieldNamesIsLogged body 是 form-urlencoded 但字段名不对
// （user/pass 而不是 login/password）时，PostForm 非空却取不到凭据，
// 必须靠「字段名不含凭据」这条 warn 留痕。
func TestGameLoginWrongFieldNamesIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	var buf captureWarns
	srv.log = newTestLogger(&buf)

	body := url.Values{
		"user": {"123"},
		"pass": {sha1Hex("pass123")},
	}
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", body)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("字段名不含") {
		t.Fatal("字段名不对时必须记录 warn，否则凭据被静默丢弃")
	}
}

// TestGameLoginQueryEscapeErrorIsLogged query 本身编码错误（%zz）时
// ParseForm 会丢弃出错的参数，warn 必须指向 query 而不是 body。
func TestGameLoginQueryEscapeErrorIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "abc", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	var buf captureWarns
	srv.log = newTestLogger(&buf)

	resp, err := joinTestClient().Get("https://" + srv.Addr() + "/login.php?login=abc&password=%zz")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	// 必须钉住「来源是 query」：只断言「有 warn」的话，把文案改成指向 body
	// 或改成无来源的通用文案，这条用例照样会过，等于没钉住它声称的边界。
	if !buf.contains("URL query 解析失败") {
		t.Fatalf("query 转义错误必须记录指向 query 的 warn；实际日志=%q", buf.all())
	}
}

// TestLoginTokenBodyRejected 免密续登 token 只接受 URL query：
// 从 body 送 token 必须被拒，不能因「凭据可放 body」而顺带扩大鉴权接受面。
func TestLoginTokenBodyRejected(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	acc, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1001001)
	if err != nil {
		t.Fatal(err)
	}
	storage := srv.store.(*SQLiteStore)
	tok := NewToken(acc.Userid)
	if err := storage.SaveToken(ctx, tok,
		TokenInfo{Userid: acc.Userid, IssuedAt: 1, Region: "CN"}, 3600); err != nil {
		t.Fatal(err)
	}

	// 对照：query 送 token 应能续登。
	resp, err := joinTestClient().Get("https://" + srv.Addr() +
		"/login_token.php?token=" + url.QueryEscape(tok))
	if err != nil {
		t.Fatal(err)
	}
	queryRaw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(queryRaw), `success="true"`) {
		t.Fatalf("query 送 token 应续登成功，响应=%.160s", string(queryRaw))
	}

	// body 送 token 必须失败。
	sessResp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login_token.php",
		url.Values{"token": {tok}})
	if err != nil {
		t.Fatal(err)
	}
	bodyRaw, _ := io.ReadAll(sessResp.Body)
	_ = sessResp.Body.Close()
	if strings.Contains(string(bodyRaw), `success="true"`) {
		t.Fatalf("body 送 token 不应续登成功，响应=%.160s", string(bodyRaw))
	}
}

// TestGameLoginIncompleteCredsIsLogged 凭据字段名在、但取不出可用凭据时
// （只带 login / 只带 password / 两者皆空）必须留 warn：这些请求同样会落到
// default 分支按来源 IP 分配 UID，否则又是「登进去了但不是我的号」且日志无痕。
func TestGameLoginIncompleteCredsIsLogged(t *testing.T) {
	cases := []struct {
		name string
		body url.Values
	}{
		{"只带 login", url.Values{"login": {"234"}}},
		{"只带 password", url.Values{"password": {sha1Hex("pass234")}}},
		{"两者皆空", url.Values{"login": {""}, "password": {""}}},
		{"login 只有空白", url.Values{"login": {"   "}, "password": {sha1Hex("pass234")}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, db := startJoinTestGateway(t)
			if _, err := db.CreateAccount(context.Background(), store.AccountInput{
				Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
			}, 1001002); err != nil {
				t.Fatal(err)
			}
			var buf captureWarns
			srv.log = newTestLogger(&buf)

			resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", c.body)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			if !buf.contains("凭据不完整") {
				t.Fatalf("凭据不完整时必须记录 warn；实际日志=%q", buf.all())
			}
		})
	}
}

// TestGameLoginQueryEscapeErrorWithBodyIsLogged query 编码错误即使带了 body
// 也必须告警：ParseForm 会静默丢弃出错的那一对参数，与有没有 body 无关。
func TestGameLoginQueryEscapeErrorWithBodyIsLogged(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1001002); err != nil {
		t.Fatal(err)
	}
	var buf captureWarns
	srv.log = newTestLogger(&buf)

	body := url.Values{
		"login":    {"234"},
		"password": {sha1Hex("pass234")},
	}
	resp, err := joinTestClient().Post(
		"https://"+srv.Addr()+"/login.php?password=%zz",
		"application/x-www-form-urlencoded",
		strings.NewReader(body.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("URL query 解析失败") {
		t.Fatalf("带 body 时 query 解析错误也必须记录指向 query 的 warn；实际日志=%q", buf.all())
	}
}

// TestGameLoginFullBodyCredentialsNotWarned 正常从 body 取到完整凭据时不应打 warn，
// 避免日志被噪音淹没（上面的用例都是反例，这条是正向对照）。
func TestGameLoginFullBodyCredentialsNotWarned(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	acc, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1001002)
	if err != nil {
		t.Fatal(err)
	}
	var buf captureWarns
	srv.log = newTestLogger(&buf)

	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", url.Values{
		"login":    {"234"},
		"password": {sha1Hex("pass234")},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if !strings.Contains(string(raw), "<userid>") {
		t.Fatalf("正常 body 登录应成功，响应=%.120s", string(raw))
	}
	// 必须绑到该账号自己分配的 UID，而不是按来源 IP 分号。
	if !strings.Contains(string(raw), fmt.Sprintf("<userid>%d</userid>", acc.Userid)) {
		t.Fatalf("正常 body 登录应绑定 UID %d，响应=%.120s", acc.Userid, string(raw))
	}
	if buf.contains("凭据不完整") || buf.contains("解析失败") {
		t.Fatalf("完整凭据的请求不应打 warn；实际日志=%q", buf.all())
	}
}

// TestGameLoginQueryOnlyCredentialsNotWarned 老客户端只用 query 传凭据时不应打 warn：
// query 登录没有 body，任何一条「body 有问题」的告警都是噪音。
func TestGameLoginQueryOnlyCredentialsNotWarned(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	acc, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1001002)
	if err != nil {
		t.Fatal(err)
	}
	var buf captureWarns
	srv.log = newTestLogger(&buf)

	resp, err := joinTestClient().Get("https://" + srv.Addr() + "/login.php?" +
		url.Values{"login": {"234"}, "password": {sha1Hex("pass234")}}.Encode())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()

	if !strings.Contains(string(raw), fmt.Sprintf("<userid>%d</userid>", acc.Userid)) {
		t.Fatalf("query 登录应绑定 UID %d，响应=%.120s", acc.Userid, string(raw))
	}
	if buf.contains("凭据不完整") || buf.contains("解析失败") ||
		buf.contains("未解析出表单字段") || buf.contains("字段名不含") {
		t.Fatalf("query-only 登录不应打任何解析类 warn；实际日志=%q", buf.all())
	}
}

// TestGameLoginQueryOnlyIncompleteCredsIsLogged query 里出现凭据字段但取不出
// 可用凭据时（如只有 ?login=234、或 ?login=234&password= 空值），同样会走
// default 按来源 IP 分配 UID，必须留 warn —— 不能因为「没有 body」就跳过判断。
func TestGameLoginQueryOnlyIncompleteCredsIsLogged(t *testing.T) {
	cases := []struct {
		name  string
		query string
	}{
		{"只有 login", "login=234"},
		{"login 有 password 为空", "login=234&password="},
		{"只有 password", "password=" + sha1Hex("pass234")},
		{"login 只有空白", "login=%20%20"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, db := startJoinTestGateway(t)
			if _, err := db.CreateAccount(context.Background(), store.AccountInput{
				Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
			}, 1001002); err != nil {
				t.Fatal(err)
			}
			var buf captureWarns
			srv.log = newTestLogger(&buf)

			resp, err := joinTestClient().Get("https://" + srv.Addr() + "/login.php?" + c.query)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()

			if !buf.contains("凭据不完整") {
				t.Fatalf("query-only 凭据不完整时必须记录 warn；实际日志=%q", buf.all())
			}
			if buf.contains("解析失败") {
				t.Fatalf("query 本身合法，不应报解析失败；实际日志=%q", buf.all())
			}
		})
	}
}

// TestGameLoginNoCredentialsAtAllNotWarned 完全不带任何凭据字段的老请求
// （纯设备身份、按来源 IP 分配）是既有兼容路径，不应打 warn。
func TestGameLoginNoCredentialsAtAllNotWarned(t *testing.T) {
	srv, _ := startJoinTestGateway(t)
	var buf captureWarns
	srv.log = newTestLogger(&buf)

	resp, err := joinTestClient().Get("https://" + srv.Addr() + "/login.php")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if buf.contains("凭据不完整") {
		t.Fatalf("不带凭据字段的兼容请求不应打 warn；实际日志=%q", buf.all())
	}
}

// TestGameLoginBodyTooLargeErrorMessageSource body 超限的错误必须与 query 错误
// 用不同文案：两者排查方向不同，日志里要能直接区分来源。
func TestGameLoginBodyTooLargeErrorMessageSource(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1001002); err != nil {
		t.Fatal(err)
	}
	var buf captureWarns
	srv.log = newTestLogger(&buf)

	body := url.Values{
		"login":    {"234"},
		"password": {sha1Hex("pass234")},
		"pad":      {strings.Repeat("x", 9<<10)},
	}
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", body)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("参数解析失败") {
		t.Fatalf("body 超限必须记录解析失败 warn；实际日志=%q", buf.all())
	}
	if buf.contains("URL query 解析失败") {
		t.Fatalf("body 超限不应被误报成 query 错误；实际日志=%q", buf.all())
	}
}
