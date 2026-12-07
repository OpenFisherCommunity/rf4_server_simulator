package gameserver

import (
	"context"
	"encoding/json"
	"math"
	"testing"

	"rf4server/internal/proto"
	"rf4server/internal/store"
)

// 型号属性覆盖必须一路贯通：写覆盖表 → item_def 视图合并 → 实例投影 → 客户端下发
// 字段。任何一环漏掉，都会表现成"后台改了数字，游戏里没变"或"界面变了、搏鱼还是
// 按老数值断线"。
//
// 换算基准取 gear_physics.go 注释里记录的实测值：位型 1096821190 表示 14.01kg。
// 不复用生产换算式自证，否则两边一起错也看不出来。

const (
	probeLoadKey      = gearAttrMaxLoad // attrs 里的载荷/拉力键
	probeStrengthCS   = csStrength      // 实例上承接它的 wire 字段
	probeLoadBits     = 1096821190      // = 14.01
	probeLoadKg       = 14.01
	probeOverrideUID  = int64(1000001)
	probeToleranceKg  = 5e-3
	probeToleranceRaw = 1e-4
)

// probeGearItemID 从静态目录取一根带载荷字段的竿，型号名不写死。
func probeGearItemID(t *testing.T, db *store.DB) (string, float64) {
	t.Helper()
	var itemID, raw string
	err := db.SQL.QueryRow(`
		SELECT item_id, COALESCE(attrs_json,'{}') FROM item_def
		WHERE category=3 AND json_extract(attrs_json,'$.`+probeLoadKey+`') IS NOT NULL
		ORDER BY numeric_id LIMIT 1`).Scan(&itemID, &raw)
	if err != nil {
		t.Fatalf("取样竿失败: %v", err)
	}
	attrs := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		t.Fatalf("解析静态属性: %v", err)
	}
	bits, ok := attrs[probeLoadKey].(float64)
	if !ok {
		t.Fatalf("取样型号 %s 没有数值载荷字段", itemID)
	}
	return itemID, bits
}

// instanceStrengthKg 读实例上被投影出来的强度字段。
//
// 同时给两个读数：一个走项目现成的 wireFloatAt（生产读法），一个是 fields_json 里
// 的原始 u32 位型。只有两者都对得上常量，才说明既没算错也没存错。
func instanceStrengthKg(t *testing.T, db *store.DB, guid string) (float64, uint64, *store.Item) {
	t.Helper()
	it, err := db.GetItemByGUID(context.Background(), guid)
	if err != nil {
		t.Fatalf("回读实例: %v", err)
	}
	fields, err := FieldsFromJSON(it.FieldsJSON)
	if err != nil {
		t.Fatalf("解析实例快照: %v", err)
	}
	idx := fieldIdxByCS(it.WireClass, probeStrengthCS)
	if idx < 0 || idx >= len(fields) {
		t.Fatalf("wire 类 %s 没有强度字段 %s", it.WireClass, probeStrengthCS)
	}
	obj := &proto.Value{Kind: proto.KindObj, Class: it.WireClass, Fields: fields}
	v, ok := wireFloatAt(obj, probeStrengthCS)
	if !ok {
		t.Fatalf("强度字段读不出浮点值: %+v", fields[idx])
	}
	return v, u64Of(fields[idx].Num), it
}

func setOverride(t *testing.T, db *store.DB, itemID string, bits float64) {
	t.Helper()
	patch, err := json.Marshal(map[string]any{probeLoadKey: bits})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(t.Context(), itemID, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}
}

