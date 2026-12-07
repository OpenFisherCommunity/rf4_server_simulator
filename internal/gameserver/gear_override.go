package gameserver

import (
	"context"
	"fmt"

	"rf4server/internal/store"
)

// applyGearOverride 把型号的当前生效属性重新投影到该型号的所有实例。
//
// 装备实例的 fields_json 存的是创建那一刻的属性位型，之后按快照重放。所以只写
// item_attr_override 的话，玩家手上那件仍是旧数字、新造的才是新值——同一件装备
// 两个数。这里走 canonicalizeItemPhysicalFields，它本来就是"新建和读取物品共用"
// 的物理字段投影入口，内部经 GetItemDef 读定义，而 GetItemDef 走 item_def 视图，
// 覆盖值已经在里面。刷新与正常下发因此用的是同一套算法，不会算出两个强度值。
//
// 该入口只重算工艺、耐久、容器枚举、强度与渔轮摩擦片这些由数据模型权威派生的字段；
// GUID、数量、装配关系（竿实例 f5）都不改写。
func (s *Server) applyGearOverride(ctx context.Context, itemID string) (int, error) {
	if itemID == "" {
		return 0, nil
	}
	rows, err := s.DB.ListItemInstancesByItemID(ctx, itemID)
	if err != nil {
		return 0, fmt.Errorf("列出 %s 的实例: %w", itemID, err)
	}

	type pendingWrite struct {
		uid         int64
		guid        string
		fieldsJSON  string
		qty         int64
		durability  float64
		workmanship float64
		rigGUID     string
	}
	var writes []pendingWrite

	// 投影要在事务之外做：投影入口内部要按 numeric_id 回查定义，而 SQLite 连接池
	// 上限是 1，事务持有连接期间再发查询会互相等到超时。
	for _, it := range rows {
		fields, err := FieldsFromJSON(it.FieldsJSON)
		if err != nil {
			// 一件坏快照不该挡住整批，但必须留痕：漏刷会表现成"改了没生效"。
			s.log.Warn("装备实例快照不可解析，跳过覆盖刷新",
				"guid", it.GUID, "item_id", it.ItemID, "err", err)
			continue
		}
		if !s.canonicalizeItemPhysicalFields(ctx, it, fields) {
			continue
		}
		fj, err := FieldsToJSON(fields)
		if err != nil {
			s.log.Warn("装备实例快照无法回写，跳过覆盖刷新",
				"guid", it.GUID, "item_id", it.ItemID, "err", err)
			continue
		}
		writes = append(writes, pendingWrite{
			uid: it.UID, guid: it.GUID, fieldsJSON: fj, qty: it.Qty,
			durability: it.Durability, workmanship: it.Workmanship, rigGUID: it.RigGUID,
		})
	}

	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("开启装备实例刷新事务: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for _, w := range writes {
		if err := s.DB.UpdateItemFieldsTx(ctx, tx, w.guid, w.fieldsJSON, w.qty,
			w.durability, w.workmanship, w.rigGUID); err != nil {
			return 0, fmt.Errorf("回写装备实例 %s: %w", w.guid, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("提交装备实例刷新: %w", err)
	}
	committed = true

	// 推送在提交之后：连接已回到池里，回读再下发既拿到权威行，也不会和事务抢连接。
	//
	// 只发 4/22 的话，客户端更新的是它已经持有的那个物品对象，背包里渲染出来的数字
	// 不会重画（服主表现为"改了没反应"）。对没挂进钓组的实例先 4/21 撤下、再 4/22 放回，
	// 走的是删除+发放那条客户端一定会重建条目的路径。钓组里的组件撤不得——客户端会把
	// 钓组拆散——那些仍只发 4/22。
	type pushedItem struct {
		uid int64
		row *store.Item
	}
	var toPush []pushedItem
	rebuild := map[int64][]string{}
	for _, w := range writes {
		row, err := s.DB.GetItemByGUID(ctx, w.guid)
		if err != nil || row == nil {
			continue
		}
		toPush = append(toPush, pushedItem{uid: w.uid, row: row})
		if row.Container == "backpack" && row.RigGUID == "" {
			rebuild[row.UID] = append(rebuild[row.UID], row.GUID)
		}
	}
	for uid, guids := range rebuild {
		for _, sess := range s.sessionsForUID(uid) {
			sess.Push4_21(guids)
		}
	}
	for _, p := range toPush {
		s.pushItemUpdate(p.uid, p.row)
	}
	s.log.Info("装备型号属性已重新投影到实例", "item_id", itemID,
		"count", len(writes), "重建条目", len(rebuild))
	return len(writes), nil
}
