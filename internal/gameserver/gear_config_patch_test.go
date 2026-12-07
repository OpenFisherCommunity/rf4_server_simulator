package gameserver

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"testing"

	"rf4server/internal/proto"
	"rf4server/internal/wiregen"
)

// 客户端启动时拉的 type_1 就是物品总表，装备详情页那几行数字和赠送技能都从它来。
// 这里钉住四件事：数值真的被换掉、技能等级真的被换掉、新增技能真的多出一条、
// 以及没有覆盖时一个字节都不动（否则客户端每次启动都要多拉 2.2MB）。

const gearCfgProbeRod = "cast_10163_M100HH"

// decodeGearTable 解出整张物品表。
func decodeGearTable(t *testing.T, data []byte) *proto.Value {
	t.Helper()
	root, _, err := proto.DecodeValue(data, 0, wiregen.Table())
	if err != nil {
		t.Fatalf("解析物品表: %v", err)
	}
	if root.Kind != proto.KindArgs {
		t.Fatalf("根节点不是数组：%s", root.Kind)
	}
	return root
}

// findGearItem 按 systemID 取物品定义。
func findGearItem(t *testing.T, root *proto.Value, itemID string) *proto.Value {
	t.Helper()
	for _, it := range root.Items {
		if it == nil || it.Kind != proto.KindObj || it.TypeID != gearItemTypeID {
			continue
		}
		if len(it.Fields) <= gearItemModifiers {
			continue
		}
		if s := it.Fields[gearItemSystemID].Str; s != nil && *s == itemID {
			return it
		}
	}
	t.Fatalf("物品表里找不到 %s", itemID)
	return nil
}

// gearModList 把修正数组摊平成便于断言的形式。
func gearModList(t *testing.T, it *proto.Value) []gearModifier {
	t.Helper()
	field := it.Fields[gearItemModifiers]
	if field.Val == nil || field.Val.Kind != proto.KindArgs {
		return nil
	}
	out := make([]gearModifier, 0, len(field.Val.Items))
	for _, el := range field.Val.Items {
		if el == nil || el.Kind != proto.KindObj {
			continue
		}
		m := gearModifier{kind: int(fieldNum(el, 3)), seq: int(fieldNum(el, 4))}
		switch el.TypeID {
		case wireModSkill:
			m.node = int(fieldNum(el, 0))
			m.level = int(fieldNum(el, 1))
		case wireModMastery:
			m.cat = int(fieldNum(el, 0))
			m.bits = uint32(fieldNum(el, 1))
		}
		out = append(out, m)
	}
	return out
}

// staticModifiers 取某型号出厂数组的 JSON 形态（和后台保存时提交的形状一致）。
func staticModifiers(t *testing.T, srv *Server, itemID string) []any {
	t.Helper()
	attrs, err := srv.DB.StaticItemAttrs(context.Background(), itemID)
	if err != nil {
		t.Fatalf("读静态属性: %v", err)
	}
	list, _ := attrs["dmcgapifbdm"].([]any)
	return list
}

