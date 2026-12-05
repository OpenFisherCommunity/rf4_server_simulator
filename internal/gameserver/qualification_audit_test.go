package gameserver

import (
	"slices"
	"strconv"
	"testing"
	"time"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// 期望取自客户端 4.0.25034 的 5007，而非中文任务文案的概括。
func TestQualificationMarineReferenceConditions(t *testing.T) {
	cases := []struct {
		id   int64
		ev   qualificationEvent
		want bool
	}{
		{8202, qualificationEvent{RigType: 52, Species: "atl_cod"}, true},
		{8202, qualificationEvent{RigType: 50, Species: "atl_cod"}, false},
		{8302, qualificationEvent{RigType: 58, Species: "turbot", Grade: 3}, true},
		{8302, qualificationEvent{RigType: 58, Species: "atl_cod", Grade: 3}, false},
		{8402, qualificationEvent{RigType: 50, Species: "p_zubatka", Grade: 3}, true},
		{8403, qualificationEvent{RigType: 57, Species: "sebastes_n", Grade: 3}, true},
		{8403, qualificationEvent{RigType: 57, Species: "sebastes_m", Grade: 3}, true},
		{8601, qualificationEvent{RigType: 50, Species: "halibut_b", Grade: 3}, true},
		{8603, qualificationEvent{RigType: 50, Rarity: 1, Grade: 2}, false},
		{8603, qualificationEvent{RigType: 50, Rarity: 1, Grade: 3}, true},
	}
	for _, tc := range cases {
		for _, rule := range qualificationRules {
			if rule.ID != tc.id {
				continue
			}
			tc.ev.LocLevel, tc.ev.CatchGUID = evLocNorthSea, "reference-fish"
			if got := rule.Counted(tc.ev) != ""; got != tc.want {
				t.Errorf("rule %d event %+v: counted=%v want=%v", tc.id, tc.ev, got, tc.want)
			}
		}
	}
}

func TestQualificationCarpNineBottomHairRigs(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	catch := func(rig int64) {
		t.Helper()
		s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: "hair-" + strconv.FormatInt(rig, 10),
			Species: "carp", RigType: rig, Grade: 3,
		})
	}
	catch(30) // 浮钓发丝不在任务的九种底部钓组中。
	for i, rig := range []int64{24, 25, 26, 27, 28, 29, 16, 32, 34} {
		catch(rig)
		catch(rig)
		states, err := db.QualificationStates(t.Context(), sess.Userid)
		if err != nil {
			t.Fatal(err)
		}
		st := states[7502]
		if len(st.Counted) != i+1 || (st.CompletedTS > 0) != (i == 8) {
			t.Fatalf("rig %d: got %d/9 complete=%v", rig, len(st.Counted), st.CompletedTS > 0)
		}
	}
}

func TestQualificationEvent12301ExactBiteWindow(t *testing.T) {
	var rule qualificationRuleDef
	for _, r := range qualificationRules {
		if r.ID == 12301 {
			rule = r
		}
	}
	ev := qualificationEvent{CatchGUID: "night-fish", LocLevel: evLocSevDon, WeightG: 3001, IsNight: true}
	if rule.Counted(ev) != "" {
		t.Fatal("legacy snapshot without precise bite time must not use settlement time")
	}
	for _, hour := range []int64{19, 22, 23, 0, 3, 4, 5} {
		ev.BiteUnix = worldDayEpochUnix + 3600 + hour*realSecPerGameHour
		if got, want := rule.Counted(ev) != "", hour >= 23 || hour < 4; got != want {
			t.Errorf("hour %d: counted=%v want=%v", hour, got, want)
		}
	}
	copy := rolledFishFromStore(rolledFishToStore(&RolledFish{BiteUnix: ev.BiteUnix}))
	if copy.BiteUnix != ev.BiteUnix {
		t.Fatal("precise bite time lost on persistence roundtrip")
	}
}

