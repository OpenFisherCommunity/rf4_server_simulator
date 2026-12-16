package gateway

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"rf4server/internal/store"
)

// sha1Hex 是客户端上报的密码形式：sha1(明文) 的小写十六进制。
func sha1Hex(plain string) string {
	return fmt.Sprintf("%x", sha1.Sum([]byte(plain)))
}

func TestNewAccountSkipsDeletedIPProfile(t *testing.T) {
	_, db := startJoinTestGateway(t)
	ctx := t.Context()
	const base, uid = 1000001, 1001001
	path := filepath.Join(t.TempDir(), defaultIPUIDFile)
	if err := os.WriteFile(path, []byte(`{"192.168.1.31":1001001}`), 0600); err != nil {
		t.Fatal(err)
	}
	logger, _ := captureLogs()
	legacy := newIPUIDTestServer(base, path, logger)
	legacy.store = NewSQLiteStore(db, logger)
	if _, err := db.EnsureLoginProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeletePlayerProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	acc, err := db.CreateAccount(ctx, store.AccountInput{Username: "independent", PasswordSHA1: "test"}, base)
	if err != nil || acc.Userid != uid+1 {
		t.Fatalf("新号应跳过旧 IP 持有的 UID %d，err=%v", uid, err)
	}
	if _, err := db.EnsureProfile(ctx, uid); err != store.ErrPlayerDeleted {
		t.Fatalf("建号后旧 UID 的墓碑应保留，err=%v", err)
	}
	old, err := db.EnsureLoginProfile(ctx, legacy.useridForRemote("192.168.1.31:50000"))
	if err != nil || old.UID != uid || old.Name != "player" {
		t.Fatalf("旧 IP 重登应独立建档，档案=%+v err=%v", old, err)
	}
	if got := legacy.useridForRemote("192.168.1.32:50001"); got != uid+2 {
		t.Fatalf("新 IP 应跳过后台账号 %d，得到 %d", acc.Userid, got)
	}
	fresh, err := db.GetProfile(ctx, acc.Userid)
	if err != nil || fresh.Name != acc.Username {
		t.Fatalf("新账号档案被改写，档案=%+v err=%v", fresh, err)
	}
}