func TestGearConfigPatchRewritesRodDetail(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()

	static, err := db.StaticItemAttrs(ctx, gearCfgProbeRod)
	if err != nil {
		t.Fatalf("读静态属性: %v", err)
	}
	originMax, ok := static["kngaaefkpka"]
	if !ok {
		t.Fatalf("%s 没有 MaxLoad 字段", gearCfgProbeRod)
	}

	freshBits := math.Float32bits(555)
	patch, err := json.Marshal(map[string]any{"kngaaefkpka": freshBits})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, gearCfgProbeRod, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	origin, err := decompressConfig(raw)
	if err != nil {
		t.Fatalf("解出厂包: %v", err)
	}

	blob, sha, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	if sha == "" {
		t.Fatal("重写后没有 SHA1，客户端无法判断要不要重拉")
	}
	if bytes.Equal(blob, raw) {
		t.Fatal("覆盖写进去了，配置包却和出厂一致")
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}
	// 有按型号覆盖时必须真的重写：解压后仍是合法的配置表，且和出厂包不同。
	if bytes.Equal(patched, origin) {
		t.Fatal("写入覆盖后配置包不应与出厂包一致")
	}

	// 数值区第 5 项是 MaxLoad（rodConfigFields 顺序）。
	want := uint64(math.Float32bits(555))
	before := findGearItem(t, decodeGearTable(t, origin), gearCfgProbeRod)
	after := findGearItem(t, decodeGearTable(t, patched), gearCfgProbeRod)
	if got := uint64(attrNumberOf(originMax)); got == want {
		t.Skip("取样型号出厂值正好等于探针值")
	}
	if got := fieldNum(after, gearValueFieldStart+5); got != want {
		t.Fatalf("MaxLoad 位型没写成 555：槽里是 %d（约 %v kg），期望 %d",
			got, math.Float32frombits(uint32(got)), want)
	}

	// 其它数值字段必须原样：错一位客户端就把硬度当 MaxLoad。
	for i, spec := range rodConfigFields {
		if spec.key == "kngaaefkpka" {
			continue
		}
		if a, b := fieldNum(before, gearValueFieldStart+i), fieldNum(after, gearValueFieldStart+i); a != b {
			t.Fatalf("字段 %s 被误改：%d -> %d", spec.key, a, b)
		}
	}

	// 再算一次必须命中缓存，且结果一致（指纹没变）。
	again, sha2, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("二次重写: %v", err)
	}
	if sha2 != sha || !bytes.Equal(again, blob) {
		t.Fatal("覆盖表没变，重写结果却在变——客户端会反复重拉")
	}
}

// attrNumberOf 把 attrs_json 里的数值取成整型位型。
func attrNumberOf(v any) int64 {
	if f, ok := v.(float64); ok {
		return int64(f)
	}
	return 0
}

// TestGearConfigPatchRewritesSkillLevel 改技能等级必须落到 f27 数组里那条的等级字段，
// 不能只改后台数据库。
func TestGearConfigPatchRewritesSkillLevel(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()

	list := staticModifiers(t, srv, gearCfgProbeRod)
	if len(list) == 0 {
		t.Fatalf("%s 出厂没有修正数组，换一根样本", gearCfgProbeRod)
	}
	// 找一条送技能的条目，把等级改成 9。
	target := -1
	for i, raw := range list {
		m, _ := raw.(map[string]any)
		if int(jsonNum(m["fopbhlmkcpe"])) == gearModSkill {
			target = i
			m["oalocpjcokm"] = float64(9)
			break
		}
	}
	if target < 0 {
		t.Fatalf("%s 出厂没有送技能条目", gearCfgProbeRod)
	}
	node := int(jsonNum(list[target].(map[string]any)["iiijkdapekg"]))

	patch, err := json.Marshal(map[string]any{"dmcgapifbdm": list})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, gearCfgProbeRod, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	blob, _, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}

	it := findGearItem(t, decodeGearTable(t, patched), gearCfgProbeRod)
	mods := gearModList(t, it)
	found := false
	for _, m := range mods {
		if m.kind == gearModSkill && m.node == node {
			found = true
			if m.level != 9 {
				t.Fatalf("节点 %d 的等级是 %d，期望 9", node, m.level)
			}
		}
	}
	if !found {
		t.Fatalf("重写后找不到节点 %d：%+v", node, mods)
	}
	// 条目总数不能变（只改等级，不该顺手删掉别的）。
	if len(mods) != len(list) {
		t.Fatalf("改等级后条目数从 %d 变成 %d", len(list), len(mods))
	}
}

// TestGearConfigPatchAddsSkill 新增一条技能：数组会长出一条，且整表仍然能被解析
// （变长以后后面的记录不能错位）。
func TestGearConfigPatchAddsSkill(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()

	list := staticModifiers(t, srv, gearCfgProbeRod)
	before := 0
	for _, raw := range list {
		if int(jsonNum(raw.(map[string]any)["fopbhlmkcpe"])) == gearModSkill {
			before++
		}
	}

	// 追加一个出厂没有的节点，形状照抄后台提交的写法。
	list = append(list, map[string]any{
		"fopbhlmkcpe": float64(gearModSkill),
		"iiijkdapekg": float64(716),
		"oalocpjcokm": float64(2),
		"liampcgfchp": float64(13),
		"jgjhipncckj": true,
	})
	patch, err := json.Marshal(map[string]any{"dmcgapifbdm": list})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, gearCfgProbeRod, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	blob, _, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}

	// 整表必须还能解（变长插入没有破坏后续记录）。
	root := decodeGearTable(t, patched)
	if len(root.Items) == 0 {
		t.Fatal("重写后整表解不出条目")
	}
	it := findGearItem(t, root, gearCfgProbeRod)
	mods := gearModList(t, it)
	after := 0
	level := 0
	for _, m := range mods {
		if m.kind != gearModSkill {
			continue
		}
		after++
		if m.node == 716 {
			level = m.level
		}
	}
	if after != before+1 {
		t.Fatalf("技能条目从 %d 变成 %d，期望多一条", before, after)
	}
	if level != 2 {
		t.Fatalf("新增的节点 716 等级是 %d，期望 2", level)
	}
	// 数组头里的条目数也得跟着长，否则客户端只读前 N 条。
	if got := len(it.Fields[gearItemModifiers].Val.Items); got != len(list) {
		t.Fatalf("数组头条目数 %d，期望 %d", got, len(list))
	}
}