func TestQualificationEventScopeStopsInactiveProgress(t *testing.T) {
	for _, tc := range []struct {
		name          string
		on            bool
		branches      string
		expired, want bool
	}{
		{"off", false, "19", false, false},
		{"other-branch", true, "9", false, false},
		{"expired", true, "19", true, false},
		{"active", true, "19", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := eventTestServerBranches(t, false, tc.on, tc.branches)
			if err := s.DB.Migrate(); err != nil {
				t.Fatal(err)
			}
			end := time.Now().Unix() + 3600
			if tc.expired {
				end = time.Now().Unix() - 1
			}
			s.tunMu.Lock()
			s.tunCache[eventEndKey] = float64(end)
			s.tunMu.Unlock()
			sess := newProbeSess(s)
			ev := qualificationEvent{Kind: qevFishLanded, CatchGUID: "event-scope", Species: "gudgeon", WeightG: 80, LocLevel: evLocVyunok}
			changed := s.evaluateQualifications(&Ctx{Sess: sess, Log: logging.Discard()}, ev)
			if got := changed[19002].CompletedTS > 0; got != tc.want {
				t.Fatalf("completed=%v want=%v", got, tc.want)
			}
			if len(changed[1001].Counted) != 1 {
				t.Fatal("event switch must not stop permanent qualifications")
			}
		})
	}
}

func TestQualificationEventAlternativesDoNotMix(t *testing.T) {
	s := eventTestServerBranches(t, false, true, "20")
	if err := s.DB.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	catch := func(guid, species string, grade, rarity int64) {
		t.Helper()
		s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: guid, Species: species,
			Grade: grade, Rarity: rarity, RodPower: "UL",
		})
	}
	catch("trophy-1", "ordinary", 3, 0)
	catch("rare-1", "rare-a", 2, 1)
	catch("rare-repeat", "rare-a", 2, 1)
	states, err := s.DB.QualificationStates(t.Context(), sess.Userid)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{20602, 20603} {
		if len(states[id].Counted) != 1 || states[id].CompletedTS != 0 {
			t.Fatalf("rule %d must not combine one trophy with one rare species: %+v", id, states[id])
		}
	}
	// 下次事件从持久化证据恢复：第二种罕见鱼无需达到星。
	catch("rare-2", "rare-b", 1, 2)
	states, err = s.DB.QualificationStates(t.Context(), sess.Userid)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{20602, 20603} {
		if len(states[id].Counted) != 2 || states[id].CompletedTS == 0 {
			t.Fatalf("rule %d must complete on two distinct rare species: %+v", id, states[id])
		}
	}
	if changed := s.evaluateQualifications(ctx, qualificationEvent{Kind: qevFishLanded, Species: "rare-b", CatchGUID: "rare-2", Rarity: 2, RodPower: "UL"}); changed[20602].RuleID != 0 {
		t.Fatal("completed alternative must not emit repeated progress")
	}
}

