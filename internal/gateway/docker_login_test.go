package gateway

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rf4server/internal/config"
)

func TestDockerBridgeLogin(t *testing.T) {
	t.Setenv("RF4_GATEWAY_ADVERTISE_HOST", "127.0.0.1")
	cfg, err := config.Load(filepath.Join("..", "..", "docker", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	if err := os.Mkdir("data", 0700); err != nil {
		t.Fatal(err)
	}
	g := cfg.Gateway
	if err := EnsureCertForHost(g.CertFile, g.KeyFile, g.LoginDomain, g.AdvertiseHost); err != nil {
		t.Fatal(err)
	}
	s, err := NewLoginServer(g, NewMemStore(g.UseridStart), slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "https://api.rf4game.ru/login.php?login=player&password=", nil)
	req.RemoteAddr = "172.19.0.1:34984"
	local := &net.TCPAddr{IP: net.ParseIP("172.19.0.3"), Port: 8443}
	req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, local))
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<host>127.0.0.1</host><port>9341</port>") {
		t.Errorf("login status %d, realtime host %q; want host-published 127.0.0.1:9341", rec.Code, s.advertiseHostForRequest(req))
	}
	if _, err := os.Stat(filepath.Join("data", "gateway_ip_uids.json")); err != nil {
		t.Errorf("UID mapping missing from player-data: %v", err)
	}
}

// TestDockerJoinConfigAdvertisesPublishedPort 断言一键加入配置下发的是客户端可达端口。
//
// 容器内监听 :8443、宿主机发布 443；请求 Host 不带端口时按 HTTPS 默认 443 下发，
// 不能把容器监听端口写进签名配置，否则启动器一键加入会连到未发布的端口。
func TestDockerJoinConfigAdvertisesPublishedPort(t *testing.T) {
	t.Setenv("RF4_GATEWAY_ADVERTISE_HOST", "127.0.0.1")
	cfg, err := config.Load(filepath.Join("..", "..", "docker", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(t.TempDir())
	g := cfg.Gateway
	if err := EnsureCertForHost(g.CertFile, g.KeyFile, g.LoginDomain, g.AdvertiseHost); err != nil {
		t.Fatal(err)
	}
	s, err := NewLoginServer(g, NewMemStore(g.UseridStart), slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	// 默认 HTTPS：Host 不带端口，应下发 443 而不是容器监听端口 8443。
	req := httptest.NewRequest(http.MethodGet, "https://127.0.0.1/.well-known/rf4-join.json", nil)
	req.Host = "127.0.0.1"
	got, err := s.currentJoinConfigForRequest(req, time.Now())
	if err != nil {
		t.Fatalf("join config: %v", err)
	}
	if got.Host != "127.0.0.1" || got.Port != 443 {
		t.Fatalf("join config = %s:%d, want 127.0.0.1:443", got.Host, got.Port)
	}
	// 换发布端口时跟随请求 Host，无需再配置第二份端口。
	req2 := httptest.NewRequest(http.MethodGet, "https://127.0.0.1:8443/.well-known/rf4-join.json", nil)
	req2.Host = "127.0.0.1:8443"
	got2, err := s.currentJoinConfigForRequest(req2, time.Now())
	if err != nil {
		t.Fatalf("join config with explicit port: %v", err)
	}
	if got2.Port != 8443 {
		t.Fatalf("join config port = %d, want 8443", got2.Port)
	}
}

// TestJoinLoginPortFallbacks 覆盖端口推导的兜底分支。
func TestJoinLoginPortFallbacks(t *testing.T) {
	// 明文兼容口不是登录入口，即使 Host 带端口也不能把 7515 下发成登录端口。
	plain := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:7515/login.php", nil)
	plain.Host = "127.0.0.1:7515"
	if got := joinLoginPort(plain, 8443); got != 8443 {
		t.Fatalf("plain HTTP join port = %d, want listen port 8443", got)
	}
	if got := joinLoginPort(nil, 8443); got != 8443 {
		t.Fatalf("nil request join port = %d, want listen port 8443", got)
	}
	for _, host := range []string{"127.0.0.1:0", "127.0.0.1:70000", "127.0.0.1:abc", ""} {
		if _, ok := hostPortOf(host); ok {
			t.Fatalf("hostPortOf(%q) should reject invalid port", host)
		}
	}
}