func TestGearConfigNoOverrideKeepsFactoryBlob(t *testing.T) {
	srv, _ := newStaticRigTestServer(t)
	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	blob, sha, err := srv.rebuildGearConfig(context.Background(), raw)
	if err != nil {
		t.Fatalf("无覆盖时重写: %v", err)
	}
	// 没有任何按型号覆盖时，配置包保持出厂原样；SHA 仍要能算出来。
	if !bytes.Equal(blob, raw) {
		t.Fatal("没有覆盖时不应改写配置包")
	}
	if sha == "" {
		t.Fatal("没有 SHA1")
	}
	again, sha2, err := srv.rebuildGearConfig(context.Background(), raw)
	if err != nil {
		t.Fatalf("二次重写: %v", err)
	}
	if sha2 != sha || !bytes.Equal(again, blob) {
		t.Fatal("无覆盖时两次重写结果不一致，客户端会反复重拉")
	}
}

// TestGearConfigPatchWritesXPBonus 经验加成（type 9）也要写进表：它属于同一数组，
// 但比率存在 kdhkgjcjpel、wire 上是 type 111 的 U32 字段。
func TestGearConfigPatchWritesXPBonus(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const rod = "bolo_10022_LB400"

	list := staticModifiers(t, srv, rod)
	found := false
	for _, raw := range list {
		m, _ := raw.(map[string]any)
		if int(jsonNum(m["fopbhlmkcpe"])) != gearModXP {
			continue
		}
		m["kdhkgjcjpel"] = float64(math.Float32bits(0.6)) // 60%
		found = true
	}
	if !found {
		t.Skipf("%s 出厂不带经验加成，换一根样本", rod)
	}

	patch, err := json.Marshal(map[string]any{"dmcgapifbdm": list})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, rod, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	blob, _, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}
	it := findGearItem(t, decodeGearTable(t, patched), rod)
	want := uint32(math.Float32bits(0.6))
	got := false
	for _, el := range it.Fields[gearItemModifiers].Val.Items {
		if el == nil || el.TypeID != wireModXP {
			continue
		}
		if uint32(fieldNum(el, 0)) != want {
			t.Fatalf("经验加成位型是 %d，期望 %d", fieldNum(el, 0), want)
		}
		if int(fieldNum(el, 3)) != gearModXP {
			t.Fatalf("类别字段是 %d，期望 9", fieldNum(el, 3))
		}
		got = true
	}
	if !got {
		t.Fatal("重写后数组里没有经验加成条目")
	}
	// 经验加成改了，技能条目不能跟着消失。
	beforeSkills := 0
	for _, raw := range list {
		if int(jsonNum(raw.(map[string]any)["fopbhlmkcpe"])) == gearModSkill {
			beforeSkills++
		}
	}
	afterSkills := 0
	for _, el := range it.Fields[gearItemModifiers].Val.Items {
		if el != nil && el.TypeID == wireModSkill {
			afterSkills++
		}
	}
	if afterSkills != beforeSkills {
		t.Fatalf("技能条目从 %d 变成 %d", beforeSkills, afterSkills)
	}
}

