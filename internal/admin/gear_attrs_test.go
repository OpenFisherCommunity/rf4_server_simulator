package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"rf4server/internal/config"
	"rf4server/internal/logging"
	"rf4server/internal/store"
)

// 装备数值编辑接口的测试跑在真实静态目录上：覆盖是靠 item_def 视图合并生效的，
// 用不挂静态库的测试库会绕过这条路径，测出来的"生效"是假的。

// gear_physics.go 注释记录"1096821190 表示 14.01kg"，其中 14.01 是四舍五入的写法：
// 该位型精确还原是 14.010198593。断言用精确值，否则 float32(14.01) 得到的是另一个
// 位型，会误判成换算错误。
const (
	gearProbeLoadBits  = 1096821190
	gearProbeLoadKg    = 14.010198593
	gearProbeRoundTrip = 14.01 // 界面上玩家会打的整数位小数
	gearProbeTol       = 5e-4
)

func gearTestServer(t *testing.T) (*Server, *store.DB, string) {
	t.Helper()
	staticPath := filepath.Join("..", "..", "server_data", "static.sqlite3")
	mainPath := filepath.Join(t.TempDir(), "admin.db")

	legacy, err := store.Open(mainPath)
	if err != nil {
		t.Fatalf("打开主库: %v", err)
	}
	if err := legacy.Migrate(); err != nil {
		t.Fatalf("迁移主库: %v", err)
	}
	if err := legacy.EnsureAdmin(context.Background(), "admin", "admin123"); err != nil {
		t.Fatalf("建管理员: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("关闭主库: %v", err)
	}

	db, err := store.OpenWithStatic(mainPath, staticPath)
	if err != nil {
		t.Fatalf("打开静态隔离库: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Migrate(); err != nil {
		t.Fatalf("迁移: %v", err)
	}

	srv := NewServer(config.Admin{JWTSecret: "gear-test"}, db, logging.Discard(), WebFS())

	// 取样：确实带载荷字段的竿，与带嵌套刹车的轮。
	var rod string
	if err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.kngaaefkpka') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&rod); err != nil {
		t.Fatalf("取竿样本: %v", err)
	}
	return srv, db, rod
}

func gearCall(srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	srv.mux.ServeHTTP(w, r)
	return w
}

func gearLogin(t *testing.T, srv *Server) string {
	t.Helper()
	w := gearCall(srv, http.MethodPost, "/api/login", "", `{"username":"admin","password":"admin123"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("登录应 200，实得 %d %s", w.Code, w.Body)
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || out.Token == "" {
		t.Fatalf("登录没拿到 token: %s", w.Body)
	}
	return out.Token
}

func gearAttrs(t *testing.T, w *httptest.ResponseRecorder) struct {
	ItemID string `json:"item_id"`
	Name   string `json:"name"`
	Attrs  []struct {
		Key          string  `json:"key"`
		Label        string  `json:"label"`
		StaticValue  float64 `json:"static_value"`
		CurrentValue float64 `json:"current_value"`
		Confirmed    bool    `json:"confirmed"`
		Scope        string  `json:"scope"`
		Overridden   bool    `json:"overridden"`
	} `json:"attrs"`
} {
	t.Helper()
	var out struct {
		ItemID string `json:"item_id"`
		Name   string `json:"name"`
		Attrs  []struct {
			Key          string  `json:"key"`
			Label        string  `json:"label"`
			StaticValue  float64 `json:"static_value"`
			CurrentValue float64 `json:"current_value"`
			Confirmed    bool    `json:"confirmed"`
			Scope        string  `json:"scope"`
			Overridden   bool    `json:"overridden"`
		} `json:"attrs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析响应 %s: %v", w.Body, err)
	}
	return out
}

func TestGearSearchFindsRealItems(t *testing.T) {
	srv, _, _ := gearTestServer(t)
	w := gearCall(srv, http.MethodGet, "/api/gear/search?category=3", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("搜索应 200，实得 %d %s", w.Code, w.Body)
	}
	var items []gearItemInfo
	if err := json.Unmarshal(w.Body.Bytes(), &items); err != nil {
		t.Fatalf("解析搜索结果: %v", err)
	}
	if len(items) == 0 {
		t.Fatal("搜索没有返回任何竿型号")
	}
	for _, it := range items {
		if it.Category != 3 {
			t.Fatalf("按类别 3 搜索却混进类别 %d（%s）", it.Category, it.ItemID)
		}
	}
	// 不支持编辑的类别要直接拒绝，而不是返回一个空页面。
	bad := gearCall(srv, http.MethodGet, "/api/gear/search?category=27", "", "")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("饵料类别应 400，实得 %d", bad.Code)
	}
}

