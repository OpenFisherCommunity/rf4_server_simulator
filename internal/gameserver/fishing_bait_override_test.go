package gameserver

import (
	"context"
	"testing"
	"time"

	"rf4server/internal/store"
)

func TestBaitOverrideLegacyCache(t *testing.T) {
	s, db := seedBaitRuleTest(t)
	setBaitRuleSwitch(t, s, "1")
	if _, err := db.SQL.Exec(`INSERT INTO loc_wiki_fish(loc,fish_key,fish_zh) VALUES
		('克马羚诺也湖','c.carp','金鲫'),('铜湖','c.carp','金鲫'||char(65279))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO fish_bait_override(fish_zh,allow_json,enabled,updated_ts) VALUES
		('金鲫'||char(65279),'["Hunter 1-001"]',1,1),('金鲫','[]',0,2)`); err != nil {
		t.Fatal(err)
	}
	checkLure := func(want bool) {
		t.Helper()
		for _, loc := range []string{"克马羚诺也湖", "铜湖"} {
			got, _ := s.filterFishBaitSet(loc, []string{"rule_lure"}, []string{"c.carp"}, []float64{1}, time.Unix(1_800_000_000, 0))
			if allowed := len(got) > 0; allowed != want {
				t.Errorf("%s 金鲫使用拟饵: %v，期望放行=%t", loc, got, want)
			}
		}
	}
	checkLure(false) // 最新覆盖已停用，按内置规则拒绝拟饵。
	ov := store.FishBaitOverride{FishZh: " 金鲫\ufeff", Allow: []string{"Hunter 1-001"}, Enabled: true}
	if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
		t.Fatal(err)
	}
	s.execAdminCmd(&AdminCommand{Op: "reload_bait_rules"})
	checkLure(true)
	if _, ok := s.baitOverrides(t.Context())["金鲫"]; !ok {
		t.Error("缓存中缺少规范键")
	}
	if r, _ := s.resolveBaitRule(t.Context(), "金 鲫", "金 鲫"); len(r.allow) == 1 && r.allow[0] == "Hunter 1-001" {
		t.Error("覆盖不应合并含内部空格的别名")
	}
	if _, err := db.DeleteFishBaitOverride(t.Context(), "金鲫"); err != nil {
		t.Fatal(err)
	}
	s.execAdminCmd(&AdminCommand{Op: "reload_bait_rules"})
	checkLure(false)
}

