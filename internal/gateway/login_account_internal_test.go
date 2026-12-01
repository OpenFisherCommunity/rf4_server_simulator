package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/store"
)

func newInternalLoginTestServer(t *testing.T, db *store.DB, mapFile string) *LoginServer {
	t.Helper()
	certFile := filepath.Join(t.TempDir(), "server.crt")
	keyFile := filepath.Join(t.TempDir(), "server.key")
	if err := EnsureCert(certFile, keyFile, "api.rf4game.ru"); err != nil {
		t.Fatal(err)
	}
	logger, _ := captureLogs()
	cfg := config.Gateway{
		LoginAddr:     "127.0.0.1:0",
		RealtimeAddr:  "127.0.0.1:0",
		CertFile:      certFile,
		KeyFile:       keyFile,
		AdvertiseHost: "127.0.0.1",
		AdvertisePort: 9341,
		Region:        "CN",
		ServerName:    "RF4_566",
		TokenTTL:      1,
		UseridStart:   1000001,
		UseridMapFile: mapFile,
	}
	srv, err := NewLoginServer(cfg, NewSQLiteStore(db, logger), logger, nil)
	if err != nil {
		t.Fatal(err)
	}
	return srv
}

func callInternalLogin(t *testing.T, srv *LoginServer, path, remote string) int64 {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "https://api.rf4game.ru"+path, nil)
	req.RemoteAddr = remote
	w := httptest.NewRecorder()
	srv.handleLogin(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("登录返回异常状态 %d: %s", w.Code, w.Body.String())
	}
	m := regexp.MustCompile(`<userid>(\d+)</userid>`).FindStringSubmatch(w.Body.String())
	if m == nil {
		t.Fatalf("登录响应缺少 userid: %s", w.Body.String())
	}
	uid, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		t.Fatalf("解析 userid 失败: %v", err)
	}
	return uid
}

func TestLoginMissingLoginFallbackAndLANIsolation(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "lan.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}

	mapFile := filepath.Join(dir, defaultIPUIDFile)
	seed := map[string]int64{"192.168.1.20": 1000002}
	b, err := json.MarshalIndent(seed, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapFile, b, 0o644); err != nil {
		t.Fatal(err)
	}

	srv := newInternalLoginTestServer(t, db, mapFile)

	// 1. 本机缺少 login 时仍回落到默认 UID 1000001，且不往 login_account 写空记录。
	if uid := callInternalLogin(t, srv, "/login.php", "127.0.0.1:50000"); uid != 1000001 {
		t.Fatalf("本机无 login 应回落到 1000001，实得 %d", uid)
	}
	if uid := callInternalLogin(t, srv, "/steam.php?ticket=opaque_steam_ticket", "127.0.0.1:50001"); uid != 1000001 {
		t.Fatalf("本机 Steam 无 login 请求应回落到 1000001，实得 %d", uid)
	}
	var count int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM login_account`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("无 login 的兼容回退不得写入 login_account: count=%d err=%v", count, err)
	}

	// 2. 新 LAN 客户端（在 localhost 登录前）带 login 登录，不得抢占 1000001 或撞上旧表 1000002。
	if uid := callInternalLogin(t, srv, "/login.php?login=NewLan", "192.168.1.99:50000"); uid != 1000003 {
		t.Fatalf("新 LAN 主机首次带 login 应分配 1000003，实得 %d", uid)
	}

	// 3. 已有 LAN IP 首次升级为带 login 登录时，继承自己原有的 1000002。
	if uid := callInternalLogin(t, srv, "/login.php?login=OldLan", "192.168.1.20:50000"); uid != 1000002 {
		t.Fatalf("旧 LAN IP 首次带 login 应继承 1000002，实得 %d", uid)
	}

	// 4. 本机玩家随后首次带 login 登录，仍可继承 1000001。
	if uid := callInternalLogin(t, srv, "/login.php?login=LocalHost", "127.0.0.1:50002"); uid != 1000001 {
		t.Fatalf("本机首次带 login 应继承 1000001，实得 %d", uid)
	}

	// 5. 另一个无 login 的新 LAN 客户端，应越过已分配给 login_account 的 1000003。
	if uid := callInternalLogin(t, srv, "/login.php", "192.168.1.88:50000"); uid != 1000004 {
		t.Fatalf("无 login 新 LAN IP 不得撞号 1000003，期望 1000004，实得 %d", uid)
	}
}

func TestLoginSinglePlayerDoesNotCreateIPMapFile(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "single.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	mapFile := filepath.Join(dir, defaultIPUIDFile)
	srv := newInternalLoginTestServer(t, db, mapFile)

	if uid := callInternalLogin(t, srv, "/login.php?login=PlayerA", "127.0.0.1:50000"); uid != 1000001 {
		t.Fatalf("PlayerA 期望 1000001，实得 %d", uid)
	}
	if uid := callInternalLogin(t, srv, "/login.php?login=PlayerB", "127.0.0.1:50001"); uid != 1000002 {
		t.Fatalf("PlayerB 期望 1000002，实得 %d", uid)
	}
	if _, err := os.Stat(mapFile); !os.IsNotExist(err) {
		t.Fatalf("单机登录不应创建局域网映射文件 %s (stat err=%v)", mapFile, err)
	}
}