// TestGearHookAndLineCategoriesEditable 鱼钩、钓线、前导同样可以编辑，且它们的拉力属于
// 已确认会落到实例字段的项——这三类是断线判定的受力件，改完界面和游戏判定都得跟着变。
func TestGearHookAndLineCategoriesEditable(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	for _, tc := range []struct {
		category int
		loadKey  string
	}{
		{12, "kngaaefkpka"}, // 鱼钩强度
		{11, "kngaaefkpka"}, // 钓线拉力
		{15, "kngaaefkpka"}, // 钢丝前导拉力
		{57, "kngaaefkpka"}, // 铅芯前导拉力
	} {
		var itemID string
		q := fmt.Sprintf("SELECT item_id FROM item_def WHERE category=%d AND json_extract(attrs_json,'$.%s') IS NOT NULL ORDER BY numeric_id LIMIT 1",
			tc.category, tc.loadKey)
		if err := db.SQL.QueryRow(q).Scan(&itemID); err != nil {
			t.Fatalf("类别 %d 取样失败: %v", tc.category, err)
		}
		list := gearCall(srv, http.MethodGet, fmt.Sprintf("/api/gear/search?category=%d", tc.category), "", "")
		if list.Code != http.StatusOK {
			t.Fatalf("类别 %d 搜索应 200，实得 %d %s", tc.category, list.Code, list.Body)
		}
		var items []gearItemInfo
		if err := json.Unmarshal(list.Body.Bytes(), &items); err != nil || len(items) == 0 {
			t.Fatalf("类别 %d 搜索结果为空: %s", tc.category, list.Body)
		}
		for _, it := range items {
			if it.Category != int64(tc.category) {
				t.Fatalf("类别 %d 混进 %d（%s）", tc.category, it.Category, it.ItemID)
			}
		}

		get := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+itemID, "", "")
		if get.Code != http.StatusOK {
			t.Fatalf("类别 %d 读 %s 的属性应 200，实得 %d：%s", tc.category, itemID, get.Code, get.Body.String())
		}
		body := gearAttrs(t, get)
		found := false
		for _, a := range body.Attrs {
			if a.Key == tc.loadKey && a.Scope == gearScopeClient {
				found = true
			}
		}
		if !found {
			t.Fatalf("类别 %d 的 %s 没有作为已确认、影响界面的项列出：%+v", tc.category, tc.loadKey, body.Attrs)
		}
		w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
			`{"item_id":"`+itemID+`","values":{"`+tc.loadKey+`":`+ftoa(gearProbeLoadKg)+`}}`)
		if w.Code != http.StatusOK {
			t.Fatalf("类别 %d 保存失败 %d %s", tc.category, w.Code, w.Body)
		}
		if _, err := db.SQL.Exec(`DELETE FROM item_attr_override WHERE item_id=?`, itemID); err != nil {
			t.Fatalf("清场: %v", err)
		}
	}
}

func TestGearAttrsReadSaveRoundTrip(t *testing.T) {
	srv, db, rod := gearTestServer(t)
	token := gearLogin(t, srv)

	get := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", "")
	if get.Code != http.StatusOK {
		t.Fatalf("匿名读属性应 200（只读接口），实得 %d %s", get.Code, get.Body)
	}
	body := gearAttrs(t, get)
	var loadRow int = -1
	for i, a := range body.Attrs {
		if a.Key == "kngaaefkpka" {
			loadRow = i
		}
		if a.Overridden {
			t.Fatalf("还没保存就显示已覆盖：%s", a.Key)
		}
	}
	if loadRow < 0 {
		t.Fatalf("样本 %s 没列出载荷字段，接口取不到可改项", rod)
	}

	// 保存"界面上的公斤数"，接口负责转成位型存储。
	save := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`},"note":"测试"}`)
	if save.Code != http.StatusOK {
		t.Fatalf("保存应 200，实得 %d %s", save.Code, save.Body)
	}

	var stored struct {
		Patch string `json:"p"`
	}
	if err := db.SQL.QueryRow(`SELECT attrs_patch p FROM item_attr_override WHERE item_id=?`, rod).Scan(&stored.Patch); err != nil {
		t.Fatalf("覆盖没落库: %v", err)
	}
	if !strings.Contains(stored.Patch, ftoa(gearProbeLoadBits)) {
		t.Fatalf("库里存的不是位型 %d，实得 %s（换算入口失效会把 14.01 当位型存）",
			gearProbeLoadBits, stored.Patch)
	}

	after := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", "")
	got := gearAttrs(t, after)
	for _, a := range got.Attrs {
		if a.Key != "kngaaefkpka" {
			continue
		}
		if !a.Overridden {
			t.Fatalf("保存后仍显示未覆盖")
		}
		if math.Abs(a.CurrentValue-gearProbeLoadKg) > gearProbeTol {
			t.Fatalf("界面回显 %v，期望约 %v（换算往返不一致）", a.CurrentValue, gearProbeLoadKg)
		}
		if a.StaticValue == a.CurrentValue {
			t.Fatalf("静态原值与现值相同，说明静态读取也被覆盖污染了")
		}
	}

	// 保存必须同时投递刷新指令，否则背包里已有的那件不会变。
	var queued int
	if err := db.SQL.QueryRow(`
		SELECT COUNT(*) FROM admin_queue WHERE payload LIKE '%apply_gear_override%' AND payload LIKE ?`,
		"%"+rod+"%").Scan(&queued); err != nil {
		t.Fatalf("查队列: %v", err)
	}
	if queued == 0 {
		t.Fatal("保存后没有投递装备实例刷新指令，玩家手上那件不会更新")
	}
}

