package admin

import (
	"io/fs"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/logging"
)

// 装备页与接口必须对得上：路径写错不会崩，只会让那一页永远空白或一直转圈，看起来
// 像"服务有问题"。这条测试把页面里出现的每个 /api/gear 路径都拿去真实请求一次，
// 未注册的路由会返回 404，而注册了但需要登录的返回 401——只有 404 才算接不上。

func TestGearPageRoutesExist(t *testing.T) {
	page := readWebFile(t, "app/pages/gear.js")
	nav := readWebFile(t, "app/main.js")

	if !strings.Contains(nav, "['gear',") || !strings.Contains(nav, "./pages/gear.js") {
		t.Fatal("装备页没有登记到导航或路由表，后台里点不到这一页")
	}

	paths := map[string]bool{}
	for _, m := range regexp.MustCompile("/api/gear[a-z/_]*").FindAllString(page, -1) {
		paths[m] = true
	}
	if len(paths) == 0 {
		t.Fatal("装备页没有请求任何 /api/gear 接口")
	}

	srv := NewServer(config.Admin{JWTSecret: "gear-wire-test"}, testDB(t), logging.Discard(), WebFS())
	for path := range paths {
		// 未注册的路径两种方法都是 404；已注册的会给出 200 / 400 / 401 / 405。
		found := false
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			w := gearCall(srv, method, path, "", `{"item_id":"__probe__"}`)
			if w.Code != http.StatusNotFound {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("页面请求 %s，但后端没有这条路由", path)
		}
	}
}

func readWebFile(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(WebFS(), name)
	if err != nil {
		t.Fatalf("读取内嵌前端文件 %s: %v", name, err)
	}
	return string(b)
}