// 走完整 14/4，证明额外鱼不仅落库，还把最终资格计数放进客户端响应。
func TestQualificationMarineExtrasSettleAndDeliverProgress(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	defer db.Close()
	sess := newProbeSess(s)
	uid := sess.Userid
	if _, err := db.EnsureProfile(t.Context(), uid); err != nil {
		t.Fatal(err)
	}
	rod, err := s.CreateItem(t.Context(), uid, "boatr_10222_SBH80_100", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	if !s.rigSetType(t.Context(), uid, rod.GUID, 59) {
		t.Fatal("marine rig setup failed")
	}
	fish := make([]*RolledFish, 3)
	for i := range fish {
		fish[i] = &RolledFish{
			FishGUID: qualificationCountedGUID("multi-qualification-" + strconv.Itoa(i)),
			Species:  "atl_cod", Grade: 3, WeightG: 10000,
			LocLevel: evLocNorthSea, BaitsKnown: true,
		}
	}
	fish[0].GearGUID = rod.GUID
	st := s.selectFishingRod(uid, rod.GUID)
	st.mu.Lock()
	st.GearGuid, st.RigType, st.Hooked = rod.GUID, 59, true
	st.Pending, st.Extra = fish[0], fish[1:]
	st.mu.Unlock()
	body, ok := s.fishingEndSettle(&Ctx{Sess: sess, Main: 14, Sub: 4, CallID: 1, ExpectResponse: true, Log: logging.Discard()})
	if !ok {
		t.Fatal("14/4 not handled")
	}
	root, _, err := proto.DecodeValue(body, 0, wiregen.Table())
	if err != nil {
		t.Fatal(err)
	}
	states, err := db.QualificationStates(t.Context(), uid)
	if err != nil {
		t.Fatal(err)
	}
	if len(states[8502].Counted) != 3 || states[8502].CompletedTS == 0 {
		t.Fatalf("three same-species fish must complete 8502: %+v", states[8502])
	}
	assertResponse := func(root *proto.Value) {
		t.Helper()
		for _, counter := range root.Field(3).Val.Field(2).Val.Items {
			id := counter.Field(0)
			if id.U32() == 8502 {
				if len(counter.Field(1).Val.Items) != 3 || *counter.Field(2).Num == 0 {
					t.Fatal("14/4 must deliver final 3/3 progress, not main-fish-only 1/3")
				}
				return
			}
		}
		t.Fatal("14/4 response missing 8502 counter")
	}
	assertResponse(root)
	body, ok = s.fishingEndSettle(&Ctx{Sess: sess, Main: 14, Sub: 4, CallID: 2, ExpectResponse: true, Log: logging.Discard()})
	if !ok {
		t.Fatal("14/4 retry not handled")
	}
	root, _, err = proto.DecodeValue(body, 0, wiregen.Table())
	if err != nil {
		t.Fatal(err)
	}
	assertResponse(root)
	states, err = db.QualificationStates(t.Context(), uid)
	if err != nil || len(states[8502].Counted) != 3 {
		t.Fatalf("14/4 retry changed counted fish: %+v err=%v", states[8502], err)
	}
}

// 5603「用竞赛竿+钓组钓名单内鱼种 32kg 以上」：面板列出的 17 种鲤鱼变种必须都能计数，
// 而名单外的普通鲤鱼 carp 不能计数。改前服务端只判 carp —— 面板列出的鱼一条都不认，
// 反而算进名单里没有的鱼，任务永远做不完。
func TestQualificationMatchRodCarpSpeciesFollowsWireList(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	state := func() (int, float64) {
		t.Helper()
		states, err := db.QualificationStates(t.Context(), sess.Userid)
		if err != nil {
			t.Fatal(err)
		}
		return len(states[5603].Counted), states[5603].CompletedTS
	}
	catch := func(guid, species string, weightG int64) map[int64]store.QualificationState {
		t.Helper()
		return s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: guid, Species: species,
			WeightG: weightG, RigType: 21, RodType: rodTypeMatch,
		})
	}

	// 名单外的普通鲤鱼不计（32kg 也满足重量）。
	catch("carp-1", "carp", 33000)
	if n, ts := state(); n != 0 || ts != 0 {
		t.Fatalf("5603 不应把名单外的普通鲤鱼算进去，实得 %d/%g", n, ts)
	}
	// 名单内鱼种但不足 32kg 不计。
	catch("din-1", "din_n_carp", 31999)
	if n, _ := state(); n != 0 {
		t.Fatalf("5603 不足 32kg 不应计数，实得 %d", n)
	}
	// 名单内的「C2超级怪胎」与竞赛钓组满足重量即完成。
	if ch := catch("freaks-1", "s_freaks", 32000); ch[5603].CompletedTS == 0 {
		t.Fatalf("5603 名单内 32kg 鱼应完成，实得 %+v", ch[5603])
	}
	if n, ts := state(); n != 1 || ts == 0 {
		t.Fatalf("5603 应为 1/已完成，实得 %d/%g", n, ts)
	}
}