func TestGearAttrsSaveRejectsBadInput(t *testing.T) {
	srv, db, rod := gearTestServer(t)
	token := gearLogin(t, srv)
	var codes []string

	for _, tc := range []struct {
		name string
		body string
	}{
		{"未登录", `{"item_id":"` + rod + `","values":{"kngaaefkpka":1}}`},
		{"越界负数", `{"item_id":"` + rod + `","values":{"kngaaefkpka":-5}}`},
		{"超出上限", `{"item_id":"` + rod + `","values":{"kngaaefkpka":99999}}`},
		{"不支持的键", `{"item_id":"` + rod + `","values":{"__no_such_key__":1}}`},
		{"该型号没有的键", `{"item_id":"` + rod + `","values":{"dlfjnokncfl.djcepbpigpe":1}}`},
		{"非整数档位", `{"item_id":"` + rod + `","values":{"bmmpdijcjdf":2.5}}`},
		{"空值", `{"item_id":"` + rod + `","values":{}}`},
		{"缺型号", `{"values":{"kngaaefkpka":1}}`},
		{"不存在的型号", `{"item_id":"__nope__","values":{"kngaaefkpka":1}}`},
	} {
		tok := token
		if tc.name == "未登录" {
			// 这条测的是鉴权：不能先用合法 token 打一次，那次会真的写进覆盖表。
			tok = ""
		}
		w := gearCall(srv, http.MethodPost, "/api/gear/attrs", tok, tc.body)
		codes = append(codes, tc.name+"="+http.StatusText(w.Code))
		if w.Code == http.StatusOK {
			t.Fatalf("%s：不该被接受，实得 %d %s", tc.name, w.Code, w.Body)
		}
	}
	var rows int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item_attr_override`).Scan(&rows); err != nil {
		t.Fatalf("查覆盖表: %v", err)
	}
	if rows != 0 {
		var detail string
		db.SQL.QueryRow(`SELECT item_id||" / "||attrs_patch FROM item_attr_override LIMIT 1`).Scan(&detail)
		t.Fatalf("全部被拒却留下 %d 行覆盖：%s；各用例结果：%s", rows, detail, strings.Join(codes, ", "))
	}
}

func TestGearAttrsResetClearsAndRequeues(t *testing.T) {
	srv, db, rod := gearTestServer(t)
	token := gearLogin(t, srv)

	save := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`}}`)
	if save.Code != http.StatusOK {
		t.Fatalf("先决条件：保存失败 %d %s", save.Code, save.Body)
	}
	reset := gearCall(srv, http.MethodPost, "/api/gear/attrs/reset", token, `{"item_id":"`+rod+`"}`)
	if reset.Code != http.StatusOK {
		t.Fatalf("恢复应 200，实得 %d %s", reset.Code, reset.Body)
	}
	var rows int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item_attr_override WHERE item_id=?`, rod).Scan(&rows); err != nil {
		t.Fatalf("查覆盖表: %v", err)
	}
	if rows != 0 {
		t.Fatalf("恢复后仍留有 %d 行覆盖", rows)
	}

	// 恢复后界面值必须回到静态原值。
	after := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	for _, a := range after.Attrs {
		if a.Key == "kngaaefkpka" && a.Overridden {
			t.Fatalf("恢复后仍显示已覆盖：静态 %v 现值 %v", a.StaticValue, a.CurrentValue)
		}
	}
	var queued int
	if err := db.SQL.QueryRow(`
		SELECT COUNT(*) FROM admin_queue WHERE payload LIKE '%apply_gear_override%'`).Scan(&queued); err != nil {
		t.Fatalf("查队列: %v", err)
	}
	if queued < 2 {
		t.Fatalf("保存和恢复都应各投一条刷新指令，队列里只有 %d 条", queued)
	}
}

func TestGearReelRootSpecSaveRoundTrip(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	var reel string
	err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=6 AND json_extract(attrs_json,'$.mlfjkaoicdn.omghfmdfjpc') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&reel)
	if err != nil {
		t.Fatalf("取渔轮样本: %v", err)
	}

	body := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+reel, "", ""))
	var hasRoot, hasDrag bool
	for _, a := range body.Attrs {
		if a.Key == gearRootSpecKey {
			hasRoot = true
		}
		if a.Key == "mlfjkaoicdn.omghfmdfjpc" {
			hasDrag = true
		}
	}
	if !hasRoot || !hasDrag {
		t.Fatalf("渔轮 %s 没列出轮根或刹车字段：%+v", reel, body.Attrs)
	}

	save := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+reel+`","values":{"`+gearRootSpecKey+`":`+ftoa(99.5)+`}}`)
	if save.Code != http.StatusOK {
		t.Fatalf("保存轮根应 200，实得 %d %s", save.Code, save.Body)
	}
	var got float64
	if err := db.SQL.QueryRow(`SELECT root_spec FROM reel_spec_override WHERE item_id=?`, reel).Scan(&got); err != nil {
		t.Fatalf("轮根覆盖没落库: %v", err)
	}
	if math.Abs(got-99.5) > 1e-6 {
		t.Fatalf("轮根 = %v，期望 99.5", got)
	}

	// 轮根是真实公斤数，不该被当成位型换算。
	after := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+reel, "", ""))
	for _, a := range after.Attrs {
		if a.Key == gearRootSpecKey {
			if math.Abs(a.CurrentValue-99.5) > 1e-6 {
				t.Fatalf("界面回显轮根 %v，期望 99.5（说明混进了位型换算）", a.CurrentValue)
			}
			if !a.Overridden {
				t.Fatalf("保存后轮根应显示已覆盖")
			}
		}
	}
}

