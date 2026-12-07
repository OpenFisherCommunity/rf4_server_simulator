package admin

import (
	"encoding/json"
	"math"
	"net/http"
	"strings"
	"testing"

	"rf4server/internal/store"
)

// 赠送技能的编辑必须整表替换数组而不破坏同数组里的其它条目，并且只允许选游戏里确实
// 有装备赠送过的技能（凭空造一个节点，客户端认不认无从验证）。

// grantedView 是 /api/gear/granted 的响应，测试从这里取数而不是自己抄常量。
type grantedView struct {
	Granted     []grantedSkillRow         `json:"granted"`
	Pool        []grantedSkillPoolEntry   `json:"pool"`
	Masteries   []grantedMasteryRow       `json:"masteries"`
	MasteryPool []grantedMasteryPoolEntry `json:"mastery_pool"`
	Has         bool                      `json:"has_other"`
}

func grantedOf(t *testing.T, srv *Server, itemID string) grantedView {
	t.Helper()
	w := gearCall(srv, http.MethodGet, "/api/gear/granted?item_id="+itemID, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读赠送技能应 200，实得 %d：%s", w.Code, w.Body)
	}
	var out grantedView
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析赠送技能: %v (%s)", err, w.Body)
	}
	return out
}

// TestGearGrantedShowsRealRod 拿真实存在的 Master 800：它出厂赠送"固定浮标钓组 3 级 +
// 滑动钓组 3 级"，正是玩家说的那两项。
func TestGearGrantedShowsRealRod(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)
	_ = token

	var itemID string
	err := db.SQL.QueryRow(`
		SELECT d.item_id FROM item_def d
		JOIN item_catalog c ON c.item_id = d.item_id
		WHERE c.name_zh = 'Master 800' LIMIT 1`).Scan(&itemID)
	if err != nil {
		t.Skipf("静态目录里找不到 Master 800: %v", err)
	}

	got := grantedOf(t, srv, itemID)
	if len(got.Granted) != 2 {
		t.Fatalf("Master 800 应有 2 项赠送技能，实得 %d：%+v", len(got.Granted), got.Granted)
	}
	names := map[int64]string{}
	levels := map[int64]int64{}
	for _, e := range got.Granted {
		names[e.NodeID] = e.Name
		levels[e.NodeID] = e.Level
	}
	if names[502] != "使用固定浮标钓组技术" || names[506] != "使用滑动钓组" {
		t.Fatalf("技能名不对：%+v", names)
	}
	if levels[502] != 3 || levels[506] != 3 {
		t.Fatalf("出厂等级应为 3/3，实得 %d/%d", levels[502], levels[506])
	}
	// 技能池不能空，否则界面没法选。
	if len(got.Pool) < 30 {
		t.Fatalf("可选技能池只有 %d 个，太少", len(got.Pool))
	}
	for _, p := range got.Pool {
		if strings.TrimSpace(p.NameZh) == "" {
			t.Fatalf("池里节点 %d 没有中文名，界面会出现空选项", p.NodeID)
		}
	}
}