func TestGearOverrideReachesOwnedInstance(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID, originBits := probeGearItemID(t, db)
	if originBits == probeLoadBits {
		t.Skipf("取样型号 %s 的载荷位型正好等于探针常量，换一根才能证明改动生效", itemID)
	}

	rod, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿: %v", err)
	}
	before, _, _ := instanceStrengthKg(t, db, rod.GUID)

	setOverride(t, db, itemID, probeLoadBits)
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	after, afterBits, _ := instanceStrengthKg(t, db, rod.GUID)
	if math.Abs(after-before) < probeToleranceRaw {
		t.Fatalf("覆盖 + 刷新后实例强度仍是 %v，改动没有落到手上那一件", after)
	}
	if math.Abs(after-probeLoadKg) > probeToleranceKg {
		t.Fatalf("实例强度 = %v，期望约 %v", after, probeLoadKg)
	}
	// 位型走字面常量：不经任何生产换算，防止换算与读取用同一个函数一起错。
	if afterBits != probeLoadBits {
		t.Fatalf("fields_json 里的强度位型 = %d，期望 %d（即 %.2fkg）", afterBits, probeLoadBits, probeLoadKg)
	}

	// 客户端读的是下发对象，必须和库里算出来的是同一个数。
	fresh, err := db.GetItemByGUID(ctx, rod.GUID)
	if err != nil {
		t.Fatalf("回读实例: %v", err)
	}
	tree, err := srv.ItemToTree(ctx, fresh)
	if err != nil {
		t.Fatalf("下发对象: %v", err)
	}
	idx := fieldIdxByCS(fresh.WireClass, probeStrengthCS)
	if idx < 0 || idx >= len(tree.Fields) {
		t.Fatalf("下发对象里没有强度字段 %s", probeStrengthCS)
	}
	// 强度在 U32 承载的类上是位型、在 FLOAT 类上是浮点，按项目的读法取值。
	clientValue, ok := wireFloatAt(tree, probeStrengthCS)
	if !ok {
		t.Fatalf("下发对象的强度读不出来： %+v", tree.Fields[idx])
	}
	if math.Abs(clientValue-probeLoadKg) > probeToleranceKg {
		t.Fatalf("客户端读到的强度 = %v，期望约 %v", clientValue, probeLoadKg)
	}

	// 覆盖之后新造的实例也要直接带新值，否则同一型号会有两套数。
	rod2, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("再造一根: %v", err)
	}
	if v, _, _ := instanceStrengthKg(t, db, rod2.GUID); math.Abs(v-probeLoadKg) > probeToleranceKg {
		t.Fatalf("覆盖后新造实例强度 = %v，期望约 %v", v, probeLoadKg)
	}
}

// TestGearOverrideKeepsInstanceState 刷新只重算物理投影。耐久、数量、存放位置都是
// 玩家状态，被冲掉就等于把用过的装备还原成出厂件。
func TestGearOverrideKeepsInstanceState(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID, originBits := probeGearItemID(t, db)
	if originBits == probeLoadBits {
		t.Skip("取样型号与探针常量相同")
	}

	rod, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿: %v", err)
	}
	if _, err := db.SQL.ExecContext(ctx,
		`UPDATE item SET durability=0.5, qty=3, container='house', slot=7 WHERE guid=?`,
		rod.GUID); err != nil {
		t.Fatalf("设置实例状态: %v", err)
	}

	setOverride(t, db, itemID, probeLoadBits)
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	after, err := db.GetItemByGUID(ctx, rod.GUID)
	if err != nil {
		t.Fatalf("回读实例: %v", err)
	}
	if after.Durability != 0.5 {
		t.Fatalf("耐久被改动: 期望 0.5，得到 %v", after.Durability)
	}
	if after.Qty != 3 {
		t.Fatalf("数量被改动: 期望 3，得到 %v", after.Qty)
	}
	if after.Container != "house" || after.Slot != 7 {
		t.Fatalf("存放位置被改动: %s/%d", after.Container, after.Slot)
	}
	if after.GUID != rod.GUID || after.ItemID != rod.ItemID || after.NumericID != rod.NumericID {
		t.Fatalf("实例身份被改动")
	}
	// 耐久一半的竿，强度按同一套投影算式打折，不该拿到满值。
	v, _, _ := instanceStrengthKg(t, db, rod.GUID)
	if v > probeLoadKg {
		t.Fatalf("半耐久实例强度 %v 超过出厂值 %v", v, probeLoadKg)
	}
}

// TestGearOverrideCoversEveryContainer 装配在钓组上、放在屋里的实例同样是玩家看到
// 的那一件，不能只刷背包。
func TestGearOverrideCoversEveryContainer(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID, originBits := probeGearItemID(t, db)
	if originBits == probeLoadBits {
		t.Skip("取样型号与探针常量相同")
	}

	for _, container := range []string{"backpack", "rig", "house", "native:18"} {
		if _, err := srv.CreateItem(ctx, probeOverrideUID, itemID, container, 1); err != nil {
			t.Fatalf("在 %s 造竿: %v", container, err)
		}
	}
	setOverride(t, db, itemID, probeLoadBits)
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	rows, err := db.ListItemInstancesByItemID(ctx, itemID)
	if err != nil {
		t.Fatalf("列出实例: %v", err)
	}
	if len(rows) < 4 {
		t.Fatalf("只列出 %d 件实例，期望覆盖全部容器", len(rows))
	}
	for _, it := range rows {
		v, _, _ := instanceStrengthKg(t, db, it.GUID)
		if math.Abs(v-probeLoadKg) > probeToleranceKg {
			t.Fatalf("容器 %s 里的实例没刷新: %v", it.Container, v)
		}
	}
}