func TestGearOverridesListing(t *testing.T) {
	srv, _, rod := gearTestServer(t)
	token := gearLogin(t, srv)

	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`},"note":"载荷测试"}`); w.Code != http.StatusOK {
		t.Fatalf("保存失败 %d %s", w.Code, w.Body)
	}
	w := gearCall(srv, http.MethodGet, "/api/gear/overrides", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("列覆盖应 200，实得 %d %s", w.Code, w.Body)
	}
	var out struct {
		ItemAttrs []store.ItemAttrOverride `json:"item_attrs"`
		ReelSpecs []store.ReelSpecOverride `json:"reel_specs"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析覆盖列表: %v", err)
	}
	if len(out.ItemAttrs) != 1 || out.ItemAttrs[0].ItemID != rod {
		t.Fatalf("覆盖列表不对：%+v", out.ItemAttrs)
	}
	if out.ItemAttrs[0].Note != "载荷测试" {
		t.Fatalf("覆盖没记下备注：%+v", out.ItemAttrs[0])
	}
}

// TestGearAttrCodecKnownValues 换算必须与项目记录的实测位型一致：位型 1096821190
// 就是 14.01kg。这条不复用接口自身的往返，防止编码与解码一起错。
func TestGearAttrCodecKnownValues(t *testing.T) {
	spec := gearAttrSpec{Key: "kngaaefkpka", Label: "载荷", F32: true, Min: 0, Max: 2000}
	stored, err := encodeGearAttr(spec, gearProbeLoadKg)
	if err != nil {
		t.Fatalf("换算失败: %v", err)
	}
	if uint64(stored) != gearProbeLoadBits {
		t.Fatalf("%v 编码成 %d，期望 %d", gearProbeLoadKg, uint64(stored), gearProbeLoadBits)
	}
	if got := decodeGearAttr(spec, gearProbeLoadBits); math.Abs(got-gearProbeLoadKg) > gearProbeTol {
		t.Fatalf("位型 %d 解码成 %v，期望 %v", gearProbeLoadBits, got, gearProbeLoadKg)
	}
	// 玩家打 14.01 时按 float32 存，回显不该出现第二个小数位漂移。
	if back := decodeGearAttr(spec, mustEncode(t, spec, gearProbeRoundTrip)); math.Abs(back-gearProbeRoundTrip) > gearProbeTol {
		t.Fatalf("14.01 往返后 = %v", back)
	}
	// 调性/硬度这类是普通整数，绝不能走位型换算。
	plain := gearAttrSpec{Key: "bmmpdijcjdf", Label: "调性", Min: 1, Max: 4}
	if v, err := encodeGearAttr(plain, 3); err != nil || v != 3 {
		t.Fatalf("调性编码 = %v err=%v，期望原样 3", v, err)
	}
}

func mustEncode(t *testing.T, spec gearAttrSpec, v float64) float64 {
	t.Helper()
	stored, err := encodeGearAttr(spec, v)
	if err != nil {
		t.Fatalf("换算 %v: %v", v, err)
	}
	return stored
}

// TestGearAttrDecodeRejectsNaNSizedBits 静态目录里确实存在解出 NaN/Inf 的 F32 位型
// （钢丝前导 br_leader_40077 就命中过）。不过滤的话整个属性面板会因为 JSON 无法编码
// NaN 而失败：一行怪数据让整页打不开。位型取 IEEE-754 的 quiet NaN 与 +Inf 常量。
func TestGearAttrDecodeRejectsNaNSizedBits(t *testing.T) {
	spec := gearAttrSpec{Key: "kngaaefkpka", Label: "拉力", F32: true, Min: 0, Max: 2000}
	for _, tc := range []struct {
		name string
		bits float64
	}{
		{"quiet NaN 0x7FC00000", 2143289344},
		{"signaling NaN 0x7FA00000", 2141184000},
		{"+Inf 0x7F800000", 2139095040},
		{"-Inf 0xFF800000", 4286578688},
	} {
		if got := decodeGearAttr(spec, tc.bits); got != 0 {
			t.Fatalf("%s 没有被归零，得到 %v（会让响应编码失败）", tc.name, got)
		}
	}
	// 正常位型不能顺手被吃掉。
	if got := decodeGearAttr(spec, gearProbeLoadBits); math.Abs(got-gearProbeLoadKg) > gearProbeTol {
		t.Fatalf("正常位型解码 = %v，期望 %v", got, gearProbeLoadKg)
	}
}

// TestGearSkillsEmptyForNonSkillCategories 鱼钩、钓线本身不带技能，这是正常状态。曾经
// 返回 400，前端把属性与技能两个请求绑在一起等，结果点「调整」整块面板直接打不开——
// 看起来就像按钮没反应。
func TestGearSkillsEmptyForNonSkillCategories(t *testing.T) {
	srv, db, _ := gearTestServer(t)

	for _, cat := range []int{12, 11, 13, 15, 57} {
		var itemID string
		q := fmt.Sprintf("SELECT item_id FROM item_def WHERE category=%d ORDER BY numeric_id LIMIT 1", cat)
		if err := db.SQL.QueryRow(q).Scan(&itemID); err != nil {
			t.Fatalf("类别 %d 取样: %v", cat, err)
		}
		w := gearCall(srv, http.MethodGet, "/api/gear/skills?item_id="+itemID, "", "")
		if w.Code != http.StatusOK {
			t.Fatalf("类别 %d 无技能应返回 200 空列表，实得 %d：%s", cat, w.Code, w.Body.String())
		}
		var out struct {
			Skills []gearSkillRow `json:"skills"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("类别 %d 响应无法解析: %v (%s)", cat, err, w.Body)
		}
		if out.Skills == nil {
			t.Fatalf("类别 %d 的 skills 是 null，前端判长度会崩", cat)
		}
		if len(out.Skills) != 0 {
			t.Fatalf("类别 %d 不该有自带技能，得到 %d 条", cat, len(out.Skills))
		}
		// 属性面板仍要能正常打开。
		a := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+itemID, "", "")
		if a.Code != http.StatusOK || a.Body.Len() == 0 {
			t.Fatalf("类别 %d 的属性面板应能打开，实得 %d 长度 %d", cat, a.Code, a.Body.Len())
		}
	}
}

