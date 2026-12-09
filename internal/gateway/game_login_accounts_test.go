package gateway

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"rf4server/internal/store"
)

var xmlUseridRe = regexp.MustCompile(`<userid>(\d+)</userid>`)

// postLoginXML 发一次游戏端登录请求，返回解析出的 userid（失败返回 0）与原始响应。
// query 与 body 可分别填写，用来覆盖两种凭据传递方式。
func postLoginXML(t *testing.T, addr, path string, query, body url.Values) (int64, string) {
	t.Helper()
	target := "https://" + addr + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	var reader io.Reader
	if len(body) > 0 {
		reader = strings.NewReader(body.Encode())
	}
	req, err := http.NewRequest(http.MethodPost, target, reader)
	if err != nil {
		t.Fatal(err)
	}
	if len(body) > 0 {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := joinTestClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	if m := xmlUseridRe.FindStringSubmatch(text); len(m) == 2 {
		uid, _ := strconv.ParseInt(m[1], 10, 64)
		return uid, text
	}
	return 0, text
}

// TestGameLoginQueryCredentialsBindAccount 老客户端把凭据放在 URL query，
// 这条路径必须保持原有行为。
func TestGameLoginQueryCredentialsBindAccount(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	acc, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	uid, raw := postLoginXML(t, srv.Addr(), "/login.php", url.Values{
		"login":    {"123"},
		"password": {sha1Hex("pass123")},
	}, nil)
	if uid != acc.Userid {
		t.Fatalf("query 账号登录应绑定 %d，实得 %d；响应=%s", acc.Userid, uid, raw)
	}
}

// TestGameLoginBodyCredentialsTwoAccounts 复刻用户反馈的完整场景：
// 后台创建 123、234 两个账号，别人联机登录时客户端把凭据放在 POST body 里，
// 必须各自绑定自己的 UID，不能都落到「按来源 IP 分配」的同一个号上。
func TestGameLoginBodyCredentialsTwoAccounts(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()

	acc123, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	acc234, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	if acc123.Userid == acc234.Userid {
		t.Fatalf("两个账号不应共用 UID: %d", acc123.Userid)
	}

	cases := []struct {
		login string
		pass  string
		want  int64
	}{
		{"123", sha1Hex("pass123"), acc123.Userid},
		{"234", sha1Hex("pass234"), acc234.Userid},
	}
	for _, c := range cases {
		uid, raw := postLoginXML(t, srv.Addr(), "/login.php", nil, url.Values{
			"login":    {c.login},
			"password": {c.pass},
		})
		if uid != c.want {
			t.Fatalf("body 登录 %s 应绑定 %d，实得 %d；响应=%s", c.login, c.want, uid, raw)
		}
	}
}

// TestGameLoginBodyWrongPasswordRejected body 送错密码必须被拒，
// 不能因为解析不到凭据就退化成「按 IP 登录成功」。
func TestGameLoginBodyWrongPasswordRejected(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	if _, err := db.CreateAccount(context.Background(), store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}
	uid, raw := postLoginXML(t, srv.Addr(), "/login.php", nil, url.Values{
		"login":    {"123"},
		"password": {sha1Hex("wrongpass")},
	})
	if uid != 0 {
		t.Fatalf("body 错密码不应登录成功，实得 userid=%d；响应=%s", uid, raw)
	}
}

// TestGameLoginQueryWinsOverBody 两处都带同名字段时以 URL query 为准，
// 避免 body 里塞一个不同账号盖掉显式参数。
func TestGameLoginQueryWinsOverBody(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	acc123, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}

	uid, raw := postLoginXML(t, srv.Addr(), "/login.php",
		url.Values{"login": {"123"}, "password": {sha1Hex("pass123")}},
		url.Values{"login": {"234"}, "password": {sha1Hex("pass234")}})
	if uid != acc123.Userid {
		t.Fatalf("query 应优先，期望 %d，实得 %d；响应=%s", acc123.Userid, uid, raw)
	}
}
