package gameserver

import (
	"testing"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
)

// 嘬饵否决的补排判据取扣饵完成后的实时状态。扣饵/14/15 期间本竿若已被别的
// 帧换鱼或收竿，入口快照已失效，不得再动当前竿状态或补排咬钩。
func TestFinishNibbleHookUsesLiveState(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableHookNibbleEnabled, "1")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	nibbled := &RolledFish{FishGUID: newFishGUID(), Species: "bream", BiteQuality: "nibble"}
	fresh := &RolledFish{FishGUID: newFishGUID(), Species: "carp", BiteQuality: "good"}

	st.mu.Lock()
	st.GearGuid = "rod-nibble-live"
	st.Loc = "lvl_004_05"
	st.Bait = "dough_garlic"
	st.CastActive = true
	st.InWater = true
	st.Pending = fresh
	st.PushSent = true
	st.Hooked = false
	st.Resolved = false
	st.pushing = nil
	st.mu.Unlock()

	finishNibbleHook(&Ctx{Sess: sess, Main: 14, Sub: 11, Log: logging.Discard()}, st, nibbled, st.GearGuid)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.Pending != fresh {
		t.Fatal("迟到嘬饵否决覆盖了扣饵期间推入的新鱼")
	}
	if st.biteTimer != nil || !st.BiteAt.IsZero() {
		t.Fatal("迟到嘬饵否决在新鱼在途时又补排了一次咬钩")
	}
	if st.CastActive != true || st.Resolved != false {
		t.Fatalf("补排判据应取实时状态，实得 castActive=%v resolved=%v", st.CastActive, st.Resolved)
	}
}

// 收竿后到达的迟到嘬饵确认不得把竿复活：CastActive 已是 false 时只清本鱼，不补排。
func TestFinishNibbleHookSkipsRescheduleAfterReelIn(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableHookNibbleEnabled, "1")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	fish := &RolledFish{FishGUID: newFishGUID(), Species: "bream", BiteQuality: "nibble"}
	st.mu.Lock()
	st.GearGuid = "rod-nibble-reeled"
	st.Loc = "lvl_004_05"
	st.Bait = "dough_garlic"
	st.CastActive = false
	st.InWater = false
	st.Pending = fish
	st.PushSent = true
	st.Hooked = false
	st.Resolved = false
	st.pushing = fish
	st.mu.Unlock()

	finishNibbleHook(&Ctx{Sess: sess, Main: 14, Sub: 11, Log: logging.Discard()}, st, fish, st.GearGuid)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.CastActive || st.biteTimer != nil || !st.BiteAt.IsZero() {
		t.Fatalf("收竿后被迟到嘬饵确认复活: castActive=%v timer=%v biteAt=%v",
			st.CastActive, st.biteTimer != nil, st.BiteAt)
	}
	if st.Pending != nil || st.pushing != nil {
		t.Fatal("嘬饵否决未清掉本轮鱼与 pushing")
	}
}

// Resolved=true 的竿在嘬饵否决后必须补排，不能清成「未 resolve 却无 timer」的半死态。
func TestFinishNibbleHookReschedulesWhenResolved(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableHookNibbleEnabled, "1")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	fish := &RolledFish{FishGUID: newFishGUID(), Species: "bream", BiteQuality: "nibble"}
	st.mu.Lock()
	st.GearGuid = "rod-nibble-resolved"
	st.Loc = "lvl_004_05"
	st.Bait = "dough_garlic"
	st.CastActive = true
	st.InWater = true
	st.Pending = fish
	st.PushSent = true
	st.Hooked = false
	st.Resolved = true
	st.pushing = nil
	st.mu.Unlock()
	t.Cleanup(func() {
		st.mu.Lock()
		if st.biteTimer != nil {
			st.biteTimer.Stop()
		}
		st.mu.Unlock()
	})

	finishNibbleHook(&Ctx{Sess: sess, Main: 14, Sub: 11, Log: logging.Discard()}, st, fish, st.GearGuid)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer == nil || st.BiteAt.IsZero() {
		t.Fatalf("Resolved=true 的竿嘬饵否决后未补排，留下半死态: resolved=%v pending=%v",
			st.Resolved, st.Pending != nil)
	}
	if st.Resolved {
		t.Fatal("清理后 Resolved 应为 false")
	}
}

// pushing 残留指向别的鱼时，补排判据必须与 scheduleBiteState 守卫对齐，
// 不把状态清成半死态（守卫会因 pushing!=nil 挡下排竿）。
func TestFinishNibbleHookKeepsStateWhenBlocked(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableHookNibbleEnabled, "1")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	nibbled := &RolledFish{FishGUID: newFishGUID(), Species: "bream", BiteQuality: "nibble"}
	other := &RolledFish{FishGUID: newFishGUID(), Species: "carp", BiteQuality: "good"}
	st.mu.Lock()
	st.GearGuid = "rod-nibble-blocked"
	st.Loc = "lvl_004_05"
	st.Bait = "dough_garlic"
	st.CastActive = true
	st.InWater = true
	st.Pending = nibbled
	st.PushSent = true
	st.Hooked = false
	st.Resolved = false
	st.pushing = other
	st.mu.Unlock()

	finishNibbleHook(&Ctx{Sess: sess, Main: 14, Sub: 11, Log: logging.Discard()}, st, nibbled, st.GearGuid)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer != nil {
		t.Fatal("pushing 残留时不应补排（scheduleBiteState 守卫会挡）")
	}
	if st.Pending != nil || st.pushing != other {
		t.Fatal("被否决的本鱼应清掉，另一尾在途鱼的 pushing 应保留等它接管")
	}
}

// 复现 11:59:38/41：嘬饵否决刚 arm 的 timer，被同一毫秒到达的
// 14/12 f0=2（对 14/15 鱼离场的回执）取消，整竿停摆。
func TestFishLeftF02AfterNibbleKeepsTimer(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableHookNibbleEnabled, "1")
	setWeatherTestTunable(t, srv, "bait_first_roll_enabled", "1")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)
	fish := &RolledFish{FishGUID: newFishGUID(), Species: "bream", BiteQuality: "nibble"}
	st.mu.Lock()
	st.GearGuid = "rod-nibble-f02"
	st.Loc = "lvl_004_05"
	st.Bait = "dough_garlic"
	st.CastActive = true
	st.InWater = true
	st.Pending = fish
	st.PushSent = true
	st.Hooked = false
	st.Resolved = false
	st.pushing = nil
	st.mu.Unlock()
	t.Cleanup(func() {
		st.mu.Lock()
		if st.biteTimer != nil {
			st.biteTimer.Stop()
		}
		st.mu.Unlock()
	})

	if _, ok := hFishingHooked(&Ctx{Sess: sess, Main: 14, Sub: 11, Log: logging.Discard()}); !ok {
		t.Fatal("14/11 未处理")
	}
	st.mu.Lock()
	armedBefore := st.biteTimer != nil
	st.mu.Unlock()
	if !armedBefore {
		t.Fatal("14/11 嘬饵否决后没有 arm 咬钩 timer")
	}

	obj := proto.Obj("lhicjpmglbo", 0, proto.Field{Op: "U32", Num: ptrU64(2)})
	tree := proto.Args524(obj)
	if _, ok := hFishingLeft(&Ctx{Sess: sess, Main: 14, Sub: 12, Tree: tree, DecodeOK: true, Log: logging.Discard()}); !ok {
		t.Fatal("14/12 未处理")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer == nil || st.BiteAt.IsZero() {
		t.Fatal("14/12 f0=2 迟到回执取消了嘬饵刚 arm 的 timer，整竿停摆")
	}
}