// TestGearAttrsHidesUnregisteredKeys 面板只列登记过含义的项。曾经附带的"未确认含义"那一
// 批（dlmaaeecbci、obifdihmcfn 等）谁都说不清是什么，摆出来只会让人乱改，现在既不显示
// 也拒绝提交。
func TestGearAttrsHidesUnregisteredKeys(t *testing.T) {
	srv, db, rod := gearTestServer(t)
	token := gearLogin(t, srv)

	body := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	if len(body.Attrs) == 0 {
		t.Fatal("一个可改项都没有列出")
	}
	static := map[string]any{}
	var raw string
	if err := db.SQL.QueryRow(`SELECT attrs_json FROM item_def WHERE item_id=?`, rod).Scan(&raw); err != nil {
		t.Fatalf("读定义: %v", err)
	}
	if err := json.Unmarshal([]byte(raw), &static); err != nil {
		t.Fatalf("解析定义: %v", err)
	}
	listed := map[string]bool{}
	for _, a := range body.Attrs {
		listed[a.Key] = true
		if strings.Contains(a.Label, "未确认") {
			t.Fatalf("面板仍在展示未确认项：%s", a.Label)
		}
	}
	missing := 0
	for k := range static {
		if _, isNum := static[k].(float64); isNum && !listed[k] {
			missing++
		}
	}
	if missing == 0 {
		t.Fatal("该样本的所有数值键都被列出了，说明过滤没生效（应当只列登记过的）")
	}

	w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"obifdihmcfn":99}}`)
	if w.Code == http.StatusOK {
		t.Fatal("提交未登记含义的键竟然成功了")
	}
}

func ftoa(v float64) string {
	packed, _ := json.Marshal(v)
	return string(packed)
}

// TestGearRodXPBonusRoundTrip 鱼竿经验加成藏在 dmcgapifbdm 数组里（fopbhlmkcpe=9），
// 曾经整页只读顶层标量，玩家在详情页看到的这一行在后台根本不存在。
func TestGearRodXPBonusRoundTrip(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	var rod string
	err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3 AND EXISTS (
			SELECT 1 FROM json_each(json_extract(attrs_json,'$.dmcgapifbdm')) je
			WHERE json_extract(je.value,'$.fopbhlmkcpe')=9)
		ORDER BY numeric_id LIMIT 1`).Scan(&rod)
	if err != nil {
		t.Fatalf("取带经验加成的竿样本: %v", err)
	}
	var before int
	if err := db.SQL.QueryRow(`SELECT json_array_length(json_extract(attrs_json,'$.dmcgapifbdm')) FROM item_def WHERE item_id=?`, rod).Scan(&before); err != nil {
		t.Fatalf("读数组长度: %v", err)
	}

	body := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	var xpRow *struct {
		StaticValue  float64 `json:"static_value"`
		CurrentValue float64 `json:"current_value"`
		Overridden   bool    `json:"overridden"`
	}
	found := false
	for _, a := range body.Attrs {
		if a.Key == gearRodXPBonusKey {
			found = true
			if a.StaticValue <= 0 {
				t.Fatalf("样本 %s 的静态经验加成读出 %v，期望大于 0", rod, a.StaticValue)
			}
			xpRow = &struct {
				StaticValue  float64 `json:"static_value"`
				CurrentValue float64 `json:"current_value"`
				Overridden   bool    `json:"overridden"`
			}{a.StaticValue, a.CurrentValue, a.Overridden}
		}
	}
	if !found || xpRow == nil {
		t.Fatalf("样本 %s 没列出经验加成项：%+v", rod, body.Attrs)
	}
	if xpRow.Overridden {
		t.Fatalf("还没保存就显示已覆盖：%v", xpRow.CurrentValue)
	}

	save := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"`+gearRodXPBonusKey+`":60}}`)
	if save.Code != http.StatusOK {
		t.Fatalf("保存经验加成应 200，实得 %d %s", save.Code, save.Body)
	}

	// 60% 必须写成 F32 位型 0.6，而不是把 60 直接塞进去。
	var patch string
	if err := db.SQL.QueryRow(`SELECT attrs_patch FROM item_attr_override WHERE item_id=?`, rod).Scan(&patch); err != nil {
		t.Fatalf("覆盖没落库: %v", err)
	}
	if !strings.Contains(patch, "1058642330") {
		t.Fatalf("库里存的不是 0.6 的位型 1058642330：%s", patch)
	}
	// 数组是整体替换的，技能/熟练度条目不能被顺手抹掉。
	var after int
	if err := db.SQL.QueryRow(`SELECT json_array_length(json_extract(attrs_json,'$.dmcgapifbdm')) FROM item_def WHERE item_id=?`, rod).Scan(&after); err != nil {
		t.Fatalf("读合并后数组长度: %v", err)
	}
	if after != before {
		t.Fatalf("保存经验加成后数组条目从 %d 变成 %d，其它赠送项被抹掉了", before, after)
	}

	got := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	seen := false
	for _, a := range got.Attrs {
		if a.Key != gearRodXPBonusKey {
			continue
		}
		seen = true
		if !a.Overridden || math.Abs(a.CurrentValue-60) > 1e-3 {
			t.Fatalf("回显 %v（overridden=%v），期望 60 且已覆盖", a.CurrentValue, a.Overridden)
		}
	}
	if !seen {
		t.Fatal("保存后经验加成项消失了")
	}

	// 填 0 等于取消这一项加成：条目从数组里去掉，但其它条目还在。
	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"`+gearRodXPBonusKey+`":0}}`); w.Code != http.StatusOK {
		t.Fatalf("保存 0 应 200，实得 %d %s", w.Code, w.Body)
	}
	zero := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	for _, a := range zero.Attrs {
		if a.Key == gearRodXPBonusKey && (a.CurrentValue != 0 || !a.Overridden) {
			t.Fatalf("填 0 后回显 %v（overridden=%v），期望 0 且已覆盖", a.CurrentValue, a.Overridden)
		}
	}
	if err := db.SQL.QueryRow(`SELECT json_array_length(json_extract(attrs_json,'$.dmcgapifbdm')) FROM item_def WHERE item_id=?`, rod).Scan(&after); err != nil {
		t.Fatalf("读取消后数组长度: %v", err)
	}
	if after != before-1 {
		t.Fatalf("填 0 后数组条目 %d，期望 %d（只去掉经验加成那条）", after, before-1)
	}
}

