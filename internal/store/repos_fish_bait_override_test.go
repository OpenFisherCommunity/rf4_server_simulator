package store

import (
	"context"
	"maps"
	"testing"
)

func TestFishBaitOverrideLegacyKeys(t *testing.T) {
	db := openIntegrityTestDB(t)
	ctx := t.Context()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.SQL.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO fish_bait_override(fish_zh,condition,updated_ts,enabled) VALUES
		(?, '旧键', 1, 1), ('金鲫', '旧配置', 2, 1), (?, '停用', 3, 0),
		(?, '单条', 1, 1), ('泥鳅', '规范键', 2, 1), (' 泥鳅', '同时间', 2, 1),
		('泥鳅鱼', '别名', 1, 1), (' 金 鲫', '首条', 1, 1), ('金 鲫 ', '次条', 1, 1),
		(?, '空名', 1, 1)`, "金鲫\ufeff", "\t\ufeff 金鲫　", "\ufeff银鲫\ufeff", " \ufeff ")
	want := map[string]string{"金鲫": "停用", "银鲫": "单条", "泥鳅": "规范键", "泥鳅鱼": "别名", "金 鲫": "首条"}
	check := func() {
		t.Helper()
		list, err := db.ListFishBaitOverrides(ctx)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, row := range list {
			got[row.FishZh] = row.Condition
			if row.Condition == "停用" && row.Enabled {
				t.Error("最新停用记录被重新启用")
			}
		}
		if len(list) != len(want) || !maps.Equal(got, want) {
			t.Errorf("读取覆盖: %v，期望 %v", got, want)
		}
	}
	check()
	empty := FishBaitOverride{FishZh: " \ufeff\t"}
	if err := db.SaveFishBaitOverride(ctx, empty, "test"); err == nil {
		t.Error("保存应拒绝空名")
	}
	if _, err := db.DeleteFishBaitOverride(ctx, empty.FishZh); err == nil {
		t.Error("重置应拒绝空名")
	}

	// 清理旧键失败时，规范键和其他旧键都应原样保留。
	exec(`CREATE TRIGGER fail_cleanup BEFORE DELETE ON fish_bait_override
		WHEN OLD.condition='旧键' BEGIN SELECT RAISE(ABORT,'cleanup failed'); END`)
	ov := FishBaitOverride{FishZh: "金鲫", Condition: "新配置", Enabled: true}
	if err := db.SaveFishBaitOverride(ctx, ov, "test"); err == nil {
		t.Error("清理旧键失败时保存应失败")
	}
	if n, err := db.DeleteFishBaitOverride(ctx, "金鲫"); err == nil || n != 0 {
		t.Errorf("重置失败应回滚: n=%d err=%v", n, err)
	}
	assertCount(t, db, `SELECT count(*) FROM fish_bait_override WHERE condition IN ('旧键','旧配置','停用')`, 3)
	exec(`DROP TRIGGER fail_cleanup`)
	ov.FishZh = " 金\ufeff鲫\t"
	if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
		t.Fatal(err)
	}
	want["金鲫"] = "新配置"
	check()
	assertCount(t, db, `SELECT count(*) FROM fish_bait_override WHERE fish_zh='金鲫' AND condition='新配置'`, 1)
	exec(`INSERT INTO fish_bait_override(fish_zh) VALUES (?), (?)`, "金鲫\ufeff", "\u00a0金鲫\t")
	if n, err := db.DeleteFishBaitOverride(ctx, "\ufeff金鲫 "); err != nil || n != 3 {
		t.Fatalf("应删除规范键和两个旧键: n=%d err=%v", n, err)
	}
	delete(want, "金鲫")
	check()

	// 图鉴名重置与阻断旧名回退必须一起提交，任何一步失败都要保留原配置。
	exec(`INSERT INTO loc_wiki_fish(loc,fish_key,fish_zh) VALUES('亚马河','valyok','真柱白鮭')`)
	exec(`INSERT INTO loc_fish(loc,fish_key,name_zh,catches) VALUES('亚马河','valyok','真柱白鲑',1)`)
	exec(`INSERT INTO fish_bait_override(fish_zh) VALUES('真柱白鮭'),('真柱白鲑')`)
	exec(`CREATE TRIGGER fail_reset BEFORE INSERT ON kv BEGIN SELECT RAISE(ABORT,'reset failed'); END`)
	if n, err := db.DeleteFishBaitOverride(ctx, "真柱白鮭"); err == nil || n != 0 {
		t.Fatalf("重置失败应回滚: n=%d err=%v", n, err)
	}
	assertCount(t, db, `SELECT count(*) FROM fish_bait_override WHERE fish_zh IN ('真柱白鮭','真柱白鲑')`, 2)
	exec(`DROP TRIGGER fail_reset`)
	if n, err := db.DeleteFishBaitOverride(ctx, "真柱白鮭"); err != nil || n != 1 {
		t.Fatalf("重置图鉴名: n=%d err=%v", n, err)
	}
	want["真柱白鲑"] = ""
	check()
	exec(`INSERT INTO kv(k,v) VALUES('other','keep')`)
	if _, err := db.DeleteAllFishBaitOverrides(ctx); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT count(*) FROM kv WHERE k GLOB 'bait-reset:*'`, 0)
	assertCount(t, db, `SELECT count(*) FROM kv WHERE k='other'`, 1)
}