func TestBaitOverrideWikiName(t *testing.T) {
	s, db := preparedRigServer(openTestDBFromTemplate(t, testDBRigStatic), "rig")
	ctx := t.Context()
	setBaitRuleSwitch(t, s, "1")
	setBaitRuleTunable(t, s, "bait_exact_only", "0")
	setBaitShareGate(t, s, "0", "0", "0")
	check := func(stage string, seconds int64, wantWorm bool) {
		t.Helper()
		s.execAdminCmd(&AdminCommand{Op: "reload_bait_rules"})
		names, _ := s.loadFishNames(ctx)
		name := names.global["valyok"]
		rule, rot := s.resolveBaitRule(ctx, name, name)
		if name != "真柱白鮭" || rot.rotateSec != seconds {
			t.Errorf("%s: 名称=%q 允许=%v 禁用=%v 间隔=%d", stage, name, rule.allow, rule.deny, rot.rotateSec)
		}
		for _, loc := range []string{"亚马河", "下通古斯卡河"} {
			keys, _ := s.filterFishBaitSet(loc, []string{"worm_01"}, []string{"valyok"}, []float64{1}, time.Unix(1_800_000_000, 0))
			if (len(keys) > 0) != wantWorm {
				t.Errorf("%s %s: 蚯蚓候选=%v，期望放行=%t", stage, loc, keys, wantWorm)
			}
		}
	}
	check("内置", 0, true)
	// 旧库只有渔获表的简体键。默认允许蚯蚓，旧配置明确禁止。
	if _, err := db.SQL.Exec(`INSERT INTO fish_bait_override(fish_zh,allow_json,deny_json,rotate_sec,enabled,updated_ts)
		VALUES('真柱白鲑','["红虫"]','["蚯蚓"]',731,1,20)`); err != nil {
		t.Fatal(err)
	}
	check("仅旧键", 731, false)
	ov := store.FishBaitOverride{FishZh: " 真柱白鮭\ufeff", Allow: []string{"蚯蚓"}, RotateSec: 913, Enabled: true}
	if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
		t.Fatal(err)
	}
	check("图鉴名优先", 913, true)
	for _, loc := range []string{"亚马河", "下通古斯卡河"} {
		cfg, err := db.GetAdminFishConfig(ctx, loc)
		if err != nil {
			t.Fatal(err)
		}
		var name string
		for _, row := range cfg.Fish {
			if row.FishKey == "valyok" && row.BaitSource == "override" && row.BaitRotSec == 913 {
				name = row.NameZh
			}
		}
		if name != "真柱白鮭" {
			t.Errorf("%s 取到的覆盖名为 %q", loc, name)
		}
	}
	ov.Enabled = false
	if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
		t.Fatal(err)
	}
	check("图鉴名停用", 0, true)
	if n, err := db.DeleteFishBaitOverride(ctx, "真柱白鮭\ufeff"); err != nil || n != 1 {
		t.Fatalf("重置图鉴名: n=%d err=%v", n, err)
	}
	check("重置后刷新", 0, true)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openStaticDBAtPath(t, db.Path)
	s = NewServer(s.cfg, s.log, nil)
	s.SetDB(db)
	check("重开库", 0, true)
	if rule, rot := s.resolveBaitRule(ctx, "真柱白鲑", "真柱白鲑"); rot.rotateSec != 731 || len(rule.deny) != 1 || rule.deny[0] != "蚯蚓" {
		t.Errorf("应保留独立的简体键: 禁用=%v 间隔=%d", rule.deny, rot.rotateSec)
	}
}

