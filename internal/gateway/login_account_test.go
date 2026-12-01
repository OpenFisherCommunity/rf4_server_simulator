package gateway_test

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"rf4server/internal/gateway"
	"rf4server/internal/logging"
	"rf4server/internal/store"
	"rf4server/internal/testutil"
)

func openGatewayTestDB(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("迁移测试库失败: %v", err)
	}
	return db
}

func newLoginHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type loginResp struct {
	Userid     int64
	Token      string
	Logintoken string
	Body       string
}

func parseLoginResp(t *testing.T, body string) loginResp {
	t.Helper()
	if !strings.Contains(body, `<logon success="true">`) && !strings.Contains(body, `<response success="true">`) {
		t.Fatalf("登录响应异常: %s", body)
	}
	mu := regexp.MustCompile(`<userid>(\d+)</userid>`).FindStringSubmatch(body)
	mt := regexp.MustCompile(`<token>([^<]+)</token>`).FindStringSubmatch(body)
	ml := regexp.MustCompile(`<logintoken>([^<]+)</logintoken>`).FindStringSubmatch(body)
	if mu == nil || mt == nil || ml == nil {
		t.Fatalf("登录响应缺少必要字段: %s", body)
	}
	var uid int64
	if _, err := fmt.Sscanf(mu[1], "%d", &uid); err != nil {
		t.Fatalf("解析 userid 失败: %v (%s)", err, body)
	}
	return loginResp{Userid: uid, Token: mt[1], Logintoken: ml[1], Body: body}
}

func doLoginGet(t *testing.T, client *http.Client, rawURL string) loginResp {
	t.Helper()
	resp, err := client.Get(rawURL)
	if err != nil {
		t.Fatalf("GET 登录失败 (%s): %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET 登录返回非 200 (%s): status=%d body=%s", rawURL, resp.StatusCode, body)
	}
	return parseLoginResp(t, string(body))
}

