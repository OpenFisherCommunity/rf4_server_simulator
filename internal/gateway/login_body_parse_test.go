package gateway

import (
	"context"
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

	if !buf.contains("URL query 解析失败") {
		t.Fatal("query 转义错误时必须记录 warn，且文案应指向 query")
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