// matchRodCarpKeys 是 5007 的判定投影，逐项锁定顺序与内容，防止后续静态表更新后再次漂移。
func TestQualificationMatchRodCarpSpeciesMatchesWireRule(t *testing.T) {
	want := qualificationRuleWireByID[5603].F16
	if !slices.Equal(matchRodCarpKeys, want) {
		t.Fatalf("5603 服务端鱼种名单与 5007 不一致:\nserver=%v\nwire=%v", matchRodCarpKeys, want)
	}
}

// 3503/5303/7603 的鱼种名单同样按 5007.Idx16 补齐：
// 3503 公告写「任何哲罗鱼」含贝加尔白鲑 b_omul；5303 写「欧鳊或东方欧鳊」；
// 7603 文案列举的 5 种鲤里含丁克斯带形鲤 din_l_carp。
func TestQualificationCarpAndBreamListsFollowWireRules(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	state := func(id int64) (int, float64) {
		t.Helper()
		states, err := db.QualificationStates(t.Context(), sess.Userid)
		if err != nil {
			t.Fatal(err)
		}
		return len(states[id].Counted), states[id].CompletedTS
	}
	seq := 0
	catch := func(ev qualificationEvent) {
		t.Helper()
		seq++
		ev.Kind = qevFishLanded
		if ev.CatchGUID == "" {
			ev.CatchGUID = qualificationCountedGUID("wire-list-" + strconv.Itoa(seq))
		}
		s.evaluateQualifications(ctx, ev)
	}

	// 3503：超轻竿钓到的贝加尔白鲑奖杯个体。
	catch(qualificationEvent{Species: "b_omul", RodPower: "UL", Grade: 3})
	if n, ts := state(3503); n != 1 || ts == 0 {
		t.Fatalf("3503 应计入贝加尔白鲑，实得 %d/%g", n, ts)
	}
	// 5303：顺流钓到的东方欧鳊奖杯个体。
	catch(qualificationEvent{Species: "e_bream", Drift: true, Grade: 3, RodType: rodTypeMatch})
	if n, ts := state(5303); n != 1 || ts == 0 {
		t.Fatalf("5303 应计入东方欧鳊，实得 %d/%g", n, ts)
	}
	// 7603：名单 + 奖杯档。5007 F12=[3,4] 与文案 trophy 都要求奖杯个体。
	catch(qualificationEvent{Species: "n_carp", Grade: 2})
	if n, _ := state(7603); n != 0 {
		t.Fatalf("7603 未达标个体不应计数，实得 %d", n)
	}
	for _, species := range []string{"n_carp", "r_carp", "l_carp", "m_carp_red"} {
		catch(qualificationEvent{Species: species, Grade: 3})
	}
	if n, _ := state(7603); n != 4 {
		t.Fatalf("7603 四种奖杯鲤后应为 4，实得 %d", n)
	}
	catch(qualificationEvent{Species: "din_l_carp", Grade: 3})
	if n, ts := state(7603); n != 5 || ts == 0 {
		t.Fatalf("7603 丁克斯带形鲤应作为第 5 种完成，实得 %d/%g", n, ts)
	}
}

