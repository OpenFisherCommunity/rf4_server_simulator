package gameserver

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"testing"
	"time"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/tunnel"
)

// TestMiscHandlerContracts 验证杂项命令的响应可解码、形状正确且持久化结果符合预期。
func TestMiscHandlerContracts(t *testing.T) {
	srv, sess, ctx := newMiscProbe(t)
	guids, _ := srv.DB.ItemGUIDsByContainers(ctx, 1000001, []string{"backpack"})
	if len(guids) < 2 {
		t.Fatalf("播种物品不足: %d", len(guids))
	}

	// ---- 4/9 suflag：标记位（dbgaheblmei）置位和清位 ----
	t.Run("4_9_suflag", func(t *testing.T) {
		// 取一件带标记位字段的物品（竿/轮/钩等装备类）
		g := ""
		for _, cand := range guids {
			row, err := srv.DB.GetItemByGUID(ctx, cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g = cand
				break
			}
		}
		if g == "" {
			t.Skip("播种物品均无标记位字段")
		}
		before := miscItemMarks(t, srv, g)
		// 整数参数依次为 flag 和 op。
		body, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(1), proto.U32(1))))
		if !ok || len(body) == 0 {
			t.Fatal("4/9 未处理")
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("4/9 响应不可解码: %v", err)
		}
		if dec.Kind != proto.KindObj || dec.Class != "dlbahppbdad" {
			t.Fatalf("4/9 响应应为 800 dlbahppbdad，实得 %v/%s", dec.Kind, dec.Class)
		}
		if after := miscItemMarks(t, srv, g); after != (before|1)&0xFFFF {
			t.Fatalf("置位失败: before=%d after=%d", before, after)
		}
		// op=0 清位（cur &^ flag）
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(1), proto.U32(0)))); !ok {
			t.Fatal("4/9 清位未处理")
		}
		if after := miscItemMarks(t, srv, g); after != before&^1&0xFFFF {
			t.Fatalf("清位失败: after=%d", after)
		}
		// 单参形态默认执行置位。
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(16)))); !ok {
			t.Fatal("4/9 单参未处理")
		}
		if after := miscItemMarks(t, srv, g); after&16 == 0 {
			t.Fatalf("单参缺省 op=1 置位失败: after=%d", after)
		}
		// 未知位（2）与越界位（0x10000）的置位请求必须被拒绝：处理器仍回 800
		// 快照（客户端视角是成功），但状态不变，只在服务端记 Warn。
		guarded := miscItemMarks(t, srv, g)
		for _, bad := range []uint32{2, 0x10000} {
			if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
				proto.Args524(proto.GuidArr([]string{g}), proto.U32(0), proto.U32(bad), proto.U32(1)))); !ok {
				t.Fatalf("4/9 flag=0x%x 未处理", bad)
			}
			if after := miscItemMarks(t, srv, g); after != guarded {
				t.Fatalf("flag=0x%x 不应写库: %d -> %d", bad, guarded, after)
			}
		}
		// obj 字段号不能干扰 flag/op 定位：只取 args 顶层整数。
		obj := &proto.Value{Kind: proto.KindObj, Fields: []proto.Field{{Num: ptrU64(999)}}}
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), obj, proto.U32(0), proto.U32(1), proto.U32(1)))); !ok {
			t.Fatal("4/9 带 obj 的参数未处理")
		}
		if after := miscItemMarks(t, srv, g); after&1 == 0 {
			t.Fatalf("obj 污染后收藏位未置位: after=%d", after)
		}
		// 同一组参数作用于请求里的全部 GUID（当前只观测到一组 [组号, flag, op]）。
		g2 := ""
		for _, cand := range guids {
			if cand == g {
				continue
			}
			row, err := srv.DB.GetItemByGUID(ctx, cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g2 = cand
				break
			}
		}
		if g2 == "" {
			t.Skip("没有第二件带标记位的物品，跳过全部 GUID 共用参数的用例")
		}
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(0), proto.U32(1), proto.U32(1),
				proto.GuidArr([]string{g2})))); !ok {
			t.Fatal("4/9 多 GUID 未处理")
		}
		if after := miscItemMarks(t, srv, g2); after&1 == 0 {
			t.Fatalf("同一组参数未置位第二件物品: after=%d", after)
		}
	})

	// ---- 4/9 实机参数形态：[组号, flag, op]，收藏 = [0, 1, 1] ----
	// 证据分级见 spec Further Notes。旧解析取 ints[0] 当 flag 会拿到组号 0，
	// 导致没有置位、收藏无反应。
	t.Run("4_9_suflag_real_args", func(t *testing.T) {
		g := ""
		for _, cand := range guids {
			row, err := srv.DB.GetItemByGUID(ctx, cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g = cand
				break
			}
		}
		if g == "" {
			t.Skip("播种物品均无标记位字段")
		}
		// 先清掉收藏位，确保后面的断言不是「本来就是 1」。
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(1), proto.U32(0)))); !ok {
			t.Fatal("4/9 预清理未处理")
		}
		before := miscItemMarks(t, srv, g)
		if before&1 != 0 {
			t.Fatalf("预清理后收藏位仍为 1: %d", before)
		}
		if _, ok := hItemSetFlag(miscCtx(sess, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(0), proto.U32(1), proto.U32(1)))); !ok {
			t.Fatal("4/9 实机形态未处理")
		}
		if after := miscItemMarks(t, srv, g); after&1 == 0 {
			t.Fatalf("三参形态未置收藏位: before=%d after=%d", before, after)
		}
	})

	// ---- 4/9 重同步：4/21 删旧 + 4/22 推新树，双向往返且不残留 ----
	// 刷新通道的证据分级见 spec Further Notes；4/21 会收起当前打开的物品面板，
	// 这是已知取舍。
	t.Run("4_9_suflag_resync_push", func(t *testing.T) {
		srv2, sess2, _ := newMiscProbe(t)
		all, _ := srv2.DB.ItemGUIDsByContainers(context.Background(), 1000001, []string{"backpack"})
		g := ""
		for _, cand := range all {
			row, err := srv2.DB.GetItemByGUID(context.Background(), cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g = cand
				break
			}
		}
		if g == "" {
			t.Skip("播种物品均无标记位字段")
		}
		// 预清理：确保起点是「未收藏」，每轮都必定产生改动。
		if _, ok := hItemSetFlag(miscCtx(sess2, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(1), proto.U32(0)))); !ok {
			t.Fatal("4/9 预清理未处理")
		}
		gc := attachTestTunnel(t, srv2, sess2)
		// readPush 读一帧推送并解析信封。
		readPush := func(round int) *proto.Envelope {
			type res struct {
				payload []byte
				err     error
			}
			ch := make(chan res, 1)
			go func() {
				_, _, payload, rerr := gc.ReadRecord()
				ch <- res{payload: payload, err: rerr}
			}()
			var payload []byte
			select {
			case r := <-ch:
				if r.err != nil {
					t.Fatalf("第 %d 轮读推送失败: %v", round, r.err)
				}
				payload = r.payload
			case <-time.After(3 * time.Second):
				t.Fatalf("第 %d 轮未收到推送", round)
			}
			env, ok := proto.ParseEnvelope(payload)
			if !ok {
				t.Fatalf("第 %d 轮推送信封解析失败", round)
			}
			return env
		}
		// expectResyncPush 断言每轮先 4/21 删旧、再 4/22 推新树，
		// 且推的树里收藏位等于本次操作（实时双向生效、无残留）。
		expectResyncPush := func(round int, want uint64) {
			del := readPush(round)
			if del.Main != 4 || del.Sub != 21 {
				t.Fatalf("第 %d 轮应先推 4/21，实得 %d/%d", round, del.Main, del.Sub)
			}
			delBody := decodeTreeValue(t, srv2, del.Body)
			if delBody.Kind != proto.KindArgs || len(delBody.Items) != 1 || delBody.Items[0].Kind != proto.KindGuidArr {
				t.Fatalf("第 %d 轮 4/21 body 应为 args[guidarr]", round)
			}
			delGuids := delBody.Items[0].Items
			if len(delGuids) != 1 || delGuids[0].Hex != g {
				t.Fatalf("第 %d 轮 4/21 应只带目标物品 GUID，实得 %d 个", round, len(delGuids))
			}
			env := readPush(round)
			if env.Main != 4 || env.Sub != 22 {
				t.Fatalf("第 %d 轮应推 4/22，实得 %d/%d", round, env.Main, env.Sub)
			}
			tree := decodeTreeValue(t, srv2, env.Body)
			if tree.Kind != proto.KindArgs || tree.ArgCount() != 1 {
				t.Fatalf("第 %d 轮 4/22 body 应为 args[1]，实得 %d 项", round, tree.ArgCount())
			}
			item := tree.ArgItem(0)
			if item == nil || item.Kind != proto.KindObj {
				t.Fatalf("第 %d 轮 4/22 应带物品树", round)
			}
			gIdx := fieldIdxByCS(item.Class, csGUID)
			if gIdx < 0 || gIdx >= len(item.Fields) || item.Fields[gIdx].Hex != g {
				t.Fatalf("第 %d 轮 4/22 推的不是目标物品（类 %s）", round, item.Class)
			}
			mIdx := fieldIdxByCS(item.Class, csItemMarks)
			if mIdx < 0 || mIdx >= len(item.Fields) {
				t.Fatalf("第 %d 轮 4/22 物品没有标记位字段（类 %s）", round, item.Class)
			}
			if got := u64Of(item.Fields[mIdx].Num) & 1; got != want {
				t.Fatalf("第 %d 轮 4/22 收藏位=%d，应为 %d", round, got, want)
			}
		}
		// 连续三轮：收藏 → 取消收藏 → 再收藏。响应为 800 快照，落库位每轮正确。
		for i, want := range []uint64{1, 0, 1} {
			op := proto.U32(0)
			if want == 1 {
				op = proto.U32(1)
			}
			round := i + 1
			body, ok := hItemSetFlag(miscCtx(sess2, 4, 9,
				proto.Args524(proto.GuidArr([]string{g}), proto.U32(0), proto.U32(1), op)))
			if !ok || len(body) == 0 {
				t.Fatalf("第 %d 轮 4/9 未处理", round)
			}
			if got := miscItemMarks(t, srv2, g) & 1; got != want {
				t.Fatalf("第 %d 轮落库收藏位=%d，应为 %d", round, got, want)
			}
			dec, _, derr := proto.DecodeValue(body, 0, srv2.Table())
			if derr != nil {
				t.Fatalf("第 %d 轮响应不可解码: %v", round, derr)
			}
			if dec.Kind != proto.KindObj || dec.Class != "dlbahppbdad" {
				t.Fatalf("第 %d 轮响应应为 800 dlbahppbdad，实得 %v/%s", round, dec.Kind, dec.Class)
			}
			expectResyncPush(round, want)
		}
		// 反复切换不应产生重复物品或残留行。
		if after, _ := srv2.DB.ItemGUIDsByContainers(context.Background(), 1000001, []string{"backpack"}); len(after) != len(all) {
			t.Fatalf("反复收藏后背包物品数变化：%d → %d", len(all), len(after))
		}
	})

	// ---- 4/9 同值重推：位已是目标值时仍补发 4/21+4/22，界面可自愈 ----
	t.Run("4_9_suflag_same_value_resync", func(t *testing.T) {
		srv3, sess3, _ := newMiscProbe(t)
		all, _ := srv3.DB.ItemGUIDsByContainers(context.Background(), 1000001, []string{"backpack"})
		g := ""
		for _, cand := range all {
			row, err := srv3.DB.GetItemByGUID(context.Background(), cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g = cand
				break
			}
		}
		if g == "" {
			t.Skip("播种物品均无标记位字段")
		}
		toggle := func() {
			if _, ok := hItemSetFlag(miscCtx(sess3, 4, 9,
				proto.Args524(proto.GuidArr([]string{g}), proto.U32(0), proto.U32(1), proto.U32(1)))); !ok {
				t.Fatal("4/9 未处理")
			}
		}
		toggle() // 先置收藏位；此时还没有测试通道，推送被丢弃。
		gc := attachTestTunnel(t, srv3, sess3)
		before := miscItemMarks(t, srv3, g)
		changesBefore := sqliteTotalChanges(t, srv3)
		toggle() // 同值再点一次：不写库，但必须补发一轮推送。
		if after := miscItemMarks(t, srv3, g); after != before {
			t.Fatalf("同值请求不应改写标记位: %d -> %d", before, after)
		}
		if got := sqliteTotalChanges(t, srv3); got != changesBefore {
			t.Fatalf("同值请求不应写库: total_changes %d -> %d", changesBefore, got)
		}
		if del := readPushEnvelope(t, gc, 1); del.Main != 4 || del.Sub != 21 {
			t.Fatalf("同值重推应先 4/21，实得 %d/%d", del.Main, del.Sub)
		}
		add := readPushEnvelope(t, gc, 2)
		if add.Main != 4 || add.Sub != 22 {
			t.Fatalf("同值重推应再 4/22，实得 %d/%d", add.Main, add.Sub)
		}
		item := decodeTreeValue(t, srv3, add.Body).ArgItem(0)
		if item == nil || item.Kind != proto.KindObj {
			t.Fatal("4/22 应带物品树")
		}
		idx := fieldIdxByCS(item.Class, csItemMarks)
		if idx < 0 || idx >= len(item.Fields) || u64Of(item.Fields[idx].Num)&1 != 1 {
			t.Fatalf("4/22 树里的收藏位应为 1（类 %s，idx=%d）", item.Class, idx)
		}

		// 清位方向：收藏位已是 0 时再点取消，同样不写库但必须补发。
		clear := func(label string, ints ...*proto.Value) {
			args := append([]*proto.Value{proto.GuidArr([]string{g})}, ints...)
			if _, ok := hItemSetFlag(miscCtx(sess3, 4, 9, proto.Args524(args...))); !ok {
				t.Fatalf("%s 未处理", label)
			}
		}
		expectResync := func(first, second int, label string) {
			if del := readPushEnvelope(t, gc, first); del.Main != 4 || del.Sub != 21 {
				t.Fatalf("%s 应先 4/21，实得 %d/%d", label, del.Main, del.Sub)
			}
			if add := readPushEnvelope(t, gc, second); add.Main != 4 || add.Sub != 22 {
				t.Fatalf("%s 应再 4/22，实得 %d/%d", label, add.Main, add.Sub)
			}
		}
		clearBefore := sqliteTotalChanges(t, srv3)
		clear("真实清位", proto.U32(0), proto.U32(1), proto.U32(0))
		if got := sqliteTotalChanges(t, srv3); got <= clearBefore {
			t.Fatalf("真实清位应写库，total_changes 未增长: %d -> %d", clearBefore, got)
		}
		expectResync(3, 4, "真实清位")
		clearBefore = sqliteTotalChanges(t, srv3)
		clear("同值清位", proto.U32(0), proto.U32(1), proto.U32(0))
		if got := sqliteTotalChanges(t, srv3); got != clearBefore {
			t.Fatalf("同值清位不应写库: total_changes %d -> %d", clearBefore, got)
		}
		expectResync(5, 6, "同值清位")
		// 空 flag 请求没有指定目标位，但仍按同值路径补发，保持与规格一致。
		changesBefore = sqliteTotalChanges(t, srv3)
		clear("空 flag 同值", proto.U32(0), proto.U32(0), proto.U32(0))
		if got := sqliteTotalChanges(t, srv3); got != changesBefore {
			t.Fatalf("空 flag 同值请求不应写库: total_changes %d -> %d", changesBefore, got)
		}
		expectResync(7, 8, "空 flag 同值")
	})

	// ---- 4/9 重复 GUID 与多组整数：按末组取参，同一物品只推一轮 ----
	t.Run("4_9_suflag_duplicate_guid_last_arg_group", func(t *testing.T) {
		srv4, sess4, _ := newMiscProbe(t)
		all, _ := srv4.DB.ItemGUIDsByContainers(context.Background(), 1000001, []string{"backpack"})
		g := ""
		for _, cand := range all {
			row, err := srv4.DB.GetItemByGUID(context.Background(), cand)
			if err == nil && row != nil && fieldIdxByCS(row.WireClass, csItemMarks) >= 0 {
				g = cand
				break
			}
		}
		if g == "" {
			t.Skip("播种物品均无标记位字段")
		}
		if _, ok := hItemSetFlag(miscCtx(sess4, 4, 9,
			proto.Args524(proto.GuidArr([]string{g}), proto.U32(0xFFFF), proto.U32(0)))); !ok {
			t.Fatal("4/9 预清理未处理")
		}
		gc := attachTestTunnel(t, srv4, sess4)
		// 数组和 obj 各出现一次同一 GUID；四个顶层整数只按末两位 flag=16、op=1 解析。
		duplicate := &proto.Value{Kind: proto.KindObj, Fields: []proto.Field{{Op: "GUID16", Hex: g}}}
		body, ok := hItemSetFlag(miscCtx(sess4, 4, 9, proto.Args524(
			proto.GuidArr([]string{g}), duplicate,
			proto.U32(0), proto.U32(1), proto.U32(16), proto.U32(1))))
		if !ok || len(body) == 0 {
			t.Fatal("4/9 重复 GUID 与多组整数未处理")
		}
		if after := miscItemMarks(t, srv4, g); after != 16 {
			t.Fatalf("应按末组写入 flag=16，实得 %#x", after)
		}
		del := readPushEnvelope(t, gc, 1)
		if del.Main != 4 || del.Sub != 21 {
			t.Fatalf("应先推 4/21，实得 %d/%d", del.Main, del.Sub)
		}
		delBody := decodeTreeValue(t, srv4, del.Body)
		if delBody.Kind != proto.KindArgs || delBody.ArgCount() != 1 {
			t.Fatal("4/21 body 应为 args[guidarr]")
		}
		delGuids := delBody.ArgItem(0)
		if delGuids == nil || delGuids.Kind != proto.KindGuidArr || len(delGuids.Items) != 1 || delGuids.Items[0].Hex != g {
			t.Fatal("4/21 应只包含一次目标 GUID")
		}
		add := readPushEnvelope(t, gc, 2)
		if add.Main != 4 || add.Sub != 22 {
			t.Fatalf("应再推 4/22，实得 %d/%d", add.Main, add.Sub)
		}
		item := decodeTreeValue(t, srv4, add.Body).ArgItem(0)
		if item == nil || item.Kind != proto.KindObj {
			t.Fatal("4/22 应带物品树")
		}
		idx := fieldIdxByCS(item.Class, csItemMarks)
		if idx < 0 || idx >= len(item.Fields) || u64Of(item.Fields[idx].Num) != 16 {
			t.Fatal("4/22 物品树应携带末组参数写入的 flag=16")
		}

		assertNoMiscPush(t, gc)
	})

	// ---- 4/10 set_slot：格位绑定持久化 ----
	t.Run("4_10_set_slot", func(t *testing.T) {
		a, b := guids[0], guids[1]
		// 请求参数为 [容器号, GUID, 槽位]；命令不返回响应。
		if body, ok := hItemSetSlot(miscCtx(sess, 4, 10,
			proto.Args524(proto.U32(0), proto.Guid(a), proto.U32(77)))); !ok || body != nil {
			t.Fatalf("4/10 应 fire-and-forget（nil body），ok=%v body=%x", ok, body)
		}
		rowA, err := srv.DB.GetItemByGUID(ctx, a)
		if err != nil || rowA == nil || rowA.Container != "backpack" || rowA.Slot != 77 {
			t.Fatalf("A 绑定失败: %+v err=%v", rowA, err)
		}
		// 绑 B → 同格：A 被解绑回背包未指派格（container='backpack', slot=0）
		if _, ok := hItemSetSlot(miscCtx(sess, 4, 10,
			proto.Args524(proto.U32(0), proto.Guid(b), proto.U32(77)))); !ok {
			t.Fatal("4/10 B 未处理")
		}
		rowA2, _ := srv.DB.GetItemByGUID(ctx, a)
		if rowA2 == nil || rowA2.Slot != 0 {
			t.Fatalf("A 未被解绑回未指派格: slot=%d", rowA2.Slot)
		}
		// container_slot 落绑定（uid, container, slot -> guid）
		var g string
		if err := srv.DB.SQL.QueryRow(
			`SELECT guid FROM container_slot WHERE uid=1000001 AND container=0 AND slot=77`).Scan(&g); err != nil || g != b {
			t.Fatalf("container_slot 绑定错误: %q err=%v", g, err)
		}
	})

	// ---- 3/20 change_name ----
	t.Run("3_20_change_name", func(t *testing.T) {
		body, ok := hChangeName(miscCtx(sess, 3, 20, proto.Args524(proto.StrVal("钓鱼佬 Pro"))))
		if !ok || len(body) == 0 {
			t.Fatal("3/20 未处理")
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("3/20 响应不可解码: %v", err)
		}
		if dec.Kind != proto.KindObj || dec.Class != "ghfbofgdflm" {
			t.Fatalf("3/20 响应应为 307 ghfbofgdflm，实得 %s", dec.Class)
		}
		f1 := dec.Field(1)
		if got := f1.StrOr(); got != "钓鱼佬 Pro" {
			t.Fatalf("307.f1 应为新昵称，实得 %q", got)
		}
		p, err := srv.DB.GetProfile(ctx, 1000001)
		if err != nil || p.Name != "钓鱼佬 Pro" {
			t.Fatalf("DB 昵称未更新: %q err=%v", p.Name, err)
		}
		// 空名称交给兜底链。
		if b, ok := hChangeName(miscCtx(sess, 3, 20, proto.Args524())); ok || b != nil {
			t.Fatal("空名应 PASS（nil,false）")
		}
	})

	// ---- 3/21 change_region ----
	t.Run("3_21_change_region", func(t *testing.T) {
		body, ok := hChangeRegion(miscCtx(sess, 3, 21, proto.Args524(proto.StrVal("RU"))))
		if !ok || len(body) == 0 {
			t.Fatal("3/21 未处理")
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("3/21 响应不可解码: %v", err)
		}
		if dec.Kind != proto.KindObj || dec.Class != "ghfbofgdflm" {
			t.Fatalf("3/21 响应应为 307，实得 %s", dec.Class)
		}
		p, _ := srv.DB.GetProfile(ctx, 1000001)
		if p.Region != "RU" {
			t.Fatalf("DB region 未更新: %q", p.Region)
		}
		// 整数形态也接受，包括 0。
		if _, ok := hChangeRegion(miscCtx(sess, 3, 21, proto.Args524(proto.U32(3)))); !ok {
			t.Fatal("3/21 u32 形态未处理")
		}
		p2, _ := srv.DB.GetProfile(ctx, 1000001)
		if p2.Region != "3" {
			t.Fatalf("u32 region 未按 str(3) 落库: %q", p2.Region)
		}
	})

	// ---- 3/23 邮箱验证码 ----
	t.Run("3_23_verify_email", func(t *testing.T) {
		sess.SetState("email_pending", map[string]any{"email": "a@b.c"})
		body, ok := hVerifyEmail(miscCtx(sess, 3, 23,
			proto.Args524(proto.StrVal("tok123"), proto.StrVal("654321"))))
		if !ok || len(body) == 0 {
			t.Fatal("3/23 未处理")
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("3/23 响应不可解码: %v", err)
		}
		if dec.Kind != proto.KindObj || dec.Class != "ghfbofgdflm" {
			t.Fatalf("3/23 响应应为 307，实得 %s", dec.Class)
		}
		p, _ := srv.DB.GetProfile(ctx, 1000001)
		if p.Email != "a@b.c" {
			t.Fatalf("pending 邮箱未落库: %q", p.Email)
		}
		if v, _ := sess.GetState("email_verified"); v != true {
			t.Fatal("email_verified 未置位")
		}
		if v, _ := sess.GetState("email_pending"); v != nil {
			t.Fatal("email_pending 未被清除")
		}
	})

	// ---- 24/10 公聊回显：载荷形状 ----
	t.Run("24_10_chat_echo_shape", func(t *testing.T) {
		payload := buildChatEchoPush("nav1_03[CN]", "hello", 1000001, 227)
		if reason := checkPushArgs(24, 27, payload); reason != "" {
			t.Fatalf("24/27 形状与合同不符: %s", reason)
		}
		body, err := proto.EncodeValue(payload, srv.Table())
		if err != nil {
			t.Fatalf("编码失败: %v", err)
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("回环解码失败: %v", err)
		}
		if dec.Kind != proto.KindArgs || len(dec.Items) != 3 {
			t.Fatalf("24/27 应 args[3]，实得 %d 参", len(dec.Items))
		}
		m := dec.Items[0]
		if !m.IsKind(proto.KindObj) || m.TypeID != 401 || m.Class != "lfbdbaffeai" {
			t.Fatalf("args[0] 应为 401 lfbdbaffeai，实得 %s/%d", m.Class, m.TypeID)
		}
		mf1 := m.Field(1)
		if got := mf1.StrOr(); got != "hello" {
			t.Fatalf("401.f1 应为文本，实得 %q", got)
		}
		mf2 := m.Field(2)
		if mf2.U32() != 1000001 {
			t.Fatalf("401.f2 应为发送者 uid，实得 %d", mf2.U32())
		}
		mf0 := m.Field(0)
		if mf0.U32() != 0 {
			t.Fatalf("401.f0 应为 CHAT_KIND_SAY=0，实得 %d", mf0.U32())
		}
		if dec.Items[1].StrOr() != "nav1_03[CN]" || dec.Items[2].U32Val() != 227 {
			t.Fatalf("args[1]=locationId / args[2]=usersCount 形状错误")
		}
	})

	// ---- 24/10 公聊回显：端到端走 24/27 推送 ----
	t.Run("24_10_chat_echo_push", func(t *testing.T) {
		srv2, sess2, _ := newMiscProbe(t)
		sess2.SetState("channel", map[string]any{"name": "nav1_03"})
		gc := attachTestTunnel(t, srv2, sess2)

		type pushed struct {
			rec tunnel.RecordType
			env *proto.Envelope
			err error
		}
		recCh := make(chan pushed, 1)
		go func() {
			rec, _, payload, rerr := gc.ReadRecord()
			if rerr != nil {
				recCh <- pushed{err: rerr}
				return
			}
			env, ok := proto.ParseEnvelope(payload)
			if !ok {
				recCh <- pushed{err: fmt.Errorf("信封解析失败")}
				return
			}
			recCh <- pushed{rec: rec, env: env}
		}()

		body, ok := hSocialPublic(miscCtx(sess2, 24, 10, proto.Args524(proto.StrVal("区域聊天测试"))))
		if !ok || body != nil {
			t.Fatalf("24/10 应 fire-and-forget（nil body），ok=%v body=%x", ok, body)
		}
		select {
		case p := <-recCh:
			if p.err != nil {
				t.Fatalf("读推送失败: %v", p.err)
			}
			if p.rec != tunnel.TypeData {
				t.Fatalf("应 DATA 记录，实得 %v", p.rec)
			}
			// 回显必须使用 24/27。
			if p.env.Main != 24 || p.env.Sub != 27 {
				t.Fatalf("回显必须走 24/27，实得 %d/%d", p.env.Main, p.env.Sub)
			}
			dec, _, derr := proto.DecodeValue(p.env.Body, 0, srv2.Table())
			if derr != nil {
				t.Fatalf("推送 body 不可解码: %v", derr)
			}
			if dec.Kind != proto.KindArgs || len(dec.Items) != 3 {
				t.Fatalf("24/27 body 应 args[3]")
			}
			mf1 := dec.Items[0].Field(1)
			if got := mf1.StrOr(); got != "区域聊天测试" {
				t.Fatalf("回显文本不符: %q", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("未收到 24/27 推送")
		}
		// 空消息 / GM 指令前缀：不回包、不推送（无第二条记录即通过——超时前收不到）
		if b, ok := hSocialPublic(miscCtx(sess2, 24, 10, proto.Args524())); !ok || b != nil {
			t.Fatal("空消息应 handled+nil")
		}
		if b, ok := hSocialPublic(miscCtx(sess2, 24, 10, proto.Args524(proto.StrVal("/help")))); !ok || b != nil {
			t.Fatal("GM 指令应 handled+nil（不回显）")
		}
		select {
		case p := <-recCh:
			t.Fatalf("空消息/GM 指令不应产生推送: %v", p.env)
		case <-time.After(300 * time.Millisecond):
		}
	})

	// ---- 容器枚举全表 ----
	t.Run("container_enum", func(t *testing.T) {
		cases := map[uint64]string{
			0: "backpack", 1: "tent", 2: "car", 3: "boat", 4: "scooter",
			5: "keepnet", 6: "tent", 7: "car", 8: "boat", 9: "scooter",
			10: "house", 11: "house", 12: "backpack", 99: "backpack",
		}
		for num, want := range cases {
			if got := containerEnumName(num); got != want {
				t.Errorf("容器 %d -> %q, 期望 %q", num, got, want)
			}
		}
		// 4/6 使用同一张容器映射表。
		if got := containerName(1); got != "tent" {
			t.Fatalf("containerName(1)=%q, 期望 tent", got)
		}
		if got := containerName(5); got != "keepnet" {
			t.Fatalf("containerName(5)=%q, 期望 keepnet", got)
		}
	})

	// ---- 4/5 非建模容器返回空 ----
	t.Run("4_5_nonmodeled_container_empty", func(t *testing.T) {
		body, ok := hItemDetails(miscCtx(sess, 4, 5,
			proto.Args524(proto.U32(1), proto.GuidArr(guids))))
		if !ok || len(body) == 0 {
			t.Fatal("4/5 未处理")
		}
		dec, _, err := proto.DecodeValue(body, 0, srv.Table())
		if err != nil {
			t.Fatalf("4/5 响应不可解码: %v", err)
		}
		if dec.Kind != proto.KindArgs || len(dec.Items) != 0 {
			t.Fatalf("非建模容器 4/5 应回空 args(61)，实得 %d 件", len(dec.Items))
		}
		// 背包容器仍按 GUID 返回物品。
		body, ok = hItemDetails(miscCtx(sess, 4, 5,
			proto.Args524(proto.U32(0), proto.GuidArr(guids[:1]))))
		if !ok {
			t.Fatal("4/5 背包未处理")
		}
		dec, _, _ = proto.DecodeValue(body, 0, srv.Table())
		if dec.Kind != proto.KindArgs || len(dec.Items) != 1 {
			t.Fatalf("背包容器 4/5 应回 1 件，实得 %d", len(dec.Items))
		}
	})
}

// attachTestTunnel 给测试会话接上真实隧道：服务端持主服侧，返回客户端侧。
// Push 只有隧道不为空才会真正落成 DATA 记录。测试结束时自动关闭两端。
func attachTestTunnel(t *testing.T, srv *Server, sess *Session) *tunnel.Conn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	type hsRes struct {
		c   *tunnel.Conn
		err error
	}
	scCh := make(chan hsRes, 1)
	go func() {
		nc, aerr := ln.Accept()
		if aerr != nil {
			scCh <- hsRes{err: aerr}
			return
		}
		c, herr := tunnel.HandshakeServer(nc, "misc")
		scCh <- hsRes{c: c, err: herr}
	}()
	nc, derr := net.DialTimeout("tcp", ln.Addr().String(), time.Second)
	if derr != nil {
		t.Fatal(derr)
	}
	gc, cerr := tunnel.HandshakeClient(nc, "misc")
	if cerr != nil {
		t.Fatal(cerr)
	}
	sr := <-scCh
	if sr.err != nil {
		t.Fatal(sr.err)
	}
	sess.tunnel = sr.c           // 游戏服持隧道主服侧
	srv.sessions[sess.ID] = sess // 广播类命令需要已注册会话
	t.Cleanup(func() { _ = gc.Close(); _ = sr.c.Close() })
	return gc
}

