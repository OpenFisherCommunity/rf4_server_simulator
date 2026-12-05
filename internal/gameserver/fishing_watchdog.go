package gameserver

import "time"

// biteWatchdogPeriod 是咬钩链停摆兜底的巡检间隔。
const biteWatchdogPeriod = 2 * time.Second

// runBiteWatchdog 定期巡检所有钓竿：已抛竿、未结算、且没有任何咬钩/推送在途
// 却没有咬钩 timer 时补 arm，避免任何遗漏路径留下永久静默。
func (s *Server) runBiteWatchdog(stop <-chan struct{}, done chan<- struct{}) {
	defer close(done)
	ticker := time.NewTicker(biteWatchdogPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case now := <-ticker.C:
			s.recoverStalledBites(now)
		}
	}
}

// recoverStalledBites 只为「已抛竿、未结算，且咬钩 timer、在途鱼/推送、待入护渔获全无」的停摆竿补 arm。
func (s *Server) recoverStalledBites(now time.Time) {
	if s != nil && s.tunableF(tunableBiteWatchdogEnabled, 1) == 0 {
		return
	}
	type rodRef struct {
		uid int64
		st  *FishState
	}
	s.fishMu.Lock()
	refs := make([]rodRef, 0)
	for uid, rods := range s.fishStates {
		for _, st := range rods {
			refs = append(refs, rodRef{uid: uid, st: st})
		}
	}
	s.fishMu.Unlock()

	for _, ref := range refs {
		// 离线会话的 CastActive 会保留，巡检不得替它 arm；重连由 resumeFishingState 接管。
		if s.liveSessionByUID(ref.uid) == nil {
			continue
		}
		st := ref.st
		st.mu.Lock()
		// 已抛竿未结算，且 timer、在途鱼/推送、待入护渔获全无才算停摆。
		if !st.CastActive || st.Resolved || st.biteTimer != nil || st.Pending != nil ||
			st.PushSent || st.pushing != nil || completedCatchPending(st) {
			st.mu.Unlock()
			continue
		}
		s.armBiteTimerLocked(ref.uid, st, now.Add(time.Second))
		gear := st.GearGuid
		st.mu.Unlock()
		if s.log != nil {
			s.log.Info("咬钩链停摆巡检补 arm", "uid", ref.uid, "rod", shortGUID(gear))
		}
	}
}

// rescueRejectedBiteSchedule 在 scheduleBiteState 被守卫拒绝后做一次自愈 arm：
// 仍满足「已抛竿、未结算、无在途鱼、无 timer」时按 1 秒后补排。
func (s *Server) rescueRejectedBiteSchedule(uid int64, st *FishState) bool {
	if s == nil || st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.CastActive || st.Resolved || st.biteTimer != nil || st.Pending != nil ||
		st.PushSent || st.pushing != nil || completedCatchPending(st) {
		return false
	}
	s.armBiteTimerLocked(uid, st, time.Now().Add(time.Second))
	return true
}