// TestGearRodXPBonusCanAdd 出厂不带经验加成的竿也能新增：只在已有条目上开放的话，
// 重竿玩家在面板里根本找不到这一项。新增条目的档位按硬度选（228 根真实数据里档位与
// 硬度严格对应），不凭空编号。
func TestGearRodXPBonusCanAdd(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	var rod string
	var hardness int
	err := db.SQL.QueryRow(`
		SELECT item_id, json_extract(attrs_json,'$.ndpfblpkagj') FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.dmcgapifbdm') IS NOT NULL
		  AND NOT EXISTS (
			SELECT 1 FROM json_each(json_extract(attrs_json,'$.dmcgapifbdm')) je
			WHERE json_extract(je.value,'$.fopbhlmkcpe')=9)
		ORDER BY numeric_id LIMIT 1`).Scan(&rod, &hardness)
	if err != nil {
		t.Fatalf("取不带经验加成的竿样本: %v", err)
	}
	body := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	found := false
	for _, a := range body.Attrs {
		if a.Key == gearRodXPBonusKey {
			found = true
			if a.StaticValue != 0 || a.CurrentValue != 0 {
				t.Fatalf("样本 %s 出厂不带加成，却读出 %v/%v", rod, a.StaticValue, a.CurrentValue)
			}
		}
	}
	if !found {
		t.Fatalf("样本 %s 没列出经验加成项，玩家无处可加", rod)
	}
	var before int
	if err := db.SQL.QueryRow(`SELECT json_array_length(json_extract(attrs_json,'$.dmcgapifbdm')) FROM item_def WHERE item_id=?`, rod).Scan(&before); err != nil {
		t.Fatalf("读数组长度: %v", err)
	}

	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"`+gearRodXPBonusKey+`":50}}`); w.Code != http.StatusOK {
		t.Fatalf("新增经验加成应 200，实得 %d %s", w.Code, w.Body)
	}
	var after int
	if err := db.SQL.QueryRow(`SELECT json_array_length(json_extract(attrs_json,'$.dmcgapifbdm')) FROM item_def WHERE item_id=?`, rod).Scan(&after); err != nil {
		t.Fatalf("读新增后数组长度: %v", err)
	}
	if after != before+1 {
		t.Fatalf("新增后数组条目 %d，期望 %d", after, before+1)
	}
	wantSeq := 3
	if hardness == 1 {
		wantSeq = 1
	} else if hardness == 2 {
		wantSeq = 2
	}
	var patch string
	if err := db.SQL.QueryRow(`SELECT attrs_patch FROM item_attr_override WHERE item_id=?`, rod).Scan(&patch); err != nil {
		t.Fatalf("覆盖没落库: %v", err)
	}
	if !strings.Contains(patch, `"liampcgfchp":`+fmt.Sprint(wantSeq)) {
		t.Fatalf("硬度 %d 应选档位 %d，实得补丁 %s", hardness, wantSeq, patch)
	}
	// 50% 是 0.5，位型是 1056964608；写成 50 就成了 7e-44 之类的垃圾值。
	if !strings.Contains(patch, "1056964608") {
		t.Fatalf("50%% 应存 0.5 的位型 1056964608：%s", patch)
	}
	got := gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	for _, a := range got.Attrs {
		if a.Key == gearRodXPBonusKey && (!a.Overridden || math.Abs(a.CurrentValue-50) > 1e-3) {
			t.Fatalf("新增后回显 %v（overridden=%v），期望 50 且已覆盖", a.CurrentValue, a.Overridden)
		}
	}
}

// TestGearReelPartsListedAndEditable 渔轮的参数在配件上（摩擦片的最大刹车、齿轮组的
// 传动比、线杯的容量）。面板必须把这台轮装的六件配件列出来，并且点进去能改。
func TestGearReelPartsListedAndEditable(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	var reel string
	if err := db.SQL.QueryRow(
		`SELECT item_id FROM item_def WHERE category=6 ORDER BY numeric_id LIMIT 1`).Scan(&reel); err != nil {
		t.Fatalf("取渔轮样本: %v", err)
	}

	w := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+reel, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读渔轮面板失败：%d %s", w.Code, w.Body.String())
	}
	var body struct {
		Parts []struct {
			Slot     string `json:"slot"`
			Label    string `json:"label"`
			Category int64  `json:"category"`
			ItemID   string `json:"item_id"`
			Name     string `json:"name"`
		} `json:"parts"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析配件列表: %v", err)
	}
	if len(body.Parts) != len(reelPartSlots) {
		t.Fatalf("渔轮 %s 列出 %d 件配件，期望 %d：%+v", reel, len(body.Parts), len(reelPartSlots), body.Parts)
	}
	wantCats := map[string]int64{}
	for _, slot := range reelPartSlots {
		wantCats[slot.key] = slot.category
	}
	var spool string
	for _, p := range body.Parts {
		if p.ItemID == "" {
			t.Fatalf("配件 %s 没有型号", p.Label)
		}
		if want, ok := wantCats[p.Slot]; !ok || want != p.Category {
			t.Fatalf("配件 %s 的类别是 %d，期望 %d", p.Label, p.Category, want)
		}
		if p.Category == 8 {
			spool = p.ItemID
		}
	}
	if spool == "" {
		t.Fatal("配件列表里没有线杯")
	}

	// 线杯面板要列出容量系数，并且能保存。
	sw := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+spool, "", "")
	if sw.Code != http.StatusOK {
		t.Fatalf("读线杯面板失败：%d %s", sw.Code, sw.Body.String())
	}
	sb := gearAttrs(t, sw)
	hasCap := false
	for _, a := range sb.Attrs {
		if a.Key == "djcepbpigpe" {
			hasCap = true
		}
	}
	if !hasCap {
		t.Fatalf("线杯 %s 没有列出容量系数：%+v", spool, sb.Attrs)
	}

	save := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+spool+`","values":{"djcepbpigpe":2000}}`)
	if save.Code != http.StatusOK {
		t.Fatalf("保存线杯参数失败：%d %s", save.Code, save.Body.String())
	}
	var stored int64
	if err := db.SQL.QueryRow(
		`SELECT CAST(json_extract(attrs_patch,'$.djcepbpigpe') AS INTEGER)
		 FROM item_attr_override WHERE item_id=?`, spool).Scan(&stored); err != nil {
		t.Fatalf("读取覆盖: %v", err)
	}
	if want := int64(math.Float32bits(2000)); stored == want {
		return
	}
	t.Fatalf("线杯容量系数存成 %d", stored)
}