func TestLegacyProfileAccountSteamCompatibility(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := t.Context()
	uid, _ := postLoginXML(t, srv.Addr(), "/steam.php", nil, nil)
	if uid != 1000001 {
		t.Fatalf("无凭据请求应使用本机 UID，实得 %d", uid)
	}
	p, err := db.EnsureLoginProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BindAccount(ctx, uid, p.InstanceID, store.AccountInput{
		Username: "legacy", PasswordSHA1: sha1Hex("test-password"), CreatedBy: "admin",
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := postLoginXML(t, srv.Addr(), "/steam.php", nil, nil); got != uid {
		t.Fatalf("补绑后无凭据登录 UID=%d，期望 %d", got, uid)
	}
	if current, err := db.EnsureLoginProfile(ctx, uid); err != nil || current.InstanceID != p.InstanceID {
		t.Fatalf("重登未保留原档案，err=%v", err)
	}
}

func TestLegacyProfileAccountLogin(t *testing.T) {
	srv, db := startJoinTestGateway(t)
	ctx := context.Background()
	// 选一个与本机默认 UID 不同的旧档，避免误把 IP 回退当成账号登录成功。
	const uid = 1000008
	if _, err := db.SQL.Exec(`INSERT INTO profile(uid,name,level) VALUES (?,'原角色',31)`, uid); err != nil {
		t.Fatal(err)
	}
	p, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BindAccount(ctx, uid, p.InstanceID, store.AccountInput{
		Username: "angler", PasswordSHA1: sha1Hex("test-password"), CreatedBy: "admin",
	}); err != nil {
		t.Fatal(err)
	}
	form := url.Values{"login": {"Angler"}, "password": {sha1Hex("test-password")}}
	if got, _ := postLoginXML(t, srv.Addr(), "/login.php", nil, form); got != uid {
		t.Fatalf("游戏登录 UID=%d，期望 %d", got, uid)
	}
	resp, err := joinTestClient().PostForm("https://"+srv.Addr()+joinLoginEndpoint, form)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out joinLoginResponse
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&out) != nil || out.Userid != uid {
		t.Fatalf("启动器登录状态 %d，UID=%d", resp.StatusCode, out.Userid)
	}
	if p, err := db.EnsureLoginProfile(ctx, out.Userid); err != nil || p.Name != "原角色" || p.Level != 31 {
		t.Fatalf("登录没有读取原角色，err=%v", err)
	}
	if got, _ := postLoginXML(t, srv.Addr(), "/login.php", nil, nil); got != 1000001 {
		t.Fatalf("原 IP 登录方式返回 UID=%d", got)
	}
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

func TestSharedIPUIDImportBeforeAccount(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db := openGatewayTestDB(t)
	path := filepath.Join(dir, defaultIPUIDFile)
	const base = 1000001
	const legacy = `{"10.0.0.1":1001001}`
	if err := os.WriteFile(path, []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}
	// 后台先启动，IP 尚无档案和墓碑。
	if err := db.ImportIPUIDs(ctx, path, base); err != nil {
		t.Fatal(err)
	}
	a, err := db.CreateAccount(ctx, store.AccountInput{Username: "new1", PasswordSHA1: "test"}, base)
	if err != nil || a.Userid != 1001002 {
		t.Fatalf("旧 IP 未保留 %v", err)
	}
	logger, _ := captureLogs()
	gw := newIPUIDTestServer(base, path, logger)
	gw.store = NewSQLiteStore(db, logger)
	if got := gw.useridForRemote("10.0.0.1:51"); got != 1001001 {
		t.Fatalf("旧 IP 换号 %d", got)
	}
	if got := gw.useridForRemote("10.0.0.2:51"); got != 1001003 {
		t.Fatalf("新 IP 未跳过账号 %d", got)
	}
	b, err := db.CreateAccount(ctx, store.AccountInput{Username: "new2", PasswordSHA1: "test"}, base)
	if err != nil || b.Userid != 1001004 {
		t.Fatalf("尚未建档的新 IP 未保留 %v", err)
	}
	p, err := db.EnsureLoginProfile(ctx, 1001001)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.BindAccount(ctx, p.UID, p.InstanceID, store.AccountInput{Username: "old", PasswordSHA1: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := db.ImportIPUIDs(ctx, path, base); err != nil {
		t.Fatalf("合法补绑不应阻止重启 %v", err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != legacy {
		t.Fatal("旧 JSON 被覆盖")
	}
	reopened, err := store.Open(db.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	restart := newIPUIDTestServer(base, filepath.Join(dir, "missing.json"), logger)
	restart.store = NewSQLiteStore(reopened, logger)
	if got := restart.useridForRemote("10.0.0.2:54"); got != 1001003 {
		t.Fatalf("重启后换号 %d", got)
	}
	if got := restart.useridForRemote("[::1]:54"); got != base {
		t.Fatalf("本机换号 %d", got)
	}
	for _, occupiedBase := range []int64{1001002, 1001003} {
		if err := db.ImportIPUIDs(ctx, path, occupiedBase); err == nil {
			t.Fatalf("不应将已占用的 %d 设为本机 UID", occupiedBase)
		}
	}
	for _, invalid := range []string{`{"10.0.0.1":1001008}`, `{"10.0.0.9":1001002}`, `{"10.0.0.9":1001003}`, `{`, `null`} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if err := db.ImportIPUIDs(ctx, path, base); err == nil {
			t.Fatalf("应拒绝冲突或损坏的映射 %s", invalid)
		}
	}
	if got := restart.useridForRemote("10.0.0.1:52"); got != 1001001 {
		t.Fatalf("冲突改写原号 %d", got)
	}
	if _, err := db.SQL.Exec(`CREATE TRIGGER reject_ip BEFORE INSERT ON gw_ip_uid BEGIN SELECT RAISE(ABORT,'reject'); END`); err != nil {
		t.Fatal(err)
	}
	if got := restart.useridForRemote("10.0.0.5:52"); got != 0 {
		t.Fatalf("存储失败不应使用独立序号 %d", got)
	}
}

// 两个网关进程抢占相同 IP，同时后台进程从同一号段创建独立角色。
func TestSharedIPUIDAcrossProcesses(t *testing.T) {
	ctx := t.Context()
	if dir := os.Getenv("RF4_TEST_IP_UID_DIR"); dir != "" {
		db, err := store.Open(filepath.Join(dir, "shared.db"))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		logger, _ := captureLogs()
		gw := newIPUIDTestServer(1000001, filepath.Join(dir, defaultIPUIDFile), logger)
		gw.store = NewSQLiteStore(db, logger)
		if err := gw.ipUID.importLegacy(db, 1000001); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "ready"+os.Getenv("RF4_TEST_IP_WORKER")), nil, 0600); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(15 * time.Second)
		for {
			if time.Now().After(deadline) {
				t.Fatal("等待并发发号超时")
			}
			if _, err := os.Stat(filepath.Join(dir, "go")); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
		for i := range 20 {
			if uid := gw.useridForRemote(fmt.Sprintf("10.0.0.%d:42", i+1)); uid < 1001001 {
				t.Fatalf("分配 IP 失败 %d", uid)
			}
		}
		return
	}
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "shared.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, defaultIPUIDFile), []byte(`{"10.0.0.100":1001000}`), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var procs [2]*exec.Cmd
	var logs [2]bytes.Buffer
	for i := range procs {
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSharedIPUIDAcrossProcesses$")
		cmd.Env = append(os.Environ(), "RF4_TEST_IP_UID_DIR="+dir, fmt.Sprintf("RF4_TEST_IP_WORKER=%d", i))
		cmd.Stdout, cmd.Stderr = &logs[i], &logs[i]
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		procs[i] = cmd
	}
	for i := range procs {
		for ctx.Err() == nil {
			if _, err := os.Stat(filepath.Join(dir, fmt.Sprintf("ready%d", i))); err == nil {
				break
			}
			time.Sleep(time.Millisecond)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "go"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if _, err := db.CreateAccount(ctx, store.AccountInput{Username: fmt.Sprintf("account%d", i), PasswordSHA1: "test"}, 1000001); err != nil {
			t.Error(err)
			break
		}
	}
	for i, cmd := range procs {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("网关 %d: %v %s", i, err, logs[i].String())
		}
	}
	var distinct int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM (SELECT userid FROM gw_ip_uid UNION SELECT userid FROM gw_account)`).Scan(&distinct); err != nil || distinct != 41 {
		t.Fatalf("应有 41 个独立身份，实际 %d %v", distinct, err)
	}
}
