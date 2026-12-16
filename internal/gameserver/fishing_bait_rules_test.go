package gameserver

import (
	"bytes"
	"context"
	"log/slog"
	"math/rand"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"rf4server/internal/config"
	"rf4server/internal/logging"
	"rf4server/internal/store"
)

func TestFishBaitRuleParsingAndTypes(t *testing.T) {
	// 252 条：哲罗鱼那份规则只列了本地不存在的「松鼠假饵/老鼠假饵」，但保留它
	// 是刻意的——「有规则但一款饵都没匹配上」会走证据兜底，行为与删规则不同。
	if len(fishBaitRules) != 252 {
		t.Fatalf("rules=%d", len(fishBaitRules))
	}
	if ruleName("真柱白鮭\ufeff") != ruleName("真柱白鲑") {
		t.Fatal("fish alias mismatch")
	}
	roach := fishBaitRules[ruleName("常见拟鲤")]
	// 常见拟鲤官方记录里 3.6% 是拟饵（Nasty worm/Spiker 等），规则不再整体禁拟饵，
	// 只保留「饵鱼类」这一条排除。
	if len(roach.deny) != 1 || roach.deny[0] != "饵鱼类" {
		t.Fatalf("exclusions=%v", roach.deny)
	}
	for _, tt := range []struct {
		name string
		bait ruleBait
		term string
		want bool
	}{
		{"natural", ruleBait{name: "蚯蚓", category: 27, baitType: 6}, "蠕虫类", true},
		{"live fish", ruleBait{name: "欧鲌", id: "c_bleak_lf", category: 27, baitType: 4}, "饵鱼类", true},
		{"dead fish is not live bait", ruleBait{name: "死鲭鱼", category: 27, baitType: 15}, "活饵类", false},
		{"fillet is not live fish", ruleBait{name: "鱼肉", id: "fish_flesh", category: 27, baitType: 1}, "饵鱼类", false},
		{"lure exclusion", ruleBait{name: "Hunter 1-001", category: 17, lureType: 4}, "拟饵", true},
		{"model", ruleBait{name: "Hunter 1-001", category: 17, lureType: 4}, "Hunter 1系列", true},
		{"different model", ruleBait{name: "Hunter 1000-001", category: 17, lureType: 4}, "Hunter 1系列", false},
		{"excluded family", ruleBait{name: "Gummi Makk 10-001", category: 17, lureType: 3}, "Gummi Makk", true},
		// 粪便蠕虫是三个地区粪蚯蚓变种，不是红蚯蚓（muckworm 的说明是红蚯蚓）。
		{"red compost worm is not muckworm", ruleBait{name: "红蚯蚓", id: "muckworm", category: 27, baitType: 6}, "粪便蠕虫", false},
		{"sura brandling", ruleBait{name: "苏尔斯基粪蚯蚓", id: "worm_sur", category: 27, baitType: 6}, "粪便蠕虫", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.bait.matches(tt.term); got != tt.want {
				t.Fatalf("match=%v want=%v", got, tt.want)
			}
		})
	}
}

func seedBaitRuleTest(t *testing.T) (*Server, *store.DB) {
	t.Helper()
	return seedBaitRuleDB(t, openRigTestDB(t))
}