// TestGearOverrideRestoreReturnsToStatic 清掉覆盖再刷新，实例必须回到静态原值：
// 玩家点"恢复默认"之后不该留着改过的数字。
func TestGearOverrideRestoreReturnsToStatic(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID, originBits := probeGearItemID(t, db)
	if originBits == probeLoadBits {
		t.Skip("取样型号与探针常量相同")
	}

	rod, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿: %v", err)
	}
	setOverride(t, db, itemID, probeLoadBits)
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})
	if v, _, _ := instanceStrengthKg(t, db, rod.GUID); math.Abs(v-probeLoadKg) > probeToleranceKg {
		t.Fatalf("先决条件没建立：覆盖后强度 = %v，期望约 %v", v, probeLoadKg)
	}

	if err := db.DeleteItemAttrOverride(ctx, itemID); err != nil {
		t.Fatalf("清除覆盖: %v", err)
	}
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	v, _, _ := instanceStrengthKg(t, db, rod.GUID)
	want := float64(math.Float32frombits(uint32(uint64(originBits))))
	if math.Abs(v-want) > probeToleranceKg {
		t.Fatalf("恢复后强度 = %v，期望回到静态值 %v", v, want)
	}
}

// TestReelRootOverrideReachesInstance 渔轮界面上的锁轮公斤数来自轮根强度，而它不在
// 装备定义里（来自内置规格表）。覆盖必须同时改到界面数值和本体机械承力，只改一边
// 就会出现"显示 99kg、搏鱼还按 36kg 断"。
func TestReelRootOverrideReachesInstance(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()

	// 型号从表里派生：必须是内置规格表收录的轮，否则走的是回退口径。
	rows, err := db.SQL.QueryContext(ctx,
		`SELECT item_id FROM item_def WHERE category=6 ORDER BY numeric_id LIMIT 400`)
	if err != nil {
		t.Fatalf("列渔轮: %v", err)
	}
	var candidates []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			candidates = append(candidates, id)
		}
	}
	rows.Close()

	var itemID string
	var builtin float64
	for _, id := range candidates {
		if spec, ok := reelRootSpec(id); ok && spec > 0 {
			itemID, builtin = id, spec
			break
		}
	}
	if itemID == "" {
		t.Skip("静态目录里没有命中内置轮根规格表的渔轮")
	}

	reel, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造轮: %v", err)
	}
	before, _ := wireFloatAt(srv.mustItemValue(t, db, reel.GUID), probeStrengthCS)
	if math.Abs(before-builtin) > probeToleranceKg*20 {
		t.Logf("出厂轮根 %v 与内置标称 %v 有差（轴承耐久），按实测比例推算期望", before, builtin)
	}
	ratio := 1.0
	if builtin > 0 {
		ratio = before / builtin
	}

	const wantRoot = 99.5
	if _, err := db.SQL.ExecContext(ctx,
		`INSERT OR REPLACE INTO reel_spec_override(item_id,root_spec,note,updated_by) VALUES(?,?,?,?)`,
		itemID, wantRoot, "probe", "tester"); err != nil {
		t.Fatalf("写轮根覆盖: %v", err)
	}
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	after, _ := wireFloatAt(srv.mustItemValue(t, db, reel.GUID), probeStrengthCS)
	if math.Abs(after-before) < probeToleranceRaw {
		t.Fatalf("覆盖轮根后界面数值没动，仍是 %v", after)
	}
	if want := wantRoot * ratio; math.Abs(after-want) > probeToleranceKg*2 {
		t.Fatalf("覆盖后轮根 = %v，期望约 %v（%.2f × 耐久比 %.4f）", after, want, wantRoot, ratio)
	}

	// 结算侧必须吃同一个数：本体机械承力按轮根算。
	fresh, err := db.GetItemByGUID(ctx, reel.GUID)
	if err != nil {
		t.Fatalf("回读: %v", err)
	}
	fields, err := FieldsFromJSON(fresh.FieldsJSON)
	if err != nil {
		t.Fatalf("解析: %v", err)
	}
	locked := srv.reelEffectiveLockedDragInFields(ctx, fresh, fields,
		srv.reelBaseDragFromRow(ctx, fresh), fresh.Durability, 1, 1)
	if locked <= 0 {
		t.Fatalf("机械承力算出 %v，覆盖没有传导到结算", locked)
	}

	if err := db.DeleteReelSpecOverride(ctx, itemID); err != nil {
		t.Fatalf("清除覆盖: %v", err)
	}
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})
	back, _ := wireFloatAt(srv.mustItemValue(t, db, reel.GUID), probeStrengthCS)
	if math.Abs(back-before) > probeToleranceKg {
		t.Fatalf("清除后轮根 = %v，期望回到 %v", back, before)
	}
}