// TestGearGrantedKeepsOtherModifiers dmcgapifbdm 数组里还混着"送大类熟练度"的条目。
// 整表替换时必须把它们带回去，否则改技能会顺手抹掉这根竿的大类加成。
func TestGearGrantedKeepsOtherModifiers(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	gearLogin(t, srv)

	var itemID, raw string
	// 数组里还混着界面上管不了的条目（送某个属性之类，type=5/6/9）：整表替换时必须原样留着。
	// 注意 attrs_json 原文里冒号后带空格，LIKE 匹配不到，必须用 json_each 判断。
	err := db.SQL.QueryRow(`
		SELECT item_id, attrs_json FROM item_def d
		WHERE EXISTS (
			SELECT 1 FROM json_each(json_extract(d.attrs_json,'$.dmcgapifbdm')) e
			WHERE json_extract(e.value,'$.fopbhlmkcpe') NOT IN (3,4))
		  AND EXISTS (
			SELECT 1 FROM json_each(json_extract(d.attrs_json,'$.dmcgapifbdm')) e
			WHERE json_extract(e.value,'$.fopbhlmkcpe') = 4)
		ORDER BY d.numeric_id LIMIT 1`).Scan(&itemID, &raw)
	if err != nil {
		t.Skipf("找不到带界面外赠送条目、又送过技能的装备: %v", err)
	}
	attrs := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		t.Fatalf("解析定义: %v", err)
	}
	before := 0
	for _, m := range attrs["dmcgapifbdm"].([]any) {
		if kind, _ := m.(map[string]any)["fopbhlmkcpe"].(float64); kind != 3 && kind != 4 {
			before++
		}
	}
	if before == 0 {
		t.Skip("样本里没有界面管不了的条目")
	}

	got := grantedOf(t, srv, itemID)
	if !got.Has {
		t.Fatal("接口没报告存在其它赠送条目，界面会少了保留提示")
	}

	skills := make([]string, 0, 2)
	for _, e := range got.Granted[:min(1, len(got.Granted))] {
		skills = append(skills, `{"node_id":`+itoa(e.NodeID)+`,"level":1}`)
	}
	if len(skills) == 0 {
		t.Skip("样本竿没有已赠送的技能节点")
	}
	w := gearCall(srv, http.MethodPost, "/api/gear/granted", gearLogin(t, srv),
		`{"item_id":"`+itemID+`","skills":[`+strings.Join(skills, ",")+`]}`)
	if w.Code != http.StatusOK {
		t.Fatalf("保存赠送技能应 200，实得 %d：%s", w.Code, w.Body)
	}

	after := grantedAttrsOf(t, db, itemID)
	kept := 0
	for _, m := range after {
		if kind, _ := m["fopbhlmkcpe"].(float64); kind != 3 && kind != 4 {
			kept++
		}
	}
	if kept != before {
		t.Fatalf("保存技能后界面外的赠送条目从 %d 条变成 %d 条（被抹掉了）", before, kept)
	}
	if _, err := db.SQL.Exec(`DELETE FROM item_attr_override WHERE item_id=?`, itemID); err != nil {
		t.Fatalf("清场: %v", err)
	}
}