// TestGearReelDragGoesToWasher 从渔轮面板改「最大刹车」时，值必须落到它装的摩擦片
// 型号上。服务端锁轮承力读的是配件定义，写轮自己的内联副本会变成「详情页显示改了、
// 实际一点没动」——这正是玩家反馈过的现象。
func TestGearReelDragGoesToWasher(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	var reel, washer string
	err := db.SQL.QueryRow(`SELECT item_id,
			json_extract(attrs_json,'$.mlfjkaoicdn.nhjofmmmngl')
		FROM item_def WHERE category=6
		  AND json_extract(attrs_json,'$.mlfjkaoicdn.omghfmdfjpc') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&reel, &washer)
	if err != nil {
		t.Fatalf("取渔轮样本: %v", err)
	}
	if washer == "" {
		t.Fatalf("样本 %s 没有内联摩擦片", reel)
	}

	w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+reel+`","values":{"mlfjkaoicdn.omghfmdfjpc":123}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("保存失败：%d %s", w.Code, w.Body.String())
	}

	want := int64(math.Float32bits(123))
	var got int64
	err = db.SQL.QueryRow(
		`SELECT CAST(json_extract(attrs_patch,'$.omghfmdfjpc') AS INTEGER)
		 FROM item_attr_override WHERE item_id=?`, washer).Scan(&got)
	if err != nil {
		t.Fatalf("摩擦片 %s 没拿到覆盖: %v", washer, err)
	}
	if got != want {
		t.Fatalf("摩擦片最大刹车存成 %d，期望 %d", got, want)
	}

	// 轮自己不该再写一份嵌套刹车：两份并存会让配置包里的值取决于写入顺序。
	var over int
	if err := db.SQL.QueryRow(
		`SELECT COUNT(*) FROM item_attr_override
		 WHERE item_id=? AND json_extract(attrs_patch,'$.mlfjkaoicdn.omghfmdfjpc') IS NOT NULL`,
		reel).Scan(&over); err != nil {
		t.Fatalf("查轮覆盖: %v", err)
	}
	if over != 0 {
		t.Fatalf("渔轮 %s 仍然写了内联刹车覆盖", reel)
	}
}

