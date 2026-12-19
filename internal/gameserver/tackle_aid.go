package gameserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"rf4server/internal/store"
)

// tackleAidItem 备用渔具里的一件物品。
type tackleAidItem struct {
	ItemID string `json:"item_id"`
	Qty    int64  `json:"qty"`
}

// tackleAidDef 一张地图的备用渔具配置；Place 为空表示所有地图的默认值。
type tackleAidDef struct {
	Place string          `json:"place"`
	Kind  string          `json:"kind"` // float / spin
	Items []tackleAidItem `json:"items"`
}

// tackleAidCooldown 两次领取之间的冷却：客户端世界时钟按 24 倍速推进，
// 1 游戏日 = 60 分钟现实时间。
const tackleAidCooldown = 60 * time.Minute

// tackleAidKVKey 保存备用渔具配置的 kv 键；改这个 JSON 即可更新，不必重启进程。
const tackleAidKVKey = "tackle_aid_defs"

// defaultTackleAidDefs 管理机构的备用装备。每件发一份，线长和铅坠数量取物品定义。
var defaultTackleAidDefs = []tackleAidDef{
	{
		Kind: "float",
		Items: []tackleAidItem{
			{ItemID: "surv_rod"},     // 竹竿子
			{ItemID: "surv_f_line"},  // 旧的钓鱼线
			{ItemID: "surv_bob"},     // 羽毛浮标
			{ItemID: "surv_hook"},    // 生锈的钓钩
			{ItemID: "surv_sinkers"}, // 一套铅坠
		},
	},
	{
		Kind: "spin",
		Items: []tackleAidItem{
			{ItemID: "old_spinrod"},     // 旧纺车竿
			{ItemID: "old_spinreel"},    // Vyatka-2
			{ItemID: "surv_f_line"},     // 旧的钓鱼线
			{ItemID: "old_spinnerlure"}, // 旧旋转亮片，自带 old_triplehook
		},
	},
}

// tackleAidDefs 读当前生效的备用渔具表：优先 kv.tackle_aid_defs，缺失或解析失败用内置兜底。
func (s *Server) tackleAidDefs(ctx context.Context) []tackleAidDef {
	if s.DB != nil {
		if raw, _, err := s.DB.KVGet(ctx, tackleAidKVKey); err == nil && raw != "" {
			var defs []tackleAidDef
			if json.Unmarshal([]byte(raw), &defs) == nil && len(defs) > 0 {
				return defs
			}
		}
	}
	return defaultTackleAidDefs
}

// tackleAidItemsFor 取某地图某类型的备用渔具：先精确匹配地图，再退回 Place 为空的默认项。
func (s *Server) tackleAidItemsFor(ctx context.Context, place, kind string) ([]tackleAidItem, bool) {
	var fallback []tackleAidItem
	for _, def := range s.tackleAidDefs(ctx) {
		if def.Kind != kind {
			continue
		}
		if def.Place == place {
			return def.Items, true
		}
		if def.Place == "" && fallback == nil {
			fallback = def.Items
		}
	}
	return fallback, fallback != nil
}

func tackleAidCoolingDown(ctx context.Context, q store.KVReader, key string) (bool, error) {
	raw, _, err := store.KVGetFrom(ctx, q, key)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	last, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return false, err
	}
	return last > 0 && time.Since(time.Unix(last, 0)) < tackleAidCooldown, nil
}

// grantTackleAid 只返回已提交的独立实例。冷却内返回空列表，不延长冷却。
func (s *Server) grantTackleAid(ctx context.Context, uid int64, key string, items []tackleAidItem) ([]*store.Item, error) {
	// 预检查省去冷却内的整套构造。物化竿、拟饵等会查静态定义，须在占用单连接前完成。
	if cooling, err := tackleAidCoolingDown(ctx, s.DB.SQL, key); err != nil || cooling {
		return nil, err
	}
	rows := make([]*store.Item, 0, len(items))
	for _, it := range items {
		row, err := s.prepareNewItem(ctx, uid, it.ItemID, "backpack", max(1, it.Qty), "")
		if err != nil {
			return nil, fmt.Errorf("构造 %s: %w", it.ItemID, err)
		}
		rows = append(rows, row)
	}

	tx, err := beginEconomyTx(ctx, s.DB)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// 不同 call_id 可以同时通过预检查，取得写锁后再决定是否发放。
	if err := store.KVLockTx(ctx, tx, key); err != nil {
		return nil, err
	}
	if cooling, err := tackleAidCoolingDown(ctx, tx, key); err != nil || cooling {
		return nil, err
	}
	slot, err := nextFreeSlotTx(ctx, tx, uid, "backpack")
	if err != nil {
		return nil, err
	}
	for i, row := range rows {
		row.Slot = slot + int64(i)
		if err := insertItemTx(ctx, tx, row); err != nil {
			return nil, fmt.Errorf("写入 %s 槽位 %d: %w", row.ItemID, row.Slot, err)
		}
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	if err := store.KVSetTx(ctx, tx, key, stamp); err != nil {
		return nil, err
	}
	// KVSetTx 不返回影响行数，防止触发器以 RAISE(IGNORE) 静默跳过冷却。
	if saved, _, err := store.KVGetTx(ctx, tx, key); err != nil {
		return nil, err
	} else if saved != stamp {
		return nil, fmt.Errorf("备用渔具冷却未更新")
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rows, nil
}

// hTackleAid 处理 3/14（备用浮子渔具）与 3/15（备用纺车竿渔具）。
//
// 客户端在管理机构按 G/J 时发出，弹窗由客户端本地给出；服务端此前只回 null，
// 导致"提示领取成功但背包里没有东西"。这里按（地图 + 类型）查配置发放，
// 配置存 kv.tackle_aid_defs，各图可以给不同的装备。
func hTackleAid(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if srv == nil || srv.DB == nil {
		return []byte{0x0F}, true
	}
	kind := "float"
	name := "浮子渔具"
	if ctx.Sub == 15 {
		kind = "spin"
		name = "纺车竿渔具"
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	place := srv.currentLevel(ctx.Sess.Userid)
	items, ok := srv.tackleAidItemsFor(cctx, place, kind)
	if !ok || len(items) == 0 {
		ctx.Log.Info("备用渔具未配置", "place", place, "kind", kind)
		return []byte{0x00}, true
	}
	dayKey := fmt.Sprintf("tackle_aid_last:%d:%s", ctx.Sess.Userid, kind)
	rows, err := srv.grantTackleAid(cctx, ctx.Sess.Userid, dayKey, items)
	if err != nil {
		ctx.Log.Warn("备用渔具发放失败", "place", place, "kind", kind, "err", err)
		return []byte{0x0F}, true
	}
	if len(rows) == 0 {
		ctx.Log.Info("备用渔具本游戏日已领取", "place", place, "kind", kind)
		return []byte{0x0F}, true
	}
	for _, row := range rows {
		srv.pushItemUpdate(ctx.Sess.Userid, row)
	}
	ctx.Log.Info("备用渔具已发放", "place", place, "kind", name, "granted", len(rows))
	return []byte{0x00}, true
}