func TestBaitOverrideLocalWikiNames(t *testing.T) {
	for _, tc := range []struct {
		stage       string
		short, long int64
	}{
		{"仅短名", 731, 0},
		{"仅长名", 0, 913},
		{"两者共存", 731, 913},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			s, db := newStaticRigTestServer(t)
			ctx := t.Context()
			setBaitRuleSwitch(t, s, "1")
			setBaitRuleTunable(t, s, "bait_exact_only", "0")
			setBaitRuleTunable(t, s, "bite_gate_enabled", "1")
			setBaitShareGate(t, s, "0", "0", "0")
			for _, ov := range []store.FishBaitOverride{
				{FishZh: "大西洋鲑", Allow: []string{"蚯蚓"}, RotateSec: tc.short, Enabled: true},
				{FishZh: "泥鳅", Allow: []string{"蚯蚓"}, RotateSec: tc.short, Enabled: true},
				{FishZh: "大西洋鲑鱼", Deny: []string{"蚯蚓"}, RotateSec: tc.long, Enabled: true},
				{FishZh: "泥鳅鱼", Deny: []string{"蚯蚓"}, RotateSec: tc.long, Enabled: true},
			} {
				if ov.RotateSec > 0 {
					if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
						t.Fatal(err)
					}
				}
			}
			// QueryFish 先用无 loc 的 base 取名，再复用同一份缓存逐图判鱼。
			base := fishRollContext{cache: newFishingRollCache(), now: time.Unix(1_800_000_000, 0)}
			preheated, ok := s.cachedFishNames(ctx, base)
			if !ok {
				t.Fatal("预热鱼名失败")
			}
			if preheated.global["a_salmon"] != "大西洋鲑鱼" || preheated.global["vjun"] != "泥鳅鱼" {
				t.Fatalf("预热全局名: %s / %s", preheated.global["a_salmon"], preheated.global["vjun"])
			}
			for _, lake := range []struct {
				scene, loc, key, name string
				seconds               int64
			}{
				{"level_005_volhov", "沃尔霍夫河", "a_salmon", "大西洋鲑", tc.short},
				{"level_011_ladoga_02", "拉多加湖群岛", "a_salmon", "大西洋鲑鱼", tc.long},
				{"level_006_ladoga", "拉多加湖", "a_salmon", "大西洋鲑", tc.short},
				{"level_001_lake", "克马羚诺也湖", "vjun", "泥鳅鱼", tc.long},
				{"level_009_ahtuba", "阿赫图巴河", "vjun", "泥鳅", tc.short},
			} {
				cfg, err := db.GetAdminFishConfig(ctx, lake.loc)
				if err != nil {
					t.Fatal(err)
				}
				var row store.FishConfigRow
				for _, fish := range cfg.Fish {
					if fish.FishKey == lake.key {
						row = fish
					}
				}
				if row.NameZh != lake.name || row.BaitRotSec != lake.seconds || row.BaitEnabled != (lake.seconds > 0) {
					t.Errorf("%s 钓场页: %q %ds enabled=%t", lake.loc, row.NameZh, row.BaitRotSec, row.BaitEnabled)
				}
				for _, cache := range []*fishingRollCache{base.cache, nil} {
					c := base
					c.loc, c.baits, c.cache = lake.scene, []string{"worm_01"}, cache
					loc := s.cachedResolveStatLoc(ctx, c, c.loc)
					if loc != lake.loc {
						t.Fatalf("%s 解析为 %q", lake.scene, loc)
					}
					keys := []string{lake.key}
					gate, _ := s.applyBiteGates(ctx, keys, []float64{1}, c, s.biteGateConfig(), loc)
					bait, _ := s.filterFishBaitSet(loc, c.baits, keys, []float64{1}, c.now, c)
					names, _ := s.cachedFishNames(ctx, c)
					name := names.at(loc, lake.key)
					_, rot := s.resolveBaitRule(ctx, name, names.global[lake.key])
					// 默认规则下两鱼都过食性门，只有泥鳅接受蚯蚓。
					wantGate := lake.seconds != 913
					wantBait := lake.seconds == 731 || (lake.seconds == 0 && lake.key == "vjun")
					if name != lake.name || rot.rotateSec != lake.seconds || (len(bait) > 0) != wantBait || (len(gate) > 0) != wantGate {
						t.Errorf("%s 预热=%t 名称=%s 间隔=%d 判鱼=%v 食性=%v，期望 %s %ds 判鱼=%t 食性=%t",
							loc, cache != nil, name, rot.rotateSec, bait, gate, lake.name, lake.seconds, wantBait, wantGate)
					}
				}
			}
		})
	}
}

