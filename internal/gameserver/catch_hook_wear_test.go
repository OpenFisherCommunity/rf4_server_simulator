package gameserver

import (
	"context"
	"math"
	"testing"
)

func TestCatchSettlementWearsOnlyTheHookThatCaught(t *testing.T) {
	srv, db := newRigTestServer(t)
	ctx := context.Background()
	const uid = int64(1000001)
	rod, err := srv.CreateItem(ctx, uid, "feeder_10125_FD360", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	line, err := srv.CreateItem(ctx, uid, "mono_40853", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	hookA, err := srv.CreateItem(ctx, uid, "clas_20163", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	hookB, err := srv.CreateItem(ctx, uid, "clas_20163", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertRigComponentAt(ctx, rod.GUID, catLine, 0, line.GUID, 0); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertRigComponentAt(ctx, rod.GUID, catHook, 0, hookA.GUID, 250); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertRigComponentAt(ctx, rod.GUID, catHook, 1, hookB.GUID, 251); err != nil {
		t.Fatal(err)
	}
	beforeA, err := db.GetItemByGUID(ctx, hookA.GUID)
	if err != nil {
		t.Fatal(err)
	}
	beforeB, err := db.GetItemByGUID(ctx, hookB.GUID)
	if err != nil {
		t.Fatal(err)
	}
	state := srv.stateFor(uid)
	state.mu.Lock()
	state.GearGuid = rod.GUID
	state.mu.Unlock()
	fish := &RolledFish{FishGUID: newFishGUID(), HookGUID: hookA.GUID, Species: "perch", Grade: 1, WeightG: 642, LengthM: .2}
	if _, err := srv.settleCatchOnce(ctx, uid, fish, 1); err != nil {
		t.Fatalf("catch settlement failed: %v", err)
	}
	afterA, err := db.GetItemByGUID(ctx, hookA.GUID)
	if err != nil {
		t.Fatal(err)
	}
	afterB, err := db.GetItemByGUID(ctx, hookB.GUID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(afterA.Durability-(beforeA.Durability-wearPerCatch["hook"])) > 1e-9 {
		t.Fatalf("selected hook wear mismatch: before=%v after=%v", beforeA.Durability, afterA.Durability)
	}
	if afterB.Durability != beforeB.Durability {
		t.Fatalf("unused hook changed: %v -> %v", beforeB.Durability, afterB.Durability)
	}
}