// 分支 7「任何发丝钓组」的名单必须与 5007.Idx9 一致。
// 旧实现把 BottomMethod(16) 与浮钓 PopUp(31) 弄反了：按面板用 16 号发丝钓组钓的鱼
// 不计数，而面板没写的 31 反而计数，玩家按面板做任务会白钓。
func TestQualificationHairRigTypesFollowWire(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	land := func(guid, species string, rig int64) map[int64]store.QualificationState {
		t.Helper()
		return s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: guid, Species: species, RigType: rig,
		})
	}

	// 5603 之外再验 7001：16 号发丝钓组必须计数。
	if ch := land("hair16", "carp", 16); ch[7001].RuleID == 0 {
		t.Fatal("7001 应计入 BottomMethod(16) 发丝钓组")
	}
	// 31 是浮钓 PopUp，不在 5007 名单里，不应计数。
	before, _ := db.QualificationStates(t.Context(), sess.Userid)
	n := len(before[7001].Counted)
	land("hair31", "tench", 31)
	after, _ := db.QualificationStates(t.Context(), sess.Userid)
	if len(after[7001].Counted) != n {
		t.Fatalf("7001 不应计入 31 号浮钓 PopUp，实得 %d -> %d", n, len(after[7001].Counted))
	}

	// 5007 名单里的每个发丝钓组都必须被「任何发丝钓组」放行。
	// 7001 按鱼种去重且已封顶、7003 的 1 尾即完成，都不能逐钓组重复计数，
	// 因此直接校验判定侧的钓组白名单与 5007 完全一致。
	want := map[int64]bool{16: true, 24: true, 25: true, 26: true, 27: true,
		28: true, 29: true, 30: true, 32: true, 34: true}
	got := make(map[int64]bool, len(hairRigTypes))
	for _, rig := range hairRigTypes {
		got[rig] = true
	}
	if len(got) != len(want) {
		t.Fatalf("hairRigTypes 数量=%d，5007 为 %d", len(got), len(want))
	}
	for rig := range want {
		if !got[rig] {
			t.Fatalf("hairRigTypes 缺少 5007 里的钓组 %d", rig)
		}
	}
	for rig := range got {
		if !want[rig] {
			t.Fatalf("hairRigTypes 含有 5007 没有的钓组 %d", rig)
		}
	}
}

// 5501 文案写 Hair Rig，5007 只给浮钓发丝(30)；31 浮钓 PopUp 不计。
// 2601「除维基外的汲钩钓组」在 5007 里含 Sbirolino 软饵(20)，服务端必须一并接受。
func TestQualificationRigListsFollowWire(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	land := func(guid string, rig int64, grade int64) map[int64]store.QualificationState {
		t.Helper()
		return s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: guid, Species: "perch",
			Grade: grade, RigType: rig, RodType: rodTypeMatch,
		})
	}

	// 5501：竞赛竿 + 浮钓发丝(30) 奖杯鱼计数；31 不计。
	if ch := land("5501-30", 30, 3); ch[5501].CompletedTS == 0 {
		t.Fatal("5501 应接受浮钓发丝钓组(30)")
	}
	if ch := land("5501-31", 31, 3); ch[5501].RuleID != 0 {
		t.Fatal("5501 不应接受 31 号浮钓 PopUp（5007 只列 30）")
	}

	// 2601：Sbirolino 软饵(20) 在 5007 名单内，奖杯鱼应计数。
	if ch := land("2601-20", 20, 3); ch[2601].RuleID == 0 {
		t.Fatal("2601 应接受 Sbirolino 软饵钓组(20)")
	}
	// 维基(11) 按文案显式排除。
	if ch := land("2601-11", 11, 3); ch[2601].RuleID != 0 {
		t.Fatal("2601 应排除维基钓组(11)")
	}
}

// 1301 文案与 5007 都写「至少四米深」（F20=4.0 米），服务端必须按 400cm 判；
// 旧值写成 300cm，会让 3 米抛投的鱼也计入。
func TestQualification1301DepthIsFourMeters(t *testing.T) {
	s, db := newDetachTestServer(t)
	if err := db.Migrate(); err != nil {
		t.Fatal(err)
	}
	sess := newProbeSess(s)
	ctx := &Ctx{Sess: sess, Log: logging.Discard()}
	land := func(guid string, depthCM int64) map[int64]store.QualificationState {
		t.Helper()
		return s.evaluateQualifications(ctx, qualificationEvent{
			Kind: qevFishLanded, CatchGUID: guid, Species: "perch",
			Grade: 3, Bait: "crank_probe", BaitCat: 17, DepthCM: depthCM,
		})
	}
	if ch := land("1301-300", 300); ch[1301].RuleID != 0 {
		t.Fatal("1301 不应接受 3 米深度（文案与 5007 均为至少 4 米）")
	}
	if ch := land("1301-400", 400); ch[1301].CompletedTS == 0 {
		t.Fatal("1301 应接受 4 米深度")
	}
}
