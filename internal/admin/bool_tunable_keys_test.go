package admin

// boolTunableKeys 是「只接受 0/1」的开关白名单。它替代了原先 handleTunableSet 里
// 15 个 req.Key == "..." 串成的单行 || 链——那种写法每加一个开关都要动整行判断，
// 漏改就会让新开关跳过值域校验。这里守住两件事：表里的每个键都真的被校验，
// 以及表不会在重构中被悄悄漏掉某个键。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/logging"
)

// 这 17 项是替代 || 链时的完整清单。新增开关要同时改这里和 boolTunableKeys，
// 让「少写一个键」变成测试红灯而不是静默放行。
var expectedBoolTunableKeys = []string{
	"fish_ecology_enabled",
	"fish_bait_rules_enabled",
	"fish_distribution_enabled",
	"fish_weather_enabled",
	"marine_layer_enabled",
	"happy_hour_enabled",
	"grade_ratio_enabled",
	"fish_hunt_enabled",
	"two_stage_hunt_enabled",
	"hook_nibble_enabled",
	"event_anniversary_enabled",
	"event_newyear_enabled",
	"condition_health_enabled",
	"condition_fishing_pause_enabled",
	"bite_pace_enabled",
	"sonar_echo",
	"bite_watchdog_enabled",
}

func TestBoolTunableKeysCoverExpectedSwitches(t *testing.T) {
	for _, key := range expectedBoolTunableKeys {
		if !boolTunableKeys[key] {
			t.Fatalf("%s 是开关型 tunable，但不在 boolTunableKeys 里，值域校验会漏", key)
		}
	}
	if len(boolTunableKeys) != len(expectedBoolTunableKeys) {
		t.Fatalf("boolTunableKeys 有 %d 项，预期 %d 项；多出来的键要么补进预期清单，要么不是开关",
			len(boolTunableKeys), len(expectedBoolTunableKeys))
	}
}

// 表里的每个键都必须真的走 0/1 校验：写入 "2" 返回 400，写入 "0"/"1" 返回 200。
// 只断言表内容不够——判断行若写成别的条件，表再对也拦不住。
func TestBoolTunableKeysRejectNonBinaryValues(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.EnsureAdmin(ctx, "admin", "bool-keys-test"); err != nil {
		t.Fatal(err)
	}
	s := NewServer(config.Admin{JWTSecret: "bool-keys-test"}, db, logging.Discard(), WebFS())
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		return w
	}
	var login struct {
		Token string `json:"token"`
	}
	w := call(http.MethodPost, "/api/login", "", `{"username":"admin","password":"bool-keys-test"}`)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &login) != nil || login.Token == "" {
		t.Fatalf("login=%s", w.Body)
	}
	set := func(key, value string) int {
		return call(http.MethodPost, "/api/tunables", login.Token,
			`{"key":"`+key+`","value":"`+value+`"}`).Code
	}

	for _, key := range expectedBoolTunableKeys {
		t.Run(key, func(t *testing.T) {
			for _, bad := range []string{"2", "-1", "on", ""} {
				if code := set(key, bad); code != http.StatusBadRequest {
					t.Fatalf("%s=%q code=%d, want 400", key, bad, code)
				}
			}
			for _, ok := range []string{"0", "1"} {
				if code := set(key, ok); code != http.StatusOK {
					t.Fatalf("%s=%q code=%d, want 200", key, ok, code)
				}
			}
		})
	}
}

// 反向对照：不在表里的数值型 tunable 不受 0/1 限制，否则白名单一旦写宽就会误伤调参。
func TestNonBoolTunableAcceptsNonBinaryValue(t *testing.T) {
	db := testDB(t)
	ctx := context.Background()
	if err := db.EnsureAdmin(ctx, "admin", "bool-keys-neg"); err != nil {
		t.Fatal(err)
	}
	s := NewServer(config.Admin{JWTSecret: "bool-keys-neg"}, db, logging.Discard(), WebFS())
	call := func(method, path, token, body string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		s.mux.ServeHTTP(w, r)
		return w
	}
	var login struct {
		Token string `json:"token"`
	}
	w := call(http.MethodPost, "/api/login", "", `{"username":"admin","password":"bool-keys-neg"}`)
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &login) != nil || login.Token == "" {
		t.Fatalf("login=%s", w.Body)
	}
	if code := call(http.MethodPost, "/api/tunables", login.Token,
		`{"key":"grade_pct_below","value":"2"}`).Code; code != http.StatusOK {
		t.Fatalf("grade_pct_below=2 code=%d, want 200（非开关型不该被 0/1 限制）", code)
	}
}