func TestFishBaitOverrideRoundTrip(t *testing.T) {
	db := openMigratedTestDB(t)
	ctx := context.Background()

	want := FishBaitOverride{
		FishZh:     "常见拟鲤",
		Allow:      []string{"蚯蚓", "红虫"},
		Deny:       []string{"拟饵"},
		BottomOnly: []string{"蚯蚓"},
		Condition:  "出现 jig 阶梯",
		Groups:     [][]string{{"蚯蚓"}, {"红虫", "玉米"}},
		RotateSec:  600,
		RotateMode: "strict",
		Enabled:    true,
	}
	if err := db.SaveFishBaitOverride(ctx, want, "tester"); err != nil {
		t.Fatal(err)
	}
	list, err := db.ListFishBaitOverrides(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 {
		t.Fatalf("rows=%d", len(list))
	}
	got := list[0]
	if got.FishZh != want.FishZh || got.Condition != want.Condition || got.RotateSec != want.RotateSec {
		t.Fatalf("scalar mismatch: %+v", got)
	}
	if got.RotateMode != "strict" || !got.Enabled || got.UpdatedBy != "tester" {
		t.Fatalf("meta mismatch: %+v", got)
	}
	if len(got.Allow) != 2 || got.Allow[0] != "蚯蚓" || got.Allow[1] != "红虫" {
		t.Fatalf("allow=%v", got.Allow)
	}
	if len(got.Groups) != 2 || len(got.Groups[1]) != 2 || got.Groups[1][1] != "玉米" {
		t.Fatalf("groups=%v", got.Groups)
	}

	// 覆盖写入：同一条鱼再次保存应更新而不是新增。
	want.Allow = []string{"玉米"}
	want.RotateMode = "soft"
	if err := db.SaveFishBaitOverride(ctx, want, "tester2"); err != nil {
		t.Fatal(err)
	}
	list, _ = db.ListFishBaitOverrides(ctx)
	if len(list) != 1 || len(list[0].Allow) != 1 || list[0].Allow[0] != "玉米" || list[0].RotateMode != "soft" {
		t.Fatalf("upsert mismatch: %+v", list)
	}

	// 删除即恢复默认。
	if n, err := db.DeleteFishBaitOverride(ctx, "常见拟鲤"); err != nil || n != 1 {
		t.Fatalf("delete n=%d err=%v", n, err)
	}
	if list, _ = db.ListFishBaitOverrides(ctx); len(list) != 0 {
		t.Fatalf("rows after delete=%d", len(list))
	}

	// 整表清空。
	for _, name := range []string{"A", "B", "C"} {
		o := FishBaitOverride{FishZh: name, Allow: []string{"蚯蚓"}, Enabled: true}
		if err := db.SaveFishBaitOverride(ctx, o, "tester"); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := db.DeleteAllFishBaitOverrides(ctx); err != nil || n != 3 {
		t.Fatalf("delete all n=%d err=%v", n, err)
	}
	if list, _ = db.ListFishBaitOverrides(ctx); len(list) != 0 {
		t.Fatalf("rows after delete all=%d", len(list))
	}
}

func TestFishBaitOverrideSanitizesInput(t *testing.T) {
	db := openMigratedTestDB(t)
	ctx := context.Background()
	// 空串、未知模式、负数间隔都应被规范化，避免脏数据进判鱼路径。
	o := FishBaitOverride{
		FishZh:     "青蛙",
		Allow:      []string{"", "  ", "青蛙"},
		Groups:     [][]string{{"", " "}, {"青蛙"}},
		RotateSec:  -5,
		RotateMode: "weird",
		Enabled:    false,
	}
	if err := db.SaveFishBaitOverride(ctx, o, "tester"); err != nil {
		t.Fatal(err)
	}
	list, _ := db.ListFishBaitOverrides(ctx)
	if len(list) != 1 {
		t.Fatalf("rows=%d", len(list))
	}
	got := list[0]
	if len(got.Allow) != 1 || got.Allow[0] != "青蛙" {
		t.Fatalf("allow not cleaned: %v", got.Allow)
	}
	if got.RotateMode != "soft" || got.RotateSec != 0 || got.Enabled {
		t.Fatalf("mode/sec/enabled not normalized: %+v", got)
	}
	if len(got.Groups) != 1 || len(got.Groups[0]) != 1 {
		t.Fatalf("empty groups not dropped: %v", got.Groups)
	}
}
