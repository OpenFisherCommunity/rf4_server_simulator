package gameserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// 登录时间线、容器、技能、快捷栏、地图和钓鱼处理器。

// requireDB 有 DB 才处理，否则交给兜底链。
func (s *Server) requireDB(ctx *Ctx) bool { return s.DB != nil }

// ---- 3/1 profile ----

func hProfile(ctx *Ctx) ([]byte, bool) {
	if !ctx.Sess.Srv.requireDB(ctx) {
		return nil, false
	}
	// 历史塑封卡册的技能点补发：修复前塑封只发奖座、不加点。先补再建档，
	// 保证本次登录的技能树（5/1）一开始就带着补出来的点。
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	ctx.Sess.Srv.ensureDeckLaminatePoints(pushCtx, ctx.Sess.Userid)
	cancelPush()
	// 稀有鱼 / 超级稀有鱼鱼种数里程碑：覆盖离线期间跨档与历史存档，幂等。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	milestones := ctx.Sess.Srv.ensureRarityMilestones(pushCtx, ctx.Sess.Userid)
	cancelPush()
	pushRarityMilestoneItems(ctx.Sess, milestones)
	// 技能等级成就（420-422）巡检：覆盖后台改技能点/旧档迁移绕开制作事件的漏判，幂等。
	ctx.Sess.Srv.ensureSkillLevelAchievements(ctx)
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	base := ctx.Sess.Srv.profileClockBase(pushCtx, ctx.Sess.Userid)
	cancelPush()
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	p, err := ctx.Sess.Srv.BuildProfile307W(pushCtx, ctx.Sess.Userid, base)
	cancelPush()
	if err != nil {
		ctx.Log.Warn("3/1 构造失败", "err", err)
		return nil, false
	}
	body, err := proto.EncodeValue(p, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	ctx.Sess.resetWorkshopClock(base)
	// 水域奖杯补发：覆盖「离线期间集齐」与「本补丁上线前就已经集齐」的水域。
	// 幂等，已发过的水域只查一次 kv 标记就跳过。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	trophies := ctx.Sess.Srv.ensureWaterwayTrophies(pushCtx, ctx.Sess.Userid)
	cancelPush()
	ctx.Sess.pushWaterwayTrophies(trophies)
	return body, true
}

// 客户端库存枚举。
const (
	containerBackpack      = 0
	containerKeepnet       = 5
	containerTradingCards  = 18
	houseContainerCapacity = 100
	// containerRewards 是客户端奖赏专用分组（lmmhdlhogdc=14）。3/16 响应处理
	// 函数 ogbnjjglplh 把奖赏写死进该组（GameAssembly 0x1147EC0 `mov edx,0xe`）；
	// 物品管理器 eegjkjenhoe 按物品 f4 容器枚举分组，house=10 进不了奖赏组。
	// 奖赏落库仍用 house（3/16 读 house），但实时推送的 wire 树须把 f4 投影成 14。
	containerRewards = 14
)

// ---- 4/1 items/count ----

func hItemCount(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	container, _ := ctx.ArgInt(0)
	var used, cap, capMember int64
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	// 奖赏物品先落房屋：展示位列表只读房屋容器（4/1/4/4/5 的 10），
	// 留在背包的奖赏不会出现在「选择物件」里。幂等，只搬一次。
	if moved, merr := srv.ensureAwardsInHouse(cctx, ctx.Sess.Userid); merr != nil {
		ctx.Log.Warn("奖赏移入房屋失败", "err", merr)
	} else if moved > 0 {
		ctx.Log.Info("奖赏已移入房屋", "uid", ctx.Sess.Userid, "moved", moved)
	}
	ctx.afterResponse = append(ctx.afterResponse, ctx.Sess.syncAwardGroupOnce)
	switch container {
	case containerBackpack:
		// 背包列表兜底补发：3/1 的巡检只推 4/22，客户端没消费推送时玩家会以为
		// 「没补发」；这里在列表请求前再巡检一次（每会话一次），奖座直接进列表。
		ctx.Sess.ensureRarityMilestonesOnce()
		used, _ = srv.DB.CountItemsByContainers(cctx, ctx.Sess.Userid, []string{"backpack", "rig"})
	case containerKeepnet:
		srv.retryCompletedCatchRecovery(ctx.Sess)
		n, err := srv.DB.KeepnetList(cctx, ctx.Sess.Userid)
		if err == nil {
			used = int64(len(n))
		}
		cap, capMember = 100, 150
	case 10, 11:
		// 房屋仓库：容量按 100 起步。回 0 时客户端认为仓库容量为零，
		// 存放交互在 UI 层就被拦下。
		used, _ = srv.DB.CountItemsByContainers(cctx, ctx.Sess.Userid, []string{"house"})
		cap = houseContainerCapacity
	case containerRewards:
		// 奖赏分组（客户端容器枚举 14）。房屋奖赏展示位按 E 后，客户端用
		// 4/1/4/4/4/5 拉这个容器；缺这一组时列表恒为空，表现为
		// 「未找到一件合适的物件」，尽管 3/16 面板能显示已拥有的奖赏。
		// 收藏数量即容量：奖赏不是可扩容仓库，不能靠存放增加。
		rows, rerr := srv.playerRewardItems(cctx, ctx.Sess.Userid)
		if rerr != nil {
			ctx.Log.Error("4/1 奖赏容器查询失败", "err", rerr)
		} else {
			used = int64(len(rows))
			cap = used
			ctx.Log.Info("4/1 奖赏容器", "uid", ctx.Sess.Userid, "used", used)
		}
	default:
		if names := nativeInventoryContainers(container); names != nil {
			used, _ = srv.DB.CountItemsByContainers(cctx, ctx.Sess.Userid, names)
		}
	}
	cap, capMember = srv.importedContainerCapacity(cctx, ctx.Sess.Userid, container, cap, capMember)
	obj := wiregen.MustMakeObj("pbndmldbfai", map[int]*proto.Value{
		0: proto.U32(uint32(used)),
		1: proto.U32(uint32(cap)),
		2: proto.U32(uint32(capMember)),
	})
	body, err := proto.EncodeValue(obj, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// ---- 4/4 items/guids ----

func hItemGUIDs(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	container, _ := ctx.ArgInt(0)
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	if moved, merr := srv.ensureAwardsInHouse(cctx, ctx.Sess.Userid); merr != nil {
		ctx.Log.Warn("奖赏移入房屋失败", "err", merr)
	} else if moved > 0 {
		ctx.Log.Info("奖赏已移入房屋", "uid", ctx.Sess.Userid, "moved", moved)
	}
	ctx.afterResponse = append(ctx.afterResponse, ctx.Sess.syncAwardGroupOnce)
	var guids []string
	switch container {
	case containerBackpack:
		ctx.Sess.ensureRarityMilestonesOnce()
		guids, _ = srv.DB.ItemGUIDsByContainers(cctx, ctx.Sess.Userid, []string{"backpack", "rig"})
	case containerKeepnet:
		srv.retryCompletedCatchRecovery(ctx.Sess)
		list, err := srv.DB.KeepnetList(cctx, ctx.Sess.Userid)
		if err == nil {
			for _, e := range list {
				guids = append(guids, e.EchoGUID)
			}
		}
	case containerRewards:
		// 奖赏容器：GUID 来源与 3/16 面板一致（house/backpack/keepnet）。
		rows, rerr := srv.playerRewardItems(cctx, ctx.Sess.Userid)
		if rerr != nil {
			ctx.Log.Error("4/4 奖赏容器查询失败", "err", rerr)
		} else {
			for _, it := range rows {
				guids = append(guids, it.GUID)
			}
			ctx.Log.Info("4/4 奖赏容器", "uid", ctx.Sess.Userid, "count", len(guids))
		}
	default:
		if names := nativeInventoryContainers(container); names != nil {
			guids, _ = srv.DB.ItemGUIDsByContainers(cctx, ctx.Sess.Userid, names)
		}
	}
	if ctx.Tree.ArgCount() >= 3 {
		start, startOK := ctx.ArgInt(1)
		count, countOK := ctx.ArgInt(2)
		if !startOK || !countOK || start > 100000 || count > 500 {
			ctx.ReplyFailure("System.ArgumentException", "物品分页参数无效")
			return nil, true
		}
		if start >= uint64(len(guids)) {
			guids = nil
		} else {
			end := start + count
			if end > uint64(len(guids)) {
				end = uint64(len(guids))
			}
			guids = guids[start:end]
		}
	}
	body, err := proto.EncodeValue(proto.GuidArr(guids), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// ---- 4/5 items/details：args("61")[物品树...] ----

func hItemDetails(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	container, _ := ctx.ArgInt(0)
	guids := deepGUIDs(ctx.Tree)
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	out := proto.Args(proto.S("61"))
	if container == containerKeepnet {
		srv.retryCompletedCatchRecovery(ctx.Sess)
		for _, g := range guids {
			e, err := srv.DB.KeepnetGet(cctx, ctx.Sess.Userid, g)
			if err != nil || e == nil {
				continue
			}
			out.Items = append(out.Items, srv.keepnetItemTree(cctx, e, srv.currentLevel(ctx.Sess.Userid)))
		}
	} else if container == containerRewards {
		// 奖赏容器的物品树必须把 f4 投影成 14（奖赏分组），不能沿用
		// house=10/backpack=0；否则客户端物品管理器不会把它挂进奖赏组，
		// 展示位列表仍然看不到。
		rows, rerr := srv.playerRewardItems(cctx, ctx.Sess.Userid)
		if rerr != nil {
			ctx.Log.Error("4/5 奖赏容器查询失败", "err", rerr)
		}
		byGUID := make(map[string]*store.Item, len(rows))
		for _, it := range rows {
			byGUID[it.GUID] = it
		}
		for _, g := range guids {
			it := byGUID[g]
			if it == nil {
				continue
			}
			tree, terr := srv.awardItemTree(cctx, it)
			if terr != nil {
				continue
			}
			out.Items = append(out.Items, tree)
		}
		ctx.Log.Info("4/5 奖赏容器", "uid", ctx.Sess.Userid, "requested", len(guids), "matched", len(out.Items))
	} else if containers := nativeInventoryContainers(container); containers != nil {
		byGUID, err := srv.DB.ItemsByGUIDs(cctx, ctx.Sess.Userid, guids)
		if err != nil {
			srv.log.Warn("4/5 读取物品详情不完整", "err", err)
		}
		for _, g := range guids {
			if cctx.Err() != nil {
				break
			}
			row := byGUID[g]
			if row == nil || !inventoryContainerMatches(row.Container, containers) {
				continue
			}
			tree, terr := srv.ItemToTree(cctx, row)
			if terr != nil {
				continue
			}
			if row.WireClass == rodPodWireClass && ctx.Log != nil {
				slots := tree.Field(fieldIdxByCS(row.WireClass, rodPodSlotsCS)).Val
				if slots.ArgCount() == 3 {
					var enabled [3]bool
					var volume [3]float32
					for i, slot := range slots.Items {
						enabled[i] = slotNum(slot, 0) != 0
						volume[i] = proto.F32FromBits(uint32(slotNum(slot, 3)))
					}
					ctx.Log.Info("4/5 竿位报警器设置", "竿架", shortGUID(row.GUID), "启用", enabled, "音量", volume)
				}
			}
			// 奖赏物品无论从哪个容器取，都必须以 f4=14 下发：客户端
			// 「奖赏」摆放标签按该分组取物，house=10 会被过滤掉。
			if row.WireClass == "enikeammfen" && row.TypeID == 2015 {
				tree, terr = srv.awardItemTree(cctx, row)
				if terr != nil {
					continue
				}
			}
			out.Items = append(out.Items, tree)
		}
	}
	body, err := proto.EncodeValue(out, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// deepGUIDs 深扫 args 里全部 guid 值。
func deepGUIDs(v *proto.Value) []string {
	var out []string
	var walk func(x *proto.Value)
	walk = func(x *proto.Value) {
		if x == nil {
			return
		}
		switch x.Kind {
		case proto.KindGuid:
			out = append(out, x.Hex)
		case proto.KindArgs, proto.KindValList, proto.KindArray, proto.KindU32Arr, proto.KindGuidArr:
			for _, it := range x.Items {
				walk(it)
			}
		case proto.KindObj:
			for i := range x.Fields {
				if x.Fields[i].Op == "GUID16" && x.Fields[i].Hex != "" {
					out = append(out, x.Fields[i].Hex)
				}
				if x.Fields[i].Val != nil {
					walk(x.Fields[i].Val)
				}
			}
		}
	}
	walk(v)
	return out
}

// ---- 5/1 skills/get ----

func hSkillsGet(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	tree, err := srv.BuildSkillTree311(pushCtx, ctx.Sess.Userid, ^uint64(0))
	cancelPush()
	if err != nil {
		ctx.Log.Error("技能树构建失败（回兜底空包会卡客户端登录）", "err", err)
		return nil, false
	}
	body, err := proto.EncodeValue(tree, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// ---- 11/1 快捷栏快照、11/2 绑定、11/3 解绑 ----

func hShortcutSnapshot(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	shortcuts := srv.BuildShortcutList(pushCtx, ctx.Sess.Userid)
	cancelPush()
	body, err := proto.EncodeValue(shortcuts, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

func hShortcutBind(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	slot, validSlot := ctx.ArgInt(0)
	guids := deepGUIDs(ctx.Tree)
	if !validSlot || slot > 2147483647 || len(guids) != 1 {
		ctx.ReplyFailure("System.ArgumentException", "快捷栏绑定参数无效")
		return nil, true
	}
	g := guids[0]
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	defer cancelPush()
	if err := srv.DB.BindShortcut(pushCtx, ctx.Sess.Userid, int64(slot), g); err != nil {
		ctx.ReplyFailure("System.ArgumentException", "快捷栏物品不可用")
		return nil, true
	}
	body, err := proto.EncodeValue(build136(int64(slot), g), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

func hShortcutUnbind(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	slot, validSlot := ctx.ArgInt(0)
	if !validSlot || slot > 2147483647 {
		ctx.ReplyFailure("System.ArgumentException", "快捷栏解绑参数无效")
		return nil, true
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	defer cancelPush()
	if err := srv.DB.BindShortcut(pushCtx, ctx.Sess.Userid, int64(slot), ""); err != nil {
		ctx.ReplyFailure("System.InvalidOperationException", "快捷栏解绑未保存")
		return nil, true
	}
	body, err := proto.EncodeValue(build136(int64(slot), ""), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// ---- 3/30 / 3/31 钓组物品同步 ----

func build800(f0, f1, f2 *proto.Value) *proto.Value {
	return wiregen.MustMakeObj("dlbahppbdad", map[int]*proto.Value{
		0: f0,
		1: f1,
		2: f2,
	})
}

// loadContainerItemTrees 按查询顺序构树。3/31 的 f2 需要原始 GUID，
// 即使某件物品读取或构树失败，也只跳过它的物品树。
func (s *Server) loadContainerItemTrees(ctx context.Context, uid int64, containers []string,
	build func(context.Context, *store.Item) (*proto.Value, error)) (*proto.Value, []string) {
	rows, guids, err := s.DB.ListSnapshotItems(ctx, uid, containers)
	if err != nil {
		s.log.Warn("读取容器快照不完整", "containers", containers, "err", err)
	}
	trees := proto.Args(proto.S("61"))
	trees.Items = make([]*proto.Value, 0, len(rows))
	for i, row := range rows {
		rows[i] = nil // 随构树释放已处理行的大字段。
		if ctx.Err() != nil {
			break
		}
		if tree, err := build(ctx, row); err == nil {
			trees.Items = append(trees.Items, tree)
		}
	}
	return trees, guids
}

// encodeBackpackRigSnapshot 供 3/30 和世界交互共用，保留背包与装备
// 分别查询和编码失败处理。
func (s *Server) encodeBackpackRigSnapshot(sess *Session) ([]byte, error) {
	ctx, cancel := sess.newPushContext()
	defer cancel()
	bp, _ := s.loadContainerItemTrees(ctx, sess.Userid, []string{"backpack"}, s.ItemToTree)
	rg, _ := s.loadContainerItemTrees(ctx, sess.Userid, []string{"rig"}, s.ItemToTree)
	return proto.EncodeValue(build800(bp, rg, proto.Null()), sess.Table())
}

func hRigSyncBackpack(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	body, err := srv.encodeBackpackRigSnapshot(ctx.Sess)
	if err != nil {
		return nil, false
	}
	return body, true
}

func hRigSyncRig(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	rg, rguids := srv.loadContainerItemTrees(cctx, ctx.Sess.Userid, []string{"rig"}, srv.ItemToTree)
	ga := proto.GuidArr(rguids)
	body, err := proto.EncodeValue(build800(proto.Null(), rg, ga), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// ---- 3/37 金币买断地图 ----

// parsePlaceBuyoutArgs 顶层 args 位置取参：[0]=place 字符串、[1]=packetId、
// [2]=price（long）。缺参按零值处理（调用方走"价格不符"分支）。
func parsePlaceBuyoutArgs(tree *proto.Value) (place string, packet, price int64) {
	if tree == nil || tree.Kind != proto.KindArgs {
		return "", 0, 0
	}
	ints := 0
	for _, it := range tree.Items {
		if it == nil {
			continue
		}
		switch it.Kind {
		case proto.KindStr:
			if it.Str != nil && *it.Str != "" && place == "" {
				place = *it.Str
			}
		case proto.KindU32, proto.KindU64:
			v := int64(it.Num)
			switch ints {
			case 0:
				packet = v
			case 1:
				price = v
			}
			ints++
		}
	}
	return place, packet, price
}

// ---- 1/12 place / 1/14 travel（切图）----

// hPlace 处理 1/12 地图读取，返回 205 dob。
// 请求为 [地图 key]；未知地图回退出生地图，避免客户端读取失败。
func hPlace(ctx *Ctx) ([]byte, bool) {
	key := spawnLevelKey
	if ctx.Tree != nil {
		if v := firstNonEmptyStr(ctx.Tree); v != "" {
			key = v
		}
	}
	key = travelLevelKey(key)
	nowUnix := time.Now().Unix()
	body, err := ctx.Sess.Srv.buildMapDobBody(ctx.Sess.Userid, key, nowUnix)
	if err != nil {
		ctx.Log.Warn("1/12 dob 构造失败", "level", key, "err", err)
		return nil, false
	}
	ctx.Sess.rememberWeather(key, nowUnix)
	return body, true
}

// settleTravel 在响应体构造成功后，把「同图判定、免费资格、银币扣款、流水、
// 位置写回」放进同一个数据库事务：任一步失败整体回滚，不会出现已扣旅费却
// 仍在原地图的状态。charge=false 用于 1/13 空请求的登录恢复（不收费）。
//
// 返回 balanceChanged（实际扣旅费或退比赛报名费，需要刷新档案）和 ok；ok=false
// 时已回业务错误，调用方必须中止切图。事务内先取得 profile 写锁再读当前地图，
// 并发的重复切图因此串行执行，后一个请求能看到前一个已提交的位置而不重复扣款。
func settleTravel(ctx *Ctx, level, scene string, spot int64, charge bool) (balanceChanged, ok bool) {
	srv := ctx.Sess.Srv
	uid := ctx.Sess.Userid
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	cost := int64(0)
	if charge {
		cost = placeTravelCost(level)
	}

	tx, err := beginEconomyTx(cctx, srv.DB)
	if err != nil {
		ctx.Log.Warn("切图开启事务失败", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	defer func() { _ = tx.Rollback() }()

	// 先取写锁：DEFERRED 事务不能在读完旧位置后再升级，也不能让两个并发
	// 切图都基于同一份旧位置各自扣款。
	if _, err := tx.ExecContext(cctx, `UPDATE profile SET uid=uid WHERE uid=?`, uid); err != nil {
		ctx.Log.Warn("切图锁定玩家档案失败", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	if err := ensureProfileTx(cctx, tx, uid); err != nil {
		ctx.Log.Warn("切图建立玩家档案失败", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	var current string
	if err := tx.QueryRowContext(cctx,
		`SELECT COALESCE(last_level_key,'') FROM profile WHERE uid=?`, uid).Scan(&current); err != nil {
		ctx.Log.Warn("切图读取当前地图失败", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	sameLevel := travelLevelKey(current) == level

	var charged, refunded bool
	if cost > 0 && !sameLevel {
		free, err := hasFreeTravelAccessTx(cctx, tx, uid, level)
		if err != nil {
			ctx.Log.Warn("切图免费通行判定失败", "level", level, "err", err)
			ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
			return false, false
		}
		if !free {
			if err := applyWalletTx(cctx, tx, uid, -cost, 0,
				"buy", level, "", "place_travel"); err != nil {
				if errors.Is(err, errInsufficientFunds) {
					ctx.Log.Info("切图银币不足，不切图", "level", level, "cost", cost)
					ctx.ReplyFailure("System.InvalidOperationException", "银币不足，无法前往该水域")
				} else {
					ctx.Log.Warn("切图银币扣款失败", "level", level, "err", err)
					ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
				}
				return false, false
			}
			charged = true
		}
	}
	if err := srv.DB.SetPlayerLocationTx(cctx, tx, uid, level, scene, spot); err != nil {
		ctx.Log.Warn("切图位置落库失败，扣款已回滚", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	// TAB 只关闭准备面板，可能没有 6/8。仅主动换到另一水域时结束单人等待赛。
	var aborted *store.Competition
	if charge && !sameLevel {
		aborted, refunded, err = store.EndSoloWaitingCompetitionsTx(cctx, tx, uid)
		if err != nil {
			ctx.Log.Warn("切图结束单人等待赛失败", "level", level, "err", err)
			ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
			return false, false
		}
	}
	if err := tx.Commit(); err != nil {
		ctx.Log.Warn("切图事务提交失败，扣款已回滚", "level", level, "err", err)
		ctx.ReplyFailure("System.InvalidOperationException", "切图结算失败，请重试")
		return false, false
	}
	if aborted != nil {
		notifyCompetitionUpdate(ctx, aborted)
	}
	if charged {
		ctx.Log.Info("切图扣银币", "level", level, "silver", -cost)
	}
	return charged || refunded, true
}

// hTravel 处理 1/14 切图，返回 [dob(205), 护网快照(800), 玩家档案(307), null]。
// 先预构造响应体（构造失败不结算），再把扣款、流水和位置写回放进同一事务；
// 提交成功后按需重新构造 307，使响应中的余额和比赛额度与存档一致。
func hTravel(ctx *Ctx) ([]byte, bool) {
	if !ctx.Sess.Srv.requireDB(ctx) {
		return nil, false
	}
	key := spawnLevelKey
	if ctx.Tree != nil {
		if v := firstNonEmptyStr(ctx.Tree); v != "" {
			key = v
		}
	}
	key = travelLevelKey(key)
	sess := ctx.Sess
	oldLevel := sess.Srv.currentLevel(sess.Userid)
	// 凭证地图不再在入口一律拒绝：settleTravel 在同一事务内判断有效
	// trip/buyout/house 是否免票；无有效凭证时按普通切图费收费，余额不足
	// 则整体回滚。这样票到期后可以重新付费进入，也不会无扣款绕过切图结算。
	nowUnix := time.Now().Unix()
	// 预构造只用于确认响应可用，避免扣款后才暴露构造失败。
	body, err := sess.Srv.buildTravelBodyAt(sess, key, nowUnix)
	if err != nil {
		ctx.Log.Warn("1/14 travel 构造失败", "level", key, "err", err)
		return nil, false
	}
	scene := sceneForLevel(key)
	var spot int64
	if ints := treeIntsDeep(ctx.Tree); len(ints) > 0 {
		spot = int64(ints[0])
	}
	balanceChanged, ok := settleTravel(ctx, key, scene, spot, true)
	if !ok {
		return nil, true
	}
	// 即使本次请求没有扣款/退款，并发会话也可能已经改变了余额或位置；
	// 预构造的 307 可能已经过期，结算成功后总是重建最新档案。
	if fresh, err := sess.Srv.buildTravelBodyAt(sess, key, nowUnix); err == nil {
		body = fresh
		if balanceChanged {
			// 当前响应已带最新 307，只给同账号的其他会话补发档案。
			notifyOtherCompetitionBalances(ctx, sess.Userid)
		}
	} else {
		ctx.Log.Warn("1/14 结算后档案构造失败，改用 2/1 刷新", "level", key, "err", err)
		// 响应会保留预构造档案，所有在线会话都需要收到新余额。
		notifyCompetitionBalance(ctx, sess.Userid)
	}
	sess.Srv.moveLocationMember(sess.Userid, oldLevel, key)
	sess.SetState("chat.entered", key)
	sess.rememberWeather(key, nowUnix)
	// 兼容旧存档：只对 last_consume_ts=0 的历史已购行补启表；新购票已在
	// 3/38 购买事务中启表。
	pushCtx, cancelPush := sess.newPushContext()
	started := sess.Srv.startTripTimers(pushCtx, sess.Userid, key)
	cancelPush()
	if started {
		sess.Push2_1()
	}
	// 装备包与地图同步：进入有效钓鱼游地图发放，切离的地图回收
	// （官方生命周期"进图发放/离图回收"，见 trip_equip.go）。
	pushCtx, cancelPush = sess.newPushContext()
	sess.Srv.syncTripEquipment(pushCtx, sess.Userid, key)
	cancelPush()
	ctx.Log.Info("1/14 travel", "level", key, "scene", scene, "spot", spot)
	return body, true
}

// ---- 1/13 enter map（登录定位：优先恢复上次所在地图）----

func hEnterMap(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	sess := ctx.Sess
	uid := sess.Userid
	oldLevel := srv.currentLevel(uid)
	requested := ""
	if ctx.Tree != nil {
		requested = firstNonEmptyStr(ctx.Tree)
	}

	level, scene, spot := spawnLevelKey, sceneForLevel(spawnLevelKey), int64(0)
	pushCtx, cancelPush := sess.newPushContext()
	saved, err := srv.DB.GetPlayerLocation(pushCtx, uid)
	cancelPush()
	if err != nil {
		ctx.Log.Warn("1/13 读取上次位置失败，回出生地图", "err", err)
	} else if saved != nil && validLevelKey(saved.LevelKey) {
		level, scene, spot = saved.LevelKey, saved.Scene, saved.Spot
	}

	// 1/13 若带地图 key，则以本次进入作为一次成功切图；空请求是登录恢复，
	// 只写回位置、不收旅费。
	charge := requested != ""
	if charge {
		level = travelLevelKey(requested)
		scene = sceneForLevel(level)
	}
	level = travelLevelKey(level)
	if scene == "" {
		scene = sceneForLevel(level)
	}
	// 空请求只恢复上次位置；银币票停留没有 access 记录，不能直接用
	// tripLevelLocked 判断。只有上次地图明确依赖已到期钓鱼游且之后没有
	// 新银币票流水时才回出生图。带 key 的真正进入交给 settleTravel：
	// 买断/有效钓鱼游/房屋免票，否则扣银币门票。
	if !charge {
		pushCtx, cancelPush := sess.newPushContext()
		expired := srv.loginRestoreTripExpired(pushCtx, uid, level)
		cancelPush()
		if expired {
			ctx.Log.Info("1/13 上次地图钓鱼游已到期，回出生地图", "level", level)
			level, scene, spot = spawnLevelKey, sceneForLevel(spawnLevelKey), 0
		}
	}

	nowUnix := time.Now().Unix()
	body, err := srv.buildSpawnLocatorBody(uid, level, scene, nowUnix)
	if err != nil {
		ctx.Log.Warn("1/13 出生点定位构造失败", "level", level, "err", err)
		return nil, false
	}
	balanceChanged, ok := settleTravel(ctx, level, scene, spot, charge)
	if !ok {
		return nil, true
	}
	if balanceChanged {
		// 1/13 的 206 响应不含档案，在应答后推送 2/1 刷新余额和比赛额度。
		notifyCompetitionBalance(ctx, uid)
	}
	srv.moveLocationMember(uid, oldLevel, level)
	sess.SetState("chat.entered", level)
	sess.rememberWeather(level, nowUnix)
	// 兼容旧存档：重登时补启 last_consume_ts=0 的历史已购行。
	pushCtx, cancelPush = sess.newPushContext()
	started := srv.startTripTimers(pushCtx, uid, level)
	cancelPush()
	if started {
		sess.Push2_1()
	}
	// 装备包与地图同步：落点=有效钓鱼游地图 → 发放；其他地图残留 → 回收。
	pushCtx, cancelPush = sess.newPushContext()
	srv.syncTripEquipment(pushCtx, uid, level)
	cancelPush()
	ctx.Log.Info("1/13 下发出生地图", "level", level, "scene", scene, "spot", spot, "bytes", len(body))
	return body, true
}

func firstNonEmptyStr(v *proto.Value) string {
	if v == nil {
		return ""
	}
	switch v.Kind {
	case proto.KindArgs, proto.KindValList:
		for _, it := range v.Items {
			if it != nil && it.Kind == proto.KindStr && it.Str != nil && *it.Str != "" {
				return *it.Str
			}
			if s := firstNonEmptyStr(it); s != "" {
				return s
			}
		}
	case proto.KindObj:
		for i := range v.Fields {
			if v.Fields[i].Str != nil && *v.Fields[i].Str != "" {
				return *v.Fields[i].Str
			}
		}
	}
	return ""
}

// hSetQuivertip 处理 17/5 竿稍设置。
// 请求为 [容器, 竿 GUID, 型号键]。竿实例的 f8 是抛竿校验读取的权威值，
// 因此同时更新 rod_setting 和实例字段；响应 800.f1 返回更新后的竿树。
func hSetQuivertip(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	gs := deepGUIDs(ctx.Tree)
	strs := treeStrsDeep(ctx.Tree)
	rodGUID, tip := "", ""
	if len(gs) > 0 {
		rodGUID = gs[0]
	}
	if len(strs) > 0 {
		tip = strs[0]
	}
	if rodGUID == "" || tip == "" {
		return nil, false // 交给兜底
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	row := srv.ownedRodRow(cctx, ctx.Sess.Userid, rodGUID)
	if row == nil {
		ctx.Log.Warn("17/5 竿不属于当前玩家，已忽略", "竿", shortGUID(rodGUID))
		return nil, true
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	tidx := fieldIdxByCS(row.WireClass, csRigTip)
	if err != nil || tidx < 0 {
		return nil, false
	}
	if len(fields) < len(wiregen.ClassOps[row.WireClass]) {
		fields = alignFieldsToOps(row, fields)
	}
	if tidx >= len(fields) {
		return nil, false
	}
	// 快照用 STR 保存字符串，线上编码仍按竿类的 U32N。
	fields[tidx] = proto.FStr("STR", &tip)
	bumpCreatedTicks(fields, row.WireClass)
	fj, err := FieldsToJSON(fields)
	if err != nil {
		return nil, false
	}
	if err = srv.DB.UpsertRodSetting(cctx, rodGUID, "quivertip", tip); err == nil {
		err = srv.DB.UpdateItemFields(cctx, row.GUID, fj, row.Qty, row.Durability, row.Workmanship, row.RigGUID)
	}
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", "竿稍设置保存失败")
		return nil, true
	}
	row.FieldsJSON = fj
	// 响应 800，Field 1（更新段）= 刚更新的竿实例。
	if tree, terr := srv.ItemToTree(cctx, row); terr == nil {
		body, encErr := proto.EncodeValue(build800(proto.Null(), proto.Args(proto.S("61"), tree), proto.Null()), ctx.Sess.Table())
		if encErr == nil {
			srv.pushRodModelRefresh(ctx, row.GUID)
			return body, true
		}
	}
	return nil, false
}

// treeStrsDeep 深扫字符串。
func treeStrsDeep(v *proto.Value) []string {
	var out []string
	var walk func(x *proto.Value)
	walk = func(x *proto.Value) {
		if x == nil {
			return
		}
		switch x.Kind {
		case proto.KindStr:
			if x.Str != nil {
				out = append(out, *x.Str)
			}
		case proto.KindArgs, proto.KindValList, proto.KindArray, proto.KindGuidArr, proto.KindU32Arr:
			for _, it := range x.Items {
				walk(it)
			}
		case proto.KindObj:
			for i := range x.Fields {
				if x.Fields[i].Str != nil {
					out = append(out, *x.Fields[i].Str)
				}
			}
		}
	}
	walk(v)
	return out
}

// ---- 14/x 钓鱼 ----

func hCastPrepare(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids := deepGUIDs(ctx.Tree)
	gear := ""
	if len(guids) > 0 {
		gear = guids[0]
	}
	st := srv.stateFor(ctx.Sess.Userid)
	if !srv.pendingCatchAllowsCast(ctx, st) {
		return nil, true
	}
	st = srv.selectFishingRod(ctx.Sess.Userid, gear)
	// 与 17/15 串行，避免读到旧档位后覆盖刚提交的在线速度。
	st.mu.Lock()
	// 未保存过 17/15 时按新竿 f5.f7 的默认值处理，避免客户端显示 15、
	// 服务端判鱼却按 0（无 trolling 加成）导致状态不一致。
	reelSpeed := defaultReelSpeed
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	saved, ok := srv.rodReelSpeedSetting(pushCtx, gear)
	cancelPush()
	if ok {
		reelSpeed = saved
	}
	// 新竿/换钓组后的第一杆：先按实际竿行算 rigType 再做路亚族的重置与种子，
	// 否则旧 st.RigType（0 或换钓组前的残留）会让第一杆丢种子（复审 P2）。
	rodRow, tipRepaired, _ := srv.prepareCastRodLocked(ctx, st, gear)
	st.GearGuid = gear
	st.ReelSetting = reelSpeed
	// 新一杆无条件清上一杆拟饵状态（14/1、14/4、装备移除/回收共用同一 helper，
	// P1-2）：换竿/换饵/同竿换钓组后旧 LureDive 不得钳制新饵，旧 LureLayer 不得
	// 压过 runtime DiveDepth 兜底，旧 LureDepthCM 不得漏进下一杆的判鱼/声呐。
	resetLureRuntimeLocked(st)
	resetMarineLayerLocked(st)
	depthCM := st.DepthCM
	rigType := st.RigType
	st.mu.Unlock()
	if err := ctx.Sess.prepareBaitForCast(st, gear); err != nil {
		ctx.Log.Warn("抛竿前补饵失败", "err", err)
		return nil, false
	}
	// 路亚抛竿：按补饵后的实际装配取拟饵名义泳层与类型名，种子进实时水层与
	// pace 复合分——落水瞬间饵在设计泳层，之后由 14/7 运动位动态修正并受该值
	// 钳制；动作权重按主导拟饵（最深）的类型计。
	if rigTypeLureFamily[rigType] {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		dive, lureType := srv.lureCoreForGear(pushCtx, gear)
		cancelPush()
		st.mu.Lock()
		if dive > 0 {
			st.LureDive = dive
			st.LureLayer = dive
		}
		st.LureType = lureType
		st.mu.Unlock()
	}
	if tipRepaired {
		ctx.Sess.Push4_22Full()
	}
	if rodRow != nil {
		if rodRow.Durability <= 0 {
			// 断竿/耐久归零的竿不可抛投（客户端可能不理会 17/7 的拒取
			// 响应继续持竿，14/1 必须再拦一道）。
			st.mu.Lock()
			st.GearGuid = ""
			st.mu.Unlock()
			ctx.Log.Info("14/1 被拒：鱼竿已损坏", "rod", shortGUID(gear))
			if body := castReady158(ctx, "", depthCM, 0); body != nil {
				return body, true
			}
			return nil, false
		}
	}
	// 水域装备限制：当前地图禁用的竿不可抛投准备（与 17/7 同一套拦截，
	// 客户端直发 14/1 时兜底）。rigType 已按竿行提前判定（复审 P2）。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	reason := srv.placeRodViolation(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if reason != "" {
		st.mu.Lock()
		st.GearGuid = ""
		st.mu.Unlock()
		ctx.Log.Info("14/1 被拒：装备限制", "rod", shortGUID(gear), "reason", reason)
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, false
	}
	// 轮子耐久归零即损坏，但它不像断竿那样从手上消失，客户端仍会发 14/1。
	// 这里必须拦住，否则损坏的轮子还能继续抛投上鱼。
	// 不清 GearGuid：竿确实还在手上，留着它 14/2 才能回出"请先修理"的提示。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	reelGUID := srv.rigBrokenReelGUID(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if reelGUID != "" {
		ctx.Log.Info("14/1 被拒：渔线轮已损坏", "rod", shortGUID(gear), "reel", shortGUID(reelGUID))
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, false
	}

	// 拟饵磨穿后拦 14/1：官服是坏饵直接不能抛竿。
	// 客户端没有「装备损坏」类错误码（回 -3 只会弹「内部错误」），游戏内也不显示
	// 「拟饵损坏」（HUD 无状态行、磨穿当刻不弹通知，2026-12-25 实测），所以这里
	// 先推 durability=0 的物品状态 4/22，再静默收尾（空 158）：不发聊天、不回错误码。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	lureGUID := srv.rigBrokenLureGUID(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if lureGUID != "" {
		ctx.Log.Info("14/1 被拒：拟饵已损坏", "rod", shortGUID(gear), "lure", shortGUID(lureGUID))
		ctx.Sess.Push4_22ItemGUIDs([]string{lureGUID})
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, false
	}

	// 海杆的 Rod 实例由 4/22 竿线全量树构建；普通纺车杆通常已从库存树
	// 实例化。海杆没有该对象时，客户端的 RUILoadIndicator 会一直显示 0。
	if srv.tunableF("marine_full_sync", 0) != 0 && marineRigType(rigType) {
		ctx.Sess.Push4_22Full()
	}

	body := castReady158(ctx, gear, depthCM, rigType)
	if body == nil {
		return nil, false
	}
	return body, true
}

func hCast(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	// loc/spot：顶层 obj olieodeoaof 第一个非空 str = loc，第二个 u32 存 spot。
	// 协议注释里该槽典型取值是 0..16 的 float（按 U32 承载位型），
	// 不能确认是钓点编号，判鱼不再拿它去对攻略点位；海图区号改用抛竿落点定位。
	guids := deepGUIDs(ctx.Tree)
	gear := ""
	if len(guids) > 0 {
		gear = guids[len(guids)-1]
	}
	st := srv.stateFor(ctx.Sess.Userid)
	if !srv.pendingCatchAllowsCast(ctx, st) {
		return nil, true
	}
	st = srv.selectFishingRod(ctx.Sess.Userid, gear)
	st.mu.Lock()
	if ctx.Tree != nil {
		if loc := findObjStr(ctx.Tree, "olieodeoaof"); loc != "" {
			st.Loc = loc
		}
		if spot := findObjNthU32(ctx.Tree, "olieodeoaof", 1); spot != 0 {
			st.Spot = spot
		}
	}
	castX, castZ, hasCastPos := castLandingPosition(ctx.Tree, st.Loc)
	st.GearGuid = gear
	st.CastPosX, st.CastPosZ, st.HasCastPos = castX, castZ, hasCastPos
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	row, _ := srv.DB.GetItemByGUID(pushCtx, gear)
	cancelPush()
	broken := row != nil && row.Durability <= 0
	if broken {
		st.GearGuid = ""
	}
	st.mu.Unlock()
	if broken {
		ctx.Log.Info("14/2 被拒：鱼竿已损坏", "rod", shortGUID(gear))
		ctx.ReplyFailure("System.InvalidOperationException", "鱼竿已损坏，请先修理")
		return nil, true
	}
	// 水域装备限制：竿或已装渔轮被当前地图禁用时不可抛投
	// （17/7 已拦正常路径，这里兜底已装配好才切图的情况）。
	// 官服语义：装配放行、抛竿拦；用 136 (kOperationResult_WrongRegion)
	// 弹正规文案，避免普通异常名落到「内部错误」。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	reason := srv.placeRigViolation(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if reason != "" {
		st.mu.Lock()
		st.GearGuid = ""
		st.mu.Unlock()
		ctx.Log.Info("14/2 被拒：装备限制", "rod", shortGUID(gear), "reason", reason)
		ctx.ReplyOperationResult(136) // kOperationResult_WrongRegion
		return nil, true
	}
	// 14/1 给的是力度上限，客户端被拒后仍可能直发 14/2，这里再拦一道。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	reelGUID := srv.rigBrokenReelGUID(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if reelGUID != "" {
		ctx.Log.Info("14/2 被拒：渔线轮已损坏", "rod", shortGUID(gear), "reel", shortGUID(reelGUID))
		ctx.ReplyFailure("System.InvalidOperationException", "渔线轮已损坏，请先修理")
		return nil, true
	}
	// 14/1 拦过断饵，客户端仍可能直发 14/2，这里再拦一道：官服坏饵不能抛竿。
	// 同样先推物品状态 4/22，再静默收尾（空 158）：不发聊天、不回 -3 信封
	// （那只会弹「内部错误」）。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	lureGUID := srv.rigBrokenLureGUID(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if lureGUID != "" {
		ctx.Log.Info("14/2 被拒：拟饵已损坏", "rod", shortGUID(gear), "lure", shortGUID(lureGUID))
		ctx.Sess.Push4_22ItemGUIDs([]string{lureGUID})
		st.mu.Lock()
		depthCM := st.DepthCM
		st.mu.Unlock()
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, true
	}
	// 低精力通过抛投距离修正体现，不在实际抛投请求中硬拒绝，避免
	// 客户端已将钓组抛入水中、服务端却未启动本竿的咬钩计时。
	if err := ctx.Sess.prepareBaitForCast(st, gear); err != nil {
		ctx.Log.Warn("抛竿前补饵失败", "err", err)
		return nil, false
	}
	st.mu.Lock()
	row, _, _ = srv.prepareCastRodLocked(ctx, st, gear)
	rigType := int64(0)
	if row != nil {
		rigType = st.RigType
	}
	st.mu.Unlock()
	// 14/1 给出的是满力度上限；14/2 才携带本次实际落点、动作和出手力度。
	// 这里只做真实请求诊断，不能把本杆力度写回下一杆的上限。
	requestedM := throwDistance(ctx.Tree)
	action := uint32(findObjNthByte(ctx.Tree, "olieodeoaof", 0))
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	profile := srv.castDistanceForRig(pushCtx, ctx.Sess.Userid, gear, rigType)
	cancelPush()
	actionMaxM := profile.DistanceM * castActionFactor(action)
	powerRatio := 0.0
	if actionMaxM > 0 {
		powerRatio = requestedM / actionMaxM
	}
	ctx.Log.Info("实际抛投请求", "rod", shortGUID(gear), "requested_m", math.Round(requestedM*100)/100,
		"max_m", math.Round(profile.DistanceM*100)/100, "action", action,
		"action_factor", math.Round(castActionFactor(action)*1000)/1000,
		"power_ratio", math.Round(powerRatio*1000)/1000)
	// 主线版本会无条件记录当前饵，供路亚咬钩规则和持久化状态使用。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	bait := srv.currentBait(pushCtx, gear)
	cancelPush()
	// 实际落点距离供后续咬钩快照给资格判定；不能用 castProf.DistanceM
	//（钓具理论最大距离），否则 5m 短抛也会满足「抛投 ≥30m」。
	//
	// 取客户端 14/2 上报值：它是客户端按竿/轮/线/载荷/技能/力度算出的真实落点，
	// 是这条数据的唯一真源；服务端的 158.f1（castDistanceForRig）只是同一个物理
	// 量的估计模型。拿估计值去 clamp 真值，估计偏低时误差就变成玩家侧的真实损失：
	//
	//   - 2026-12-05 实机：Monster Match 440（60g Test）+ 30000 型杯在岸边满力连抛，
	//     客户端上报 30.31~31.38m，模型上限 22.5m → 每次都被截成 22.5m，
	//     「30m 距离」类资格（5402）与成就阶梯因此物理上不可达。
	//   - 同一成因在成就系统早有记录（achievements_rules.go:maxAchievementCastM）：
	//     「不拿 actionMaxM 做上限：模型与客户端实测仍有偏差（requested_m=38.81 /
	//     max_m=20.75），用它 clamp 会把已验证的成就误杀」。
	//
	// 因此这里只做合法性校验，不按模型值收口：
	//   - NaN / Inf / 负值 → 视为未上报（归零）；
	//   - 超过 maxCastDistanceM 的伪造值 → 压到物理上限。
	// 模型值（actionMaxM）仍写进上面的日志供对拍，但不参与判定。
	castM := requestedM
	if math.IsNaN(castM) || math.IsInf(castM, 0) || castM < 0 {
		castM = 0
	}
	if castM > maxCastDistanceM {
		ctx.Log.Info("抛投距离超出物理上限，按上限收口",
			"requested_m", math.Round(castM*100)/100, "cap_m", maxCastDistanceM)
		castM = maxCastDistanceM
	}
	if profile.ClipLimitM > 0 && castM > profile.ClipLimitM {
		// 轮管卡是机械止线：客户端按竿树 153.f5 自行截停，落点坐标不会
		// 超过卡米数；requested（红区）仍可能超卡，实测距离以卡米为准。
		ctx.Log.Info("抛投请求超轮管卡，按卡米截停",
			"requested_m", math.Round(castM*100)/100, "clip_m", math.Round(profile.ClipLimitM*100)/100)
		castM = profile.ClipLimitM
	}
	st.mu.Lock()
	st.Bait = bait
	st.CastM = castM
	st.mu.Unlock()
	// 水体距离闸门：玩家离水体太远（抛投够不到）时不派鱼。
	// 只有该地点有水体矩形数据时才判定；没有数据一律放行，避免误伤。
	st.mu.Lock()
	hasPos, px, pz, locNow := st.HasPos, st.PosX, st.PosZ, st.Loc
	st.mu.Unlock()
	activated := false
	scheduled := false
	if hasPos {
		const waterReachM = 15.0
		nearWater, hasData := waterWithin(locNow, px, pz, waterReachM)
		ctx.Log.Info("抛竿水体诊断", "loc", locNow, "x", px, "z", pz, "hasData", hasData, "near", nearWater)
		if hasData && !nearWater {
			ctx.Log.Info("距水体过远，本杆不派鱼", "loc", locNow, "x", px, "z", pz, "reach", waterReachM)
		} else {
			scheduled = true
			// 激活排在排鱼失败检查之后、鱼种预抽之前：首杆预抽要吃到
			// 欢乐时光鱼口加成，同时不会因为“请先处理当前鱼获”白激活。
			if !srv.scheduleBiteWithHook(ctx.Sess, st, func() {
				activated = ctx.Sess.startHappyHourForAction()
			}) {
				ctx.ReplyFailure("System.InvalidOperationException", "请先处理当前鱼获")
				return nil, true
			}
		}
	} else {
		scheduled = true
		if !srv.scheduleBiteWithHook(ctx.Sess, st, func() {
			activated = ctx.Sess.startHappyHourForAction()
		}) {
			ctx.ReplyFailure("System.InvalidOperationException", "请先处理当前鱼获")
			return nil, true
		}
	}
	if !scheduled {
		activated = ctx.Sess.startHappyHourForAction()
	}
	if activated {
		ctx.AfterResponse(func() {
			ctx.Sess.announceHappyHour()
			ctx.Sess.Push2_1()
		})
	}
	// 抛投已受理（含够不到水面的空杆）：扣本次抛投精力，动作写入总是落库。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	srv.spendEnergy(pushCtx, ctx.Sess.Userid, srv.conditionParams().CastEnergyCost)
	cancelPush()

	// 响应 800.f0 返回当前钓组 157 对象，包含完整竿树和重建后的 f5。
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	out := proto.Args(proto.S("61"))
	if tree := srv.buildRigObject(cctx, ctx.Sess.Userid, gear); tree != nil {
		out.Items = append(out.Items, tree)
	}
	body, err := proto.EncodeValue(build800(out, proto.Null(), proto.Null()), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	// 抛投事件交给成就规则判断一次；2/8 弹窗排在 800 应答之后。
	// 距离用 castM：与资格判定（st.CastM）同一个值，避免成就与资格两套口径。
	// RigType 一并带上：206「抛掷诱饵笼」等文案写「抛掷」的成就应抛竿即判，
	// 不必等上鱼（旧版绑 evFishLanded 导致抛了诱饵笼没上鱼就不亮）。
	srv.evaluateAchievements(ctx, achievementEvent{Kind: evCast, DistanceM: castM, RigType: rigType})
	return body, true
}

func findObjStr(root *proto.Value, class string) string {
	if o := findObj(root, class); o != nil {
		for i := range o.Fields {
			if o.Fields[i].Str != nil && *o.Fields[i].Str != "" {
				return *o.Fields[i].Str
			}
		}
	}
	return ""
}

func findObjU32(root *proto.Value, class string) uint64 {
	return findObjNthU32(root, class, 0)
}

// castLandingPosition 读取 14/2 olieodeoaof.f6/f7 的实际抛竿落点。
// 这两列在 wire 上以 U32 承载 F32 位型。
func castLandingPosition(root *proto.Value, loc string) (float64, float64, bool) {
	obj := findObj(root, "olieodeoaof")
	if obj == nil {
		return 0, 0, false
	}
	xi := fieldIdxByCS("olieodeoaof", "bopigefkkom")
	zi := fieldIdxByCS("olieodeoaof", "ceicchfhpld")
	if xi < 0 || zi < 0 || xi >= obj.FieldCount() || zi >= obj.FieldCount() {
		return 0, 0, false
	}
	xf, zf := obj.Field(xi), obj.Field(zi)
	if xf.Num == nil || zf.Num == nil {
		return 0, 0, false
	}
	x := float64(math.Float32frombits(uint32(u64Of(xf.Num))))
	z := float64(math.Float32frombits(uint32(u64Of(zf.Num))))
	if math.IsNaN(x) || math.IsNaN(z) || math.IsInf(x, 0) || math.IsInf(z, 0) {
		return 0, 0, false
	}
	if strings.HasPrefix(loc, "loc12_") || loc == "level_012_north_sea" {
		pose := obj.Field(10).Val
		if pose == nil || pose.Class != "deggnlnohoh" || pose.Field(0).Num == nil || pose.Field(2).Num == nil || obj.Field(0).Num == nil {
			return 0, 0, false
		}
		px := float64(math.Float32frombits(uint32(*pose.Field(0).Num)))
		pz := float64(math.Float32frombits(uint32(*pose.Field(2).Num)))
		return seaChartLanding(x, z, px, pz, throwDistance(obj))
	}
	return x, z, true
}

// findObjNthByte 取对象第 n 个 BYTE 字段。14/2 的 olieodeoaof.f8 是本次
// 抛投动作枚举，不能和距离、钓点这些 U32 混读。
func findObjNthByte(root *proto.Value, class string, n int) uint64 {
	if o := findObj(root, class); o != nil {
		seen := 0
		for i := range o.Fields {
			if o.Fields[i].Op != "BYTE" || o.Fields[i].Num == nil {
				continue
			}
			if seen == n {
				return u64Of(o.Fields[i].Num)
			}
			seen++
		}
	}
	return 0
}

// findObjNthU32 取对象第 n 个 U32 字段。14/2 中 loc 是首个非空字符串，
// spot 是第二个 U32，不能改用第一个数字字段。
func findObjNthU32(root *proto.Value, class string, n int) uint64 {
	if o := findObj(root, class); o != nil {
		seen := 0
		for i := range o.Fields {
			if o.Fields[i].Op != "U32" || o.Fields[i].Num == nil {
				continue
			}
			if seen == n {
				return u64Of(o.Fields[i].Num)
			}
			seen++
		}
	}
	return 0
}

func findObj(root *proto.Value, class string) *proto.Value {
	if root == nil {
		return nil
	}
	switch root.Kind {
	case proto.KindObj:
		if root.Class == class {
			return root
		}
		for i := range root.Fields {
			if root.Fields[i].Val != nil {
				if o := findObj(root.Fields[i].Val, class); o != nil {
					return o
				}
			}
		}
	case proto.KindArgs, proto.KindValList:
		for _, it := range root.Items {
			if o := findObj(it, class); o != nil {
				return o
			}
		}
	}
	return nil
}

// 14/7 lobemkloehp 中以 U32 承载 float32 位型的两列（见 wiregen.ClassMeta）。
const (
	stepTelemetryFieldY      = "bjgjacahgkn" // f1：钩体垂直坐标，<=0 在水下或恰在水面
	stepTelemetryFieldWaterM = "halihhfpmih" // f10：当前钩位水深
)

// stepTelemetryF32 按 CS 名读取 14/7 的深度遥测列。用字段属性名代替 f1/f10
// 魔数索引，并校验 Op==U32 / Num 非空 / 值有限，口径与 findObjNthU32、
// castLandingPosition 一致：非有限值按“无证据”处理，但仍把原值返回给日志。
func stepTelemetryF32(obj *proto.Value, csName string) (float64, bool) {
	idx := fieldIdxByCS("lobemkloehp", csName)
	if idx < 0 || idx >= obj.FieldCount() {
		return 0, false
	}
	f := obj.Field(idx)
	if f.Op != "U32" || f.Num == nil {
		return 0, false
	}
	v := float64(proto.F32FromBits(uint32(u64Of(f.Num))))
	return v, !math.IsNaN(v) && !math.IsInf(v, 0)
}

// fireAndForget14 客户端上报族：只记录不回包。
func hFishingStep(ctx *Ctx) ([]byte, bool) {
	// 14/7：obj lobemkloehp f5=anim 位掩码；0x200=MotionlessInWaterColumn（水中静止）
	if ctx.Tree != nil {
		if o := findObj(ctx.Tree, "lobemkloehp"); o != nil && o.FieldCount() > 5 {
			anim := u32Of(o.Field(5).Num)
			settled := anim&rigAnimSettledMask != 0
			var seq uint64
			if o.FieldCount() > 14 && o.Field(14).Num != nil {
				seq = u64Of(o.Field(14).Num)
			}
			strs := treeStrsDeep(o)
			st := ctx.Sess.Srv.fishingStateForRequest(ctx)
			st.mu.Lock()
			st.TickSeen = true
			st.TickSeq = seq
			// 每帧按当前动画位重算，不保留上一帧的就位状态。
			st.RigSettled = settled
			// 从 lobemkloehp 的第一个非空 STR 更新当前水域，避免跨图后沿用上一地点。
			for _, s := range strs {
				if s != "" {
					st.Loc = s
					break
				}
			}
			changed := anim != st.LastAnim
			st.LastAnim = anim
			previousMask := st.LureMotionMask
			st.LureMotionMask = anim
			st.LureTickAt = time.Now()
			isLure := rigTypeLureFamily[st.RigType]
			now := time.Now()
			workStarted := false
			if marineRigType(st.RigType) {
				ctx.Sess.Srv.updateMarineLayerLocked(st, anim, now)
			}
			// 挪威海 215 坑抓包已给出海钓 14/7 实证：f10 稳定 214.78~215.93m、
			// 触底 -f1/f10=1.002、226 帧 0 异常，f1/f10 在海图深水下同样成立。
			// 因此海钓路亚（50–54 等）与淡水路亚统一消费 f1/f10；海钓底部钓组
			// （55–59）不属于路亚族，另走下面的只写绝对深度分支。f10 缺失时
			// 不再用 5m 兜底分母钳成贴底，而是回退运动位（见 lureLayerFromDepth）。
			depthFromTelemetry := isLure || marineRigType(st.RigType)
			// 原值（含 NaN/Inf）留给日志核对；只有有限值才作为深度证据。
			depthY, yFinite := stepTelemetryF32(o, stepTelemetryFieldY)
			waterDepthM, waterFinite := stepTelemetryF32(o, stepTelemetryFieldWaterM)
			hasDepthY := depthFromTelemetry && yFinite
			anomalous := hasDepthY && depthY <= 0 && lureDepthAnomalous(depthY, waterDepthM)
			// 表层哨兵也覆盖真正离水的饵。扑咬只采信本帧 f1，按线上 F32 精度比较边界。
			st.LureAtSurface = isLure && yFinite && !anomalous && math.Abs(depthY) <= float64(float32(lureSurfaceBandM))
			if isLure {
				logEligible := anim != previousMask || st.LureLayerAt.IsZero() || now.Sub(st.LureLayerAt) >= 1500*time.Millisecond
				// f10 无效（缺失/非有限/过浅）时 lureLayerFromDepth 返回 false：
				// 回退运动位而非用 5m 分母伪造贴底，海钓 100m+ 铁板因此不会被钳成 1.0。
				layer, layerOK := float64(0), false
				if hasDepthY && depthY <= 0 && !anomalous {
					layer, layerOK = lureLayerFromDepth(depthY, waterDepthM)
				}
				switch {
				case hasDepthY && depthY <= 0 && !anomalous:
					// 有效水下/表层坐标：深度证据优先，绝不被动画位覆盖。
					// 绝对饵深只依赖 f1（×100，含 500m 上限防溢出，P1-2），f10 缺失也能写；
					// 相对水层才需 f10 归一化，f10 无效时回退运动位（P1-1）。
					st.LureDepthCM = lureDepthCMFromY(depthY, waterDepthM)
					if layerOK {
						st.LureLayer = layer
						st.LureLayerAt = now
					} else if logEligible {
						st.LureLayer = lureLayerFromMotion(anim, st.LureLayer, st.LureDive)
						st.LureLayerAt = now
					}
				case hasDepthY && depthY > 0:
					// f1 略高于零点（<=lureSurfaceBandM）是表水饵正常浮态，按表层哨兵处理；
					// 明显更高（如高点收回的 +3.19m）才是真正离水态。两者都清绝对饵深、
					// 不回退运动位；只有后者打日志，避免表水饵每帧误报成跨地图零点异常。
					if logEligible && depthY > lureSurfaceBandM {
						ctx.Log.Warn("14/7 f1 高于水面基准，按离水态处理", "f1", depthY, "f10", waterDepthM)
					}
					st.LureLayer = lureSurfaceLayer
					st.LureDepthCM = 0
					st.LureLayerAt = now
				case logEligible:
					// f1 缺失/非有限、f10 无效或实测深度明显超过 f10 时，才走运动位推导；
					// 同时清掉旧的实测饵深，避免 LureLayer 与 LureDepthCM 分裂。
					if anomalous {
						ctx.Log.Warn("14/7 实测深度超过当前水域深度，忽略本帧 f1", "f1", depthY, "f10", waterDepthM)
					}
					st.LureLayer = lureLayerFromMotion(anim, st.LureLayer, st.LureDive)
					st.LureDepthCM = 0
					st.LureLayerAt = now
				}
				st.updateLureActionLocked(now, previousMask, anim)
				// 自然下沉时 f5 可能长时间不变（勺子抓包 f5=0），changed 日志不会打；
				// 这里按独立节流戳补一条实测坐标，供跨地图抓包直接核对 f1/f10 语义。
				// 不能用 logEligible/LureLayerAt：深度证据帧每帧都刷新 LureLayerAt，
				// 1.5s 窗口永远打不开，下沉段就只剩首帧一条。changed 帧由下方动画位
				// 日志承担（已带 y/water_m），避免重复刷屏。
				telemetryLogEligible := st.LureTelemetryLogAt.IsZero() ||
					now.Sub(st.LureTelemetryLogAt) >= 1500*time.Millisecond
				if telemetryLogEligible && !changed && (hasDepthY || waterFinite) {
					st.LureTelemetryLogAt = now
					ctx.Log.Info("14/7 实测深度坐标", "rod", shortGUID(st.GearGuid),
						"f5", fmt.Sprintf("0x%X", anim),
						"y", depthY, "water_m", waterDepthM,
						"layer", st.LureLayer, "layer_cm", st.LureDepthCM)
				}
				// 路亚"操竿才给口"：抛投时玩家还没收线就不排咬钩 timer，
				// 这里等第一次出现 0x400 收线位（官方抓包：静置六秒不派鱼，
				// 收线后才 14/14），把等待时间的起点记成收线那一刻，再排 timer。
				// 见 lureWorking / lureOneCastMode。
				if srv := ctx.Sess.Srv; srv.lureOneCastMode(st.RigType) &&
					!lureWorkingMask(previousMask) && lureWorkingMask(anim) {
					if st.LureWorkAt.IsZero() {
						st.LureWorkAt = now
					}
					workStarted = true
				}
			} else if marineRigType(st.RigType) {
				// 海钓底部钓组（55–60）不是路亚族，原逻辑不消费 f1/f10；资格
				// 8401/8503 的 ≥120m 判定需要绝对饵深，这里只写 LureDepthCM，
				// 不动 LureLayer（海钓判鱼仍走原口径）。底部钓组的 f1 语义尚未
				// 由实机抓包确认，缺帧或异常帧不能把最后一次有效深度清掉，否则
				// 咬钩前偶发缺帧会让深水资格退回 17/12 的小值。
				switch {
				case hasDepthY && depthY <= 0 && !anomalous:
					st.LureDepthCM = lureDepthCMFromY(depthY, waterDepthM)
				case hasDepthY && depthY > 0:
					st.LureDepthCM = 0
				}
			}
			if marineRigType(st.RigType) {
				// 路亚水层回退运动位时，渔获仍保留本杆最近的有效深度。
				// 缺少钩体坐标且明确在底部静止或移动时，才用钩位水深补足。
				switch {
				case hasDepthY && !lureDepthAnomalous(depthY, waterDepthM):
					st.CatchDepthCM = st.LureDepthCM
				case anim&marineSurfaceMask != 0:
					st.CatchDepthCM, st.LureDepthCM = 0, 0
				case !hasDepthY && anim&(marineBottomStillBit|marineBottomMoveBit) != 0 &&
					lureWaterDepthValid(waterDepthM) && waterDepthM <= lureDepthMaxM:
					st.CatchDepthCM = int64(math.Round(waterDepthM * 100))
				}
			}
			// 入水证据见 rigAnimInWater：基础位族之外，浮钓接受顺流 0x40 与
			// 下沉 0x80000；岸上抛竿不会出现这些位。
			enterWater := false
			needBite := false
			if st.CastActive && !st.InWater && rigAnimInWater(anim, st.RigType) {
				st.InWater = true
				enterWater = true
				if st.NeedBite {
					st.NeedBite = false
					needBite = true
				}
			}
			// P1-3：解锁后一律只读局部快照，不再触碰 st 字段。14/7 每帧并发、
			// 定时器回调与 14/1 并行时，解锁后直接读 st 会触发 data race。
			// effectiveBaitDepthCMLocked 方法名明确约定持锁调用（它读
			// LureDepthCM/LureLayer/LureDive/RigType），必须在解锁前算好。
			gear := st.GearGuid
			castActive, resolved, lureVoid := st.CastActive, st.Resolved, st.LureVoid
			rigType := st.RigType
			lureStateAt := st.LureStateAt
			lureAction, lureLayer := st.LureAction, st.LureLayer
			layerCM := st.effectiveBaitDepthCMLocked(now)
			marineState, marineLayer := st.MarineState, st.MarineLayer
			reelSetting := st.ReelSetting
			st.mu.Unlock()
			if enterWater {
				if err := ctx.Sess.Srv.consumeCastBait(ctx.Sess, st); err != nil {
					ctx.Log.Warn("入水窝料扣减失败", "err", err)
					st.mu.Lock()
					st.InWater = false
					resetMarineLayerLocked(st)
					st.mu.Unlock()
					return nil, true
				}
			}
			if needBite {
				ctx.Log.Info("钓组在水中，补排咬钩", "rod", shortGUID(gear), "f5", fmt.Sprintf("0x%X", anim))
				ctx.Sess.Srv.scheduleBiteForHooked(ctx.Sess, st)
			} else if workStarted && castActive && !resolved && !lureVoid {
				// 玩家刚开始收线：按官方口径从这一刻起算等待时间，排上第一口。
				ctx.Log.Info("路亚开始收线，排第一口", "rod", shortGUID(gear),
					"rig_type", rigType, "f5", fmt.Sprintf("0x%X", anim))
				ctx.Sess.Srv.scheduleBiteForHooked(ctx.Sess, st)
			} else if enterWater {
				ctx.Log.Info("钓组在水中", "rod", shortGUID(gear), "f5", fmt.Sprintf("0x%X", anim))
			}
			// pace 开启时动作复合档位升高 → 立即按新档重排咬钩（只升不降，
			// 内部自持锁与守卫复核；好动作一出来即进对应等待窗，见
			// specs/changes/lure-action-pace/spec.md）。
			if isLure {
				ctx.Sess.Srv.paceLureActionRearm(ctx.Sess, st)
			}
			// 14/7 每帧都会发送，仅在动画位变化时记录日志；路亚帧顺带带上
			// 服务端实际读到的 f1(y) / f10(water_m)，便于核对各水体语义。
			if changed {
				stateAgeMS := time.Since(lureStateAt).Milliseconds()
				args := []any{
					"rod", shortGUID(gear), "f5", fmt.Sprintf("0x%X", anim),
					"mask", fmt.Sprintf("0x%X", anim&lureMotionStatusMask),
					"action", lureAction, "layer", lureLayer,
					"layer_cm", layerCM,
					"marine_state", marineState, "marine_layer", marineLayer,
					"speed", reelSetting, "state_age_ms", stateAgeMS,
				}
				if isLure {
					args = append(args, "y", depthY, "water_m", waterDepthM)
				}
				ctx.Log.Info("14/7 钓组动画位", args...)
			}
		}
	}
	return nil, true // handled + nil body = 不回包
}

func hFishingFall(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	st := srv.fishingStateForRequest(ctx)
	st.mu.Lock()
	st.FallSeen = true
	st.FallTs = time.Now()
	rigType, gear := st.RigType, st.GearGuid
	// 14/3 是客户端“钩体已在水中”的一次性上报（FishingSet.gpnmjgkigmg 以
	// BodyEnvironment 在水判定发送，岸上落点不发），与 14/7 的入水位互为补充：
	// 覆盖路亚线杯开自由下沉（f5=0x0 无姿态位）与各钓法的下沉相位。
	// 打窝竿不锁存——它不钓鱼，历史上靠“永不入水”挡住发鱼定时器。
	enterWater, needBite := false, false
	if st.CastActive && !st.InWater && !spodRigTypes[rigType] {
		st.InWater = true
		enterWater = true
		if st.NeedBite {
			st.NeedBite = false
			needBite = true
		}
	}
	st.mu.Unlock()
	// 打窝器入水就把料倒进落点：它不发 14/7，14/3 就是它的入水信号。
	// 幂等键沿用本次抛竿，客户端重复上报不会重复扣份。
	if spodRigTypes[rigType] {
		if err := srv.consumeCastBait(ctx.Sess, st); err != nil {
			ctx.Log.Warn("打窝器入窝料扣减失败", "rod", shortGUID(gear), "err", err)
		}
	} else if enterWater {
		if err := srv.consumeCastBait(ctx.Sess, st); err != nil {
			ctx.Log.Warn("入水窝料扣减失败", "rod", shortGUID(gear), "err", err)
		}
	}
	if needBite {
		ctx.Log.Info("钓组在水中（14/3），补排咬钩", "rod", shortGUID(gear))
		ctx.Sess.Srv.scheduleBiteForHooked(ctx.Sess, st)
	}
	return nil, true
}

func hFishingPull(ctx *Ctx) ([]byte, bool) {
	// 14/9 fishing/pull：纺车杆的"抬杆"（右键）与"小刺"（Ctrl+右键）。
	// 客户端在本地播放杆梢动作，这条命令是 fire-and-forget 通知，不需要回包。
	// 海钓使用 Pull 作为实际刺鱼入口，不一定另发普通钓法的 14/11。
	// ⚠️ 下面的 marineHookConfirm 分支推送的 14/15 实为"鱼离场"（见 fishing.go
	// Push14_15 注释），开启 marine_hook_confirm 会把刚上钩的海钓鱼直接放走，
	// 保持默认关闭。
	srv := ctx.Sess.Srv
	// 搏鱼抬杆/小刺扣精力：14/9 无官服拒绝样本，只扣不拒（搏鱼中拒绝会破坏
	// 鱼战状态一致性）。
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	srv.spendEnergy(pushCtx, ctx.Sess.Userid, srv.conditionParams().PullEnergyCost)
	cancelPush()
	st := srv.fishingStateForRequest(ctx)
	st.mu.Lock()
	wasHooked := st.Hooked
	pending, gear, rigType := st.Pending, st.GearGuid, st.RigType
	// 架上抬竿不一定有 17/7。记录动作之前的状态，便于和同竿 14/14、14/11 对时。
	fish, confirmed := "", false
	if pending != nil {
		fish, confirmed = shortGUID(pending.FishGUID), pending.HookConfirmed
	}
	castActive, resolved := st.CastActive, st.Resolved
	isLure := rigTypeLureFamily[rigType]
	if isLure {
		st.recordLurePulseLocked(time.Now())
	}
	needsConfirmation := marineRigType(rigType) && pending != nil && castActive && !resolved && !pending.HookConfirmed
	reconfirm := marineRigType(rigType) && pending != nil && pending.HookConfirmed && !wasHooked && castActive && !resolved
	nibble := false
	if needsConfirmation {
		nibble = srv.hookNibbleEnabled() && !pending.LuckProtected && pending.BiteQuality == "nibble"
		if !wasHooked && !nibble {
			nibble = srv.hookRetentionFails(pending)
		}
		if !nibble {
			st.Hooked = true
			pending.HookConfirmed = true
		}
	} else if reconfirm {
		st.Hooked = true
	}
	var hookedFish RolledFish
	var announce bool
	if needsConfirmation && !nibble {
		hookedFish, announce = st.takeHookedChatFishLocked()
	}
	st.mu.Unlock()
	// pace 开启时动作复合档位升高 → 立即按新档重排咬钩（只升不降，内部自持
	// 锁与守卫复核；海钓铁板的垂直抖法同样走这里）。
	if isLure {
		srv.paceLureActionRearm(ctx.Sess, st)
	}
	if needsConfirmation && nibble {
		finishNibbleHook(ctx, st, pending, gear)
		ctx.Log.Info("14/9 海钓嘬饵未中钩，重新排鱼", "rod", shortGUID(gear),
			"fish", shortGUID(pending.FishGUID), "species", pending.Species)
		return nil, true
	}
	if needsConfirmation {
		// 扣饵不在海钓抬竿确认瞬间执行：与 14/11 同理，客户端此刻正进入搏鱼
		// ctor 读挂载态，确认阶段任何扣饵推送（4/21+竿树重建）都会打断构造
		// → f4=0 秒脱（specs/changes/bait-consume-fight-end）。由该鱼自己的
		// 终局（14/12/14/5/14/6/14/4）按 FishGUID 幂等键扣除。
		bound := false
		if ctx.Sess.marineHookConfirm() {
			bound = ctx.Sess.Push14_15(gear, pending.FishGUID)
		} else if !ctx.Sess.marineHookItemSync() {
			ctx.Log.Info("14/9 海钓抬竿走真服 14/11 口径，只补中鱼钩挂载位")
		}
		if ctx.Sess.marineHookItemSync() {
			ctx.Sess.Push4_22Hook(false, gear)
		}
		// 海钓 14/9 是实际刺鱼入口，客户端不一定再补发 14/11（见本函数开头）。
		// 若只走这条路径，多钩倒钓臂（1001/1005/1009）同样需要按鱼实际咬的钩
		// 补挂竿运行位，否则客户端仍把鱼挂到线末端钩、中鱼钩留在水下。
		// 这里只发单钩帧（与 14/11 钩帧同形状），不重建竿树，不会触发
		// “扣饵 4/21 + 竿树同步打断搏鱼 ctor”的秒脱问题。
		ctx.Sess.pushFightHookMounted(gear, pending)
		ctx.Log.Info("14/9 海钓抬竿确认", "rod", shortGUID(gear), "fish", shortGUID(pending.FishGUID),
			"rig_type", rigType, "14/15", bound)
	} else if reconfirm {
		ctx.Log.Info("14/9 重复确认已中钩鱼，幂等恢复 Hooked", "rod", shortGUID(gear),
			"fish", shortGUID(pending.FishGUID))
	} else {
		ctx.Log.Info("14/9 抬杆/小刺", "len", len(ctx.Body), "hex", traceHexHead(ctx.Body, 96), "rig_type", rigType,
			"rod", shortGUID(gear), "fish", fish, "was_hooked", wasHooked, "confirmed", confirmed)
	}
	if announce {
		srv.notifyFishHooked(ctx.Sess, hookedFish, gear)
	}
	if needsConfirmation {
		// 海钓 14/9 是刺鱼入口：确认后补派额外鱼实体，它们才能挂到各自钩上。
		srv.pushExtrasAfterStrike(ctx.Sess, st, gear, rigType)
	}
	return nil, true
}

func hFishingHooked(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	st := srv.fishingStateForRequest(ctx)
	st.mu.Lock()
	wasHooked := st.Hooked
	pending := st.Pending
	gear := st.GearGuid
	rigType := st.RigType
	castActive := st.CastActive
	resolved := st.Resolved
	// 多钩：这条 14/11 也可能属于队列里的额外鱼。按鱼 GUID 认领，不碰主鱼。
	if pending != nil {
		if i := extraIndexByAnyGUID(st, deepGUIDs(ctx.Tree)); i >= 0 {
			extra := st.Extra[i]
			extra.HookConfirmed = true
			st.mu.Unlock()
			// 扣饵不在额外鱼中钩确认瞬间执行（specs/changes/bait-consume-fight-end）：
			// 与主鱼同理，确认推送（钩树 4/22）之前扣饵+4/21 会打断客户端搏鱼
			// ctor。额外鱼的饵由 14/4 多钩结算（settleExtraOnReelIn）按 FishGUID
			// 幂等键兜底扣除——那里本就是额外鱼唯一的终局。
			// 挂竿位要推这尾鱼自己的钩，不能推线末端那枚（Push4_22Hook 只取槽位 12）。
			ctx.Sess.Push4_22HookGUID(extra.HookGUID, true)
			ctx.Log.Info("14/11 额外鱼中钩确认", "rod", shortGUID(gear),
				"fish", shortGUID(extra.FishGUID), "hook", shortGUID(extra.HookGUID),
				"species", extra.Species, "重量_g", extra.WeightG)
			return nil, true
		}
	}
	if pending != nil && pending.HookConfirmed {
		if !wasHooked {
			st.Hooked = true
		}
		hookedFish, announce := st.takeHookedChatFishLocked()
		st.mu.Unlock()
		if announce {
			srv.notifyFishHooked(ctx.Sess, hookedFish, gear)
		}
		ctx.Log.Info("14/11 重复中钩确认，幂等恢复", "rod", shortGUID(gear),
			"fish", shortGUID(pending.FishGUID), "species", pending.Species)
		return nil, true
	}
	// 钩型保持率只在首次中钩确认时抽样一次；已经 Hooked 的早期确认
	// 或登录恢复不再重抽，但仍需为这尾鱼记录一次确认完成。
	nibble := pending != nil && srv.hookNibbleEnabled() && !pending.LuckProtected && pending.BiteQuality == "nibble"
	if pending != nil && !wasHooked && !nibble && srv.hookRetentionFails(pending) {
		pending.BiteQuality = "nibble"
		nibble = true
	}
	if !nibble {
		st.Hooked = true
		if pending != nil {
			pending.HookConfirmed = true
		}
	}
	hookedFish, announce := st.takeHookedChatFishLocked()
	st.mu.Unlock()
	fishGUID, species := "", ""
	if pending != nil {
		fishGUID, species = pending.FishGUID, pending.Species
	}
	ctx.Log.Info("14/11 中鱼", "rod", shortGUID(gear), "fish", shortGUID(fishGUID), "species", species, "was_hooked", wasHooked)
	if nibble {
		finishNibbleHook(ctx, st, pending, gear)
		ctx.Log.Info("14/11 嘬饵未中钩，重新排鱼", "fish", shortGUID(fishGUID), "species", species)
		return nil, true
	}
	// 扣饵不在中鱼确认瞬间执行：此时客户端搏鱼 ctor 正在读取挂载态，扣饵
	// 触发的 4/21 + 竿树重建 4/22（f5 去饵、flags=定义基值缺挂载运行位）会
	// 让钩组/传动链构造失败 → f4=0 → 秒脱（specs/changes/bait-consume-fight-end）。
	// 扣饵挪到搏鱼终局：14/12 跑鱼 / 14/5 入护 / 14/6 放生 / 14/4 收竿，
	// 共享 txn(uid,'bait_bite',FishGUID) 幂等键，先到先扣。

	// 登录恢复/提前起竿：复用完整判鱼链（概率、GM、装备限重、mounted hook），
	// 保留本次 Hooked=true；不能直接 roll 后把竿 guid 当 f23。
	if pending == nil && !resolved && castActive {
		srv.scheduleBiteForHooked(ctx.Sess, st)
	}
	if pending != nil && marineRigType(rigType) && !wasHooked && ctx.Sess.marineHookConfirm() {
		// 14/15 仍是"鱼离场"分支，继续默认不推。
		ctx.Sess.Push14_15(gear, pending.FishGUID)
	}
	// 挂竿位四钓法通用（官方抓包沉底/浮钓/海钓/路亚中鱼钩 flags 均含 1024）。
	// 多钩钓组必须按本杆实际中鱼的钩补位：线末端钩不一定是鱼咬的那枚
	// （倒钓臂 1001/1005/1009），否则鱼模型会挂到线末端钩上、中鱼钩留水下。
	ctx.Sess.pushFightHookMounted(gear, pending)
	// 中鱼即进搏鱼态：客户端搏鱼 ctor 一次性读取全部挂载态并锁定整场，
	// 竿/线/轮/前导的运行位必须当刻可达——只等结算再推对秒脱来说已经晚了
	// （官方搏鱼期每 2s 全树帧同口径）。紧随钩帧发一次全树运行位同步；
	// extras 取受力链组件（轮/前导/丝锁/铅芯），竿线由全量分支覆盖。
	// A/B：fight_hook_full_sync=0 时只发钩帧，不发紧随的全树，用于验证
	// 全树同步是否会把客户端刚建立的搏鱼目标重建掉。
	if srv.tunableF("fight_hook_full_sync", 1) != 0 {
		fightExtras := make([]string, 0, 4)
		dbCtx, cancelDB := newDBContext()
		ids := srv.rigGearIDs(dbCtx, ctx.Sess.Userid, gear)
		cancelDB()
		for _, g := range []string{ids.ReelGUID, ids.LeaderGUID, ids.LeadcoreGUID, ids.ConnectorGUID} {
			if g != "" {
				fightExtras = append(fightExtras, g)
			}
		}
		ctx.Sess.Push4_22FightSync(gear, fightExtras)
	}
	if announce {
		srv.notifyFishHooked(ctx.Sess, hookedFish, gear)
	}
	if !wasHooked {
		// 刺鱼确认后客户端才把鱼转进搏鱼态：此时补派额外鱼实体才会挂到钩上。
		srv.pushExtrasAfterStrike(ctx.Sess, st, gear, rigType)
	}
	return nil, true
}

// finishNibbleHook 统一普通与海钓的嘬饵失败收尾：轻耗一份饵，
// 清掉本轮鱼实体并重新跑一次咬口调度。
func finishNibbleHook(ctx *Ctx, st *FishState, pending *RolledFish, gear string) {
	srv := ctx.Sess.Srv
	if pending != nil {
		pending.HookConfirmed = false
		if err := srv.consumeNibbleBait(ctx.Sess, pending, gear); err != nil {
			ctx.Log.Warn("嘬饵扣饵失败", "fish", pending.FishGUID, "err", err)
		}
		// 14/11 的客户端语义是"鱼实体已进搏鱼态"，服务端单方面否决必须让客户端
		// 知情：推送鱼离场（14/15 = 鱼离场分支，args[1]=鱼 GUID），
		// 客户端走与自然脱钩相同的离场状态机放鱼游走，否则它会一直搏到岸边凭空消失。
		// 客户端尚未接受鱼实体（此前 f0=3/5 拒收）时这是一次无效查找，无副作用。
		if bound := ctx.Sess.Push14_15(gear, pending.FishGUID); bound {
			ctx.Log.Info("嘬饵否决推送鱼离场 14/15", "fish", shortGUID(pending.FishGUID),
				"species", pending.Species)
		}
	}
	st.mu.Lock()
	// 抢跑的 14/12 可能已清 Pending；PushSent/pushing 残留会挡住排竿守卫，一并清掉。
	if st.Pending == pending || st.Pending == nil {
		st.Pending = nil
		st.PushSent = false
		st.Hooked = false
		st.Resolved = false
		st.PendingRepush = 0
	}
	// 否决鱼的同时清掉指向它的 pushing，使本次抛竿可被重新排咬钩。
	if st.pushing == pending {
		st.pushing = nil
	}
	// 判据取锁内实时状态并与排竿守卫对齐，避免状态清了却没排上 timer 的半死态。
	// Pending==nil 已经蕴含 completedCatchPending(st)==false（该函数要求 Pending!=nil），
	// 所以这里不再重复判断；PushSent 同理不再是独立轴——上面的清状态块已把
	// Pending==nil 时的 PushSent 清回 false，残留的 PushSent 必须交给重排自愈。
	needReschedule := st.CastActive && st.Pending == nil && st.pushing == nil
	st.mu.Unlock()
	if needReschedule && !srv.scheduleBiteState(ctx.Sess, st, false, false) {
		ctx.Log.Warn("嘬饵否决后补排咬钩被拒，尝试自愈 arm", "rod", shortGUID(gear))
		if !srv.rescueRejectedBiteSchedule(ctx.Sess, st) {
			ctx.Log.Warn("嘬饵否决自愈 arm 也被守卫挡下，交巡检兜底", "rod", shortGUID(gear))
		}
	}
}

func hFishingLeft(ctx *Ctx) ([]byte, bool) {
	// 14/12 的 f0 是客户端鱼实体状态变化：
	//   f0=3/5：客户端因钓组状态拒收鱼实体，保留当前鱼并延迟重推；
	//   f0=6：鱼实体已经进入当前钓组，等待玩家刺鱼；不能重推或清 Hooked，
	//          否则海钓会每 6 秒重复生成同一尾鱼并锁住右键抬竿。
	//   f0=1/2/8：当前鱼未中钩离场；钓组仍在水中时重新等待下一尾；
	//   其他：保守按本轮没有鱼处理。
	srv := ctx.Sess.Srv
	st := srv.fishingStateForRequest(ctx)
	f0 := uint32(0)
	if ctx.Tree != nil {
		if o := findObj(ctx.Tree, "lhicjpmglbo"); o != nil && o.FieldCount() > 0 {
			f0 = u32Of(o.Field(0).Num)
		}
	}
	st.mu.Lock()
	ctx.Log.Info("14/12 鱼状态", "rod", shortGUID(st.GearGuid), "f0", f0, "hooked", st.Hooked)
	// 14/12 顶层 args 为 [竿 GUID, 鱼 GUID, 状态对象]（实机 TRACE 与 14/14
	// 推送核对）。鱼 GUID 与当前 Pending 不一致的是陈旧/异常帧：它描述的是
	// 别的鱼，不得影响正在搏斗或待入护的这条。
	reported := ""
	if guids := deepGUIDs(ctx.Tree); len(guids) >= 2 {
		reported = guids[1]
	}
	// 多钩队列里的鱼各自有状态帧，必须按 GUID 认领，不能当"不一致"丢掉。
	if reported != "" {
		if i := extraIndexByGUID(st, reported); i >= 0 {
			extra := st.Extra[i]
			switch f0 {
			case 6:
				extra.HookConfirmed = true
				st.mu.Unlock()
				ctx.Log.Info("14/12 额外鱼实体已就位", "fish", shortGUID(extra.FishGUID),
					"hook", shortGUID(extra.HookGUID))
				return nil, true
			case 3, 5:
				// 刺鱼后补派被拒收：客户端确实画不出这条鱼，但它已经咬了钩。
				// 标记 NoEntity 保留渔获（14/4 照常结算），只是不再重派实体；
				// 旧路径（咬口即派）仍按"放弃该尾"处理，避免从未演过咬口的鱼凭空入护。
				if srv.extraPushDeferredOnStrike() {
					st.Extra[i].NoEntity = true
					st.mu.Unlock()
					ctx.Log.Info("14/12 客户端拒收额外鱼实体，改为只结算不显示",
						"fish", shortGUID(extra.FishGUID), "hook", shortGUID(extra.HookGUID))
					return nil, true
				}
				hooked := extra.HookConfirmed
				removeExtraAt(st, i)
				rodGUID := st.GearGuid
				st.mu.Unlock()
				if hooked {
					if err := srv.consumeHookedBait(ctx.Sess, extra, rodGUID); err != nil {
						ctx.Log.Warn("额外鱼放弃时扣饵失败", "fish", shortGUID(extra.FishGUID), "err", err)
					}
				}
				ctx.Log.Info("14/12 客户端拒收额外鱼实体，放弃该尾", "fish", shortGUID(extra.FishGUID))
				return nil, true
			case 1, 2, 8:
				hooked := extra.HookConfirmed
				removeExtraAt(st, i)
				rodGUID := st.GearGuid
				st.mu.Unlock()
				if hooked {
					if err := srv.consumeHookedBait(ctx.Sess, extra, rodGUID); err != nil {
						ctx.Log.Warn("额外鱼离场扣饵失败", "fish", shortGUID(extra.FishGUID), "err", err)
					}
				}
				ctx.Log.Info("14/12 额外鱼离场", "fish", shortGUID(extra.FishGUID),
					"hooked", hooked)
				return nil, true
			}
		}
	}
	if st.Pending != nil && reported != "" && !strings.EqualFold(reported, st.Pending.FishGUID) {
		ctx.Log.Info("14/12 忽略不一致的鱼 GUID", "f0", f0,
			"reported", shortGUID(reported), "pending", shortGUID(st.Pending.FishGUID))
		st.mu.Unlock()
		return nil, true
	}
	if completedCatchPending(st) {
		// 14/4 已结算、等待 14/5 入护 / 14/6 放生：经验已落账，任何迟到的
		// 状态上报不得清掉这尾鱼，否则结算无处安放（幽灵鱼）。
		ctx.Log.Info("14/12 已结算渔获等待处理，忽略状态上报", "f0", f0)
		st.mu.Unlock()
		return nil, true
	}
	if f0 == 6 {
		// 与 f0=3/5、f0=1/2/8 同构：Pending 已空说明这是离场之后的迟到回执
		// （典型：14/15 推鱼离场后客户端补报实体状态）。此时绝不能置 PushSent——
		// Pending=nil + PushSent=true 是判鱼、排竿、巡检三处守卫都不接受的非法组合，
		// 整竿会永久静默。
		if st.Pending == nil {
			st.mu.Unlock()
			ctx.Log.Info("14/12 无在途鱼，按离场回执忽略", "f0", f0, "reported", shortGUID(reported))
			return nil, true
		}
		st.cancelPendingTimerLocked()
		st.PushSent = true
		st.mu.Unlock()
		return nil, true
	}
	if f0 == 3 || f0 == 5 {
		// 客户端尚未接收鱼实体：保留当前鱼，延迟重推同一尾，
		// 不能把不兼容的钓组状态误当成鱼已离场。
		//
		// 例外：Pending 为空时这是一条离场回执（典型：嘬饵否决推送 14/15 后
		// 客户端放鱼游走的 f0=5）。此时本竿刚重排完，绝不能走下面的拒收路径——
		// 它会 cancel 刚 armed 的咬钩 timer 并把 Resolved 置真，整竿就此哑火。
		if st.Pending == nil {
			st.mu.Unlock()
			ctx.Log.Info("14/12 无在途鱼，按离场回执忽略", "f0", f0, "reported", shortGUID(reported))
			return nil, true
		}
		st.cancelBiteTimerLocked()
		st.PushSent = false
		st.Hooked = false
		st.PendingRepush++
		if st.PendingRepush <= maxPendingRepush && st.CastActive && st.Pending != nil {
			srv.armPendingTimerLocked(ctx.Sess.Userid, st, 6*time.Second)
		} else {
			// 连续拒收说明当前钓组状态与鱼实体不兼容；继续重推只会每 6 秒
			// 重新刷一次鱼。放弃这尾鱼，等玩家重新抛竿。
			ctx.Log.Info("14/12 连续拒收鱼实体，停止重推", "f0", f0, "retries", maxPendingRepush)
			st.Pending = nil
			st.PendingRepush = 0
			st.Resolved = true
		}
		st.mu.Unlock()
		return nil, true
	}
	if f0 == 1 || f0 == 2 || f0 == 8 {
		// 实机日志确认：1/2/8 会在鱼未中钩、钓组仍在水中时上报。
		// 它们不代表收竿、断线或钓组离水；
		// 本分支不得清 CastActive/InWater（旧逻辑曾在此哑火）。
		// 只清理当前鱼，并在同一水中钓组上重新安排下一次判鱼；
		// 路亚脱钩同样重新排鱼，收线途中仍可能再次咬钩。
		//
		// 官方语义（客户端两阶段模型，2026-11-16 逆向收敛，
		// docs/路亚脱钩率分析-2026-11-16.md）：阶段一 kldglnchdec
		// 进场保持掷骰失败 → 鱼叼住拟饵 0.5~2.0s 后吐出 = f0=1
		// （咬饵未咬钩：客户端连「上鱼」通知都不出，本地化模板表
		// 也无此类播报载体 → 官方静默）；阶段二 kejihbadeej 搏鱼
		// 危险累计掷骰失败 → f0=2（真脱钩）；f0=8 试探窗口。
		// 是否真脱钩 = 服务端 14/11 中鱼确认（st.Hooked）且 f0≠1。
		// 注意 f0=7 是「无钓组」终态（docs/analysis-fishing-chain-2026-11-07.md），不在此分支。
		// 与 f0=3/5 分支一致：Pending 已空说明这是 14/15 的迟到离场回执，
		// 不得取消 finishNibbleHook 刚 arm 的 timer，否则整竿停摆。
		if st.Pending == nil {
			st.mu.Unlock()
			ctx.Log.Info("14/12 无在途鱼，按离场回执忽略", "f0", f0, "reported", shortGUID(reported))
			return nil, true
		}
		st.cancelBiteTimerLocked()
		pending := st.Pending
		alreadyResolved := st.Resolved
		hooked := st.Hooked
		st.Pending = nil
		st.PushSent = false
		st.Hooked = false
		st.Resolved = false
		// 离场时清掉指向它的 pushing，使本次抛竿可被重新排咬钩。
		if st.pushing == pending {
			st.pushing = nil
		}
		castActive := st.CastActive
		inWater := st.InWater
		loc, spot := st.Loc, st.Spot
		rodGUID := st.GearGuid
		st.mu.Unlock()
		if hooked && !alreadyResolved {
			if f0 == 1 {
				// 阶段一吐饵：鱼从未真正挂牢——默认无播报、不计 escapes、
				// 不触发大鱼脱钩补偿；咬饵拉扯照样磨轮，重排照常。
				// lure_spit_chat=1 只补一条「吐饵」提示，刻意不复用脱钩播报：
				// 官方模板表没有吐饵载体，照搬脱钩文案会把咬饵未咬钩播成跑鱼
				// （specs/capabilities/settlement-and-idempotency.md §3）。
				fid := ""
				if pending != nil {
					fid = shortGUID(pending.FishGUID)
				}
				if srv.tunableF("lure_spit_chat", 0) > 0 {
					srv.notifyLureSpit(ctx.Sess, pending)
					ctx.Log.Info("14/12 叼住吐出（咬饵未咬钩），按 lure_spit_chat 播报吐饵提示", "f0", f0, "fish", fid)
				} else {
					ctx.Log.Info("14/12 叼住吐出（咬饵未咬钩），官方静默", "f0", f0, "fish", fid)
				}
			} else {
				srv.bumpFishingCounter(ctx.Sess.Userid, "escapes")
				pushCtx, cancelPush := ctx.Sess.newPushContext()
				srv.recordHuntEscape(pushCtx, ctx.Sess.Userid, loc, spot, pending)
				cancelPush()
				srv.notifyFishEscape(ctx.Sess, pending, "脱钩离开")
				ctx.Log.Info("14/12 搏鱼脱钩，按真脱钩播报", "f0", f0)
			}
		} else {
			ctx.Log.Info("14/12 鱼未上钩离场，官方静默", "f0", f0, "hooked", hooked)
		}
		// 扣饵在搏鱼终局（此处客户端已离开搏鱼态）执行：中鱼确认瞬间扣饵会
		// 打断搏鱼 ctor（specs/changes/bait-consume-fight-end）。幂等键
		// txn(uid,'bait_bite',FishGUID)，与 14/5/14/6/14/4 先到先扣。
		if hooked && pending != nil {
			if err := srv.consumeHookedBait(ctx.Sess, pending, rodGUID); err != nil {
				ctx.Log.Warn("脱钩后鱼饵扣减失败", "fish", pending.FishGUID, "err", err)
			}
		}
		// 这一尾鱼的渔轮账到此为止，先落库再排下一尾。
		dbCtx, cancelDB := newDBContext()
		srv.settleFightReelWearState(dbCtx, st, ctx.Sess.Userid, "14/12")
		cancelDB()
		// 多钩：当前这条走了，队列里还有就立刻接管，不重新排咬钩。
		if next := srv.promoteAfterActiveGone(st); next != nil {
			ctx.Log.Info("14/12 多钩接管下一条", "rod", shortGUID(rodGUID),
				"fish", shortGUID(next.FishGUID), "hook", shortGUID(next.HookGUID),
				"剩余", srv.pendingExtraCount(st))
			srv.repushPromotedAfterTakeover(ctx.Sess, st)
			return nil, true
		}
		if castActive && inWater && !srv.scheduleBiteState(ctx.Sess, st, false, false) {
			ctx.Log.Warn("14/12 离场后补排咬钩被拒，尝试自愈 arm", "rod", shortGUID(rodGUID))
			if !srv.rescueRejectedBiteSchedule(ctx.Sess, st) {
				ctx.Log.Warn("14/12 离场自愈 arm 也被守卫挡下，交巡检兜底", "rod", shortGUID(rodGUID))
			}
		}
		return nil, true
	}
	st.cancelBiteTimerLocked()
	st.cancelPendingTimerLocked()
	pending := st.Pending
	alreadyResolved := st.Resolved
	hooked := st.Hooked
	loc, spot := st.Loc, st.Spot
	rodGUID := st.GearGuid
	st.Resolved = true
	st.Pending = nil
	st.Hooked = false
	st.PushSent = false
	st.CastActive = false
	st.mu.Unlock()
	// 脱钩同样是这一竿的终局：渔轮发热账当场落库。
	dbCtx, cancelDB := newDBContext()
	srv.settleFightReelWearState(dbCtx, st, ctx.Sess.Userid, "14/12")
	cancelDB()
	if hooked && pending != nil && !alreadyResolved {
		srv.bumpFishingCounter(ctx.Sess.Userid, "escapes")
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		srv.recordHuntEscape(pushCtx, ctx.Sess.Userid, loc, spot, pending)
		cancelPush()
		srv.notifyFishEscape(ctx.Sess, pending, "脱钩离开")
		ctx.Log.Info("14/12 未知帧已中鱼跑鱼，按真脱钩播报", "f0", f0)
	} else {
		ctx.Log.Info("14/12 未知帧鱼未上钩，不记脱钩补偿", "f0", f0, "hooked", hooked)
	}
	// 扣饵在搏鱼终局执行（与 14/12 已知帧分支 / 14/5 / 14/6 / 14/4 共享幂等键）。
	if hooked && pending != nil {
		if err := srv.consumeHookedBait(ctx.Sess, pending, rodGUID); err != nil {
			ctx.Log.Warn("脱钩后鱼饵扣减失败", "fish", pending.FishGUID, "err", err)
		}
	}
	return nil, true
}

func hFishingGen(ctx *Ctx) ([]byte, bool) { return nil, true } // fire-and-forget
func hFishingLoad(ctx *Ctx) ([]byte, bool) {
	// 14/8 是持续发送的钓组负载/姿态遥测，不是中钩确认。
	// 一条负载上报折算一次受力账：受力秒按真实间隔累计、达到打滑门槛磨摩擦片；
	// 磨损按官服帧节奏中途落库并经 Push4_22Trees 下发裸部件子树。
	// 严禁在这里做全量 4/22 同步——全量会重建鱼实体，打断冲刺与体力阶段。
	ctx.Sess.Srv.recordFightReelLoad(ctx)
	// 咬断线组以 14/8 为节拍：鱼在挣扎时按官方概率掷骰，命中即断组。
	ctx.Sess.Srv.maybeBiteOff(ctx)
	return nil, true
}

// hFishingEnd 处理 14/4 收竿结算。
// 结算由 progress_ops.go 的 fishingEndSettle 完成，包括经验、Premium 加成和等级更新。
func hFishingEnd(ctx *Ctx) ([]byte, bool) {
	// 收竿：钓组离水，清掉“在水中/挂起”状态。
	st := ctx.Sess.Srv.fishingStateForRequest(ctx)
	st.mu.Lock()
	st.InWater = false
	st.NeedBite = false
	resetLureRuntimeLocked(st)
	resetMarineLayerLocked(st)
	st.mu.Unlock()
	body, ok := ctx.Sess.Srv.fishingEndSettle(ctx)
	ctx.Log.Info("14/4 收竿", "handled", ok, "bytes", len(body))
	return body, ok
}

// hFishingKeep 14/5 入护。
func hFishingKeep(ctx *Ctx) ([]byte, bool) {
	return ctx.Sess.Srv.fishingKeep(ctx)
}

// hFishingRelease 14/6 放生。
func hFishingRelease(ctx *Ctx) ([]byte, bool) {
	return ctx.Sess.Srv.fishingRelease(ctx)
}

// hFishStats 处理 3/2 钓鱼统计，321 根据 catch_log 实时构造。
func hFishStats(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	tree, err := srv.buildStats321(pushCtx, ctx.Sess.Userid)
	cancelPush()
	if err != nil {
		ctx.Log.Warn("3/2 统计构造失败", "err", err)
		return nil, false
	}
	f0, f1, f4 := tree.Field(0), tree.Field(1), tree.Field(4)
	// 同时输出 f11/f13，便于与客户端面板逐项对照这两个语义未定的槽位。
	f11, f13 := tree.Field(11), tree.Field(13)
	ctx.Log.Info("3/2 统计快照", "total", f0.U32(), "rare", f1.U32(), "daily_count", f4.U32(),
		"slot_f11", f11.U64(), "slot_f13", f13.U64())
	body, err := proto.EncodeValue(tree, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// registerSessionHandlers 注册登录时间线 + 钓鱼族。
func registerSessionHandlers(d *Dispatch) {
	d.Register(3, 1, hProfile)
	d.Register(3, 14, hTackleAid)
	d.Register(3, 15, hTackleAid)
	d.Register(3, 2, hFishStats)
	d.Register(4, 1, hItemCount)
	d.Register(4, 4, hItemGUIDs)
	d.Register(4, 5, hItemDetails)
	d.Register(5, 1, hSkillsGet)
	d.Register(11, 1, hShortcutSnapshot)
	d.Register(11, 2, hShortcutBind)
	d.Register(11, 3, hShortcutUnbind)
	d.Register(3, 9, hPositionReport) // 位置同步：记录玩家世界坐标
	d.Register(3, 13, hKitchenEat)    // 3/13 player/kitchen_eat：野外厨房进食，恢复饱食度
	d.Register(3, 30, hRigSyncBackpack)
	d.Register(3, 31, hRigSyncRig)
	d.Register(1, 12, hPlace)
	d.Register(1, 13, hEnterMap)
	d.Register(1, 14, hTravel)
	d.Register(17, 5, hSetQuivertip)
	// 14/x
	d.Register(14, 1, hCastPrepare)
	d.Register(14, 2, hCast)
	d.Register(14, 3, hFishingFall)
	d.Register(14, 4, hFishingEnd)
	d.Register(14, 5, hFishingKeep)
	d.Register(14, 6, hFishingRelease)
	d.Register(14, 7, hFishingStep)
	d.Register(14, 8, hFishingLoad)
	d.Register(14, 9, hFishingPull)
	d.Register(14, 10, hFishingGen)
	d.Register(14, 11, hFishingHooked)
	d.Register(14, 12, hFishingLeft)
}

// ---- 25 护网条目 ----

// rarityOf25 取鱼种稀有度（ecknbkpeeji.f4，jmpghlofkoc：0 普通 1 稀有 2 超稀有）。
// 结算卡与图鉴按它渲染紫/粉标（icn_rare_* / icn_very_rare_*），缺省为普通。
func (s *Server) rarityOf25(fishKey string) int64 {
	dbCtx, cancelDB := newDBContext()
	defer cancelDB()
	return s.DB.SpeciesRarity(dbCtx, fishKey)
}

func buildKeepnet25(e *store.KeepnetEntry, levelKey string, rarity int64, modelKey string) *proto.Value {
	if e.KeepLevel != "" {
		levelKey = e.KeepLevel
	}
	lengthBits := proto.F32Bits(float32(e.LengthM))
	grade := int(e.Cat)
	var opt byte
	if grade >= 2 {
		opt = 1
	}
	// 游戏时刻 600：gameSec=(u-1438387200)*24
	day, hour, minute := gameClockOf(e.TS)
	state := keepnetStateBits(grade, e.NameZh, rarity)
	if modelKey == "" {
		modelKey = e.ModelVariant
	}
	var name *string
	switch {
	case modelKey != "":
		name = &modelKey
	case e.NameZh != "":
		name = &e.NameZh
	}
	var nameText *string
	if modelKey != "" && e.NameZh != "" {
		nameText = &e.NameZh
	}
	var bait *string
	if e.KeepBait != "" {
		bait = &e.KeepBait
	}
	var species *string
	if e.Species != "" {
		species = &e.Species
	}
	var loc *string
	if levelKey != "" {
		loc = &levelKey
	}
	created := uint64(netTicksNow()) // f22 是版本戳，每次序列化必须严格变大
	updated := uint64(filetimeFromUnixFloat(e.TS))
	// f14(hpankiigdbj) = XP：客户端上鱼结算弹窗读它显示"获得经验"。
	// 必须与 obj310.f0（14/4 真实入账经验）同口径：优先用 e.XP（buildPending25 在
	// 14/4 结算后传入的 f.XP，已含 xp_gain）；没有结算上下文时（鱼护/礼包展示）
	// 才回退重量×系数的估算值。旧版只用估算式，xp_gain=3 时显示偏小 3 倍。
	shownXP := e.XP
	if shownXP <= 0 {
		shownXP, _ = catchValue(e.Species, int64(grade), e.WeightG)
	}
	if shownXP < 0 {
		shownXP = 0
	}
	if shownXP > 0xffff {
		shownXP = 0xffff // f14 是 U16（Int16@120），防溢出回绕
	}
	displayXP := uint32(shownXP)

	return wiregen.MustMakeObj("ecknbkpeeji", map[int]*proto.Value{
		0: proto.Str(species),
		1: proto.U32(uint32(e.WeightG)),
		2: proto.U32(lengthBits),
		3: proto.U32(uint32(grade)),
		4: proto.U32(uint32(rarity)),
		5: proto.U64(updated),
		6: wiregen.MustMakeObj("bncmdhbgahe", map[int]*proto.Value{
			0: proto.U32(uint32(day)),
			1: proto.U32(uint32(hour)),
			2: proto.U32(uint32(minute)),
		}),
		7:  proto.U32(uint32(opt)),
		8:  proto.Str(bait),
		9:  proto.U32(27), // 钩位：浮钓
		10: proto.Str(loc),
		11: proto.Str(name),
		12: proto.Str(nameText),
		14: proto.U32(displayXP),
		16: proto.Guid(e.EchoGUID),
		18: proto.U32(5), // 鱼护容器 id
		22: proto.U64(created),
		23: proto.U64(updated),
		24: proto.U32(state),
	})
}

// gameClockOf 游戏时刻 (day,hour,min)：现实 1h = 游戏 24h，基线 2015-08-01。
func gameClockOf(unixSec float64) (uint32, uint32, uint32) {
	gameSec := (unixSec - 1438387200) * 24
	totalMin := int64(gameSec) / 60
	if totalMin < 0 {
		totalMin = 0
	}
	day := totalMin / 1440
	hour := (totalMin / 60) % 24
	min := totalMin % 60
	return uint32(day), uint32(hour), uint32(min)
}

// filetimeFromUnixFloat 将 Unix 时间转换为 FILETIME，并保留亚秒精度。
func filetimeFromUnixFloat(ts float64) int64 {
	return int64(ts*10_000_000) + 116444736000000000
}

// netTicksFromUnix .NET Ticks。
func netTicksFromUnix(unixSec float64) int64 {
	return int64(unixSec)*10_000_000 + 621_355_968_000_000_000
}

// premiumBundleItem 捆绑包里的单件物品与数量。
type premiumBundleItem struct {
	ItemID string `json:"item_id"`
	Qty    int64  `json:"qty"`
}

// premiumBundleDef 一个地图的捆绑包档位：客户端按（地图 + 价位）区分，不同地图内容不同。
type premiumBundleDef struct {
	Place string              `json:"place"`
	Price int64               `json:"price"`
	Name  string              `json:"name"`
	Items []premiumBundleItem `json:"items"`
}

// bundleDefsKVKey 保存捆绑包配置的 kv 键；改这个 JSON 即可更新配置，不必重启进程。
const bundleDefsKVKey = "bundle_defs"

// defaultPremiumBundleDefs 内置兜底配置：北海三档与铜湖两档。
// 铜湖 22.90 档只卖无限访问、页面也标"无装备"，因此不登记捆绑包，
// 避免把纯授权档记成"已购礼包"而挡住玩家之后补买含道具的档。
var defaultPremiumBundleDefs = []premiumBundleDef{
	{
		Place: "level_012_north_sea",
		Price: 17990,
		Name:  "北海-全捆绑包",
		Items: northSeaBundleItems,
	},
	{
		Place: "level_012_north_sea",
		Price: 15990,
		Name:  "北海-扩展捆绑包",
		Items: northSeaBundleItems,
	},
	{
		Place: "level_012_north_sea",
		Price: 3290,
		Name:  "北海-基本捆绑包",
		Items: northSeaBundleItems,
	},
	{
		Place: "level_018_moskitnoe",
		Price: 8990,
		Name:  "铜湖-全捆绑包",
		Items: copperLakeBundleItems,
	},
	{
		Place: "level_018_moskitnoe",
		Price: 6990,
		Name:  "铜湖-扩展捆绑包",
		Items: copperLakeExtendedItems,
	},
}

// northSeaBundleItems 北海捆绑包附赠物品。
//
// 海鱼饵按 box_sea_baits 的盒内清单逐件发放（12 种）：该套盒物品在 4.0.25034
// 客户端里加载不出来，整盒发放会让背包显示"正在下载"。
var northSeaBundleItems = []premiumBundleItem{
	{ItemID: "pilkr_10208_fu88_sbtn", Qty: 1},
	{ItemID: "spin_5140_sbtn", Qty: 1},
	{ItemID: "seafish_book", Qty: 1},
	{ItemID: "fb_lf_makrel", Qty: 1},
	{ItemID: "fb_lf_saida", Qty: 1},
	{ItemID: "fb_lf_seld", Qty: 1},
	{ItemID: "fb_bf_makrel", Qty: 1},
	{ItemID: "fb_bf_saida", Qty: 1},
	{ItemID: "fb_bf_seld", Qty: 1},
	{ItemID: "fb_shrimp", Qty: 1},
	{ItemID: "fb_nereis", Qty: 1},
	{ItemID: "fb_lugworm", Qty: 1},
	{ItemID: "fb_squid", Qty: 1},
	{ItemID: "fb_mussel", Qty: 1},
	{ItemID: "fb_scallop", Qty: 1},
	{ItemID: "ticket_boat_norw_sea_a_120", Qty: 10},
}

// copperLakeExtendedItems 铜湖扩展捆绑包（69.90）附赠：一把 Sage Copper Picker
// M98M 派克竿与一只 Evia 6000 Copper Lake 纺车轮。
var copperLakeExtendedItems = []premiumBundleItem{
	{ItemID: "picker_10250_cm98ml", Qty: 1},
	{ItemID: "spin_6018", Qty: 1},
}

// copperLakeBundleItems 铜湖全捆绑包（89.90）附赠：扩展包的竿与轮，外加
// 水底技能书、一套鱼饵（box_baits_01，4.0.25034 客户端可直接打开的礼盒）
// 与「铜湖2024」收藏雕像。
var copperLakeBundleItems = []premiumBundleItem{
	{ItemID: "picker_10250_cm98ml", Qty: 1},
	{ItemID: "spin_6018", Qty: 1},
	{ItemID: "feeder_book", Qty: 1},
	{ItemID: "box_baits_01", Qty: 1},
	{ItemID: "statuette_mednoe", Qty: 1},
}

// premiumBundleKey 捆绑包配置的唯一键：同一（地点 + 价位）只保留一条。
type premiumBundleKey struct {
	Place string
	Price int64
}

// mergePremiumBundleDefs 把 kv 配置叠加在内置清单上：同（地点 + 价位）以 kv 为准，
// 未配置的档位保留内置项。kv 条目排在前面，保证 premiumBundleFor 先命中覆盖项。
// 不能整表替换：存量部署的 kv 往往只配过北海，整表替换会让新内置的铜湖档消失。
func mergePremiumBundleDefs(base, override []premiumBundleDef) []premiumBundleDef {
	out := make([]premiumBundleDef, 0, len(base)+len(override))
	seen := make(map[premiumBundleKey]bool, len(override))
	for _, def := range override {
		seen[premiumBundleKey{Place: def.Place, Price: def.Price}] = true
		out = append(out, def)
	}
	for _, def := range base {
		if seen[premiumBundleKey{Place: def.Place, Price: def.Price}] {
			continue
		}
		out = append(out, def)
	}
	return out
}

// bundleDefs 读当前生效的捆绑包表：kv.bundle_defs 按（地点 + 价位）覆盖内置清单，
// 未覆盖的档位继续使用内置项；kv 缺失或解析失败时只用内置清单。
func (s *Server) bundleDefs(ctx context.Context) []premiumBundleDef {
	if s.DB != nil {
		if raw, _, err := s.DB.KVGet(ctx, bundleDefsKVKey); err == nil && raw != "" {
			var defs []premiumBundleDef
			if json.Unmarshal([]byte(raw), &defs) == nil && len(defs) > 0 {
				return mergePremiumBundleDefs(defaultPremiumBundleDefs, defs)
			}
		}
	}
	return defaultPremiumBundleDefs
}

// premiumBundleFor 按（地点 + 价位）取当前生效的捆绑包档位；无匹配返回 nil。
func (s *Server) premiumBundleFor(ctx context.Context, place string, price int64) *premiumBundleDef {
	for _, def := range s.bundleDefs(ctx) {
		if def.Price != price {
			continue
		}
		if def.Place != "" && def.Place != place {
			continue
		}
		d := def
		return &d
	}
	return nil
}

// preparePremiumBundleItems 在开启买断事务前只读构造附赠物品：可堆叠条目按
// 「定义单位量 × 条目数量」合成一行，其余条目按条目数量逐件建实例
// （船票 10 张不再退化成 1 张）。任一条目定义缺失、数量非法、构造失败或实例数
// 超上限都返回错误，由调用方在扣款前整单拒绝，避免「付了钱、道具不全」。
func (s *Server) preparePremiumBundleItems(ctx context.Context, uid int64, def *premiumBundleDef) ([]*store.Item, error) {
	items := make([]*store.Item, 0, len(def.Items))
	for _, entry := range def.Items {
		if entry.Qty <= 0 {
			return nil, fmt.Errorf("捆绑包条目数量非法: %s: %d", entry.ItemID, entry.Qty)
		}
		child, err := s.DB.GetItemDefByItemID(ctx, entry.ItemID)
		if err != nil || child == nil {
			return nil, fmt.Errorf("捆绑包内含物定义不存在: %s: %w", entry.ItemID, err)
		}
		count, units := entry.Qty, entry.Qty
		if countableCategories[child.Category] {
			count = 1
		} else {
			// 不可堆叠条目逐件建实例，数量由行数表达。
			units = 1
		}
		if int64(len(items))+count > maxBundlePreparedItems {
			return nil, fmt.Errorf("捆绑包内含物实例数超过上限 %d: %s", maxBundlePreparedItems, def.Name)
		}
		for i := int64(0); i < count; i++ {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			it, err := s.prepareNewItem(ctx, uid, entry.ItemID, "backpack", units, "")
			if err != nil {
				return nil, fmt.Errorf("捆绑包内含物构造失败: %s: %w", entry.ItemID, err)
			}
			items = append(items, it)
		}
	}
	return items, nil
}

// grantPremiumBundleTx 在买断同一事务内插入已构造的附赠物品：每件按自身实际
// 容器取空槽（卡片类构造时已改到 native:18），互不重复；可堆叠物品并入同类堆。
// 任一件插入失败返回错误，由调用方整单回滚。
func (s *Server) grantPremiumBundleTx(ctx context.Context, tx *sql.Tx, uid int64, items []*store.Item) ([]*store.Item, error) {
	if len(items) == 0 {
		return nil, nil
	}
	rows := make([]*store.Item, 0, len(items))
	for _, it := range items {
		slot, err := nextFreeSlotTx(ctx, tx, uid, it.Container)
		if err != nil {
			return nil, err
		}
		it.Slot = slot
		row, _, err := grantPreparedItemTx(ctx, tx, it, true)
		if err != nil {
			return nil, err
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// bundlePurchaseKey 记录某玩家在某地图已购买过捆绑包（含附赠物品）。
// 请求级幂等仍由全局请求回执负责；这个键只阻止同一地图重复扣款/重复发奖。
// 值记录已购档的价格，用于区分「同档重试」与「清单不同的跨档补买」。
// 末尾固定 done 后缀，避免删档清理的 `%:<uid>` 把地图键尾误认成他人 uid。
func bundlePurchaseKey(uid int64, place string) string {
	return fmt.Sprintf("place-bundle:%d:%s:done", uid, place)
}

// parseBundlePurchasedPrice 解析购买标记里的已购档价；旧代码写入的 "1"
// 解析为 0，按「未知档位」处理，保持旧标记的幂等成功语义。
func parseBundlePurchasedPrice(v string) int64 {
	if price, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
		return price
	}
	return 0
}

// samePremiumBundleItems 判断两档附赠清单是否完全相同。北海三档共用同一份
// 清单，跨档重试仍应幂等成功；铜湖两档清单不同，跨档补买必须明确拒绝。
func samePremiumBundleItems(a, b []premiumBundleItem) bool {
	counts := make(map[string]int64, len(a))
	for _, it := range a {
		counts[it.ItemID] += it.Qty
	}
	for _, it := range b {
		counts[it.ItemID] -= it.Qty
	}
	for _, n := range counts {
		if n != 0 {
			return false
		}
	}
	return true
}

// bundlePurchasedPrice 在事务外预读购买标记：返回已购档价与是否存在。
// 已购玩家重试时跳过附赠物品构造，配置漂移不应把幂等返回变成业务错误。
func (s *Server) bundlePurchasedPrice(ctx context.Context, uid int64, place string) (int64, bool, error) {
	v, _, err := s.DB.KVGet(ctx, bundlePurchaseKey(uid, place))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return parseBundlePurchasedPrice(v), true, nil
}

// bundlePurchasedPriceTx 在买断事务内复核该地图已购档价。
func bundlePurchasedPriceTx(ctx context.Context, tx *sql.Tx, uid int64, place string) (int64, bool, error) {
	v, _, err := store.KVGetTx(ctx, tx, bundlePurchaseKey(uid, place))
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return parseBundlePurchasedPrice(v), true, nil
}

// markBundlePurchasedTx 在买断事务内记录该地图已购买捆绑包及档价，和扣款/发奖一起提交。
func markBundlePurchasedTx(ctx context.Context, tx *sql.Tx, uid int64, place string, price int64) error {
	return store.KVSetTx(ctx, tx, bundlePurchaseKey(uid, place), strconv.FormatInt(price, 10))
}

var _ = context.Background