// readPushEnvelope 从测试隧道读一帧推送并解析信封。
func readPushEnvelope(t *testing.T, gc *tunnel.Conn, round int) *proto.Envelope {
	t.Helper()
	type res struct {
		payload []byte
		err     error
	}
	ch := make(chan res, 1)
	go func() {
		_, _, payload, err := gc.ReadRecord()
		ch <- res{payload: payload, err: err}
	}()
	select {
	case r := <-ch:
		if r.err != nil {
			t.Fatalf("第 %d 帧读推送失败: %v", round, r.err)
		}
		env, ok := proto.ParseEnvelope(r.payload)
		if !ok {
			t.Fatalf("第 %d 帧推送信封解析失败", round)
		}
		return env
	case <-time.After(3 * time.Second):
		t.Fatalf("第 %d 帧未收到推送", round)
		return nil
	}
}

// assertNoMiscPush 断言当前请求没有产生额外推送。
func assertNoMiscPush(t *testing.T, gc *tunnel.Conn) {
	t.Helper()
	type readResult struct {
		payload []byte
		err     error
	}
	extra := make(chan readResult, 1)
	go func() {
		_, _, payload, err := gc.ReadRecord()
		extra <- readResult{payload: payload, err: err}
	}()
	select {
	case r := <-extra:
		if r.err != nil {
			t.Fatalf("读取额外推送失败: %v", r.err)
		}
		env, ok := proto.ParseEnvelope(r.payload)
		if !ok {
			t.Fatal("额外推送信封解析失败")
		}
		t.Fatalf("不应产生额外推送，实得 %d/%d", env.Main, env.Sub)
	case <-time.After(200 * time.Millisecond):
	}
}