func TestBaitOverrideCustomWikiReset(t *testing.T) {
	s, db := seedBaitRuleDB(t, openTestDBFromTemplate(t, testDBRigItems))
	ctx := t.Context()
	setBaitRuleSwitch(t, s, "1")
	setBaitRuleTunable(t, s, "bait_exact_only", "0")
	if _, err := db.SQL.Exec(`INSERT INTO loc_wiki_fish(loc,fish_key,fish_zh) VALUES ('rules-test','custom','测试鱼（甲）')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO loc_fish(loc,fish_key,name_zh,catches) VALUES ('rules-test','custom','测试鱼甲',1)`); err != nil {
		t.Fatal(err)
	}
	save := func(name string, sec int64, enabled bool, bait string) {
		t.Helper()
		ov := store.FishBaitOverride{FishZh: name, RotateSec: sec, Enabled: enabled, Allow: []string{bait}}
		if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
			t.Fatal(err)
		}
	}
	check := func(stage string, sec int64, wantLure bool) {
		t.Helper()
		s.execAdminCmd(&AdminCommand{Op: "reload_bait_rules"})
		names, _ := s.loadFishNames(ctx)
		name := names.at("rules-test", "custom")
		_, rot := s.resolveBaitRule(ctx, name, names.global["custom"])
		keys, _ := s.filterFishBaitSet("rules-test", []string{"rule_lure"}, []string{"custom"}, []float64{1}, time.Unix(1_800_000_000, 0))
		if name != "测试鱼（甲）" || rot.rotateSec != sec || (len(keys) > 0) != wantLure {
			t.Errorf("%s 名称=%s 间隔=%d 拟饵=%v，期望图鉴名 %ds 拟饵放行=%t", stage, name, rot.rotateSec, keys, sec, wantLure)
		}
		if _, old := s.resolveBaitRule(ctx, "测试鱼甲", "测试鱼甲"); old.rotateSec != 731 {
			t.Errorf("%s 旧名独立配置丢失: %ds", stage, old.rotateSec)
		}
		if _, other := s.resolveBaitRule(ctx, "青蛙", "青蛙"); other.rotateSec != 641 {
			t.Errorf("%s 其他鱼配置丢失: %ds", stage, other.rotateSec)
		}
	}
	save("测试鱼甲", 731, true, "Hunter 1-001")
	save("青蛙", 641, true, "蚯蚓")
	check("仅旧名", 731, true)
	save(" 测试鱼（甲）\ufeff", 913, true, "蚯蚓")
	check("图鉴优先", 913, false)
	save("测试鱼（甲）", 913, false, "蚯蚓")
	check("明确停用", 0, false)
	if n, err := db.DeleteFishBaitOverride(ctx, "测试鱼（甲）"); err != nil || n != 1 {
		t.Fatalf("重置图鉴名: n=%d err=%v", n, err)
	}
	check("重置后刷新", 0, false)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	var err error
	db, err = store.Open(db.Path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	s = NewServer(s.cfg, s.log, nil)
	s.SetDB(db)
	check("重开库", 0, false)
	save("测试鱼（甲）", 827, true, "Hunter 1-001")
	check("重新保存", 827, true)
}

func TestBaitOverrideWikiBOMVariants(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	setBaitRuleSwitch(t, s, "1")
	setBaitRuleTunable(t, s, "bait_exact_only", "0")
	setBaitShareGate(t, s, "0", "0", "0")
	rows, err := db.SQL.Query(`SELECT a.fish_key, a.fish_zh, MIN(a.loc), MIN(b.loc)
		FROM loc_wiki_fish a JOIN loc_wiki_fish b
		ON a.fish_key=b.fish_key AND b.fish_zh=a.fish_zh||char(65279)
		GROUP BY a.fish_key, a.fish_zh`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	type pair struct{ key, name, clean, bom string }
	var pairs []pair
	for rows.Next() {
		var p pair
		if err := rows.Scan(&p.key, &p.name, &p.clean, &p.bom); err != nil {
			t.Fatal(err)
		}
		pairs = append(pairs, p)
	}
	if err := rows.Err(); err != nil || len(pairs) == 0 {
		t.Fatalf("读取跨湖 BOM 写法: %d 组 err=%v", len(pairs), err)
	}
	for _, p := range pairs {
		ov := store.FishBaitOverride{
			FishZh: p.name + "\ufeff", Enabled: true, RotateMode: "strict", RotateSec: 600,
			Allow: []string{"蚯蚓", "红虫"}, Groups: [][]string{{"蚯蚓"}, {"红虫"}},
		}
		if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
			t.Fatal(err)
		}
	}
	c := fishRollContext{cache: newFishingRollCache()}
	for _, p := range pairs {
		for _, loc := range []string{p.clean, p.bom} {
			for bucket := range 2 {
				now := time.Unix(1_800_000_000+int64(bucket)*600, 0)
				for i, bait := range []string{"worm_01", "bloodworm"} {
					keys, _ := s.filterFishBaitSet(loc, []string{bait}, []string{p.key}, []float64{1}, now, c)
					if (len(keys) > 0) != (i == bucket) {
						t.Errorf("%s %s 第%d组 %s 候选=%v", loc, p.name, bucket, bait, keys)
					}
				}
			}
		}
	}
	t.Logf("跨湖 BOM 写法 %d 组", len(pairs))
}

