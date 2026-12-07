package admin

import (
	"encoding/json"
	"net/http"
	"testing"

	"rf4server/internal/store"
)

// 「最近改过」是快捷入口：漏了某个覆盖表、或者把型号串当名字显示，服主就认不出自己改的是哪根。

func gearRecentOf(t *testing.T, srv *Server, query string) []gearRecentItem {
	t.Helper()
	w := gearCall(srv, http.MethodGet, "/api/gear/recent"+query, "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("读最近改过应 200，实得 %d：%s", w.Code, w.Body)
	}
	var out []gearRecentItem
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("解析最近改过: %v (%s)", err, w.Body)
	}
	return out
}

// pickGearIDs 按类别取几个型号，样本从库里来而不是写死。
func pickGearIDs(t *testing.T, db *store.DB, category int64, want int) []string {
	t.Helper()
	rows, err := db.SQL.Query(`
		SELECT d.item_id FROM item_def d
		WHERE d.category=? AND COALESCE(json_extract(d.attrs_json,'$.kngaaefkpka'),0) > 0
		GROUP BY d.item_id ORDER BY MIN(d.numeric_id) LIMIT ?`, category, want)
	if err != nil {
		t.Fatalf("查型号: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("读型号: %v", err)
		}
		out = append(out, id)
	}
	if len(out) < want {
		t.Skipf("类别 %d 可用型号不足 %d 个", category, want)
	}
	return out
}

func TestGearRecentTracksBothOverrideTables(t *testing.T) {
	srv, db, _ := gearTestServer(t)
	token := gearLogin(t, srv)

	if got := gearRecentOf(t, srv, ""); len(got) != 0 {
		t.Fatalf("起点应为空，实得 %d 条", len(got))
	}

	rods := pickGearIDs(t, db, 3, 2)
	for _, id := range rods {
		w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
			`{"item_id":"`+id+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`}}`)
		if w.Code != http.StatusOK {
			t.Fatalf("改 %s 应 200：%s", id, w.Body)
		}
	}
	// 渔轮的强度不在 kngaaefkpka 上，单独取一个型号即可。
	var reel string
	if err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def WHERE category=6 GROUP BY item_id ORDER BY MIN(numeric_id) LIMIT 1`).Scan(&reel); err != nil {
		t.Skipf("找不到渔轮型号: %v", err)
	}
	root := 42.0
	if err := db.SetReelSpecOverride(t.Context(), reel, &root, "probe", "tester"); err != nil {
		t.Fatalf("写渔轮覆盖: %v", err)
	}

	// 造出确定的时间差，才能验"最近"真的是按时间排而不是按入库顺序。
	if _, err := db.SQL.Exec(`UPDATE item_attr_override SET updated_ts=1000 WHERE item_id=?`, rods[0]); err != nil {
		t.Fatalf("改时间: %v", err)
	}
	if _, err := db.SQL.Exec(`UPDATE item_attr_override SET updated_ts=2000 WHERE item_id=?`, rods[1]); err != nil {
		t.Fatalf("改时间: %v", err)
	}
	if _, err := db.SQL.Exec(`UPDATE reel_spec_override SET updated_ts=3000 WHERE item_id=?`, reel); err != nil {
		t.Fatalf("改渔轮时间: %v", err)
	}

	// 渔轮只写了 reel_spec_override，必须也出现在总表里。
	all := gearRecentOf(t, srv, "")
	if len(all) != 3 {
		t.Fatalf("总列表应有 3 条，实得 %d：%+v", len(all), all)
	}
	if all[0].ItemID != reel {
		t.Fatalf("最该在第一位的是渔轮 %s，实得 %s", reel, all[0].ItemID)
	}
	if all[1].ItemID != rods[1] || all[2].ItemID != rods[0] {
		t.Fatalf("倒序不对：%+v", all)
	}
	for _, it := range all {
		if it.UpdatedTS == 0 {
			t.Fatalf("%s 没带时间戳", it.ItemID)
		}
	}

	// 类别过滤：鱼竿下拉里不能混进渔轮。
	only := gearRecentOf(t, srv, "?category=3")
	if len(only) != 2 {
		t.Fatalf("鱼竿类别应 2 条，实得 %d：%+v", len(only), only)
	}
	for _, it := range only {
		if it.Category != 3 {
			t.Fatalf("鱼竿列表混进了类别 %d 的 %s", it.Category, it.ItemID)
		}
	}
	if only[0].ItemID != rods[1] {
		t.Fatalf("鱼竿列表第一位应是后改的 %s，实得 %s", rods[1], only[0].ItemID)
	}

	// 显示名要能用：下拉里给服主认的是名字，不是型号串。
	if only[0].Name == "" {
		t.Fatalf("%s 没有显示名，下拉会是一串型号代码", only[0].ItemID)
	}
	if got := gearRecentOf(t, srv, "?category=12"); len(got) != 0 {
		t.Fatalf("鱼钩类别不该有条目，实得 %+v", got)
	}
}
