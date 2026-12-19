package gameserver

import (
	"testing"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
)

func TestHanditemSkillUnlockBothPages(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name          string
		float, bottom float64
		sling, cobra  uint32
	}{
		{"float only", 100, 0, 1, 1},
		{"bottom only", 17.6, 100, 1, 1},
		{"below both", 44.9, 44.9, 0, 0},
		{"sling", 45, 0, 1, 0},
		{"below cobra", 45, 84.9, 1, 0},
		{"cobra", 0, 85, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sharedSkillTestServer(t, 10)
			ctx := t.Context()
			for cat, pts := range map[int64]float64{1: tc.float, 3: tc.bottom} {
				if pts > 0 {
					if err := s.DB.AddSkillPoints(ctx, sharedSkillUID, cat, pts); err != nil {
						t.Fatal(err)
					}
				}
			}
			sess := &Session{ID: 1, Userid: sharedSkillUID, Srv: s}
			body, ok := (&handlerBox{srv: s, sess: sess, main: 5, sub: 1, tree: proto.Args524()}).invoke(t)
			if !ok {
				t.Fatal("5/1 未处理")
			}
			tree := decodeTreeValue(t, s, body)
			for _, page := range []struct {
				cat, sling, cobra int64
				points            float64
			}{{1, 530, 531, tc.float}, {3, 330, 331, tc.bottom}} {
				for _, cat := range []*proto.Value{skillCategoryForTest(t, tree, page.cat), s.buildSingleSkill312(ctx, sharedSkillUID, page.cat)} {
					if got := proto.F32FromBits(cat.Fields[1].U32()); got != float32(page.points) {
						t.Fatalf("cat=%d mastery=%g want %g", page.cat, got, page.points)
					}
					for node, want := range map[int64]uint32{page.sling: tc.sling, page.cobra: tc.cobra} {
						if got := u32Of(skillNodeForTest(t, cat, node).Field(6).Num); got != want {
							t.Errorf("node=%d unlocked=%d want %d", node, got, want)
						}
					}
				}
			}
		})
	}
}

func TestHanditemSkillLearnAndResetAcrossPages(t *testing.T) {
	t.Parallel()
	s := sharedSkillTestServer(t, 10)
	ctx := t.Context()
	sess := &Session{ID: 1, Userid: sharedSkillUID, Srv: s}
	if err := s.DB.AddSkillPoints(ctx, sharedSkillUID, 1, 45); err != nil {
		t.Fatal(err)
	}
	check := func(sub uint8, cat, node uint32, points uint64, sling, cobra int64) {
		t.Helper()
		args := proto.Args524(proto.U32(cat))
		if node != 0 {
			args = proto.Args524(proto.U32(cat), proto.U32(node))
		}
		body, ok := (&handlerBox{srv: s, sess: sess, main: 5, sub: sub, tree: args}).invoke(t)
		if !ok {
			t.Fatalf("5/%d 未处理", sub)
		}
		tree := decodeTreeValue(t, s, body)
		if got := treeAvailPoints(t, tree); got != points {
			t.Fatalf("5/%d cat=%d node=%d available=%d want %d", sub, cat, node, got, points)
		}
		for _, item := range []struct{ cat, node, rank int64 }{{1, 530, sling}, {3, 330, sling}, {1, 531, cobra}, {3, 331, cobra}} {
			page := skillCategoryForTest(t, tree, item.cat)
			if got := u32Of(skillNodeForTest(t, page, item.node).Field(3).Num); int64(got) != item.rank {
				t.Fatalf("node=%d rank=%d want %d", item.node, got, item.rank)
			}
		}
	}
	check(2, 3, 307, 9, 0, 0) // 其他水底技能仍按自己的熟练度解锁。
	check(2, 3, 331, 9, 0, 0)
	check(2, 3, 330, 8, 1, 0)
	check(2, 1, 530, 7, 2, 0)
	check(2, 3, 330, 6, 3, 0)
	check(2, 1, 530, 6, 3, 0)
	if err := s.DB.AddSkillPoints(ctx, sharedSkillUID, 3, 85); err != nil {
		t.Fatal(err)
	}
	check(2, 1, 531, 5, 3, 1)
	check(3, 1, 530, 8, 0, 1)
	check(3, 3, 330, 8, 0, 1)
	check(3, 3, 0, 9, 0, 0)
}