func seedBaitRuleDB(t *testing.T, db *store.DB) (*Server, *store.DB) {
	t.Helper()
	s, _ := preparedRigServer(db, "detach")
	for _, q := range []string{
		`INSERT INTO loc_alias(alias,loc) VALUES('level_900_rules','rules-test')`,
		`INSERT INTO loc_wiki_fish(loc,fish_key,fish_zh) VALUES('rules-test','c.roach','常见拟鲤'),('rules-test','frog','青蛙')`,
		`INSERT INTO item_def(numeric_id,item_id,category,attrs_json) VALUES(999801,'rule_worm',27,'{"fopbhlmkcpe":6}'),(999802,'rule_lure',17,'{"mbemakijdeh":4}'),(999803,'rule_other',27,'{"fopbhlmkcpe":6}')`,
		`INSERT INTO item_catalog(item_id,name_zh) VALUES('rule_worm','蚯蚓'),('rule_lure','Hunter 1-001'),('rule_other','补充饵')`,
	} {
		if _, err := db.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	// 食性分级（bait-evidence-threshold）默认关闭：旧测试验证的是规则匹配与
	// 替代路径；分级路径由 TestBaitEvidenceThresholdGrading 显式开启覆盖。
	// 必须落库而不只是写缓存：setBaitRuleSwitch / reload_tunables 都会把
	// tunAt 置零触发重载，缓存里的手写值会被 DB 缺省值静默顶掉。
	s.tunMu.Lock()
	if s.tunCache == nil {
		s.tunCache = map[string]float64{}
	}
	s.tunMu.Unlock()
	setBaitShareGate(t, s, "0", "0", "0")
	return s, db
}

// setBaitRuleTunable 落库一条运行参数并强制下次读取重载。
// 只写 tunCache 是不够的：setBaitRuleSwitch 与 reload_tunables 都会把 tunAt
// 置零触发重载，缓存里的手写值会被 DB 里的真实值（缺省时是代码默认值）
// 静默覆盖回去。要固定某个取值必须让它成为 DB 里的记录。
func setBaitRuleTunable(t *testing.T, s *Server, key, value string) {
	t.Helper()
	if err := s.DB.TunableSet(context.Background(), key, value, "test"); err != nil {
		t.Fatal(err)
	}
	s.tunMu.Lock()
	s.tunAt = time.Time{}
	s.tunMu.Unlock()
}

// setBaitShareGate 设置拟饵占比门的三项阈值（食性分级总开关）。
// 任一为 0 即整道门关闭、回旧行为。
func setBaitShareGate(t *testing.T, s *Server, strong, medium, tail string) {
	t.Helper()
	setBaitRuleTunable(t, s, "bait_share_strong", strong)
	setBaitRuleTunable(t, s, "bait_share_medium", medium)
	setBaitRuleTunable(t, s, "bait_share_tail", tail)
}

func setBaitRuleSwitch(t *testing.T, s *Server, value string) {
	t.Helper()
	if err := s.DB.TunableSet(context.Background(), "fish_bait_rules_enabled", value, "test"); err != nil {
		t.Fatal(err)
	}
	s.tunMu.Lock()
	s.tunAt = time.Time{}
	s.tunMu.Unlock()
}

// TestSeedBaitRuleTestDisablesGrading 守住 seedBaitRuleTest 的核心约定：
// 食性分级默认关闭。这个约定没有编译期保障，一旦 seedBaitRuleTest 少设阈值、
// 或有人为了"方便"把某一项改回正数，全部 33 处调用点都会静默漂移到分级开启态，
// 却不会有任何用例变红——这正是本用例存在的意义。
func TestSeedBaitRuleTestDisablesGrading(t *testing.T) {
	s, _ := seedBaitRuleTest(t)
	// 走 tunableF 而不是直接读 tunCache：必须验证"重载之后仍然是 0"，
	// 否则缓存里写死 0、DB 里没有记录的写法会蒙混过关。
	strong := s.tunableF("bait_share_strong", 5)
	medium := s.tunableF("bait_share_medium", 1)
	tail := s.tunableF("bait_share_tail", 0.2)
	if strong != 0 || medium != 0 || tail != 0 {
		t.Fatalf("seedBaitRuleTest 未关闭食性分级: strong=%g medium=%g tail=%g（应全为 0）", strong, medium, tail)
	}
	// 再触发一次强制重载，确认取值来自 DB 而非残留缓存。
	s.tunMu.Lock()
	s.tunAt = time.Time{}
	s.tunMu.Unlock()
	if got := s.tunableF("bait_share_strong", 5); got != 0 {
		t.Fatalf("强制重载后分级仍非关闭态: strong=%g", got)
	}
}

func TestFishBaitSwitchFiltersAndRestoresLegacy(t *testing.T) {
	s, db := seedBaitRuleTest(t)
	if err := db.TunableSet(context.Background(), "bait_pref_scale", "0", "test"); err != nil {
		t.Fatal(err)
	}
	// 默认及关闭后仍允许旧流程回退。
	if s.rollFish("unknown-map", "") == nil {
		t.Fatal("legacy fallback changed")
	}
	setBaitRuleSwitch(t, s, "1")
	for _, bait := range []string{"", "missing", "rule_lure"} {
		if f := s.rollFish("level_900_rules", bait); f != nil {
			t.Fatalf("unsupported bait %q produced %s", bait, f.Species)
		}
	}
	for range 32 {
		if f := s.rollFish("level_900_rules", "rule_worm"); f == nil || (f.Species != "c.roach" && f.Species != "frog") {
			t.Fatalf("wrong fish: %+v", f)
		}
	}
	if s.rollFish("unknown-map", "rule_worm") == nil {
		t.Fatal("bait-only rules must retain water-wide fallback")
	}
	// 实钓证据可补充未列出的搭配，但不能绕过明确不吃拟饵的规则。
	for _, bait := range []string{"rule_lure", "rule_other"} {
		if _, err := db.SQL.Exec(`INSERT INTO companion_bait_fish(bait_id,fish_key,tier,evidence) VALUES(?,'c.roach',1,1)`, bait); err != nil {
			t.Fatal(err)
		}
	}
	if s.rollFish("level_900_rules", "rule_lure") == nil {
		t.Fatal("lure should be reachable after official-share correction")
	}
	if f := s.rollFish("level_900_rules", "rule_other"); f == nil {
		t.Fatalf("evidence ignored: %+v", f)
	}
	for _, q := range []string{
		`INSERT INTO loc_alias(alias,loc) VALUES('level_901_rules','rules-added')`,
		`INSERT INTO loc_wiki_fish(loc,fish_key,fish_zh) VALUES('rules-added','frog','青蛙'),('rules-added','c.carp','金鲫')`,
		`INSERT INTO fish_weight_override(loc,fish_key,weight,enabled,updated_by,updated_ts) VALUES('rules-added','c.carp',1,1,'test',0)`,
	} {
		if _, err := db.SQL.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if s.rollFish("level_901_rules", "rule_lure") != nil {
		t.Fatal("added fish bypassed global exclusions")
	}
	if _, err := db.SQL.Exec(`INSERT INTO fish_weight_override(loc,fish_key,weight,enabled,updated_by,updated_ts) VALUES('rules-test','c.roach',0,0,'test',0),('rules-test','frog',0,0,'test',0)`); err != nil {
		t.Fatal(err)
	}
	if s.rollFish("level_900_rules", "rule_worm") != nil {
		t.Fatal("all-disabled fish were restored")
	}
	setBaitRuleSwitch(t, s, "0")
	if s.rollFish("unknown-map", "") == nil {
		t.Fatal("switch did not restore legacy")
	}
}

func TestFishBaitNoCandidateTimerAndHotReload(t *testing.T) {
	s, db := seedBaitRuleTest(t)
	// 先读入旧缓存，再走管理指令刷新，验证真实的热更新路径。
	if s.tunableF("fish_bait_rules_enabled", 0) != 0 {
		t.Fatal("unexpected default")
	}
	if err := db.TunableSet(context.Background(), "fish_bait_rules_enabled", "1", "test"); err != nil {
		t.Fatal(err)
	}
	s.execAdminCmd(&AdminCommand{Op: "reload_tunables"})
	if s.tunableF("fish_bait_rules_enabled", 0) != 1 {
		t.Fatal("hot reload failed")
	}
	sess := registerBiteTestSession(t, s, 901, nil)
	st := s.stateFor(sess.Userid)
	st.mu.Lock()
	st.CastActive, st.InWater = true, true
	st.Loc, st.Bait = "level_900_rules", "rule_lure"
	st.CastTs = time.Now().Add(-time.Minute)
	st.mu.Unlock()
	s.onBiteTimer(sess.Userid)
	st.mu.Lock()
	defer st.mu.Unlock()
	defer st.cancelBiteTimerLocked()
	if st.Resolved || st.Pending != nil || st.PushSent || st.biteTimer == nil {
		t.Fatalf("no-candidate state: resolved=%v pending=%v pushed=%v", st.Resolved, st.Pending, st.PushSent)
	}
}

func TestSwordfishRollRespectsSeaGuideLocation(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	// 隔离 00117 内置 fish_paint：本用例只验证 fish_weight_override 下的剑鱼筛选。
	if _, err := db.SQL.Exec(`DELETE FROM fish_paint`); err != nil {
		t.Fatal(err)
	}
	setBaitRuleSwitch(t, s, "1")
	// 复现岸边实钓时的全图名册：只启用剑鱼，地点和拟饵须继续筛选。
	if _, err := db.SQL.Exec(`INSERT INTO fish_weight_override(loc,fish_key,weight,enabled,updated_by,updated_ts)
		SELECT loc,fish_key,CASE fish_key WHEN 'x_gladius' THEN 1.63 ELSE 0 END,
		       fish_key='x_gladius','test',0
		FROM loc_wiki_fish WHERE loc='挪威海'`); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GODEBUG", "randseednop=0")
	t.Run("缺少本竿落点时区域条件保持中性", func(t *testing.T) {
		var log bytes.Buffer
		original := s.log
		s.log = slog.New(slog.NewTextHandler(&log, nil))
		t.Cleanup(func() { s.log = original })
		sess := registerBiteTestSession(t, s, 901, nil)
		st := s.stateFor(sess.Userid)
		st.mu.Lock()
		st.CastActive, st.InWater, st.HasPos = true, true, true
		st.PosX, st.PosZ = 3282, -925
		st.Loc, st.Bait, st.RigType = "loc12_252", "pilkerlures_2658", 50
		st.CastTs = time.Now().Add(-time.Minute)
		st.mu.Unlock()
		rand.Seed(1)
		s.onBiteTimer(sess.Userid)
		st.mu.Lock()
		defer st.mu.Unlock()
		st.cancelBiteTimerLocked()
		if st.Pending == nil || st.Pending.Species != "x_gladius" ||
			!strings.Contains(log.String(), "海图区号=未知 攻略标深=未知") ||
			strings.Contains(log.String(), "空因=饵料规则（strict）") || strings.Contains(log.String(), "x=3282") {
			t.Fatalf("仅人物位于80米钓点时应保持区域条件中性，且不能借用人物坐标：%s", log.String())
		}
	})
	for _, exact := range []string{"0", "1"} {
		setWeatherTestTunable(t, s, "bait_exact_only", exact)
		for _, p := range []struct {
			loc  string
			x, z float64
			want bool
		}{{"loc12_15", 272, 769, false}, {"loc12_264", 384, -290, false},
			{"loc12_95", 3921, 1182, true}, {"loc12_252", 3282, -925, true},
			{"loc12_95", 4258, 6, false}, {"loc12_170", 3282, -925, true},
			{"loc12_94", 3577.362, 1090.034, true}} {
			t.Run(p.loc+"/exact="+exact, func(t *testing.T) {
				rand.Seed(1)
				c := fishRollContext{
					hasPos: true, x: p.x, z: p.z, rigType: 50, lureMask: 0x400,
					forRig: true, biteRoll: func() float64 { return 0 }, now: time.Unix(1795397878, 0),
				}
				f := s.rollFishWithRules(p.loc, "pilkerlures_2658", 0, neutralFishingSkillBonus(), c)
				if (f != nil) != p.want || (f != nil && f.Species != "x_gladius") {
					t.Fatalf("落点 (%.0f,%.0f) 应派剑鱼=%t，实际=%+v", p.x, p.z, p.want, f)
				}
			})
		}
	}
	t.Run("岸边和75米浅滩实钓设置", func(t *testing.T) {
		setWeatherTestTunable(t, s, "bait_exact_only", "0")
		for _, key := range []string{"bite_gate_enabled", "fish_ecology_enabled", "fish_weather_enabled", "fish_distribution_enabled", "happy_hour_enabled"} {
			setWeatherTestTunable(t, s, key, "1")
		}
		for _, pity := range []bool{false, true} {
			c := fishRollContext{
				x: 272, z: 769, hasPos: true, rigType: 50, lureLayer: .91, lureMask: 0x400000,
				forRig: true, pityEnv: pity, now: time.Date(2026, 11, 23, 4, 26, 50, 0, time.UTC),
				biteRoll: func() float64 { return 0 }, audit: &fishRollAudit{},
			}
			f := s.rollFishWithRules("loc12_15", "pilkerlures_2658", 0, neutralFishingSkillBonus(), c)
			if f != nil || c.audit.emptyReason != "饵料规则（strict）" {
				t.Errorf("岸边保底=%t，鱼=%+v，空因=%s", pity, f, c.audit.emptyReason)
			}
			c.x, c.z = 3577.362, 1090.034
			c.now = time.Date(2026, 11, 23, 5, 17, 11, 0, time.UTC)
			c.lureMask, c.onBoat, c.boatKnown = 0x400, true, true
			f = s.rollFishWithRules("loc12_94", "pilkerlures_2658", 0, neutralFishingSkillBonus(), c)
			if f == nil || f.Species != "x_gladius" {
				t.Errorf("75米浅滩保底=%t，鱼=%+v，空因=%s", pity, f, c.audit.emptyReason)
			}
		}
	})
}

func TestSeaBaitEmptyRollLogsChartAndRosterZone(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	setBaitRuleSwitch(t, s, "1")
	saveZoneForTest(t, db, store.FishZone{
		Loc: "挪威海", Name: "试钓区", Kind: "sea_zone", SeaZones: []int64{15, 75}, Mode: "exclusive", Enabled: true,
		Fish: []store.FishZoneFish{
			{FishKey: "x_gladius", Weight: 1, Enabled: true},
			{FishKey: "lamna_n", Weight: 1, Enabled: true},
		},
	})
	// 管理员明确把这两种鱼限制在声呐 75 号区，15 号区因此产生规则空轮。
	for _, fish := range []string{"剑鱼", "鼠鲨"} {
		ov := store.FishBaitOverride{
			FishZh: fish, Allow: []string{"Pilker №2-800 RD"}, Condition: "声呐75区", Enabled: true,
		}
		if err := db.SaveFishBaitOverride(t.Context(), ov, "test"); err != nil {
			t.Fatal(err)
		}
	}
	const bait = "pilkerlures_2658"
	control := fishRollContext{loc: "loc12_15", x: 1046, z: 44, hasPos: true, baits: []string{bait}, rigType: 50}
	s.prepareFishRollRuntime(context.Background(), &control, "挪威海")
	matched, _ := s.filterFishBaitSet("挪威海", control.baits, []string{"x_gladius", "lamna_n"}, []float64{1, 1}, time.Now(), control)
	if !slices.Contains(matched, "x_gladius") {
		t.Fatalf("75号区的 Pilker 应当保留剑鱼，候选为 %v", matched)
	}

	var log bytes.Buffer
	s.log = slog.New(slog.NewTextHandler(&log, nil))
	sess := registerBiteTestSession(t, s, 901, nil)
	st := s.stateFor(sess.Userid)
	st.mu.Lock()
	st.CastActive, st.InWater, st.HasCastPos = true, true, true
	st.CastPosX, st.CastPosZ = 272, 767
	st.HasPos, st.PosX, st.PosZ = true, 1046, 44
	st.Loc, st.Bait, st.RigType = "loc12_75", bait, 50
	st.CastTs = time.Now().Add(-time.Minute)
	st.mu.Unlock()
	// 固定首轮鱼口掷骰，使计时器进入真实判鱼链。
	t.Setenv("GODEBUG", "randseednop=0")
	rand.Seed(1)
	s.onBiteTimer(sess.Userid)
	st.mu.Lock()
	st.cancelBiteTimerLocked()
	st.mu.Unlock()
	for _, field := range []string{"空因=饵料规则（strict）", "场景=loc12_75", "网格=挪威海/6/19", "海图区号=15", "攻略标深=12 ", "名册区域=试钓区（exclusive）"} {
		if !strings.Contains(log.String(), field) {
			t.Errorf("空轮日志缺少 %q：%s", field, log.String())
		}
	}
}

func TestFishBaitRulesWithReadOnlyStaticAndExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "existing.db")
	legacy, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := legacy.Migrate(); err != nil {
		t.Fatal(err)
	}
	if err := legacy.TunableSet(context.Background(), "xp_gain", "1.25", "legacy"); err != nil {
		t.Fatal(err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatal(err)
	}
	for attempt := range 2 {
		db, err := store.OpenWithStatic(path, filepath.Join("..", "..", "server_data", "static.sqlite3"))
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Migrate(); err != nil {
			db.Close()
			t.Fatal(err)
		}
		s := NewServer(config.Game{Tunnel: config.Tunnel{PSK: "rules-runtime"}}, logging.Discard(), nil)
		s.SetDB(db)
		if attempt == 0 {
			setBaitRuleSwitch(t, s, "1")
		}
		if s.tunableF("fish_bait_rules_enabled", 0) != 1 || s.tunableF("xp_gain", 0) != 1.25 {
			db.Close()
			t.Fatal("restart lost tunables")
		}
		// 本地已有 1275 条证据的搭配，附件未列出也可生效。
		keys, _ := s.filterFishBaits("惟有诺克河", "muckworm", []string{"c_nase"}, []float64{1})
		if len(keys) != 1 {
			db.Close()
			t.Fatal("read-only evidence not applied")
		}
		keys, _ = s.filterFishBaits("克马羚诺也湖", "spinnerbaits_1244", []string{"c.carp"}, []float64{1})
		if len(keys) != 0 {
			db.Close()
			t.Fatal("read-only rule exclusion ignored")
		}
		if f := s.rollFish("level_009_ahtuba", "worm_01"); f == nil {
			db.Close()
			t.Fatal("real map and bait returned no fish")
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFishBaitGuideConditionsParseChartAndMotion(t *testing.T) {
	wrasse := fishBaitRules[ruleName("皱鳃鲨")]
	if wrasse.chartAny || len(wrasse.chartZones) != 1 || wrasse.chartZones[0] != 120 {
		t.Fatalf("皱鳃鲨海图条件 zones=%v any=%v", wrasse.chartZones, wrasse.chartAny)
	}
	tuna := fishBaitRules[ruleName("北方蓝鳍金枪鱼")]
	if len(tuna.chartZones) != 2 || tuna.chartZones[0] != 75 || tuna.chartZones[1] != 80 {
		t.Fatalf("金枪鱼海图条件 zones=%v", tuna.chartZones)
	}
	haddock := fishBaitRules[ruleName("大西洋鳕")]
	if !haddock.chartAny || len(haddock.chartZones) != 0 {
		t.Fatalf("大西洋鳕应只要求在海图上: zones=%v any=%v", haddock.chartZones, haddock.chartAny)
	}
	nase := fishBaitRules[ruleName("大鼻软口鱼")]
	if !nase.needDrift {
		t.Fatal("大鼻软口鱼应要求顺水漂流")
	}
	salmon := fishBaitRules[ruleName("大西洋鲑鱼")]
	if !salmon.needMotion || salmon.needJig || !salmon.needBoat {
		t.Fatalf("大西洋鲑鱼动作条件 jig=%v motion=%v boat=%v", salmon.needJig, salmon.needMotion, salmon.needBoat)
	}
	if catfishRule := fishBaitRules[ruleName("花鲶")]; catfishRule.needBoat {
		t.Fatal("花鲶的“已上船”属于二选一分支，不该单独作为条件")
	}
	catfish := fishBaitRules[ruleName("花鲶")]
	if !catfish.jigOrMotion || catfish.needJig || catfish.needMotion {
		t.Fatalf("花鲶应是 jig 或水动的二选一: %+v", catfish)
	}
}

func TestRuleConditionAllowsChartZoneAndMotionEvidence(t *testing.T) {
	inSea := func(zone int, known bool) fishRollContext {
		return fishRollContext{runtime: &fishRollRuntime{chartKnown: true, zone: zone, zoneKnown: known}}
	}
	zoneRule := fishBaitRule{chartZones: []int{75, 80}}
	s, _ := newStaticRigTestServer(t)
	for _, tc := range []struct {
		name, scene string
		x, z        float64
		want        bool
	}{
		{"海图75标注", "loc12_95", 3921, 1182, true},
		{"海图80标注", "loc12_252", 3282, -925, true},
		{"海图120标注", "loc12_170", 4258, 6, false},
		{"同一声呐水域的其他采样格", "loc12_170", 4235, 6, false},
		{"80米斜线内距数字超过20米", "loc12_252", 3310, -925, true},
		{"80米斜线外仍在同一声呐网格", "loc12_252", 3440, -1085, false},
		{"场景包含75米标注但饵落在120米处", "loc12_95", 4258, 6, false},
		{"场景未覆盖80米标注但饵落在80米处", "loc12_170", 3282, -925, true},
	} {
		c := fishRollContext{loc: tc.scene, x: tc.x, z: tc.z, hasPos: true}
		s.prepareFishRollRuntime(t.Context(), &c, "挪威海")
		if got := ruleConditionAllows(zoneRule, c); got != tc.want {
			t.Errorf("%s：海图75或80的前置条件 got=%t want=%t", tc.name, got, tc.want)
		}
	}
	for _, tc := range []struct {
		loc  string
		spot int
	}{
		{"loc12_15", 80}, {"loc12_170", 75}, {"loc12_252", 80},
		{"loc12_244", 41},
	} {
		c := fishRollContext{loc: tc.loc}
		s.prepareFishRollRuntime(t.Context(), &c, "挪威海")
		if got := ruleConditionAllows(fishBaitRule{chartZones: []int{tc.spot}}, c); !got {
			t.Errorf("仅上报 %s 时没有落点证据，%d米钓点条件应保持中性，得到 false", tc.loc, tc.spot)
		}
	}
	if !ruleConditionAllows(zoneRule, inSea(0, false)) || !ruleConditionAllows(fishBaitRule{sonarZones: []int{252}}, inSea(0, false)) {
		t.Fatal("缺少落点时限定标深或声呐区条件应保持中性")
	}
	if ruleConditionAllows(zoneRule, fishRollContext{runtime: &fishRollRuntime{chartKnown: true, guideKnown: true, guideSpot: 120}}) ||
		ruleConditionAllows(zoneRule, fishRollContext{runtime: &fishRollRuntime{chartKnown: true, guideKnown: true}}) {
		t.Fatal("已定位纸图但不在规则标深时应剔除")
	}
	if !ruleConditionAllows(zoneRule, inSea(95, true)) || ruleConditionAllows(fishBaitRule{sonarZones: []int{252}}, inSea(95, true)) {
		t.Fatal("纸图未定位时应按已有声呐证据处理，已定位的声呐区不匹配时应剔除")
	}
	offGrid := fishRollContext{loc: "loc12_95", x: 3921, z: 2093, hasPos: true}
	s.prepareFishRollRuntime(t.Context(), &offGrid, "挪威海")
	if !ruleConditionAllows(fishBaitRule{chartZones: []int{100}}, offGrid) || offGrid.runtime.zoneKnown {
		t.Fatal("声呐矩形外的已标定100米钓点应按饵落点命中，声呐区应为未知")
	}
	if ruleConditionAllows(zoneRule, fishRollContext{runtime: &fishRollRuntime{}}) {
		t.Fatal("不在海图上时不该放行带海图前置条件的鱼")
	}
	if !ruleConditionAllows(zoneRule, fishRollContext{}) {
		t.Fatal("没有地点证据时不该限制上鱼")
	}
	if !ruleConditionAllows(fishBaitRule{chartAny: true}, inSea(0, false)) {
		t.Fatal("“海图，区域不限”在有海图的地点应放行")
	}
	drift := fishBaitRule{needDrift: true}
	if !ruleConditionAllows(drift, fishRollContext{lureBait: true, lureMask: 0}) {
		t.Fatal("没有钓组动作上报时不该按顺流条件封鱼")
	}
	if !ruleConditionAllows(drift, fishRollContext{lureBait: true, lureMask: lureMotionDriftBit}) {
		t.Fatal("顺流移动应满足顺水漂流条件")
	}
	if ruleConditionAllows(drift, fishRollContext{lureBait: true, lureMask: 0x400}) {
		t.Fatal("已上报稳定收线且无顺流时不该放行顺水漂流条件")
	}
	either := fishBaitRule{jigOrMotion: true}
	if !ruleConditionAllows(either, fishRollContext{lureBait: true, lureMask: lureMotionJigBit, boatKnown: true, onBoat: false}) {
		t.Fatal("jig 阶梯应满足二选一条件")
	}
	if !ruleConditionAllows(either, fishRollContext{lureBait: true, lureMask: 0x400}) {
		t.Fatal("饵在水中运动应满足二选一条件")
	}
	if ruleConditionAllows(either, fishRollContext{lureBait: true, lureMask: 0x400, boatKnown: true, onBoat: false}) {
		t.Fatal("水动分支在确认不在船上时不该放行")
	}
	if ruleConditionAllows(either, fishRollContext{lureBait: true, lureMask: 0x200}) {
		t.Fatal("水层静置既不 jig 也不水动，不该放行")
	}
	boatRule := fishBaitRule{needBoat: true}
	if !ruleConditionAllows(boatRule, fishRollContext{boatKnown: true, onBoat: false}) {
		t.Fatal("天然饵不该被拟饵专用的船条件封口")
	}
	if ruleConditionAllows(boatRule, fishRollContext{lureBait: true, boatKnown: true, onBoat: false}) {
		t.Fatal("拟饵在确认不在船上时不该放行")
	}
	if !ruleConditionAllows(boatRule, fishRollContext{lureBait: true, boatKnown: true, onBoat: true}) {
		t.Fatal("拟饵在确认在船上时应放行")
	}
}
