package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/logging"
)

type probeHTTP func(http.ResponseWriter, *http.Request) bool

func (f probeHTTP) HandleHTTP(w http.ResponseWriter, r *http.Request) bool { return f(w, r) }

func TestExtensionSharesOnlyLoginTLS(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Gateway{
		LoginAddr: "127.0.0.1:0", LoginCompatAddr: "127.0.0.1:0", PortalAddr: "127.0.0.1:0",
		CertFile: filepath.Join(dir, "cert.pem"), KeyFile: filepath.Join(dir, "key.pem"),
		LoginDomain: "localhost", UseridStart: 1000001, TokenTTL: 1, AdvertiseHost: "127.0.0.1", AdvertisePort: 9341,
		UseridMapFile: filepath.Join(dir, "uids.json"),
	}
	if err := EnsureCert(cfg.CertFile, cfg.KeyFile, cfg.LoginDomain); err != nil {
		t.Fatal(err)
	}
	log := logging.Discard()
	srv, err := NewLoginServer(cfg, NewSQLiteStore(openGatewayTestDB(t), log), log, nil)
	if err != nil {
		t.Fatal(err)
	}

	// An unhandled extension request must not fall through to automatic login.
	for _, path := range []string{"/ofcm", "/ofcm/", "/ofcm/v1/policy"} {
		rec := httptest.NewRecorder()
		srv.handler.ServeHTTP(rec, httptest.NewRequest("GET", "https://localhost"+path, nil))
		if rec.Code != 404 {
			t.Fatalf("unmounted %s: %d", path, rec.Code)
		}
	}
	var calls atomic.Int32
	srv.SetHTTPExtension(probeHTTP(func(w http.ResponseWriter, r *http.Request) bool {
		calls.Add(1)
		if r.URL.Path != "/ofcm/v1/rpc" {
			return false
		}
		if r.TLS == nil || r.Method != "POST" || r.URL.RawQuery != "test=1" || r.Form != nil {
			t.Errorf("extension request altered: %s %s", r.Method, r.URL)
		}
		data, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write(data)
		return true
	}))
	if _, err = srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	client := joinTestClient()
	defer client.CloseIdleConnections()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	login := "https://" + srv.Addr()
	data := strings.Repeat("x", maxLoginBody+1)
	for _, tc := range []struct {
		url      string
		code     int
		contains string
	}{
		{login + "/ofcm/v1/rpc?test=1", 202, data},
		{login + "/ofcm/v1/unknown", 404, ""},
		{"http://" + srv.CompatAddr() + "/ofcm/v1/rpc", 404, ""},
		{"http://" + srv.PortalAddr() + "/ofcm/v1/rpc", 404, ""},
		{login + "/ofcm-other", 200, "<logon "},
		{login + "/lv54/https://api.rf4game.ru/login.php", 200, "<response "},
		{login + "/login.php", 200, "<logon "},
	} {
		body := ""
		if tc.code == 202 {
			body = data
		}
		resp, err := client.Post(tc.url, "application/x-www-form-urlencoded", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != tc.code || !strings.Contains(string(raw), tc.contains) {
			t.Errorf("%s status=%d length=%d err=%v", tc.url, resp.StatusCode, len(raw), err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("extension invoked %d times, want 2", n)
	}
}

func TestChainHTTPExtensionsStopsAtFirstMatch(t *testing.T) {
	var calls []string
	chain := ChainHTTPExtensions(
		HTTPExtensionFunc(func(http.ResponseWriter, *http.Request) bool {
			calls = append(calls, "miss")
			return false
		}),
		HTTPExtensionFunc(func(http.ResponseWriter, *http.Request) bool {
			calls = append(calls, "hit")
			return true
		}),
		HTTPExtensionFunc(func(http.ResponseWriter, *http.Request) bool {
			calls = append(calls, "after")
			return true
		}),
	)
	if !chain.HandleHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://localhost/ofcm/v1/test", nil)) {
		t.Fatal("chain should report handled")
	}
	if !reflect.DeepEqual(calls, []string{"miss", "hit"}) {
		t.Fatalf("chain calls = %v", calls)
	}
}

func TestChainHTTPExtensionsSkipsNilAndMisses(t *testing.T) {
	chain := ChainHTTPExtensions(nil, HTTPExtensionFunc(nil))
	if chain.HandleHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "https://localhost/ofcm/v1/test", nil)) {
		t.Fatal("empty chain should miss")
	}
}
