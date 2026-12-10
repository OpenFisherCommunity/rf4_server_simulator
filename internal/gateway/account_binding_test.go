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

// TestJoinLoginRejectsOtherAccountsPassword 用 123 的账号名配 234 的密码必须被拒，
// 否则等于可以用别人的密码登进 123 的存档。
func TestJoinLoginRejectsOtherAccountsPassword(t *testing.T) {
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
	form.Set("password", sha1Hex("pass234"))
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("用别的账号密码登录应 401，实得 %d", resp.StatusCode)
	}
}

// TestJoinLoginDisabledAccountCannotLogin 停用账号即使密码正确也不能登录。
func TestJoinLoginDisabledAccountCannotLogin(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	acc, err := db.CreateAccount(ctx, store.AccountInput{
		Username: "123", PasswordSHA1: sha1Hex("pass123"), CreatedBy: "admin",
	}, 1000001)
	if err != nil {
		t.Fatal(err)
	}
	disabled := store.AccountStatusDisabled
	if _, err := db.UpdateAccount(ctx, acc.Userid, store.AccountUpdate{Status: &disabled}, "admin"); err != nil {
		t.Fatal(err)
	}

	form := url.Values{}
	form.Set("login", "123")
	form.Set("password", sha1Hex("pass123"))
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("停用账号登录应 401，实得 %d", resp.StatusCode)
	}
}

// TestJoinLoginSessionKeepsBoundUserid 续登校验必须仍然绑定同一账号。
// 之前 123 登录拿到 token 后，用 234 的 login 名去续登必须失败。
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

	// 用 123 的 token 但声称自己是 234，续登必须被拒。
	//
	// /api/join-session 只接受 POST 并从 form body（r.PostFormValue）取字段：
	// 用 GET 送 query 会在方法检查处 405、用 POST 送 query 会在缺字段处 400，
	// 两条都绕开 login.go 里 acc.Userid != tokInfo.Userid 的归属校验，
	// 断言就成了恒真。这里必须按真实调用方式发 POST + form body。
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
