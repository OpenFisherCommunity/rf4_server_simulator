package gameserver

import (
	"context"
	"testing"
	"time"

	"rf4server/internal/logging"
)

// 咬钩链通用兜底：已抛竿、未结算、无在途鱼且无 timer 时必须补 arm。
func TestRecoverStalledBitesArmsTimer(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	st.mu.Lock()
	st.GearGuid = "rod-watchdog"
	st.CastActive = true
	st.Resolved = false
	st.biteTimer = nil
	st.Pending = nil
	st.PushSent = false
	st.pushing = nil
	st.mu.Unlock()

	srv.recoverStalledBites(time.Now())

	st.mu.Lock()
	defer st.mu.Unlock()
	defer st.cancelBiteTimerLocked()
	if st.biteTimer == nil {
		t.Fatal("停摆巡检未补 arm 咬钩 timer")
	}
}

// 在途鱼或已有 timer 时巡检不得重复 arm，否则会覆盖已推送的鱼。
func TestRecoverStalledBitesSkipsInFlight(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	st.mu.Lock()
	st.GearGuid = "rod-watchdog-inflight"
	st.CastActive = true
	st.Resolved = false
	st.biteTimer = nil
	st.Pending = &RolledFish{FishGUID: newFishGUID()}
	st.mu.Unlock()

	srv.recoverStalledBites(time.Now())

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer != nil {
		t.Fatal("有在途鱼时巡检不得补 arm")
	}
}

// 离线会话的 CastActive 会保留，巡检不得替它 arm；重连由 resumeFishingState 接管。
func TestWatchdogSkipsOfflineSession(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	st := srv.stateFor(1000001)

	st.mu.Lock()
	st.GearGuid = "rod-watchdog-offline"
	st.CastActive = true
	st.Resolved = false
	st.biteTimer = nil
	st.Pending = nil
	st.PushSent = false
	st.pushing = nil
	st.mu.Unlock()

	srv.recoverStalledBites(time.Now())

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer != nil {
		t.Fatal("离线会话不得被巡检 arm")
	}
}

// bite_watchdog_enabled=0 时巡检整体关闭，避免与作者主线口径冲突时可单独回滚。
func TestWatchdogDisabledByTunable(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	setWeatherTestTunable(t, srv, tunableBiteWatchdogEnabled, "0")
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	st.mu.Lock()
	st.GearGuid = "rod-watchdog-off"
	st.CastActive = true
	st.Resolved = false
	st.biteTimer = nil
	st.Pending = nil
	st.mu.Unlock()

	srv.recoverStalledBites(time.Now())

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer != nil {
		t.Fatal("bite_watchdog_enabled=0 时巡检不得 arm")
	}
}

// 补排被守卫拒绝后仍可自愈 arm：状态干净时不能留下永久静默。
func TestRescueRejectedBiteScheduleArms(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	st := srv.stateFor(sess.Userid)

	st.mu.Lock()
	st.GearGuid = "rod-rescue"
	st.CastActive = true
	st.Resolved = false
	st.biteTimer = nil
	st.Pending = nil
	st.PushSent = false
	st.pushing = nil
	st.mu.Unlock()

	if !srv.rescueRejectedBiteSchedule(sess.Userid, st) {
		t.Fatal("状态干净时自愈 arm 不应被拒")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	defer st.cancelBiteTimerLocked()
	if st.biteTimer == nil {
		t.Fatal("自愈 arm 未安装咬钩 timer")
	}
}

// 14/4 收竿结算走 cancelBiteTimerLocked，递增 biteTicket 让在途回调失效，
// 与全仓其它取消路径一致；裸 Stop 会让迟到回调撞上重抛的新状态。
func TestFishingEndCancelsBiteTicket(t *testing.T) {
	srv, _ := newDetachTestServer(t)
	sess := newProbeSess(srv)
	srv.sessions[sess.ID] = sess
	if err := srv.EnsurePlayer(context.Background(), sess.Userid); err != nil {
		t.Fatal(err)
	}
	st := srv.stateFor(sess.Userid)

	st.mu.Lock()
	st.GearGuid = "rod-end-cancel"
	st.CastActive = true
	st.InWater = true
	st.Resolved = false
	st.Pending = nil
	st.mu.Unlock()
	srv.armBiteTimerLocked(sess.Userid, st, time.Now().Add(time.Hour))
	st.mu.Lock()
	ticket := st.biteTicket
	if st.biteTimer == nil {
		st.mu.Unlock()
		t.Fatal("前置条件失败：timer 未安装")
	}
	st.mu.Unlock()

	if _, handled := srv.fishingEndSettle(&Ctx{Sess: sess, CallID: 1, Main: 14, Sub: 4,
		ExpectResponse: true, Log: logging.Discard()}); !handled {
		t.Fatal("14/4 结算未处理")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.biteTimer != nil {
		t.Fatal("收竿后咬钩 timer 未清除")
	}
	if st.biteTicket == ticket {
		t.Fatal("收竿未递增 biteTicket，迟到回调仍可能命中")
	}
}