// newMiscProbe 创建带探针数据库和服务器的测试会话。
func newMiscProbe(t *testing.T) (*Server, *Session, context.Context) {
	t.Helper()
	ctx := context.Background()
	srv, _ := preparedRigServer(openRigTestDB(t), "misc")
	if err := srv.EnsurePlayer(ctx, 1000001); err != nil {
		t.Fatal(err)
	}
	sess := &Session{ID: 1, Userid: 1000001, Srv: srv, log: logging.Discard()}
	sess.state = map[string]any{}
	return srv, sess, ctx
}

// miscCtx 探针请求上下文。
func miscCtx(sess *Session, main, sub int, tree *proto.Value) *Ctx {
	return &Ctx{Sess: sess, Main: main, Sub: sub, CallID: 1, Tree: tree, DecodeOK: true, Log: logging.Discard()}
}

// miscCtxLog 与 miscCtx 相同，但注入可断言的 logger。
func miscCtxLog(sess *Session, main, sub int, tree *proto.Value, log *slog.Logger) *Ctx {
	return &Ctx{Sess: sess, Main: main, Sub: sub, CallID: 1, Tree: tree, DecodeOK: true, Log: log}
}

// sqliteTotalChanges 返回该连接累计写入行数。连接池固定为 1，故可用于断言
// 某次请求没有触发写库。
func sqliteTotalChanges(t *testing.T, srv *Server) int64 {
	t.Helper()
	if got := srv.DB.SQL.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("连接池上限应为 1，否则 total_changes 断言不可靠: %d", got)
	}
	var n int64
	if err := srv.DB.SQL.QueryRow(`SELECT total_changes()`).Scan(&n); err != nil {
		t.Fatalf("读取 total_changes 失败: %v", err)
	}
	return n
}

// miscItemMarks 读 DB fields_json 里的物品标记位（dbgaheblmei）。
func miscItemMarks(t *testing.T, srv *Server, guid string) uint64 {
	t.Helper()
	row, err := srv.DB.GetItemByGUID(context.Background(), guid)
	if err != nil || row == nil {
		t.Fatalf("取物品失败: %v", err)
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil {
		t.Fatalf("字段解析失败: %v", err)
	}
	idx := fieldIdxByCS(row.WireClass, csItemMarks)
	if idx < 0 || idx >= len(fields) {
		t.Fatalf("类 %s 无标记位字段", row.WireClass)
	}
	return u64Of(fields[idx].Num)
}