// findGearItemOf 按类型和型号键取物品定义。渔轮和鱼竿的型号键放在不同字段上。
func findGearItemOf(t *testing.T, root *proto.Value, typeID uint32, sidIdx int, itemID string) *proto.Value {
	t.Helper()
	for _, it := range root.Items {
		if it == nil || it.Kind != proto.KindObj || it.TypeID != typeID {
			continue
		}
		if len(it.Fields) <= sidIdx {
			continue
		}
		if s := it.Fields[sidIdx].Str; s != nil && *s == itemID {
			return it
		}
	}
	t.Fatalf("物品表里找不到 %s（类型 %d）", itemID, typeID)
	return nil
}

// TestGearConfigPatchRewritesReelDetail 渔轮的详情页数值不在一条连着的字段带上：
// 自重和「面板按克显示」那项在顶层，最大刹车在刹车片子对象、线容量在线杯子对象里。
// 这里钉住三处都真的写进去了，而且没碰相邻的字段。
func TestGearConfigPatchRewritesReelDetail(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const reel = "bclp_7007"

	dragBits := uint64(math.Float32bits(199))
	capBits := uint64(math.Float32bits(2125))
	forceBits := uint64(math.Float32bits(49))
	patch, err := json.Marshal(map[string]any{
		"mlfjkaoicdn": map[string]any{"omghfmdfjpc": dragBits},
		"dlfjnokncfl": map[string]any{"djcepbpigpe": capBits},
		"dakogfmkclb": forceBits,
	})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, reel, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	origin, err := decompressConfig(raw)
	if err != nil {
		t.Fatalf("解出厂包: %v", err)
	}
	blob, _, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}
	// 有按型号覆盖时必须真的重写：解压后仍是合法的配置表，且和出厂包不同。
	if bytes.Equal(patched, origin) {
		t.Fatal("写入覆盖后配置包不应与出厂包一致")
	}

	before := findGearItemOf(t, decodeGearTable(t, origin), reelItemTypeID, reelItemSystemID, reel)
	after := findGearItemOf(t, decodeGearTable(t, patched), reelItemTypeID, reelItemSystemID, reel)

	// 最大刹车：f7（刹车片子对象）的 f0。
	if got := fieldNum(after, 11); got != forceBits {
		t.Fatalf("基础制动力位型 %d，期望 %d（约 %v）", got, forceBits, math.Float32frombits(uint32(got)))
	}
	if got := fieldNum(after.Fields[7].Val, 0); got != dragBits {
		t.Fatalf("最大刹车位型 %d，期望 %d（约 %v kg）", got, dragBits, math.Float32frombits(uint32(got)))
	}
	if got := fieldNum(after.Fields[6].Val, 2); got != capBits {
		t.Fatalf("线容量系数位型 %d，期望 %d（约 %v）", got, capBits, math.Float32frombits(uint32(got)))
	}

	// 没点到的字段必须原样：轮型、线杯规格、自重、传动比。
	if a, b := fieldNum(before, 0), fieldNum(after, 0); a != b {
		t.Fatalf("轮型被误改：%d -> %d", a, b)
	}
	if a, b := fieldNum(before, 3), fieldNum(after, 3); a != b {
		t.Fatalf("渔轮自重被误改：%d -> %d", a, b)
	}
	if a, b := fieldNum(before.Fields[15].Val, 0), fieldNum(after.Fields[15].Val, 0); a != b {
		t.Fatalf("传动比被误改：%d -> %d", a, b)
	}
	if a, b := fieldNum(before.Fields[6].Val, 1), fieldNum(after.Fields[6].Val, 1); a != b {
		t.Fatalf("线杯自重被误改：%d -> %d", a, b)
	}
}

// TestGearConfigPatchReelNestedFlatten 后台存的嵌套对象必须摊成 "a.b" 才能对上
// 字段路径；这条只测解析，不碰真表。
func TestGearConfigPatchReelNestedFlatten(t *testing.T) {
	row, err := parseConfigPatch("bclp_7007",
		`{"dakogfmkclb":1111752704,"dlfjnokncfl":{"djcepbpigpe":1157943296},"mlfjkaoicdn":{"omghfmdfjpc":1128726528}}`)
	if err != nil {
		t.Fatalf("解析补丁: %v", err)
	}
	if got := row.values["dakogfmkclb"]; got != 1111752704 {
		t.Fatalf("顶层字段 = %d", got)
	}
	if got := row.values["dlfjnokncfl.djcepbpigpe"]; got != 1157943296 {
		t.Fatalf("线容量 = %d", got)
	}
	if got := row.values["mlfjkaoicdn.omghfmdfjpc"]; got != 1128726528 {
		t.Fatalf("最大刹车 = %d", got)
	}
}

