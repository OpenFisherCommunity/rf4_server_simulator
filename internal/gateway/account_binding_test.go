package gateway

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"testing"

	"rf4server/internal/store"
)

// sha1Hex 是客户端上报的密码形式：sha1(明文) 的小写十六进制。
func sha1Hex(plain string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(plain)))
}

// TestJoinLoginBindsEachAccountToItsOwnUserid 复刻用户报告的场景：
// 后台创建 123 和 234 两个账号，用 123 登录必须拿到 123 绑定的 UID，
// 用 234 登录必须拿到 234 绑定的 UID，两者不能串号。
func TestJoinLoginBindsEachAccountToItsOwnUserid(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()

	acc123, err := db.CreateAccount(ctx, store.AccountInput{
		Username:     "123",
		PasswordSHA1: sha1Hex("pass123"),
		CreatedBy:    "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	acc234, err := db.CreateAccount(ctx, store.AccountInput{
		Username:     "234",
		PasswordSHA1: sha1Hex("pass234"),
		CreatedBy:    "admin",
	}, 1000002)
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
		form := url.Values{}
		form.Set("login", c.login)
		form.Set("password", c.pass)
		resp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinLoginEndpoint, form)
		if err != nil {
			t.Fatalf("%s 登录请求失败: %v", c.login, err)
		}
		var out joinLoginResponse
		decErr := json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s 登录应 200，实得 %d", c.login, resp.StatusCode)
		}
		if decErr != nil {
			t.Fatalf("%s 解析响应失败: %v", c.login, decErr)
		}
		if out.Userid != c.want {
			t.Fatalf("%s 登录绑定 UID=%d，期望 %d（串号）", c.login, out.Userid, c.want)
		}
	}
}

// TestJoinLoginSessionKeepsBoundUserid 续登必须仍然绑定 token 所属账号：
// 同一账号正常续登 200，用 234 的 login 名配上 123 的 token 则必须 401。
//
// 先跑正常续登做前置对照，确保下面的 401 是「归属校验拦下」而不是别的原因
// （缺字段 400、方法不对 405 都会给出非 200 但与归属无关的结果）。
func TestJoinLoginSessionKeepsBoundUserid(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	if _, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001); err != nil {
		t.Fatal(err)
	}
	if _, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "234", PasswordSHA1: sha1Hex("pass234"), CreatedBy: "admin",
	}, 1000002); err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set("login", "123")
	form.Set("password", sha1Hex("pass123"))
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	var out joinLoginResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("123 登录应 200，实得 %d", resp.StatusCode)
	}

	// 前置对照：123 用自己的 login 续登必须 200，证明 token 与字段传法都对。
	sameForm := url.Values{}
	sameForm.Set("token", out.Token)
	sameForm.Set("logintoken", out.Logintoken)
	sameForm.Set("login", "123")
	sameResp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinSessionEndpoint, sameForm)
	if err != nil {
		t.Fatal(err)
	}
	_ = sameResp.Body.Close()
	if sameResp.StatusCode != http.StatusOK {
		t.Fatalf("123 正常续登应 200，实得 %d", sameResp.StatusCode)
	}

	// 用 123 的 token 但声称自己是 234，续登必须被拒。
	// /api/join-session 只接受 POST 并从 form body 取字段：用 GET 送 query 会 405、
	// 用 POST 送 query 会 400，都不经过归属校验，断言会变成恒真。
	sessForm := url.Values{}
	sessForm.Set("token", out.Token)
	sessForm.Set("logintoken", out.Logintoken)
	sessForm.Set("login", "234")
	sessResp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinSessionEndpoint, sessForm)
	if err != nil {
		t.Fatal(err)
	}
	defer sessResp.Body.Close()
	if sessResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("123 的 token 冒充 234 续登应 401，实得 %d", sessResp.StatusCode)
	}
	var errBody map[string]string
	if err := json.NewDecoder(sessResp.Body).Decode(&errBody); err != nil {
		t.Fatalf("解析续登错误响应失败: %v", err)
	}
	if errBody["error"] != "session revoked" {
		t.Fatalf("续登拒绝原因应为 session revoked，实得 %q", errBody["error"])
	}
}