func doLoginPostForm(t *testing.T, client *http.Client, rawURL string, form url.Values) loginResp {
	t.Helper()
	resp, err := client.PostForm(rawURL, form)
	if err != nil {
		t.Fatalf("POST 登录失败 (%s): %v", rawURL, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST 登录返回非 200 (%s): status=%d body=%s", rawURL, resp.StatusCode, body)
	}
	return parseLoginResp(t, string(body))
}

func TestLoginMultiAccountSwitchAndPersistence(t *testing.T) {
	_, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	dbPath := filepath.Join(t.TempDir(), "multi.db")
	client := newLoginHTTPClient()

	t.Run("switch_and_normalize", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))

		rA := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("PlayerA"))
		if rA.Userid != 1000001 {
			t.Fatalf("首个本地账号应承接默认 UID 1000001，实得 %d", rA.Userid)
		}
		rB := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("PlayerB"))
		if rB.Userid != 1000002 {
			t.Fatalf("第二个账号应分配 1000002，实得 %d", rB.Userid)
		}
		if rA.Userid == rB.Userid {
			t.Fatalf("PlayerA 与 PlayerB 不得共用同一 userid=%d", rA.Userid)
		}

		for _, variant := range []string{"PlayerA", "playera", " PlayerA "} {
			got := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape(variant))
			if got.Userid != rA.Userid {
				t.Fatalf("登录名 %q 应回到存档 A (%d)，实得 %d", variant, rA.Userid, got.Userid)
			}
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?login=PlayerB"); got.Userid != rB.Userid {
			t.Fatalf("再次登录 PlayerB 应回到 %d，实得 %d", rB.Userid, got.Userid)
		}
		if got := doLoginPostForm(t, client, gw.LoginURL, url.Values{"login": {"PlayerB"}}); got.Userid != rB.Userid {
			t.Fatalf("POST 表单 login=PlayerB 应回到 %d，实得 %d", rB.Userid, got.Userid)
		}

		rUnicode := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("玩家甲"))
		if rUnicode.Userid != 1000003 {
			t.Fatalf("中文登录名应分配 1000003，实得 %d", rUnicode.Userid)
		}
		rEmail := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("user@example.com"))
		if rEmail.Userid != 1000004 {
			t.Fatalf("邮箱格式登录名应分配 1000004，实得 %d", rEmail.Userid)
		}
	})

	t.Run("persisted_after_restart", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))

		if got := doLoginGet(t, client, gw.LoginURL+"?login=PlayerA"); got.Userid != 1000001 {
			t.Fatalf("重启后 PlayerA 应仍为 1000001，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?login=PlayerB"); got.Userid != 1000002 {
			t.Fatalf("重启后 PlayerB 应仍为 1000002，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("玩家甲")); got.Userid != 1000003 {
			t.Fatalf("重启后 玩家甲 应仍为 1000003，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?login="+url.QueryEscape("user@example.com")); got.Userid != 1000004 {
			t.Fatalf("重启后邮箱账号应仍为 1000004，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?login=PlayerC"); got.Userid != 1000005 {
			t.Fatalf("重启后新账号 PlayerC 应接着最大号分配 1000005，实得 %d", got.Userid)
		}
	})
}

func TestLoginAutoLoginRestoresSaveAcrossRestart(t *testing.T) {
	_, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	dbPath := filepath.Join(t.TempDir(), "autologin.db")
	client := newLoginHTTPClient()

	var httpsA, httpsB, legacyB loginResp
	const rawPlusTokenB = "deadbeef0123456789abcdef01234567|1700000000|1000002|abc+def=="

	t.Run("issue_tokens", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gwStore := gateway.NewSQLiteStore(db, logging.Discard())
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gwStore)

		httpsA = doLoginGet(t, client, gw.LoginURL+"?login=PlayerA")
		httpsB = doLoginGet(t, client, gw.LoginURL+"?login=PlayerB")
		legacyB = doLoginGet(t, client, strings.TrimSuffix(gw.LoginPlainURL, "/login.php")+
			"/lv54/https://api.rf4game.ru/login.php?login=PlayerB&version=4.0.25034&region=CN")

		if httpsA.Userid != 1000001 || httpsB.Userid != 1000002 || legacyB.Userid != 1000002 {
			t.Fatalf("签发阶段 UID 异常: A=%d B=%d legacyB=%d", httpsA.Userid, httpsB.Userid, legacyB.Userid)
		}
		if err := gwStore.SaveToken(context.Background(), rawPlusTokenB, gateway.TokenInfo{
			Userid:   1000002,
			IssuedAt: time.Now().Unix(),
			Region:   "CN",
		}, 24*time.Hour); err != nil {
			t.Fatalf("预置带加号 token 失败: %v", err)
		}
	})

	t.Run("restore_and_boundaries_after_restart", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))

		if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape(httpsB.Logintoken)); got.Userid != 1000002 {
			t.Fatalf("HTTPS logintoken 自动登录应恢复 1000002，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?token="+url.QueryEscape(httpsB.Logintoken)); got.Userid != 1000002 {
			t.Fatalf("HTTPS token 参数自动登录应恢复 1000002，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape(httpsB.Token[:64])); got.Userid != 1000002 {
			t.Fatalf("64 字符 token 前缀自动登录应恢复 1000002，实得 %d", got.Userid)
		}
		if got := doLoginPostForm(t, client, gw.LoginURL, url.Values{"logintoken": {httpsB.Logintoken}}); got.Userid != 1000002 {
			t.Fatalf("POST 表单 logintoken 自动登录应恢复 1000002，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, strings.TrimSuffix(gw.LoginPlainURL, "/login.php")+
			"/lv54/https://api.rf4game.ru/login.php?logintoken="+url.QueryEscape(legacyB.Logintoken)); got.Userid != 1000002 {
			t.Fatalf("7515 兼容口 logintoken 自动登录应恢复 1000002，实得 %d", got.Userid)
		}
		// 模拟客户端未对 base64 中的 '+' 做百分号编码，URL 解析后变成空格的场景。
		if got := doLoginGet(t, client, gw.LoginURL+"?token="+rawPlusTokenB); got.Userid != 1000002 {
			t.Fatalf("未转义加号 token 自动登录应恢复 1000002，实得 %d", got.Userid)
		}

		// 显式传入 login 时优先于旧 token。
		if got := doLoginGet(t, client, gw.LoginURL+"?login=PlayerA&logintoken="+url.QueryEscape(httpsB.Logintoken)); got.Userid != 1000001 {
			t.Fatalf("显式 login=PlayerA 应覆盖旧 logintoken，期望 1000001，实得 %d", got.Userid)
		}

		// 安全与过期边界：未登记串、短前缀、已过期 token 都不得恢复 1000002。
		if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape("a|b|1000002|c")); got.Userid != 1000001 {
			t.Fatalf("未登记伪造 token 不得恢复 1000002，实得 %d", got.Userid)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape(httpsB.Logintoken[:10])); got.Userid != 1000001 {
			t.Fatalf("短前缀 token 不得恢复 1000002，实得 %d", got.Userid)
		}
		if _, err := db.SQL.Exec(`UPDATE gw_token SET expires = 1 WHERE token = ?`, httpsB.Logintoken); err != nil {
			t.Fatalf("置过期 token 失败: %v", err)
		}
		if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape(httpsB.Logintoken)); got.Userid != 1000001 {
			t.Fatalf("已过期 token 不得恢复 1000002，实得 %d", got.Userid)
		}
	})
}

