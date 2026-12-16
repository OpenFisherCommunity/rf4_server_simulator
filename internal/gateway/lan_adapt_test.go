package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/joinconfig"
	"rf4server/internal/store"
)

func TestAdvertiseHostForRequestAdaptsLANAndLocal(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := EnsureCertForHost(certFile, keyFile, "api.rf4game.ru", "192.168.1.100"); err != nil {
		t.Fatalf("EnsureCertForHost failed: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := NewMemStore(1000001)
	s, err := NewLoginServer(config.Gateway{
		LoginAddr:     ":443",
		CertFile:      certFile,
		KeyFile:       keyFile,
		AdvertiseHost: "127.0.0.1",
		AdvertisePort: 9341,
		Region:        "CN",
		ServerName:    "RF4_566",
		TokenTTL:      365,
		UseridStart:   1000001,
	}, store, log, nil)
	if err != nil {
		t.Fatalf("NewLoginServer failed: %v", err)
	}

	// 1) 回环请求返回 127.0.0.1
	reqLocal := httptest.NewRequest(http.MethodGet, "https://api.rf4game.ru/login.php", nil)
	reqLocal.RemoteAddr = "127.0.0.1:54321"
	if got := s.advertiseHostForRequest(reqLocal); got != "127.0.0.1" {
		t.Fatalf("loopback request advertise host = %q, want 127.0.0.1", got)
	}

	// 2) 局域网请求携带 LocalAddrContextKey 时返回服务端命中网卡内网 IP
	reqLAN := httptest.NewRequest(http.MethodGet, "https://192.168.1.100/login.php", nil)
	reqLAN.RemoteAddr = "192.168.1.50:54321"
	ctxLAN := context.WithValue(reqLAN.Context(), http.LocalAddrContextKey, &net.TCPAddr{
		IP:   net.ParseIP("192.168.1.100"),
		Port: 443,
	})
	reqLAN = reqLAN.WithContext(ctxLAN)
	if got := s.advertiseHostForRequest(reqLAN); got != "192.168.1.100" {
		t.Fatalf("LAN request with LocalAddr advertise host = %q, want 192.168.1.100", got)
	}

	// 3) 完整走 handleLogin 时响应 XML 携带局域网内网 IP
	rec := httptest.NewRecorder()
	s.handler.ServeHTTP(rec, reqLAN)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<host>192.168.1.100</host>") {
		t.Fatalf("handleLogin LAN response mismatch: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 4) 无 LocalAddrContextKey 时可从 r.Host 识别局域网服务端 IP
	reqHostIP := httptest.NewRequest(http.MethodGet, "https://192.168.1.88:443/login.php", nil)
	reqHostIP.RemoteAddr = "192.168.1.50:54322"
	reqHostIP.Host = "192.168.1.88:443"
	if got := s.advertiseHostForRequest(reqHostIP); got != "192.168.1.88" {
		t.Fatalf("LAN request with Host IP advertise host = %q, want 192.168.1.88", got)
	}

	// 5) 显式配置局域网内网 IP 时始终使用配置值
	s.cfg.AdvertiseHost = "10.0.0.5"
	if got := s.advertiseHostForRequest(reqLocal); got != "10.0.0.5" {
		t.Fatalf("explicit LAN advertise host (local req) = %q, want 10.0.0.5", got)
	}
	if got := s.advertiseHostForRequest(reqLAN); got != "10.0.0.5" {
		t.Fatalf("explicit LAN advertise host (LAN req) = %q, want 10.0.0.5", got)
	}
}

func TestEnsureCertForHostIncludesLANAndDomains(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")

	if err := EnsureCertForHost(certFile, keyFile, "api.rf4game.ru", "192.168.1.100"); err != nil {
		t.Fatalf("EnsureCertForHost failed: %v", err)
	}
	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatalf("read cert failed: %v", err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("failed to decode cert PEM")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatalf("parse cert failed: %v", err)
	}

	for _, wantDNS := range []string{"api.rf4game.ru", "api.rf4game.com", "localhost"} {
		found := false
		for _, got := range cert.DNSNames {
			if strings.EqualFold(got, wantDNS) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("cert DNSNames %v missing %q", cert.DNSNames, wantDNS)
		}
	}
	for _, wantIP := range []string{"127.0.0.1", "::1", "192.168.1.100"} {
		found := false
		for _, got := range cert.IPAddresses {
			if got.String() == wantIP {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("cert IPAddresses %v missing %q", cert.IPAddresses, wantIP)
		}
	}
}

func TestJoinSessionEndpointRejectsRevokedAndDisabled(t *testing.T) {
	dir := t.TempDir()
	db := openGatewayTestDB(t)
	ctx := context.Background()
	oldHash := "0123456789abcdef0123456789abcdef01234567"
	acc, err := db.CreateAccount(ctx, store.AccountInput{
		Username:     "angler",
		PasswordSHA1: oldHash,
	}, 1000001)
	if err != nil {
		t.Fatalf("CreateAccount failed: %v", err)
	}

	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := EnsureCertForHost(certFile, keyFile, "api.rf4game.ru", "127.0.0.1"); err != nil {
		t.Fatalf("EnsureCertForHost failed: %v", err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := NewSQLiteStore(db, log)
	s, err := NewLoginServer(config.Gateway{
		LoginAddr:     ":443",
		CertFile:      certFile,
		KeyFile:       keyFile,
		AdvertiseHost: "127.0.0.1",
		AdvertisePort: 9341,
		Region:        "CN",
		ServerName:    "RF4_566",
		TokenTTL:      365,
		UseridStart:   1000001,
	}, st, log, nil)
	if err != nil {
		t.Fatalf("NewLoginServer failed: %v", err)
	}

	postVerify := func(token, loginToken string, withTLS bool) int {
		form := url.Values{
			"login":      {acc.Username},
			"token":      {token},
			"logintoken": {loginToken},
		}
		req := httptest.NewRequest(http.MethodPost, "https://127.0.0.1:443"+joinSessionEndpoint, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if withTLS {
			req.TLS = &tls.ConnectionState{}
		} else {
			req.TLS = nil
		}
		rec := httptest.NewRecorder()
		s.handler.ServeHTTP(rec, req)
		return rec.Code
	}

	tok1, loginTok1, _, err := s.issueJoinLoginTokens(ctx, acc.Userid, "CN")
	if err != nil {
		t.Fatalf("issueJoinLoginTokens failed: %v", err)
	}
	if code := postVerify(tok1, loginTok1, false); code != http.StatusBadRequest {
		t.Fatalf("non-TLS /api/join-session code = %d, want 400", code)
	}
	if code := postVerify(tok1, loginTok1, true); code != http.StatusOK {
		t.Fatalf("active session code = %d, want 200", code)
	}

	newHash := "fedcba9876543210fedcba9876543210fedcba98"
	if _, err := db.UpdateAccount(ctx, acc.Userid, store.AccountUpdate{PasswordSHA1: &newHash}, "admin"); err != nil {
		t.Fatalf("UpdateAccount password failed: %v", err)
	}
	if code := postVerify(tok1, loginTok1, true); code != http.StatusUnauthorized {
		t.Fatalf("revoked session after password change code = %d, want 401", code)
	}

	tok2, loginTok2, _, err := s.issueJoinLoginTokens(ctx, acc.Userid, "CN")
	if err != nil {
		t.Fatalf("issueJoinLoginTokens(2) failed: %v", err)
	}
	if code := postVerify(tok2, loginTok2, true); code != http.StatusOK {
		t.Fatalf("fresh session code = %d, want 200", code)
	}
	disabled := store.AccountStatusDisabled
	if _, err := db.UpdateAccount(ctx, acc.Userid, store.AccountUpdate{Status: &disabled}, "admin"); err != nil {
		t.Fatalf("UpdateAccount disable failed: %v", err)
	}
	if code := postVerify(tok2, loginTok2, true); code != http.StatusUnauthorized {
		t.Fatalf("disabled account session code = %d, want 401", code)
	}
}

func TestVirtualLANAndPort26Adapt(t *testing.T) {
	dir := t.TempDir()
	certFile := filepath.Join(dir, "server.crt")
	keyFile := filepath.Join(dir, "server.key")
	if err := EnsureCertForHost(certFile, keyFile, "api.rf4game.ru", "26.12.34.100"); err != nil {
		t.Fatalf("EnsureCertForHost(26.12.34.100) failed: %v", err)
	}
	pemBytes, err := os.ReadFile(certFile)
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		t.Fatal("decode cert failed")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	found26 := false
	for _, ip := range cert.IPAddresses {
		if ip.String() == "26.12.34.100" {
			found26 = true
			break
		}
	}
	if !found26 {
		t.Fatalf("cert IPAddresses %v missing virtual LAN IP 26.12.34.100", cert.IPAddresses)
	}

	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, err := NewLoginServer(config.Gateway{
		LoginAddr:     ":26",
		CertFile:      certFile,
		KeyFile:       keyFile,
		AdvertiseHost: "auto",
		AdvertisePort: 9341,
		Region:        "CN",
		ServerName:    "RF4_566",
		TokenTTL:      365,
		UseridStart:   1000001,
	}, NewMemStore(1000001), log, nil)
	if err != nil {
		t.Fatalf("NewLoginServer(:26) failed: %v", err)
	}

	req26 := httptest.NewRequest(http.MethodGet, "https://26.12.34.100:26/login.php", nil)
	req26.RemoteAddr = "26.12.34.50:54321"
	ctx26 := context.WithValue(req26.Context(), http.LocalAddrContextKey, &net.TCPAddr{
		IP:   net.ParseIP("26.12.34.100"),
		Port: 26,
	})
	req26 = req26.WithContext(ctx26)
	if got := s.advertiseHostForRequest(req26); got != "26.12.34.100" {
		t.Fatalf("advertiseHostForRequest(26.x) = %q, want 26.12.34.100", got)
	}

	host, port, err := joinconfig.LoginHostPort(":26", "26.12.34.100")
	if err != nil || host != "26.12.34.100" || port != 26 {
		t.Fatalf("LoginHostPort(:26, 26.12.34.100) = (%q, %d, %v), want (26.12.34.100, 26, nil)", host, port, err)
	}
}
