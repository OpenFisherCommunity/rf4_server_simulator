package gameserver

import (
	"context"
	"testing"
)

// 拟饵磨穿后仍挂在钓组上，客户端手里的耐久还是旧快照，会继续直发 14/1/14/2。
// 官服是坏饵直接不能抛竿，所以 14/1/14/2 靠这个判定把抛投拦下来（issue #1015）。
func TestBrokenLureDetection(t *testing.T) {
	s, db := newStaticRigTestServer(t)
	ctx := context.Background()
	uid := int64(1000001)

	rod, err := s.CreateItem(ctx, uid, "spin_10001_S60MH", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	baitTestMount(t, s, rod.GUID, "spinnerbaits_1244", 1, 300)
	lureGUID := s.mountedLureGUID(ctx, rod.GUID)
	if lureGUID == "" {
		t.Fatal("拟饵未挂到竿上")
	}
	if got := s.rigBrokenLureGUID(ctx, uid, rod.GUID); got != "" {
		t.Fatalf("拟饵完好时不应判成断饵，rigBrokenLureGUID=%q", got)
	}
	if err := db.SetItemDurability(ctx, lureGUID, 0); err != nil {
		t.Fatal(err)
	}
	if got := s.rigBrokenLureGUID(ctx, uid, rod.GUID); got != lureGUID {
		t.Fatalf("拟饵磨穿后应判成断饵，rigBrokenLureGUID=%q 期望 %q", got, lureGUID)
	}
	// 没挂拟饵的空钓组不能被判成断饵。
	plain, err := s.CreateItem(ctx, uid, "spin_10001_S60MH", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.rigBrokenLureGUID(ctx, uid, plain.GUID); got != "" {
		t.Fatalf("空钓组不应判成断饵，rigBrokenLureGUID=%q", got)
	}
}
