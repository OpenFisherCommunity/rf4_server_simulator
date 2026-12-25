package gameserver

import (
	"fmt"
	"math"
	"testing"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

func snapshotWorkshopRequestPartPayment(guid string, category uint32, systemID string, clientCost uint64, useGold bool) *proto.Value {
	goldFlag := uint32(0)
	if useGold {
		goldFlag = 1
	}
	return proto.Args524(proto.StrVal("workshop_01"), wiregen.MustMakeObj("nfmkdcbnkhp", map[int]*proto.Value{
		0: proto.Guid(guid),
		1: proto.Args(proto.S("503"), wiregen.MustMakeObj("gcllbdkgkna", map[int]*proto.Value{
			0: proto.U32(category),
			1: proto.StrVal(systemID),
		})),
		2: proto.U32(goldFlag),
		3: proto.U64(clientCost),
	}))
}

func snapshotWorkshopRequestPart(guid string, category uint32, systemID string, clientCost uint64) *proto.Value {
	return snapshotWorkshopRequestPartPayment(guid, category, systemID, clientCost, false)
}

func seedWornWorkshopRod(t *testing.T, srv *Server, db *store.DB, partLife, bodyLife float64) (*store.Item, string) {
	t.Helper()
	ctx := t.Context()
	const uid = int64(1000001)

	rod, err := srv.CreateItem(ctx, uid, "feeder_10125_FD360", "backpack", 1)
	if err != nil {
		t.Fatalf("造竿失败: %v", err)
	}
	fields := snapshotFields(t, rod.FieldsJSON)
	part, partDef := snapshotPart(t, srv, fields, 4)
	if part == nil || partDef == nil {
		t.Fatal("竿柄部件缺失")
	}
	setWireFloat(part.Fields, part.Class, fieldIdxByCS(part.Class, csDurability), partLife)
	raw := snapshotJSON(t, fields)
	rod.FieldsJSON = raw
	if err := db.UpdateItemFields(ctx, rod.GUID, raw, rod.Qty, bodyLife, rod.Workmanship, rod.RigGUID); err != nil {
		t.Fatalf("预置竿状态失败: %v", err)
	}
	rod.Durability = bodyLife
	return rod, partDef.ItemID
}

func seedWornWorkshopReel(t *testing.T, srv *Server, db *store.DB, gearLife, washerLife, bearingLife, bodyLife float64) (*store.Item, string) {
	t.Helper()
	ctx := t.Context()
	const uid = int64(1000001)

	reel, err := srv.CreateItem(ctx, uid, "spin_5354", "backpack", 1)
	if err != nil {
		t.Fatalf("造轮失败: %v", err)
	}
	fields := snapshotFields(t, reel.FieldsJSON)
	gear, gearDef := snapshotPart(t, srv, fields, reelPartCatGear)
	washer, washerDef := snapshotPart(t, srv, fields, reelPartCatWasher)
	bearing, _ := snapshotPart(t, srv, fields, reelPartCatBearing)
	setWireFloat(gear.Fields, gear.Class, fieldIdxByCS(gear.Class, csDurability), gearLife)
	setWireFloat(bearing.Fields, bearing.Class, fieldIdxByCS(bearing.Class, csDurability), bearingLife)
	setWireFloat(washer.Fields, washer.Class, fieldIdxByCS(washer.Class, csDurability), washerLife)
	if _, present, idx := frictionWasherDrag(washer); present {
		setWireFloat(washer.Fields, washer.Class, idx,
			itemDefF32(washerDef, gearAttrDragMax)*reel.Workmanship*washerLife)
	}
	raw := snapshotJSON(t, fields)
	reel.FieldsJSON = raw
	if err := db.UpdateItemFields(ctx, reel.GUID, raw, reel.Qty, bodyLife, reel.Workmanship, reel.RigGUID); err != nil {
		t.Fatalf("预置轮状态失败: %v", err)
	}
	reel.Durability = bodyLife
	return reel, gearDef.ItemID
}

// 同型号零件修理只恢复该零件的耐久；竿的本体耐久不随非本体零件变化，
// 否则修 1% 的竿柄就能把 50% 磨损的本体顺带修满。
func TestWorkshopSameModelPartRepairKeepsRodBody(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	rod, partID := seedWornWorkshopRod(t, srv, db, .4, .5)

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(rod.GUID, 4, partID, 0),
		Log:  logging.Discard(),
	}
	body, ok := orderAndFinishWorkshop(t, c)
	if !ok || len(body) == 0 {
		t.Fatal("同型号竿柄修理失败")
	}
	fresh := mustItem(t, db, rod.GUID)
	if fresh.Durability != .5 {
		t.Fatalf("只修竿柄不应改动本体耐久，期望 0.5，实得 %v", fresh.Durability)
	}
	freshFields := snapshotFields(t, fresh.FieldsJSON)
	repairedPart, _ := snapshotPart(t, srv, freshFields, 4)
	if got := snapshotFloat(repairedPart.Fields, repairedPart.Class, csDurability); got != 1 {
		t.Fatalf("同型号修理后竿柄耐久应回 1，实得 %v", got)
	}
}