// TestGearGrantedRejectsUnknownNodeAndLevel 只能选有赠送先例的节点，等级不能超过上限。
func TestGearGrantedRejectsUnknownNodeAndLevel(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	// 样本要一根确实赠送过技能的竿，否则"恢复赠送技能不影响属性"无从验证。
	var itemID string
	err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.kngaaefkpka') IS NOT NULL
		  AND json_extract(attrs_json,'$.dmcgapifbdm[0].iiijkdapekg') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&itemID)
	if err != nil {
		t.Skipf("找不到同时有可改属性和赠送技能的竿: %v", err)
	}
	got := grantedOf(t, srv, itemID)
	if len(got.Pool) == 0 {
		t.Skip("技能池为空")
	}
	capable := got.Pool[0]

	for _, tc := range []struct {
		name string
		body string
	}{
		{"没有赠送先例的节点", `{"item_id":"` + itemID + `","skills":[{"node_id":999999,"level":1}]}`},
		{"超过上限", `{"item_id":"` + itemID + `","skills":[{"node_id":` + itoa(capable.NodeID) + `,"level":99}]}`},
		{"重复节点", `{"item_id":"` + itemID + `","skills":[{"node_id":` + itoa(capable.NodeID) +
			`,"level":1},{"node_id":` + itoa(capable.NodeID) + `,"level":2}]}`},
		{"型号不存在", `{"item_id":"__nope__","skills":[{"node_id":` + itoa(capable.NodeID) + `,"level":1}]}`},
		{"缺型号", `{"skills":[{"node_id":` + itoa(capable.NodeID) + `,"level":1}]}`},
	} {
		w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, tc.body)
		if w.Code == http.StatusOK {
			t.Fatalf("%s：不该被接受，实得 %s", tc.name, w.Body)
		}
		var rows int
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item_attr_override WHERE item_id=?`, itemID).Scan(&rows); err != nil {
			t.Fatalf("查覆盖: %v", err)
		}
		if rows != 0 {
			t.Fatalf("%s：被拒之后仍写入 %d 行覆盖", tc.name, rows)
		}
	}
}

// grantedAttrsOf 读该型号当前生效的 dmcgapifbdm 数组（走 item_def 视图，含覆盖）。
func grantedAttrsOf(t *testing.T, db *store.DB, itemID string) []map[string]any {
	t.Helper()
	var raw string
	if err := db.SQL.QueryRow(`SELECT attrs_json FROM item_def WHERE item_id=?`, itemID).Scan(&raw); err != nil {
		t.Fatalf("读生效属性: %v", err)
	}
	attrs := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		t.Fatalf("解析生效属性: %v", err)
	}
	list, _ := attrs["dmcgapifbdm"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, m := range list {
		if e, ok := m.(map[string]any); ok {
			out = append(out, e)
		}
	}
	return out
}

// TestGearGrantedResetKeepsOtherOverrides 恢复赠送技能时不能把同型号的属性覆盖一起清掉。
func TestGearGrantedResetKeepsOtherOverrides(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	// 样本要一根既有可改属性、又确实赠送过技能的竿。
	var rod string
	err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.kngaaefkpka') IS NOT NULL
		  AND json_extract(attrs_json,'$.dmcgapifbdm[0].iiijkdapekg') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&rod)
	if err != nil {
		t.Skipf("找不到既有属性又可改赠送技能的竿: %v", err)
	}
	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`}}`); w.Code != http.StatusOK {
		t.Fatalf("先改属性应 200，实得 %d %s", w.Code, w.Body)
	}
	got := grantedOf(t, srv, rod)
	if len(got.Pool) == 0 || len(got.Granted) == 0 {
		t.Skip("样本竿没有可改的赠送技能")
	}
	entry := got.Granted[0]
	if w := gearCall(srv, http.MethodPost, "/api/gear/granted", token,
		`{"item_id":"`+rod+`","skills":[{"node_id":`+itoa(entry.NodeID)+`,"level":1}]}`); w.Code != http.StatusOK {
		t.Fatalf("改赠送技能应 200，实得 %d %s", w.Code, w.Body)
	}

	if w := gearCall(srv, http.MethodPost, "/api/gear/granted/reset", token,
		`{"item_id":"`+rod+`"}`); w.Code != http.StatusOK {
		t.Fatalf("恢复赠送技能应 200，实得 %d %s", w.Code, w.Body)
	}

	row, err := db.GetItemAttrOverride(t.Context(), rod)
	if err != nil || row == nil {
		t.Fatalf("属性覆盖被连带清掉了: err=%v row=%v", err, row)
	}
	if strings.Contains(row.AttrsPatch, "dmcgapifbdm") {
		t.Fatalf("赠送技能没被清掉：%s", row.AttrsPatch)
	}
	if !strings.Contains(row.AttrsPatch, "kngaaefkpka") {
		t.Fatalf("属性覆盖丢了：%s", row.AttrsPatch)
	}
	if _, err := db.SQL.Exec(`DELETE FROM item_attr_override WHERE item_id=?`, rod); err != nil {
		t.Fatalf("清场: %v", err)
	}
}

// masterySampleRod 取一根既有赠送技能、又有送钓法熟练度的竿。
func masterySampleRod(t *testing.T, db *store.DB) string {
	t.Helper()
	var itemID string
	err := db.SQL.QueryRow(`
		SELECT d.item_id FROM item_def d
		WHERE EXISTS (SELECT 1 FROM json_each(json_extract(d.attrs_json,'$.dmcgapifbdm')) e
			WHERE json_extract(e.value,'$.fopbhlmkcpe') = 3)
		  AND EXISTS (SELECT 1 FROM json_each(json_extract(d.attrs_json,'$.dmcgapifbdm')) e
			WHERE json_extract(e.value,'$.fopbhlmkcpe') = 4)
		ORDER BY d.numeric_id LIMIT 1`).Scan(&itemID)
	if err != nil {
		t.Skipf("找不到同时送技能和送钓法熟练度的装备: %v", err)
	}
	return itemID
}

// skillsJSON 把当前赠送技能原样拼回请求体，用来验证改熟练度不会牵连技能。
func skillsJSON(rows []grantedSkillRow) string {
	out := make([]string, 0, len(rows))
	for _, r := range rows {
		out = append(out, `{"node_id":`+itoa(r.NodeID)+`,"level":`+itoa(r.Level)+`}`)
	}
	return strings.Join(out, ",")
}

// poolExcept 取池里第一个大类不等于 exclude 的条目。
func poolExcept(t *testing.T, pool []grantedMasteryPoolEntry, exclude int64) grantedMasteryPoolEntry {
	t.Helper()
	for _, p := range pool {
		if p.Cat != exclude {
			return p
		}
	}
	t.Skip("熟练度池里只有一个大类，无法换选")
	return grantedMasteryPoolEntry{}
}

// TestGearGrantedMasteryPoolIsUsable 熟练度区要真的能选：中文名、先例值、上限、序号齐备。
func TestGearGrantedMasteryPoolIsUsable(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	gearLogin(t, srv)
	itemID := masterySampleRod(t, db)

	got := grantedOf(t, srv, itemID)
	if len(got.MasteryPool) == 0 {
		t.Fatal("可选钓法池为空，界面没法选")
	}
	for _, p := range got.MasteryPool {
		if strings.TrimSpace(p.NameZh) == "" {
			t.Fatalf("大类 %d 没有中文名", p.Cat)
		}
		if p.Seq <= 0 {
			t.Fatalf("大类 %d 没有 liampcgfchp 序号，客户端认不出这种条目", p.Cat)
		}
		if len(p.Seen) == 0 {
			t.Fatalf("大类 %d 没有游戏先例值可提示", p.Cat)
		}
		if p.MaxPct <= 0 {
			t.Fatalf("大类 %d 没有上限", p.Cat)
		}
	}
	if len(got.Masteries) != 1 {
		t.Fatalf("样本装备应有 1 条送熟练度，实得 %d：%+v", len(got.Masteries), got.Masteries)
	}
	m := got.Masteries[0]
	if m.Pct <= 0 {
		t.Fatalf("读回来的百分比是 %v（f32 位模式没解码？）", m.Pct)
	}
	// 展示名必须取自池，而不是退化成"大类 N"。
	var matched *grantedMasteryPoolEntry
	for i := range got.MasteryPool {
		if got.MasteryPool[i].Cat == m.Cat {
			matched = &got.MasteryPool[i]
		}
	}
	if matched == nil {
		t.Fatalf("已有大类 %d 不在池里", m.Cat)
	}
	if m.Name != matched.NameZh {
		t.Fatalf("大类 %d 名字应是池里的「%s」，实得「%s」", m.Cat, matched.NameZh, m.Name)
	}
}

// TestGearGrantedMasteryEditKeepsSkills 改熟练度不能抹掉赠送技能；不提交熟练度时必须保留原状。
func TestGearGrantedMasteryEditKeepsSkills(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)
	itemID := masterySampleRod(t, db)

	got := grantedOf(t, srv, itemID)
	if len(got.Granted) == 0 || len(got.Masteries) == 0 {
		t.Skip("样本装备缺技能或熟练度条目")
	}
	beforeCat := got.Masteries[0].Cat
	want := poolExcept(t, got.MasteryPool, beforeCat)
	pct := want.Seen[len(want.Seen)-1]

	body := `{"item_id":"` + itemID + `","skills":[` + skillsJSON(got.Granted) +
		`],"masteries":[{"cat":` + itoa(want.Cat) + `,"pct":` + itoa(int64(pct)) + `}]}`
	if w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, body); w.Code != http.StatusOK {
		t.Fatalf("改熟练度应 200，实得 %d：%s", w.Code, w.Body)
	}

	after := grantedOf(t, srv, itemID)
	if len(after.Masteries) != 1 || after.Masteries[0].Cat != want.Cat {
		t.Fatalf("送熟练度没换成大类 %d：%+v", want.Cat, after.Masteries)
	}
	if int64(after.Masteries[0].Pct) != int64(pct) {
		t.Fatalf("百分比应为 %d，实得 %v（f32 往返丢了？）", pct, after.Masteries[0].Pct)
	}
	if len(after.Granted) != len(got.Granted) {
		t.Fatalf("改熟练度把赠送技能从 %d 条改成 %d 条", len(got.Granted), len(after.Granted))
	}
	// 库里也必须是同一结论，不能只信接口自己的回读。
	raw := grantedAttrsOf(t, db, itemID)
	n3, n4 := 0, 0
	for _, e := range raw {
		switch e["fopbhlmkcpe"] {
		case float64(3):
			n3++
		case float64(4):
			n4++
		}
	}
	if n3 != 1 || n4 != len(got.Granted) {
		t.Fatalf("数组里熟练度 %d 条、技能 %d 条，应为 1 条和 %d 条", n3, n4, len(got.Granted))
	}
	// 线上格式必须是 f32 位模式：gameserver 侧按位模式解码，这里写成十进制它就解出 1e-44。
	var storedBits float64
	var storedSeq float64
	for _, e := range raw {
		if kind, _ := e["fopbhlmkcpe"].(float64); kind == 3 {
			storedBits, _ = e["oalocpjcokm"].(float64)
			storedSeq, _ = e["liampcgfchp"].(float64)
		}
	}
	if want := float64(math.Float32bits(float32(pct))); storedBits != want {
		t.Fatalf("百分比 %d 应存成位模式 %v，实得 %v", pct, want, storedBits)
	}
	if storedSeq != float64(want.Seq) {
		t.Fatalf("大类 %d 的序号应为 %d（游戏里这个大类固定用这个序号），实得 %v", want.Cat, want.Seq, storedSeq)
	}

	// 只提交技能、不带熟练度：必须保留刚改好的那条，而不是退回或清空。
	only := `{"item_id":"` + itemID + `","skills":[` + skillsJSON(after.Granted) + `]}`
	if w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, only); w.Code != http.StatusOK {
		t.Fatalf("只提交技能应 200，实得 %d：%s", w.Code, w.Body)
	}
	kept := grantedOf(t, srv, itemID)
	if len(kept.Masteries) != 1 || kept.Masteries[0].Cat != want.Cat {
		t.Fatalf("只提交技能后熟练度条目没了：%+v", kept.Masteries)
	}

	// 显式清空要真的清掉。
	empty := `{"item_id":"` + itemID + `","skills":[` + skillsJSON(after.Granted) + `],"masteries":[]}`
	if w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, empty); w.Code != http.StatusOK {
		t.Fatalf("清空熟练度应 200，实得 %d：%s", w.Code, w.Body)
	}
	if cleared := grantedOf(t, srv, itemID); len(cleared.Masteries) != 0 {
		t.Fatalf("传空数组后仍有熟练度条目：%+v", cleared.Masteries)
	}
	if _, err := db.SQL.Exec(`DELETE FROM item_attr_override WHERE item_id=?`, itemID); err != nil {
		t.Fatalf("清场: %v", err)
	}
}

// TestGearGrantedMasteryRejectsBadInput 只能选有先例的大类，百分比有上下限，同一大类不能重复。
func TestGearGrantedMasteryRejectsBadInput(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)
	itemID := masterySampleRod(t, db)

	got := grantedOf(t, srv, itemID)
	if len(got.MasteryPool) == 0 {
		t.Skip("熟练度池为空")
	}
	good := got.MasteryPool[0]
	skills := `{"item_id":"` + itemID + `","skills":[` + skillsJSON(got.Granted) + `],"masteries":`

	for _, tc := range []struct {
		name string
		tail string
	}{
		{"没有先例的大类", `[{"cat":999,"pct":5}]}`},
		{"超过上限", `[{"cat":` + itoa(good.Cat) + `,"pct":` + itoa(good.MaxPct+1) + `}]}`},
		{"负数", `[{"cat":` + itoa(good.Cat) + `,"pct":-1}]}`},
		{"同一大类重复", `[{"cat":` + itoa(good.Cat) + `,"pct":5},{"cat":` + itoa(good.Cat) + `,"pct":7}]}`},
	} {
		w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, skills+tc.tail)
		if w.Code == http.StatusOK {
			t.Fatalf("%s：不该被接受，实得 %s", tc.name, w.Body)
		}
		var rows int
		if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item_attr_override WHERE item_id=?`, itemID).Scan(&rows); err != nil {
			t.Fatalf("查覆盖: %v", err)
		}
		if rows != 0 {
			t.Fatalf("%s：被拒之后仍写入 %d 行覆盖", tc.name, rows)
		}
	}
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