// TestGearConfigPatchSpoolSyncsReelCopies 渔轮的线杯是独立配件，但每条渔轮记录里
// 还内联了一份副本。改线杯参数必须两份都改：只改独立条目，服务端判定变了、
// 客户端详情页还是旧数。
func TestGearConfigPatchSpoolSyncsReelCopies(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const spool = "zmn_spool_lp_jetseries_jsx"

	capBits := uint64(math.Float32bits(999))
	patch, err := json.Marshal(map[string]any{"djcepbpigpe": capBits})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, spool, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	origin, err := decompressConfig(raw)
	if err != nil {
		t.Fatalf("解出厂包: %v", err)
	}
	blob, _, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}
	if bytes.Equal(patched, origin) {
		t.Fatal("写入覆盖后配置包不应与出厂包一致")
	}

	// 1) 独立配件条目自己得改。
	beforePart := findGearItemOf(t, decodeGearTable(t, origin), wireSpool, 7, spool)
	afterPart := findGearItemOf(t, decodeGearTable(t, patched), wireSpool, 7, spool)
	if got := fieldNum(afterPart, 2); got != capBits {
		t.Fatalf("线杯容量系数位型 %d，期望 %d", got, capBits)
	}
	if a, b := fieldNum(beforePart, 1), fieldNum(afterPart, 1); a != b {
		t.Fatalf("线杯自重被误改：%d -> %d", a, b)
	}

	// 2) 每条装着这个线杯的渔轮，内联副本也得跟着改。
	beforeReels := reelCopiesOf(t, decodeGearTable(t, origin), spool)
	afterReels := reelCopiesOf(t, decodeGearTable(t, patched), spool)
	if len(beforeReels) == 0 {
		t.Fatalf("表里没有装 %s 的渔轮，样本失效", spool)
	}
	if len(afterReels) != len(beforeReels) {
		t.Fatalf("装着该线杯的渔轮数从 %d 变成 %d", len(beforeReels), len(afterReels))
	}
	for i := range afterReels {
		if got := fieldNum(afterReels[i], 2); got != capBits {
			t.Fatalf("第 %d 条渔轮的内联线杯容量系数是 %d，期望 %d", i, got, capBits)
		}
		// 线杯里的其它字段不能动（同名键 dhlkahnodoo 在渔轮顶层也有，最容易写错）。
		if a, b := fieldNum(beforeReels[i], 1), fieldNum(afterReels[i], 1); a != b {
			t.Fatalf("第 %d 条渔轮的内联线杯自重被误改：%d -> %d", i, a, b)
		}
	}
}

// reelCopiesOf 取出所有装着指定线杯型号的渔轮，返回它们内联的线杯子对象。
func reelCopiesOf(t *testing.T, root *proto.Value, spoolID string) []*proto.Value {
	t.Helper()
	var out []*proto.Value
	for _, it := range root.Items {
		if it == nil || it.Kind != proto.KindObj || it.TypeID != reelItemTypeID || len(it.Fields) <= 6 {
			continue
		}
		child := it.Fields[6].Val
		if child == nil || child.Kind != proto.KindObj || len(child.Fields) <= 7 {
			continue
		}
		if s := child.Fields[7].Str; s != nil && *s == spoolID {
			out = append(out, child)
		}
	}
	return out
}