// 客户端报价只作诊断：低于服务端价时仍按服务端价扣费，不整笔拒绝。
func TestWorkshopOrderLowClientQuoteChargesServerPrice(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	rod, partID := seedWornWorkshopRod(t, srv, db, .8, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1000, 0, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(rod.GUID, 4, partID, 1),
		Log:  logging.Discard(),
	}
	if _, ok := orderAndFinishWorkshop(t, c); !ok {
		t.Fatal("低报价不应拒绝订单")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(1000 - 168); profile.Silver != want {
		t.Fatalf("应按服务端价 %d 结算，余额应为 %d，实得 %d", 168, want, profile.Silver)
	}
	fresh := mustItem(t, db, rod.GUID)
	if fresh.Durability != .5 {
		t.Fatalf("只修竿柄不应改动本体耐久，期望 0.5，实得 %v", fresh.Durability)
	}
	fields := snapshotFields(t, fresh.FieldsJSON)
	part, _ := snapshotPart(t, srv, fields, 4)
	if got := snapshotFloat(part.Fields, part.Class, csDurability); math.Abs(got-1) > 1e-6 {
		t.Fatalf("竿柄应修好，实得 %v", got)
	}
}

func TestWorkshopOrderRollsBackWalletWhenQueueWriteFails(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	rod, partID := seedWornWorkshopRod(t, srv, db, .8, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1000, 0, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.ExecContext(ctx, `CREATE TRIGGER fail_workshop_queue BEFORE INSERT ON kv
   WHEN NEW.k GLOB 'workshop:*' BEGIN SELECT RAISE(ABORT,'工单写入失败'); END`); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(rod.GUID, 4, partID, 0),
		Log:  logging.Discard(),
	}
	if _, ok := hWorkshopOrder(c); ok {
		t.Fatal("工单写库失败时工坊订单不应成功")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Silver != 1000 {
		t.Fatalf("工单写库失败后余额必须回滚为 1000，实得 %d", profile.Silver)
	}
	var txnCount int
	if err := db.SQL.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM txn WHERE uid=? AND kind='workshop_part'`, uid).Scan(&txnCount); err != nil {
		t.Fatal(err)
	}
	if txnCount != 0 {
		t.Fatalf("工单写库失败后流水必须回滚，实得 %d 条", txnCount)
	}
	fresh := mustItem(t, db, rod.GUID)
	if fresh.Durability != .5 {
		t.Fatalf("工单写库失败后本体耐久应保持 0.5，实得 %v", fresh.Durability)
	}
}

func TestWorkshopReelRepairRejectsGoldPayment(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, gearID := seedWornWorkshopReel(t, srv, db, 1, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1000, 1000, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPartPayment(reel.GUID, uint32(reelPartCatGear), gearID, 0, true),
		Log:  logging.Discard(),
	}
	if _, ok := hWorkshopOrder(c); ok {
		t.Fatal("同型号修理不应接受金币支付")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Silver != 1000 || profile.Gold != 1000 {
		t.Fatalf("金币修理被拒绝后余额应保持 1000/1000，实得 %d/%d",
			profile.Silver, profile.Gold)
	}
	fresh := mustItem(t, db, reel.GUID)
	if fresh.Durability != .5 {
		t.Fatalf("金币修理被拒绝后本体耐久应保持 0.5，实得 %v", fresh.Durability)
	}
}

func TestWorkshopReelRepairFullPartLeavesOtherWearUnchanged(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, gearID := seedWornWorkshopReel(t, srv, db, 1, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, 0),
		Log:  logging.Discard(),
	}
	if body, ok := orderAndFinishWorkshop(t, c); !ok || len(body) == 0 {
		t.Fatal("满耐久齿轮应返回当前装备")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if profile.Silver != 1_000_000 {
		t.Fatalf("满耐久齿轮不应扣费，余额为 %d", profile.Silver)
	}
	fresh := mustItem(t, db, reel.GUID)
	if fresh.Durability != .5 {
		t.Fatalf("无操作本体耐久应保持 .5，实得 %v", fresh.Durability)
	}
	fields := snapshotFields(t, fresh.FieldsJSON)
	washer, _ := snapshotPart(t, srv, fields, reelPartCatWasher)
	if got := snapshotFloat(washer.Fields, washer.Class, csDurability); math.Abs(got-.2) > 1e-6 {
		t.Fatalf("未选择的摩擦片耐久应保持 .2，实得 %v", got)
	}
}

func TestWorkshopReelRepairZeroCostReturnsCurrentItem(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, gearID := seedWornWorkshopReel(t, srv, db, 1, 1, 1, 1)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1000, 0, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, 0),
		Log:  logging.Discard(),
	}
	for _, sub := range []int{3, 4} {
		c.Sub = sub
		body, ok := hWorkshopOrder(c)
		if !ok {
			t.Fatalf("21/%d 无磨损请求应返回当前装备，不能落入空列表兜底", sub)
		}
		tree, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil || tree == nil || tree.Kind != proto.KindObj || tree.Class != reel.WireClass {
			t.Fatalf("21/%d 响应不是当前装备: tree=%v err=%v", sub, tree, err)
		}
		fresh := mustItem(t, db, reel.GUID)
		if fresh.FieldsJSON != reel.FieldsJSON || fresh.Durability != reel.Durability {
			t.Fatal("无磨损请求不得修改装备")
		}
		profile, err := db.GetProfile(ctx, uid)
		if err != nil || profile.Silver != 1000 || profile.Gold != 0 {
			t.Fatalf("无磨损请求不得扣费: profile=%v err=%v", profile, err)
		}
		if len(c.afterResponse) != 0 {
			t.Fatal("无磨损请求不应发送装备更新推送")
		}
	}
	var txnCount int
	if err := db.SQL.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM txn WHERE uid=? AND kind='workshop_part'`, uid).Scan(&txnCount); err != nil {
		t.Fatal(err)
	}
	if txnCount != 0 {
		t.Fatalf("零金额修理不得写流水，实得 %d 条", txnCount)
	}
}

func TestWorkshopReelRepairChargesSelectedWear(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, gearID := seedWornWorkshopReel(t, srv, db, .8, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, 0),
		Log:  logging.Discard(),
	}
	if body, ok := orderAndFinishWorkshop(t, c); !ok || len(body) == 0 {
		t.Fatal("所选部件修理订单失败")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	// 仅修齿轮：20% 磨损 × (911925 × 40%) = 72954 分。
	wantCost := int64(72954)
	if got := int64(1_000_000) - profile.Silver; got != wantCost {
		t.Fatalf("所选部件修理费=%d，期望 %d", got, wantCost)
	}
}

func TestWorkshopWornReelDirectReplaceSequence(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, gearID := seedWornWorkshopReel(t, srv, db, .8, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}
	// 直接更换仍提交已装型号：21/3 可重复，21/4 随后携带确认价格。
	d := NewDispatch(srv)
	registerEconMarket(d)
	for i, sub := range []int{3, 3, 4} {
		quote := uint64(0)
		if sub == 4 {
			quote = 72954
		}
		c := &Ctx{Sess: newProbeSess(srv), Main: 21, Sub: sub,
			Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, quote),
			Log:  logging.Discard()}
		body, ok := d.lookup(21, uint8(sub))(c)
		if !ok {
			t.Fatalf("步骤 %d 的 21/%d 落入兜底", i, sub)
		}
		tree, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil || tree == nil || tree.Kind != proto.KindObj || tree.Class != reel.WireClass {
			t.Fatalf("步骤 %d 响应不是渔轮: err=%v", i, err)
		}
		if got := tree.Fields[fieldIdxByCS(tree.Class, csGUID)].Hex; got != reel.GUID {
			t.Fatalf("步骤 %d 渔轮 GUID 改变", i)
		}
		if sub == 4 {
			if mustItem(t, db, reel.GUID).FieldsJSON != reel.FieldsJSON {
				t.Fatal("付款后尚未经过工期，装备不应改变")
			}
			advanceWorkshopTest(t, c)
		}
		fresh := mustItem(t, db, reel.GUID)
		if sub == 3 {
			if fresh.Durability >= 1 {
				t.Fatalf("步骤 %d 还没换主齿轮，本体不应回满", i)
			}
		} else if math.Abs(fresh.Durability-1) > 1e-6 {
			// 官服口径：本体 = 主齿轮寿命。主齿轮换新后本体回满，
			// 其余件仍各自带着自己的磨损。
			t.Fatalf("步骤 %d 换新主齿轮后本体应回满，实得 %v", i, fresh.Durability)
		}
		for _, part := range srv.repairPartsOf(ctx, fresh) {
			want := 1.0
			if part.Cat == uint32(reelPartCatGear) && sub == 3 {
				want = .8
			}
			if part.Cat == uint32(reelPartCatWasher) {
				want = .2
			}
			if part.Cat == uint32(reelPartCatBearing) {
				want = .5
			}
			if math.Abs(part.Cond-want) > 1e-6 {
				t.Fatalf("步骤 %d 部件 %d 完好度=%v", i, part.Cat, part.Cond)
			}
		}
		fields := snapshotFields(t, fresh.FieldsJSON)
		_, installed := snapshotPart(t, srv, fields, reelPartCatGear)
		if installed.ItemID != gearID {
			t.Fatal("直接更换不应换成替代型号")
		}
		p, err := db.GetProfile(ctx, uid)
		if err != nil {
			t.Fatal(err)
		}
		// 预览无副作用，仅最终确认扣除齿轮修理费 72954。
		wantSilver, wantTxns := int64(1_000_000), 0
		if sub == 4 {
			wantSilver, wantTxns = 1_000_000-72954, 1
		}
		if p.Silver != wantSilver || p.Gold != 0 {
			t.Fatalf("步骤 %d 余额不正确: silver=%d gold=%d", i, p.Silver, p.Gold)
		}
		var count int
		if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM txn WHERE uid=? AND kind='workshop_part'`, uid).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != wantTxns {
			t.Fatalf("步骤 %d 交易流水=%d，期望 %d", i, count, wantTxns)
		}
	}
}

func TestWorkshopDiagReelRepairQuoteMatchesSelectedPart(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	defer db.Close()
	reel, gearID := seedWornWorkshopReel(t, srv, db, .8, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}

	diagBody, ok := hWorkshopDiag(&Ctx{
		Sess: newProbeSess(srv),
		Tree: proto.Args524(proto.Guid(reel.GUID)),
		Log:  logging.Discard(),
	})
	if !ok || len(diagBody) == 0 {
		t.Fatal("21/2 未返回诊断")
	}
	diag, _, err := proto.DecodeValue(diagBody, 0, srv.Table())
	if err != nil {
		t.Fatal(err)
	}
	comps := diag.Field(1).Val
	if comps == nil || comps.ArgCount() == 0 {
		t.Fatal("21/2 缺少内件报价")
	}
	gear, _ := snapshotPart(t, srv, snapshotFields(t, reel.FieldsJSON), reelPartCatGear)
	gearGUID := gear.Fields[fieldIdxByCS(gear.Class, csGUID)].Hex
	var price *proto.Value
	for _, entry := range comps.Items {
		if entry.Fields[0].Hex == gearGUID {
			price = entry.Fields[5].Val.Items[0].Fields[2].Val
		}
	}
	if price == nil {
		t.Fatal("21/2 缺少价格对象")
	}
	quoteField := price.Field(0)
	quote := int64(quoteField.U64())
	// 只选择磨损 20% 的齿轮。
	want := int64(72954)
	if quote != want {
		t.Fatalf("21/2 所选部件修理报价=%d，期望 %d", quote, want)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, uint64(quote)),
		Log:  logging.Discard(),
	}
	if body, ok := orderAndFinishWorkshop(t, c); !ok || len(body) == 0 {
		t.Fatal("客户端按 21/2 所选部件报价提交同型号修理应成功")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(1_000_000) - profile.Silver; got != want {
		t.Fatalf("所选部件修理扣费=%d，期望 %d", got, want)
	}
}

func TestWorkshopReelRepairAcceptsAggregatedClientQuote(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	defer db.Close()
	reel, gearID := seedWornWorkshopReel(t, srv, db, .8, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}

	quote := int64(118550) // 齿轮 72954 + 轴承 45596。
	_, bearingDef := snapshotPart(t, srv, snapshotFields(t, reel.FieldsJSON), reelPartCatBearing)
	orders := proto.Args(proto.S("503"),
		wiregen.MustMakeObj("gcllbdkgkna", map[int]*proto.Value{
			0: proto.U32(uint32(reelPartCatBearing)),
			1: proto.StrVal(bearingDef.ItemID),
		}),
		wiregen.MustMakeObj("gcllbdkgkna", map[int]*proto.Value{
			0: proto.U32(uint32(reelPartCatGear)),
			1: proto.StrVal(gearID),
		}),
	)
	req := proto.Args524(proto.StrVal("workshop_01"), wiregen.MustMakeObj("nfmkdcbnkhp", map[int]*proto.Value{
		0: proto.Guid(reel.GUID),
		1: orders,
		2: proto.U32(0),
		3: proto.U64(uint64(quote)),
	}))
	c := &Ctx{Sess: newProbeSess(srv), Main: 21, Sub: 3, Tree: req, Log: logging.Discard()}
	if body, ok := orderAndFinishWorkshop(t, c); !ok || len(body) == 0 {
		t.Fatal("客户端多选累加后的所选部件报价应被接受")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if got := int64(1_000_000) - profile.Silver; got != quote {
		t.Fatalf("所选部件修理应只扣一次 %d，实扣 %d", quote, got)
	}
	fresh := mustItem(t, db, reel.GUID)
	fields := snapshotFields(t, fresh.FieldsJSON)
	for _, category := range []int64{reelPartCatGear, reelPartCatBearing} {
		part, _ := snapshotPart(t, srv, fields, category)
		if reelChildDurability(part) != 1 {
			t.Fatal("多选部件未修好")
		}
	}
	washer, _ := snapshotPart(t, srv, fields, reelPartCatWasher)
	if math.Abs(reelChildDurability(washer)-.2) > 1e-6 {
		t.Fatal("多选修理修改了未选择的摩擦片")
	}
}

// 轮内零件的低报价同样按服务端价结算。
func TestWorkshopReelRepairLowQuoteChargesServerPrice(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	defer db.Close()
	reel, gearID := seedWornWorkshopReel(t, srv, db, .8, .2, .5, .5)
	ctx := t.Context()
	const uid = int64(1000001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
		t.Fatal(err)
	}

	c := &Ctx{
		Sess: newProbeSess(srv), Main: 21, Sub: 3,
		Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, 1),
		Log:  logging.Discard(),
	}
	if _, ok := orderAndFinishWorkshop(t, c); !ok {
		t.Fatal("低报价不应拒绝订单")
	}
	profile, err := db.GetProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(1_000_000 - 72954); profile.Silver != want {
		t.Fatalf("应按服务端价 %d 结算，余额应为 %d，实得 %d", 72954, want, profile.Silver)
	}
	fields := snapshotFields(t, mustItem(t, db, reel.GUID).FieldsJSON)
	gear, _ := snapshotPart(t, srv, fields, reelPartCatGear)
	if reelChildDurability(gear) != 1 {
		t.Fatal("齿轮应修好")
	}
}

func TestWorkshopListUsesOfficialFixedGrade(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	defer db.Close()
	ctx := t.Context()
	const uid = int64(1000001)
	reel, err := srv.CreateItem(ctx, uid, "spin_5820", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	body, ok := hWorkshopList(&Ctx{Sess: newProbeSess(srv), Log: logging.Discard()})
	if !ok || len(body) == 0 {
		t.Fatal("21/1 工坊列表未处理")
	}
	list, _, err := proto.DecodeValue(body, 0, srv.Table())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range list.Items {
		if item == nil || item.Kind != proto.KindObj || item.Fields[0].GuidHex() != reel.GUID {
			continue
		}
		if got := item.Fields[2].U32(); got != 4 {
			t.Fatalf("21/1 f2=%d，官服固定值应为 4", got)
		}
		if slots := item.Fields[3].Val; slots == nil || len(slots.Items) != 0 {
			t.Fatal("全新轮应返回空品类数组")
		}
		return
	}
	t.Fatal("21/1 工坊列表缺少渔轮")
}

func TestWorkshopLegacyPulsarMechanism(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	ctx := t.Context()
	reel, err := srv.CreateItem(ctx, 1000001, "spin_5400", "backpack", 1)
	if err != nil {
		t.Fatal(err)
	}
	// 旧版过载只把轮体清零，装置和轴承仍是搏鱼留下的微量磨损。
	fields := snapshotFields(t, reel.FieldsJSON)
	gear, def := snapshotPart(t, srv, fields, reelPartCatGear)
	bearing, _ := snapshotPart(t, srv, fields, reelPartCatBearing)
	setReelChildDurability(gear, .9999179840087891)
	setReelChildDurability(bearing, .999969482421875)
	raw := snapshotJSON(t, fields)
	if err := db.UpdateItemFields(ctx, reel.GUID, raw, reel.Qty, 0, reel.Workmanship, reel.RigGUID); err != nil {
		t.Fatal(err)
	}
	row := mustItem(t, db, reel.GUID)
	tree, err := srv.ItemToTree(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	sent := rigRequestTree(t, tree).Items[0]
	sentGear, _ := snapshotPart(t, srv, sent.Fields, reelPartCatGear)
	sentBearing, _ := snapshotPart(t, srv, sent.Fields, reelPartCatBearing)
	if life := reelChildDurability(sentGear); life != 0 {
		t.Errorf("背包装置剩余耐久 %v，应为 0", life)
	}
	if reelChildDurability(sentBearing) != reelChildDurability(bearing) {
		t.Error("过载不应改变轴承损耗")
	}
	c := &Ctx{Sess: newProbeSess(srv), Tree: proto.Args524(proto.Guid(row.GUID)), Log: logging.Discard()}
	body, ok := hWorkshopDiag(c)
	if !ok {
		t.Fatal("21/2 failed")
	}
	diag, _, err := proto.DecodeValue(body, 0, srv.Table())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range diag.Fields[1].Val.Items {
		if p.Fields[0].Hex != sentGear.Fields[fieldIdxByCS(sentGear.Class, csGUID)].Hex {
			continue
		}
		job := p.Fields[5].Val.Items[0]
		if p.Fields[1].U32() != 0 || job.Fields[2].Val.Fields[0].U64() == 0 || *job.Fields[0].Str != def.ItemID {
			t.Fatal("工坊未按已装传动装置提供全损报价")
		}
		if mustItem(t, db, reel.GUID).FieldsJSON != raw {
			t.Fatal("查看背包或工坊不应改写存档")
		}
		return
	}
	t.Fatal("工坊未返回背包中的传动装置")
}

func TestWorkshopBrokenMechanism(t *testing.T) {
	t.Parallel()
	for _, legacy := range []bool{false, true} {
		t.Run(fmt.Sprintf("legacy=%v", legacy), func(t *testing.T) {
			srv, db := newStaticRigTestServer(t)
			ctx := t.Context()
			const uid = int64(1000001)
			reel, gearID := seedWornWorkshopReel(t, srv, db, 1, 1, 1, 1)
			if legacy {
				if err := db.SetItemDurability(ctx, reel.GUID, 0); err != nil {
					t.Fatal(err)
				}
			} else {
				rod, err := srv.CreateItem(ctx, uid, "spin_10003_S60UL", "backpack", 1)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := srv.damageReelLockOverload(ctx, uid, rod.GUID, reel.GUID); err != nil {
					t.Fatal(err)
				}
			}
			row := mustItem(t, db, reel.GUID)
			gear, _ := snapshotPart(t, srv, snapshotFields(t, row.FieldsJSON), reelPartCatGear)
			if !legacy && reelChildDurability(gear) != 0 {
				t.Fatal("过载后装置未持久化损坏")
			}
			guid := gear.Fields[fieldIdxByCS(gear.Class, csGUID)].Hex
			c := &Ctx{Sess: newProbeSess(srv), Tree: proto.Args524(proto.Guid(reel.GUID)), Log: logging.Discard()}
			body, ok := hWorkshopList(c)
			if !ok {
				t.Fatal("21/1 failed")
			}
			list, _, err := proto.DecodeValue(body, 0, srv.Table())
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, item := range list.Items {
				if item.Fields[0].Hex != reel.GUID {
					continue
				}
				slots := item.Fields[3].Val
				if slots == nil || len(slots.Items) != 1 || slots.Items[0].Num != uint64(reelPartCatGear) {
					t.Fatal("21/1 应只标记传动装置")
				}
				found = true
			}
			if !found {
				t.Fatal("21/1 缺少坏轮")
			}
			body, ok = hWorkshopDiag(c)
			if !ok {
				t.Fatal("21/2 failed")
			}
			diag, _, err := proto.DecodeValue(body, 0, srv.Table())
			if err != nil {
				t.Fatal(err)
			}
			found = false
			for _, p := range diag.Fields[1].Val.Items {
				job := p.Fields[5].Val.Items[0]
				price := job.Fields[2].Val.Fields[0].U64()
				if p.Fields[0].Hex != guid {
					if price != 0 || p.Fields[0].Hex == reel.GUID {
						t.Fatal("重复报价或错误轮体行")
					}
					continue
				}
				if p.Fields[1].U32() != 0 || price != 364770 || *job.Fields[0].Str != gearID || p.Fields[3].Val.Fields[0].U64() != 0 {
					t.Fatalf("传动装置诊断错误，报价 %d", price)
				}
				found = true
			}
			if !found {
				t.Fatal("未按装置 GUID 返回诊断")
			}
			if _, err := db.EnsureProfile(ctx, uid); err != nil {
				t.Fatal(err)
			}
			if err := db.UpdateBalance(ctx, uid, 1_000_000, 0, 0); err != nil {
				t.Fatal(err)
			}
			req := snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), gearID, 364770)
			ok, charged := runWorkshopOrderViaDispatch(t, srv, req)
			if !ok || charged != 364770 || mustItem(t, db, reel.GUID).Durability < .99999 {
				t.Fatalf("装置修复失败，扣费 %d", charged)
			}
		})
	}
}

func TestWorkshopRepairPricingModes(t *testing.T) {
	t.Parallel()
	srv, _ := newStaticRigTestServer(t)
	for _, tc := range []struct {
		host, id          string
		cat, light, heavy int64
	}{
		{"feeder_10125_FD360", "rcs_basic_fd", 5, 420, 420},
		{"spin_5354", "zmn_bb_sp_plt", 7, 45596, 45596},
		{"spin_5354", "zmn_spool_jsx20S", 8, 91193, 91193},
		{"spin_5354", "rgm_zmn_jsx20s", 52, 91193, 273578},
		{"spin_5354", "zmn_reel_oil", 10, 4770, 4770},
	} {
		for life, want := range map[float64]int64{1: 0, .75: tc.light, .25: tc.heavy} {
			if got, _ := testWorkshopRates(t, srv, tc.host).line(tc.id, tc.cat, life, true); got != want {
				t.Errorf("%s life=%v got=%d want=%d", tc.id, life, got, want)
			}
		}
	}
}

func TestWorkshopBurnedWasherDoesNotBreakGear(t *testing.T) {
	t.Parallel()
	srv, db := newStaticRigTestServer(t)
	reel, _ := seedWornWorkshopReel(t, srv, db, 1, 0, 1, 0)
	tree, err := srv.ItemToTree(t.Context(), reel)
	if err != nil {
		t.Fatal(err)
	}
	gear, _ := snapshotPart(t, srv, tree.Fields, reelPartCatGear)
	if reelChildDurability(gear) != 1 {
		t.Fatal("摩擦片烧穿时背包不应显示装置损坏")
	}
	slots := workshopSlots(srv.repairPartsOf(t.Context(), reel))
	if len(slots) != 1 || slots[0] != uint32(reelPartCatWasher) {
		t.Fatalf("磨穿摩擦片错误归因 %v", slots)
	}
	c := &Ctx{Sess: newProbeSess(srv), Tree: snapshotWorkshopRequestPart(reel.GUID, uint32(reelPartCatGear), "tama_reel_oil", 0), Log: logging.Discard()}
	for _, handler := range []Handler{hWorkshopPreview, hWorkshopOrder} {
		if _, ok := handler(c); ok {
			t.Fatal("不应将轮油装进传动装置槽")
		}
	}
}