// mustItemValue 读回实例并包成可查询的 wire 对象。
func (s *Server) mustItemValue(t *testing.T, db *store.DB, guid string) *proto.Value {
	t.Helper()
	it, err := db.GetItemByGUID(context.Background(), guid)
	if err != nil {
		t.Fatalf("回读实例: %v", err)
	}
	fields, err := FieldsFromJSON(it.FieldsJSON)
	if err != nil {
		t.Fatalf("解析实例快照: %v", err)
	}
	return &proto.Value{Kind: proto.KindObj, Class: it.WireClass, Fields: fields}
}

// TestGearOverrideNoopCases 未知型号与空型号都不该动任何实例。
func TestGearOverrideNoopCases(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID, _ := probeGearItemID(t, db)

	rod, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿: %v", err)
	}
	for _, target := range []string{"", "__no_such_rod__"} {
		count, err := srv.applyGearOverride(ctx, target)
		if err != nil {
			t.Fatalf("空操作却报错 %q: %v", target, err)
		}
		if count != 0 {
			t.Fatalf("%q 刷了 %d 件，期望 0", target, count)
		}
	}
	unchanged, err := db.GetItemByGUID(ctx, rod.GUID)
	if err != nil {
		t.Fatalf("回读实例: %v", err)
	}
	if unchanged.FieldsJSON != rod.FieldsJSON {
		t.Fatalf("空操作改动了实例快照")
	}
}

// instanceFloatAt 读实例快照里某个 wire 字段的浮点值。
func instanceFloatAt(t *testing.T, db *store.DB, guid, csName string) float64 {
	t.Helper()
	it, err := db.GetItemByGUID(t.Context(), guid)
	if err != nil || it == nil {
		t.Fatalf("读实例 %s: err=%v", guid, err)
	}
	fields, err := FieldsFromJSON(it.FieldsJSON)
	if err != nil {
		t.Fatalf("解析实例快照: %v", err)
	}
	obj := &proto.Value{Kind: proto.KindObj, Class: it.WireClass, Fields: fields}
	v, ok := wireFloatAt(obj, csName)
	if !ok {
		t.Fatalf("实例 %s（%s）读不出字段 %s", guid, it.WireClass, csName)
	}
	return v
}

// TestGearOverrideProjectsSensitivity 竿的灵敏度在实例上是独立一格（cnolibojkao f7）。
// 创建时抄了定义值（实测 cast_10160_F70H 的 f7=0.883=静态 ddebfbbjppk），但重投影以前
// 只写强度不写它，于是后台改完灵敏度，手上那件仍是出厂数，那一行永远不动。
func TestGearOverrideProjectsSensitivity(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()

	var itemID string
	var rawBits float64
	err := db.SQL.QueryRow(`
		SELECT item_id, COALESCE(json_extract(attrs_json,'$.ddebfbbjppk'),0)
		FROM item_def
		WHERE category=3 AND COALESCE(json_extract(attrs_json,'$.ddebfbbjppk'),0) > 0
		ORDER BY numeric_id LIMIT 1`).Scan(&itemID, &rawBits)
	if err != nil {
		t.Skipf("找不到带灵敏度的鱼竿: %v", err)
	}
	fromDef := float64(math.Float32frombits(uint32(rawBits)))

	rod, err := srv.CreateItem(ctx, probeOverrideUID, itemID, "backpack", 1)
	if err != nil {
		t.Fatalf("造竿 %s: %v", itemID, err)
	}
	// 先钉住夹具：这一格出厂确实抄了定义值，否则"改后变了"可能一直是 0。
	before := instanceFloatAt(t, db, rod.GUID, gearAttrSensitivity)
	if math.Abs(before-fromDef) > 1e-4 {
		t.Fatalf("夹具没建立：实例灵敏度 %v，定义 %v", before, fromDef)
	}
	if before == 0.42 {
		t.Skip("样本灵敏度正好等于目标值，换一根才能证明改动生效")
	}

	patch, err := json.Marshal(map[string]any{gearAttrSensitivity: float64(math.Float32bits(0.42))})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, itemID, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写覆盖: %v", err)
	}
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})

	after := instanceFloatAt(t, db, rod.GUID, gearAttrSensitivity)
	if math.Abs(after-0.42) > 1e-3 {
		t.Fatalf("改完实例灵敏度 = %v，期望 0.42（重投影漏了 f7 这一格）", after)
	}

	if err := db.DeleteItemAttrOverride(ctx, itemID); err != nil {
		t.Fatalf("清覆盖: %v", err)
	}
	srv.execAdminCmd(&AdminCommand{Op: "apply_gear_override", ItemID: itemID})
	back := instanceFloatAt(t, db, rod.GUID, gearAttrSensitivity)
	if math.Abs(back-fromDef) > 1e-4 {
		t.Fatalf("恢复默认后灵敏度 = %v，应回到出厂 %v", back, fromDef)
	}
}