func TestHanditemSkillGearStaysWithItsCategory(t *testing.T) {
	t.Parallel()
	s := sharedSkillTestServer(t, 10)
	ctx := t.Context()
	rod, err := s.CreateItem(ctx, sharedSkillUID, "bolo_10073_BL600", "backpack", 1) // 浮子 +10%
	if err != nil {
		t.Fatal(err)
	}
	st := s.stateFor(sharedSkillUID)
	st.mu.Lock()
	st.GearGuid = rod.GUID
	st.mu.Unlock()
	if err := s.DB.AddSkillPoints(ctx, sharedSkillUID, 3, 40); err != nil {
		t.Fatal(err)
	}
	if ok, reason := s.skillLearn(ctx, sharedSkillUID, 3, 330); ok || reason != "locked" {
		t.Fatalf("浮子加成错误叠加到水底: %v %s", ok, reason)
	}
	if err := s.DB.AddSkillPoints(ctx, sharedSkillUID, 1, 35); err != nil {
		t.Fatal(err)
	}
	if ok, reason := s.skillLearn(ctx, sharedSkillUID, 3, 330); !ok {
		t.Fatalf("浮子 35+10 应能在水底页加点: %s", reason)
	}
	st.mu.Lock()
	st.GearGuid = ""
	st.mu.Unlock()
	node := skillNodeForTest(t, s.buildSingleSkill312(ctx, sharedSkillUID, 3), 330)
	if u32Of(node.Field(6).Num) != 0 || u32Of(node.Field(3).Num) != 1 {
		t.Fatal("放竿后应重新锁定且保留已投入的一级")
	}
}

func TestHanditemSkillRefreshOnCatch(t *testing.T) {
	t.Parallel()
	s := sharedSkillTestServer(t, 10)
	sess, received := progressNotificationSession(t, s, 1862)
	if err := s.DB.AddSkillPoints(t.Context(), sharedSkillUID, 1, 44.6); err != nil {
		t.Fatal(err)
	}
	s.randFloat = func() float64 { return 0 } // 每尾 +0.2%
	st := s.stateFor(sharedSkillUID)
	// 44.6 → 44.8 不推，44.8 → 45 补推一次，重放第二尾不再推送。
	for i, want := range []int{0, 1, 0} {
		if i < 2 {
			fish := &RolledFish{FishGUID: newFishGUID(), Species: "perch", Grade: 2, WeightG: 642, LengthM: .28}
			st.mu.Lock()
			st.Pending, st.Hooked, st.RigType = fish, true, 1
			st.mu.Unlock()
		}
		c := &Ctx{Sess: sess, Main: 14, Sub: 4, Log: logging.Discard()}
		if body, ok := s.fishingEndSettle(c); !ok || len(body) == 0 {
			t.Fatal("缺少结算响应")
		}
		for _, fn := range c.afterResponse {
			fn()
		}
		batch := progressNotificationBatch(t, sess, received)
		if got := progressNotificationCount(batch, 4); got != want {
			t.Fatalf("第 %d 次结算推送技能树 %d 次，期望 %d", i+1, got, want)
		}
		for _, env := range batch {
			if env.Main == 2 && env.Sub == 4 {
				tree := decodeTreeValue(t, s, env.Body).ArgItem(0)
				bottom := skillCategoryForTest(t, tree, 3)
				if u32Of(skillNodeForTest(t, bottom, 330).Field(6).Num) != 1 {
					t.Fatal("浮子达到 45% 时水底页弹弓未解锁")
				}
			}
		}
	}
	if got, err := s.DB.GetSkillPoints(t.Context(), sharedSkillUID, 1); err != nil || got != 45 {
		t.Fatalf("重放后浮子熟练度 %g，期望 45，err=%v", got, err)
	}
}

func TestHanditemSkillLinkPreservesCategoryEffects(t *testing.T) {
	t.Parallel()
	s := sharedSkillTestServer(t, 10)
	// 升级后再启动，水底节点的效果不能覆盖浮子页已有的独立配置。
	if _, err := s.DB.SQL.Exec(`UPDATE skill_fish_effect_def SET source='custom',per_level=0.02
		WHERE cat_id=1 AND node_id IN (530,531)`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ensureFishSkillEffects(t.Context()); err != nil {
		t.Fatal(err)
	}
	var kept int
	if err := s.DB.SQL.QueryRow(`SELECT COUNT(*) FROM skill_fish_effect_def WHERE cat_id=1
		AND node_id IN (530,531) AND source='custom' AND per_level=0.02`).Scan(&kept); err != nil || kept != 2 {
		t.Fatalf("浮子页保留的工具效果=%d want 2 err=%v", kept, err)
	}
}
