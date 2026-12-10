package gateway

import (
	"context"
	"io"
	"log/slog"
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

	// 用超长 unused 字段把 body 撑过 maxLoginFormBody，凭据本身仍在 body 里。
	body := url.Values{
		"login":    {"123"},
		"password": {sha1Hex("pass123")},
		"unused":   {strings.Repeat("x", maxLoginFormBody)},
	}
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+"/login.php", body)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	if !buf.contains("登录表单解析失败") {
		t.Fatal("body 超限时必须记录 warn，否则静默退化无法排查")
	}
}

// TestGameLoginJSONBodyIsLogged Content-Type 不是 form-urlencoded 时
// ParseForm 拿不到字段，必须留 warn 说明需要哪种 Content-Type。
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
// 时 body 里的值仍要生效——有的封装会先拼空 query 再把真实凭据放进 body，
// 若把空值当成「query 已指定」，凭据会被再次丢弃、退回按 IP 分号，
// 也就是本 PR 修的故障。这里把它钉住，防止未来有人改成 Has() 判定。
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
