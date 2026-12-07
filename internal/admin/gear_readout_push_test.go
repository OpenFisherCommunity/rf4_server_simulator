package admin

import (
	"net/http"
	"testing"
)

// 改完数值必须在游戏画面上给出反馈：装备详情页读的是客户端自己的数据（实测把强度改成
// 555、灵敏度改成 0.2，面板仍显示 142 公斤 / 8/10），所以保存和恢复默认都要让 gameserver
// 往聊天区推一条生效值——玩家不看后台。

func TestGearSaveAndResetQueueScreenReadout(t *testing.T) {
	srv, db, rod := gearTestServer(t)
	token := gearLogin(t, srv)

	queuedFor := func(op, itemID string) int {
		t.Helper()
		var n int
		if err := db.SQL.QueryRow(`
			SELECT COUNT(*) FROM admin_queue WHERE payload LIKE ? AND payload LIKE ?`,
			`%"`+op+`"%`, `%`+itemID+`%`).Scan(&n); err != nil {
			t.Fatalf("查队列 %s: %v", op, err)
		}
		return n
	}
	queued := func(op string) int { return queuedFor(op, rod) }

	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs", token,
		`{"item_id":"`+rod+`","values":{"kngaaefkpka":`+ftoa(gearProbeLoadKg)+`}}`); w.Code != http.StatusOK {
		t.Fatalf("保存应 200，实得 %d：%s", w.Code, w.Body)
	}
	if queued("gear_readout") == 0 {
		t.Fatal("保存后没排队屏幕数值推送，玩家在游戏里得不到任何反馈")
	}
	// 刷新实例和推送屏幕是两件事，缺一个都不算生效。
	if queued("apply_gear_override") == 0 {
		t.Fatal("保存后没排队实例刷新")
	}

	if w := gearCall(srv, http.MethodPost, "/api/gear/attrs/reset", token,
		`{"item_id":"`+rod+`"}`); w.Code != http.StatusOK {
		t.Fatalf("恢复默认应 200：%s", w.Body)
	}
	if queued("gear_readout") < 2 {
		t.Fatalf("恢复默认后也该推一次屏幕数值，队列里只有 %d 条", queued("gear_readout"))
	}

	// 赠送技能改动同样看不见，必须一起推。样本换成确实带赠送技能的竿。
	var skillRod string
	if err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.dmcgapifbdm[0].iiijkdapekg') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&skillRod); err != nil {
		t.Fatalf("找不到带赠送技能的竿: %v", err)
	}
	before := queuedFor("gear_readout", skillRod)
	got := grantedOf(t, srv, skillRod)
	if len(got.Granted) == 0 {
		t.Fatalf("接口读不到 %s 的赠送技能，后面的推送断言没有依据", skillRod)
	}
	body := `{"item_id":"` + skillRod + `","skills":[{"node_id":` + itoa(got.Granted[0].NodeID) + `,"level":1}]}`
	if w := gearCall(srv, http.MethodPost, "/api/gear/granted", token, body); w.Code != http.StatusOK {
		t.Fatalf("保存赠送技能应 200：%s", w.Body)
	}
	if queuedFor("gear_readout", skillRod) <= before {
		t.Fatalf("改赠送技能后没推屏幕数值（队列仍为 %d 条）", before)
	}
	// 保存要真的落到覆盖里，否则"推送了"也毫无意义。
	after := grantedOf(t, srv, skillRod)
	if len(after.Granted) != 1 || after.Granted[0].Level != 1 {
		t.Fatalf("技能保存结果不对：%+v", after.Granted)
	}
}