// TestGearRodBigReelSwitch 枪柄竿出厂只允许 LP 水滴号（8），电动鼓轮是 18 号，
// 所以装不上。后台这个开关要把竿的允许列表补成船竿那套，0 则恢复出厂列表。
// 列表是数组，存的是整体替换，所以两个方向都得验。
func TestGearRodBigReelSwitch(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	// 取一根出厂列表非空的枪柄竿，才能验「恢复出厂」这一侧。
	var rod, factory string
	err := db.SQL.QueryRow(`SELECT item_id, attrs_json FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.fopbhlmkcpe')=2
		  AND json_array_length(json_extract(attrs_json,'$.omilihjoenk'))>0
		ORDER BY numeric_id LIMIT 1`).Scan(&rod, &factory)
	if err != nil {
		t.Fatalf("取枪柄竿样本: %v", err)
	}

	w := gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读面板失败：%d %s", w.Code, w.Body.String())
	}
	body := gearAttrs(t, w)
	found := false
	for _, a := range body.Attrs {
		if a.Key != gearRodBigReelKey {
			continue
		}
		found = true
		if a.CurrentValue != 0 {
			t.Fatalf("出厂状态就显示允许大号轮（%v）", a.CurrentValue)
		}
	}
	if !found {
		t.Fatalf("竿 %s 的面板没有「可装大号轮」这一项", rod)
	}

	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"`+gearRodBigReelKey+`":1}}`); w.Code != http.StatusOK {
		t.Fatalf("打开开关失败：%d %s", w.Code, w.Body.String())
	}

	var stored string
	if err := db.SQL.QueryRow(
		`SELECT CAST(attrs_patch AS TEXT) FROM item_attr_override WHERE item_id=?`, rod).Scan(&stored); err != nil {
		t.Fatalf("读覆盖: %v", err)
	}
	var got []int64
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored), &obj); err != nil {
		t.Fatalf("解覆盖: %v", err)
	}
	if err := json.Unmarshal(obj["omilihjoenk"], &got); err != nil {
		t.Fatalf("覆盖里没有 omilihjoenk 数组: %s", stored)
	}
	has18 := false
	for _, v := range got {
		if v == 18 {
			has18 = true
		}
	}
	if !has18 {
		t.Fatalf("允许列表里没有 18 号电动鼓轮：%v", got)
	}

	// 读回来要显示 1。
	body = gearAttrs(t, gearCall(srv, http.MethodGet, "/api/gear/attrs?item_id="+rod, "", ""))
	for _, a := range body.Attrs {
		if a.Key == gearRodBigReelKey && a.CurrentValue != 1 {
			t.Fatalf("保存后读回来仍是 %v", a.CurrentValue)
		}
	}

	// 关掉：覆盖里的列表要落回出厂那串。
	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"`+gearRodBigReelKey+`":0}}`); w.Code != http.StatusOK {
		t.Fatalf("关闭开关失败：%d %s", w.Code, w.Body.String())
	}
	// 写回出厂值等价于清除覆盖，行可能直接没了；两种都算恢复成功。
	var restored []int64
	err = db.SQL.QueryRow(
		`SELECT CAST(attrs_patch AS TEXT) FROM item_attr_override WHERE item_id=?`, rod).Scan(&stored)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		merged, err := db.ItemAttrs(context.Background(), rod)
		if err != nil {
			t.Fatalf("读合并属性: %v", err)
		}
		restored = rodReelSizes(merged)
	case err != nil:
		t.Fatalf("读覆盖: %v", err)
	default:
		obj = nil
		if err := json.Unmarshal([]byte(stored), &obj); err != nil {
			t.Fatalf("解覆盖: %v", err)
		}
		if raw, has := obj["omilihjoenk"]; has {
			if err := json.Unmarshal(raw, &restored); err != nil {
				t.Fatalf("恢复后数组解不开: %s", stored)
			}
		} else {
			merged, err := db.ItemAttrs(context.Background(), rod)
			if err != nil {
				t.Fatalf("读合并属性: %v", err)
			}
			restored = rodReelSizes(merged)
		}
	}
	var factoryList []int64
	if err := json.Unmarshal([]byte(jsonField(t, factory, "omilihjoenk")), &factoryList); err != nil {
		t.Fatalf("解出厂列表: %v", err)
	}
	if len(restored) != len(factoryList) {
		t.Fatalf("恢复后的列表 %v 与出厂 %v 长度不同", restored, factoryList)
	}
	for i := range restored {
		if restored[i] != factoryList[i] {
			t.Fatalf("恢复后的列表 %v 与出厂 %v 不一致", restored, factoryList)
		}
	}
}

// jsonField 取 attrs_json 里某个顶层键的原始 JSON。
func jsonField(t *testing.T, attrs, key string) string {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal([]byte(attrs), &obj); err != nil {
		t.Fatalf("解 attrs_json: %v", err)
	}
	return string(obj[key])
}