// TestGearConfigPatchRodReelSizes 鱼竿的 omilihjoenk（f16）是「允许安装的线杯规格」
// 白名单。后台按型号改这一项时，写进配置表的必须是改后的列表：数组真被换掉、
// 元素编码仍是 typed_u32arr、竿的其它数值字段没跟着串位。
func TestGearConfigPatchRodReelSizes(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	const rod = "cast_10163_M60UL"

	// 后台把这个型号的白名单改成一组自定义值，配置表应原样下发这一组。
	want := []int64{4, 5, 6, 7, 23, 24, 21, 22, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}
	patch, err := json.Marshal(map[string]any{"omilihjoenk": want})
	if err != nil {
		t.Fatalf("构造补丁: %v", err)
	}
	if err := db.SetItemAttrOverride(ctx, rod, string(patch), "probe", "tester"); err != nil {
		t.Fatalf("写入覆盖: %v", err)
	}

	raw, err := configBlob(gearConfigType)
	if err != nil {
		t.Fatalf("读出厂配置包: %v", err)
	}
	origin, err := decompressConfig(raw)
	if err != nil {
		t.Fatalf("解出厂包: %v", err)
	}
	blob, sha, err := srv.rebuildGearConfig(ctx, raw)
	if err != nil {
		t.Fatalf("重写配置包: %v", err)
	}
	if sha == "" {
		t.Fatal("重写后没有 SHA1")
	}
	patched, err := decompressConfig(blob)
	if err != nil {
		t.Fatalf("解重写包: %v", err)
	}

	before := findGearItem(t, decodeGearTable(t, origin), rod)
	after := findGearItem(t, decodeGearTable(t, patched), rod)

	// 出厂是 [8]；改完必须正是后台存的那一组。
	if n := len(before.Fields[16].Val.Items); n != 1 {
		t.Fatalf("样本 %s 出厂列表有 %d 个规格，换了样本就得改断言", rod, n)
	}
	val := after.Fields[16].Val
	if val == nil || val.Kind != proto.KindTypedU32Arr {
		t.Fatalf("f16 编码变成 %v，客户端会解不出来", val)
	}
	if val.TypeName != "321" {
		t.Fatalf("f16 类型名丢成 %q", val.TypeName)
	}
	if len(val.Items) != len(want) {
		t.Fatalf("f16 有 %d 个元素，期望 %d", len(val.Items), len(want))
	}
	got := make(map[uint64]bool, len(val.Items))
	for _, it := range val.Items {
		if it.Kind != proto.KindU32 {
			t.Fatalf("f16 元素编码是 %v，期望 u32", it.Kind)
		}
		got[it.Num] = true
	}
	for _, v := range want {
		if !got[uint64(v)] {
			t.Fatalf("新列表里没有 %d", v)
		}
	}

	// 竿的数值区不能被数组改动带偏（数组变长会挪动后面的字节，最容易串位）。
	for i, spec := range rodConfigFields {
		if a, b := fieldNum(before, gearValueFieldStart+i), fieldNum(after, gearValueFieldStart+i); a != b {
			t.Fatalf("字段 %s 被误改：%d -> %d", spec.key, a, b)
		}
	}
}

// TestBuildGearModifierItemsWritesMasteryCategory 钉住「送钓法熟练度」的类别。
// wire 条目 f0 就是钓法大类；照抄模板不写 f0 会让后台选的纺车在游戏里
// 仍按模板显示成海洋。
func TestBuildGearModifierItemsWritesMasteryCategory(t *testing.T) {
	tpl := &proto.Value{
		Kind:   proto.KindObj,
		TypeID: wireModMastery,
		Fields: make([]proto.Field, 6),
	}
	// 故意让模板是海洋（cat=11），覆盖要改成纺车（cat=2）。
	setFieldNum(&tpl.Fields[0], 11)
	setFieldNum(&tpl.Fields[1], uint64(math.Float32bits(5)))
	setFieldNum(&tpl.Fields[3], gearModMastery)
	setFieldNum(&tpl.Fields[4], 70)

	wantBits := uint64(math.Float32bits(10))
	items, err := buildGearModifierItems([]gearModifier{
		{kind: gearModMastery, cat: 2, seq: 34, bits: uint32(wantBits)},
	}, nil, map[uint32]*proto.Value{wireModMastery: tpl})
	if err != nil {
		t.Fatalf("重建修正数组: %v", err)
	}
	if len(items) != 1 || items[0] == nil {
		t.Fatalf("修正数组长度不对：%+v", items)
	}
	if got := int(fieldNum(items[0], 0)); got != 2 {
		t.Fatalf("钓法大类是 %d，期望 2（纺车钓法）", got)
	}
	if got := uint64(fieldNum(items[0], 1)); got != wantBits {
		t.Fatalf("熟练度位型是 %d，期望 %d", got, wantBits)
	}
	if got := int(fieldNum(items[0], 3)); got != gearModMastery {
		t.Fatalf("条目类别是 %d，期望 %d", got, gearModMastery)
	}
	if got := int(fieldNum(items[0], 4)); got != 34 {
		t.Fatalf("档位是 %d，期望 34", got)
	}
}