func TestLoginLegacyLocalSaveCompatibility(t *testing.T) {
	_, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	dbPath := filepath.Join(t.TempDir(), "legacy-save.db")
	db := openGatewayTestDB(t, dbPath)
	ctx := context.Background()

	// 预置升级前的本地存档（1000001）以及一个已存在的较高 UID 存档（1000005）。
	if _, err := db.EnsureProfile(ctx, 1000001); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE profile SET silver=99999 WHERE uid=1000001`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProfile(ctx, 1000005); err != nil {
		t.Fatal(err)
	}
	gwStore := gateway.NewSQLiteStore(db, logging.Discard())
	preUpgradeToken := gateway.NewLogintoken(1000001)
	if err := gwStore.SaveToken(ctx, preUpgradeToken, gateway.TokenInfo{
		Userid:   1000001,
		IssuedAt: time.Now().Unix(),
		Region:   "CN",
	}, 24*time.Hour); err != nil {
		t.Fatal(err)
	}

	gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gwStore)
	client := newLoginHTTPClient()

	if got := doLoginGet(t, client, gw.LoginURL+"?logintoken="+url.QueryEscape(preUpgradeToken)); got.Userid != 1000001 {
		t.Fatalf("升级前自动登录 token 应恢复旧存档 1000001，实得 %d", got.Userid)
	}
	if got := doLoginGet(t, client, gw.LoginURL+"?login=OldPlayer"); got.Userid != 1000001 {
		t.Fatalf("首次输入本机用户名 OldPlayer 应继承旧存档 1000001，实得 %d", got.Userid)
	}
	p, err := db.GetProfile(ctx, 1000001)
	if err != nil || p.Silver != 99999 {
		t.Fatalf("旧存档进度必须保持不变: profile=%+v err=%v", p, err)
	}
	if got := doLoginGet(t, client, gw.LoginURL+"?login=AltPlayer"); got.Userid != 1000006 {
		t.Fatalf("第二个本地账号不得撞上既有存档 1000005，期望 1000006，实得 %d", got.Userid)
	}
}

func TestLoginConcurrentAllocationSQLite(t *testing.T) {
	_, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	client := newLoginHTTPClient()

	const n = 20
	distinctUIDs := make([]int64, n)

	t.Run("concurrent_login", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))

		// 1. 20 个并发请求使用相同的新登录名，必须拿到完全相同的 userid。
		sameUIDs := make([]int64, n)
		var wgSame sync.WaitGroup
		for i := 0; i < n; i++ {
			wgSame.Add(1)
			go func(idx int) {
				defer wgSame.Done()
				resp, err := client.Get(gw.LoginURL + "?login=RaceSame")
				if err != nil {
					t.Errorf("并发相同登录名请求失败: %v", err)
					return
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != http.StatusOK {
					t.Errorf("并发相同登录名状态异常: %d %s", resp.StatusCode, body)
					return
				}
				sameUIDs[idx] = parseLoginResp(t, string(body)).Userid
			}(i)
		}
		wgSame.Wait()
		for i := 1; i < n; i++ {
			if sameUIDs[i] <= 0 || sameUIDs[i] != sameUIDs[0] {
				t.Fatalf("并发登录同一账号应得到同一 userid：idx0=%d idx%d=%d", sameUIDs[0], i, sameUIDs[i])
			}
		}

		// 2. 20 个并发请求使用不同登录名，必须分配 20 个互不相同的 userid。
		var wgDiff sync.WaitGroup
		for i := 0; i < n; i++ {
			wgDiff.Add(1)
			go func(idx int) {
				defer wgDiff.Done()
				name := fmt.Sprintf("RaceUser%02d", idx)
				resp, err := client.Get(gw.LoginURL + "?login=" + name)
				if err != nil {
					t.Errorf("并发不同登录名请求 %s 失败: %v", name, err)
					return
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != http.StatusOK {
					t.Errorf("并发不同登录名 %s 状态异常: %d %s", name, resp.StatusCode, body)
					return
				}
				distinctUIDs[idx] = parseLoginResp(t, string(body)).Userid
			}(i)
		}
		wgDiff.Wait()

		seen := make(map[int64]string, n+1)
		seen[sameUIDs[0]] = "RaceSame"
		for i, uid := range distinctUIDs {
			name := fmt.Sprintf("RaceUser%02d", i)
			if uid <= 0 {
				t.Fatalf("%s 分配了非法 uid=%d", name, uid)
			}
			if prev, dup := seen[uid]; dup {
				t.Fatalf("并发不同登录名撞号：%s 与 %s 都分到 uid=%d", prev, name, uid)
			}
			seen[uid] = name
		}
	})

	t.Run("restart_keeps_concurrent_uids", func(t *testing.T) {
		db := openGatewayTestDB(t, dbPath)
		gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))
		for i, want := range distinctUIDs {
			name := fmt.Sprintf("RaceUser%02d", i)
			if got := doLoginGet(t, client, gw.LoginURL+"?login="+name).Userid; got != want {
				t.Fatalf("重启后 %s 的 userid 变化：期望 %d，实得 %d", name, want, got)
			}
		}
	})
}

func TestLoginStoreErrorAndInvalidInput(t *testing.T) {
	_, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	db, err := store.Open(filepath.Join(t.TempDir(), "broken.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))
	client := newLoginHTTPClient()

	// 非法 login（控制字符、超长）必须返回 400。
	for _, bad := range []string{
		"bad\x00user",
		"bad\nuser",
		strings.Repeat("a", 257),
	} {
		resp, err := client.Get(gw.LoginURL + "?login=" + url.QueryEscape(bad))
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("非法登录名 %q 应返回 400，实得 %d", bad, resp.StatusCode)
		}
	}

	// 数据库已关闭时，不得静默退回默认 1000001。
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"?login=PlayerB", "?logintoken=local|deadbeef|1000002|cafebabe"} {
		resp, err := client.Get(gw.LoginURL + q)
		if err != nil {
			t.Fatalf("请求失败: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusInternalServerError {
			t.Fatalf("数据库故障时请求 %s 应返回 500，实得 %d", q, resp.StatusCode)
		}
	}
}

func TestLoginEndToEndRealtimeDifferentSaves(t *testing.T) {
	stub, stubAddr := testutil.StartStubGameServer(t, testutil.TestPSK)
	db := openGatewayTestDB(t, filepath.Join(t.TempDir(), "e2e.db"))
	gw := testutil.StartGatewayWithStore(t, stubAddr, testutil.TestPSK, gateway.NewSQLiteStore(db, logging.Discard()))
	httpc := newLoginHTTPClient()

	connectAndEcho := func(token string) {
		fc := testutil.NewFakeClient(t, gw.RealAddr)
		fc.Dial(token, false)
		defer fc.Close()
		fc.SendRequest(1, 3, 1)
		env := fc.WaitResponse(3 * time.Second)
		if env.CallID != 1 {
			t.Fatalf("响应 CallID=%d，期望 1", env.CallID)
		}
	}

	respA := doLoginGet(t, httpc, gw.LoginURL+"?login=PlayerA")
	connectAndEcho(respA.Token)

	respB := doLoginGet(t, httpc, gw.LoginURL+"?login=PlayerB")
	connectAndEcho(respB.Token)

	respAutoB := doLoginGet(t, httpc, gw.LoginURL+"?logintoken="+url.QueryEscape(respB.Logintoken))
	if respAutoB.Userid != respB.Userid {
		t.Fatalf("自动登录应恢复 PlayerB (%d)，实得 %d", respB.Userid, respAutoB.Userid)
	}
	connectAndEcho(respAutoB.Token)

	opened, dataN, _ := stub.Stats()
	if len(opened) != 3 || dataN != 3 {
		t.Fatalf("主服桩应收到 3 次 OPEN 和 3 次 DATA，实得 opened=%d data=%d", len(opened), dataN)
	}
	if opened[0].Userid != 1000001 || opened[1].Userid != 1000002 || opened[2].Userid != 1000002 {
		t.Fatalf("主服收到的会话 UID 不符合存档切换预期: %+v", opened)
	}
}
