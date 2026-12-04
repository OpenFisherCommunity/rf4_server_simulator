package gameserver

import (
	"strings"
	"testing"

	"rf4server/internal/logging"
)

// 14/12 未知帧终局补挂后，钩上仍有饵。
func TestReloadBaitAfterTerminalReplenishesMountedBait(t *testing.T) {
	s, db := newRigTestServer(t)
	rod := baitTestRod(t, s)
	mountHookForBaitTest(t, s, rod, 0)
	source, child := baitTestMount(t, s, rod, "worm_01", 5, 350)
	if _, err := s.consumeBaitEvent(t.Context(), 1000001, rod, "bite-1", []string{child}, false); err != nil {
		t.Fatal(err)
	}
	before, _ := s.biteBaitSnapshot(t.Context(), rod)
	if ids := strings.Fields(before); len(ids) != 0 {
		t.Fatalf("bait should be pending refill before terminal reload: %v", ids)
	}

	ctx := &Ctx{Sess: newProbeSess(s), Log: logging.Discard()}
	s.reloadBaitAfterTerminal(ctx, rod)

	after, _ := s.biteBaitSnapshot(t.Context(), rod)
	ids := strings.Fields(after)
	if len(ids) != 1 || ids[0] == child {
		t.Fatalf("terminal reload did not mount a fresh bait: %v", ids)
	}
	// 库存来源堆 5→3。
	row, _ := db.GetItemByGUID(t.Context(), source)
	if row == nil || row.Qty != 3 {
		t.Fatalf("terminal reload did not consume exactly one stock unit: %+v", row)
	}

	// 幂等：重复调用不再扣库存。
	s.reloadBaitAfterTerminal(ctx, rod)
	row, _ = db.GetItemByGUID(t.Context(), source)
	if row == nil || row.Qty != 3 {
		t.Fatalf("repeated terminal reload consumed another unit: %+v", row)
	}
}