func TestBaitOverrideRoundTripsSeaGuideCondition(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	setBaitRuleSwitch(t, s, "1")
	info, ok := ExportedBaitRules("剑鱼")
	if !ok {
		t.Fatal("缺少剑鱼内置规则")
	}
	for _, tc := range []struct {
		name, condition              string
		at80, at75, at120, atUnknown bool
	}{
		{"只编辑内置规则的饵", info.Condition, true, true, false, true},
		{"玩家填写的钓点", "80区", true, false, false, true},
		{"多个纸图钓点", "75或80区", true, true, false, true},
		{"旧版无标记条件", "海图80号区域", true, false, false, true},
		{"已保存的标深说明", "海图80号区域（纸图标深）", true, false, false, true},
		{"明确指定声呐网格", "声呐252区", true, false, false, true},
		{"仅带有声呐前缀的编号使用网格", "80区或声呐第170区", true, false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ov := store.FishBaitOverride{FishZh: "剑鱼", Allow: []string{"Hunter 1000-1"}, Deny: info.Deny,
				BottomOnly: info.BottomOnly, Condition: tc.condition, Enabled: true}
			if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
				t.Fatal(err)
			}
			s.invalidateBaitOverrides()
			for _, point := range []struct {
				scene string
				x, z  float64
				want  bool
			}{{"loc12_252", 3282, -925, tc.at80}, {"loc12_95", 3921, 1182, tc.at75},
				{"loc12_170", 4258, 6, tc.at120}, {"loc12_80", 0, 0, tc.atUnknown}} {
				c := fishRollContext{loc: point.scene, x: point.x, z: point.z, hasPos: point.x != 0}
				s.prepareFishRollRuntime(t.Context(), &c, "挪威海")
				keys, _ := s.filterFishBaitSet("挪威海", []string{"pilkerlures_2687"}, []string{"x_gladius"}, []float64{1}, time.Now(), c)
				if (len(keys) > 0) != point.want {
					t.Errorf("保存条件 %q 后，场景 %s、攻略标深 %d 的候选=%v，期望放行=%t", tc.condition, point.scene, c.runtime.guideSpot, keys, point.want)
				}
			}
		})
	}
}

func TestSeaBaitOverrideMatchesBothPrinted90Areas(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	setBaitRuleSwitch(t, s, "1")
	ov := store.FishBaitOverride{FishZh: "剑鱼", Allow: []string{"Hunter 1000-1"}, Condition: "海图90区", Enabled: true}
	if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		u, v int
		want bool
	}{{550, 1476, true}, {361, 1040, true}, {1182, 850, false}, {1040, 930, false}} {
		c := fishRollContext{loc: "loc12_90", hasPos: true,
			x: (float64(tc.u) - 78) / .38, z: (1970-float64(tc.v))/.38 - 1957}
		s.prepareFishRollRuntime(t.Context(), &c, "挪威海")
		keys, _ := s.filterFishBaitSet("挪威海", []string{"pilkerlures_2687"}, []string{"x_gladius"}, []float64{1}, time.Now(), c)
		if (len(keys) > 0) != tc.want {
			t.Errorf("饵落点 (%d,%d) 标深=%d，剑鱼候选=%v", tc.u, tc.v, c.runtime.guideSpot, keys)
		}
	}
}

