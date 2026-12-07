package gameserver

import (
	"context"
	"testing"
)

// TestProfile307CareerStatCards 锁定统计页另外四张生涯计数卡的数据源：
// 307.f13（322）的 f2 断竿、f3 断轮、f6 参赛、f7 获胜。
//
// 断竿断轮读 player_counters 的 rod_breaks / reel_breaks，而不是数
// item_damage_log：后者把摩擦片磨穿也记成 reel_overload，按日志数会把普通
// 磨损当成坏轮。他玩家的计数与赛事名次一律不计入当前玩家。
func TestProfile307CareerStatCards(t *testing.T) {
	t.Parallel()
	srv, db := newEconomyTxTestServer(t)
	ctx := context.Background()
	const uid = int64(1000001)
	const peer = int64(1000002)

	// 断竿断轮：当前玩家各累计，他玩家不参与（player_counters 按 uid 分行）。
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO player_counters(uid,key,value) VALUES(?,?,?)`, uid, "rod_breaks", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO player_counters(uid,key,value) VALUES(?,?,?)`, uid, "reel_breaks", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO player_counters(uid,key,value) VALUES(?,?,?)`, peer, "rod_breaks", 9); err != nil {
		t.Fatal(err)
	}
	// 摩擦片磨穿也写 reel_overload。这里塞 5 条，而 reel_breaks 计数器只有 1：
	// 按日志数会得到 5，按计数器得到 1，正好把两种口径区分开，防止实现退化成数日志。
	for i := 0; i < 5; i++ {
		if _, err := db.SQL.Exec(`INSERT INTO item_damage_log(uid,item_guid,item_id,event,created_ts) VALUES(?,?,?,?,?)`,
			uid, "reel-guid", "spin_7002", "reel_overload", float64(i)); err != nil {
			t.Fatal(err)
		}
	}

	// 参赛：当前玩家两条，他玩家一条。
	for _, m := range []struct {
		comp string
		who  int64
	}{{"comp_a", uid}, {"comp_b", uid}, {"comp_peer", peer}} {
		if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO competition_member(comp_id,uid,team,ready) VALUES(?,?,?,?)`,
			m.comp, m.who, 0, 1); err != nil {
			t.Fatal(err)
		}
	}
	// 获胜：当前玩家在 comp_a 拿第 1，在 comp_b 拿第 3；他玩家在 comp_peer 拿第 1 不计。
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO competition_result(comp_id,uid,rank) VALUES(?,?,?)`, "comp_a", uid, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO competition_result(comp_id,uid,rank) VALUES(?,?,?)`, "comp_b", uid, 3); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT OR REPLACE INTO competition_result(comp_id,uid,rank) VALUES(?,?,?)`, "comp_peer", peer, 1); err != nil {
		t.Fatal(err)
	}

	profile, err := srv.BuildProfile307(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	f13 := profile.Field(13)
	stats := f13.Tree()
	if stats == nil || stats.Class != "kkmhfbeldpg" {
		t.Fatalf("307.f13 应为 kkmhfbeldpg，实得 %+v", stats)
	}
	cases := []struct {
		field int
		name  string
		want  uint32
	}{
		{2, "断竿", 2},
		{3, "断轮", 1},
		{6, "参赛", 2},
		{7, "获胜", 1},
	}
	for _, c := range cases {
		f := stats.Field(c.field)
		if got := f.U32(); got != c.want {
			t.Fatalf("322.f%d %s=%d，期望 %d", c.field, c.name, got, c.want)
		}
	}
}

// TestProfile307CareerCardsSurviveMissingTables 锁定失败路径：计数表不可用时
// 四张卡按 0 下发，307 仍正常返回，不影响其它字段。
func TestProfile307CareerCardsSurviveMissingTables(t *testing.T) {
	t.Parallel()
	srv, db := newEconomyTxTestServer(t)
	ctx := context.Background()
	const uid = int64(1000001)
	for _, tbl := range []string{"player_counters", "competition_member", "competition_result"} {
		if _, err := db.SQL.Exec(`DROP TABLE ` + tbl); err != nil {
			t.Fatal(err)
		}
	}
	profile, err := srv.BuildProfile307(ctx, uid)
	if err != nil {
		t.Fatalf("计数表缺失不应拖垮档案: %v", err)
	}
	f13 := profile.Field(13)
	stats := f13.Tree()
	if stats == nil || stats.Class != "kkmhfbeldpg" {
		t.Fatalf("307.f13 应为 kkmhfbeldpg，实得 %+v", stats)
	}
	for _, idx := range []int{2, 3, 6, 7} {
		f := stats.Field(idx)
		if got := f.U32(); got != 0 {
			t.Fatalf("失败路径 322.f%d=%d，期望 0", idx, got)
		}
	}
}