func TestSeaBaitOverrideAtHarborShore(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	setBaitRuleSwitch(t, s, "1")
	ov := store.FishBaitOverride{FishZh: "剑鱼", Allow: []string{"Hunter 1000-1"}, Condition: "海图13区或80号区或12号区", Enabled: true}
	if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		x, z  float64
		spot  int
		allow bool
	}{
		{"港口近岸实钓落点", 257, 774, 12, true},
		{"同一岸尖的陆地", 257, 790, 0, false},
		{"相邻38区", 371, 788, 38, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := fishRollContext{loc: "loc12_15", x: tc.x, z: tc.z, hasPos: true}
			s.prepareFishRollRuntime(t.Context(), &c, "挪威海")
			keys, _ := s.filterFishBaitSet("挪威海", []string{"pilkerlures_2687"}, []string{"x_gladius"}, []float64{1}, time.Now(), c)
			if c.runtime.guideSpot != tc.spot || (len(keys) > 0) != tc.allow {
				t.Errorf("饵落点 (%g,%g) 标深=%d，候选=%v；期望标深=%d，放行=%t", tc.x, tc.z, c.runtime.guideSpot, keys, tc.spot, tc.allow)
			}
		})
	}
}

// 轮换用时间桶计算：同桶不变、跨桶轮转、未配置或间隔过小不启用。
func TestExportedRotationState(t *testing.T) {
	groups := [][]string{{"甲"}, {"乙"}, {"丙"}}
	base := time.Unix(1_800_000_000, 0)
	st := ExportedRotationState(groups, 3600, "soft", base)
	if !st.Enabled || st.Total != 3 || st.Active < 0 || len(st.ActiveBaits) != 1 {
		t.Fatalf("state=%+v", st)
	}
	if st.NextSwitch <= base.Unix() || st.NextSwitch > base.Unix()+3600 {
		t.Fatalf("next_switch=%d not in current bucket", st.NextSwitch)
	}
	same := ExportedRotationState(groups, 3600, "soft", base.Add(3599*time.Second))
	if same.Active != st.Active || same.NextSwitch != st.NextSwitch {
		t.Fatalf("同一时间桶应保持不变: %+v vs %+v", same, st)
	}
	next := ExportedRotationState(groups, 3600, "soft", base.Add(3600*time.Second))
	if want := (st.Active + 1) % 3; next.Active != want {
		t.Fatalf("下一桶应轮转到 %d，实得 %d", want, next.Active)
	}
	// 转满一圈回到原组。
	circle := ExportedRotationState(groups, 3600, "soft", base.Add(3*3600*time.Second))
	if circle.Active != st.Active {
		t.Fatalf("满一轮应回到 %d，实得 %d", st.Active, circle.Active)
	}
	// 关闭与非法输入。
	if d := ExportedRotationState(groups, 30, "soft", base); d.Enabled {
		t.Fatal("间隔小于 60 秒不应启用")
	}
	if d := ExportedRotationState(nil, 3600, "soft", base); d.Enabled {
		t.Fatal("没有组不应启用")
	}
	if d := ExportedRotationState([][]string{{"甲"}}, 3600, "strict", base); d.Enabled || d.Active != -1 || d.NextSwitch != 0 || len(d.ActiveBaits) != 0 {
		t.Fatalf("只有一组时不应启用轮换: %+v", d)
	}
	if d := ExportedRotationState(groups, 3600, "weird", base); d.Mode != "soft" {
		t.Fatalf("未知模式应归一化为 soft，实得 %q", d.Mode)
	}
}

// 后台覆盖：strict 只认当前组，soft 两组都能咬但当前组权重更高。
func TestBaitRotationStrictAndSoft(t *testing.T) {
	s, db := seedBaitRuleTest(t)
	setBaitRuleSwitch(t, s, "1")
	ctx := context.Background()
	for _, q := range []string{
		`INSERT INTO item_def(numeric_id,item_id,category,attrs_json) VALUES(999811,'rot_a',27,'{"fopbhlmkcpe":6}'),(999812,'rot_b',27,'{"fopbhlmkcpe":6}')`,
		`INSERT INTO item_catalog(item_id,name_zh) VALUES('rot_a','轮换饵甲'),('rot_b','轮换饵乙')`,
	} {
		if _, err := db.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	groups := [][]string{{"轮换饵甲"}, {"轮换饵乙"}}
	save := func(mode string) {
		t.Helper()
		ov := store.FishBaitOverride{
			FishZh: "常见拟鲤", Allow: []string{"轮换饵甲", "轮换饵乙"},
			Groups: groups, RotateSec: 600, RotateMode: mode, Enabled: true,
		}
		if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
			t.Fatal(err)
		}
		s.invalidateBaitOverrides()
	}
	keys := []string{"c.roach"}
	roll := func(bait string, at time.Time) ([]string, []float64) {
		return s.filterFishBaitSet("rules-test", []string{bait}, keys, []float64{100}, at)
	}
	// 选一个落在组 0（甲）的时间点。
	at := time.Unix(1_800_000_000, 0)
	for (at.Unix()/600)%2 != 0 {
		at = at.Add(600 * time.Second)
	}

	save("strict")
	if got, _ := roll("rot_a", at); len(got) != 1 {
		t.Fatalf("strict 当前组应可咬，实得 %v", got)
	}
	if got, _ := roll("rot_b", at); len(got) != 0 {
		t.Fatalf("strict 组外不应咬，实得 %v", got)
	}
	next := at.Add(600 * time.Second)
	if got, _ := roll("rot_b", next); len(got) != 1 {
		t.Fatalf("strict 下一组应可咬，实得 %v", got)
	}
	if got, _ := roll("rot_a", next); len(got) != 0 {
		t.Fatalf("strict 上一组不应再咬，实得 %v", got)
	}

	save("soft")
	_, wA := roll("rot_a", at)
	_, wB := roll("rot_b", at)
	if len(wA) != 1 || len(wB) != 1 {
		t.Fatalf("soft 两组都应可咬: A=%v B=%v", wA, wB)
	}
	if wA[0] <= wB[0] {
		t.Fatalf("soft 当前组权重应更高: A=%f B=%f", wA[0], wB[0])
	}
}

// 覆盖可以整组替换内置规则；删掉覆盖后回到内置规则。
func TestBaitOverrideReplacesDefaultAndResets(t *testing.T) {
	s, db := seedBaitRuleTest(t)
	setBaitRuleSwitch(t, s, "1")
	ctx := context.Background()
	keys := []string{"c.roach"}
	at := time.Unix(1_800_000_000, 0)
	roll := func(bait string) ([]string, []float64) {
		return s.filterFishBaitSet("rules-test", []string{bait}, keys, []float64{100}, at)
	}
	// 内置规则：常见拟鲤 不吃拟饵。
	if got, _ := roll("rule_lure"); len(got) != 0 {
		t.Fatalf("内置规则应拒绝拟饵，实得 %v", got)
	}
	// 覆盖成允许 Hunter 1-001（拟饵类名）。
	ov := store.FishBaitOverride{FishZh: "常见拟鲤", Allow: []string{"Hunter 1-001"}, Enabled: true}
	if err := db.SaveFishBaitOverride(ctx, ov, "test"); err != nil {
		t.Fatal(err)
	}
	s.invalidateBaitOverrides()
	if got, _ := roll("rule_lure"); len(got) != 1 {
		t.Fatalf("覆盖后应允许 Hunter 1-001，实得 %v", got)
	}
	// 恢复默认。
	if _, err := db.DeleteFishBaitOverride(ctx, "常见拟鲤"); err != nil {
		t.Fatal(err)
	}
	s.invalidateBaitOverrides()
	if got, _ := roll("rule_lure"); len(got) != 0 {
		t.Fatalf("恢复默认后应再次拒绝拟饵，实得 %v", got)
	}
}
