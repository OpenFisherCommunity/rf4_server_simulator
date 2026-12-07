package admin

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"

	"rf4server/internal/store"
)

// 装备赠送技能。
//
// 竿的属性里 dmcgapifbdm 是一个数组，每项形如
//
//	{"fopbhlmkcpe":4,"iiijkdapekg":502,"oalocpjcokm":3,"liampcgfchp":21,...}
//
// fopbhlmkcpe=4 表示"送某个技能节点几级"（gameserver 侧对应
// effectiveFishingEffects.GearNodes），=3 表示"送某个钓法大类若干熟练度百分比"。
// 玩家说的"Master 800 自带固定钓组 3 级、滑动钓组 3 级"就是两项 type=4。
//
// 只允许选游戏里确实有装备赠送过的节点（见 assets/gear_granted_skills.json）：每个节点
// 的 liampcgfchp 取值来自这些真实条目。凭空造一个从没被送过的节点，这个字段没有依据，
// 客户端大概率不认。

//go:embed assets/gear_granted_skills.json
var gearGrantedSkillPoolJSON []byte

// grantedSkillPoolEntry 是技能池里的一行。
type grantedSkillPoolEntry struct {
	NodeID     int64  `json:"node_id"`
	DefaultSeq int64  `json:"default_seq"`
	Seqs       []int  `json:"seqs"`
	NameZh     string `json:"name_zh"`
	MaxLevel   int64  `json:"max_level"`
}

type grantedSkillRow struct {
	NodeID   int64  `json:"node_id"`
	Name     string `json:"name"`
	Level    int64  `json:"level"`
	MaxLevel int64  `json:"max_level"`
}

// gearSkillPool 解析内置技能池。文件随二进制发布，读一次缓存。
var gearSkillPool = func() []grantedSkillPoolEntry {
	var out []grantedSkillPoolEntry
	_ = json.Unmarshal(gearGrantedSkillPoolJSON, &out)
	sort.Slice(out, func(i, j int) bool { return out[i].NameZh < out[j].NameZh })
	return out
}()

func gearSkillPoolByNode(nodeID int64) (grantedSkillPoolEntry, bool) {
	for _, e := range gearSkillPool {
		if e.NodeID == nodeID {
			return e, true
		}
	}
	return grantedSkillPoolEntry{}, false
}

// grantedMasteryPoolEntry 是可选的"送钓法大类熟练度"一行。
//
// 数据来自静态目录实测：全游戏 100 件装备带 fopbhlmkcpe=3 条目，每件最多一条，
// 大类只出现 1/2/3/11，且 liampcgfchp 与大类一一对应（1→36、2→34、3→35、11→70）。
// 中文名取自客户端 resources.assets 简体中文块的 skill_N。
type grantedMasteryPoolEntry struct {
	Cat    int64   `json:"cat"`
	NameZh string  `json:"name_zh"`
	Seq    int64   `json:"seq"`
	Seen   []int64 `json:"seen"`
	MaxPct int64   `json:"max_pct"`
}

var grantedMasteryPool = []grantedMasteryPoolEntry{
	{Cat: 1, NameZh: "浮子钓鱼", Seq: 36, Seen: []int64{5, 7, 10}, MaxPct: grantedMasteryMaxPct},
	{Cat: 2, NameZh: "纺车钓法", Seq: 34, Seen: []int64{5, 7, 10}, MaxPct: grantedMasteryMaxPct},
	{Cat: 3, NameZh: "水底钓鱼", Seq: 35, Seen: []int64{5, 7, 10}, MaxPct: grantedMasteryMaxPct},
	{Cat: 11, NameZh: "海洋钓鱼", Seq: 70, Seen: []int64{5, 7}, MaxPct: grantedMasteryMaxPct},
}

// grantedMasteryMaxPct 对齐 gameserver 侧 effectiveSkillCap：再高也只是被截断。
const grantedMasteryMaxPct = 110

func grantedMasteryByCat(cat int64) (grantedMasteryPoolEntry, bool) {
	for _, e := range grantedMasteryPool {
		if e.Cat == cat {
			return e, true
		}
	}
	return grantedMasteryPoolEntry{}, false
}

// grantedMasteryEntries 从属性里取 fopbhlmkcpe=3 的送熟练度项。
func grantedMasteryEntries(attrs map[string]any) []map[string]any {
	list, _ := attrs["dmcgapifbdm"].([]any)
	out := make([]map[string]any, 0, 1)
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok && m["fopbhlmkcpe"] == float64(3) {
			out = append(out, m)
		}
	}
	return out
}

// grantedEntries 从属性里取 fopbhlmkcpe=4 的赠送项。
func grantedEntries(attrs map[string]any) []map[string]any {
	list, _ := attrs["dmcgapifbdm"].([]any)
	out := make([]map[string]any, 0, len(list))
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok && m["fopbhlmkcpe"] == float64(4) {
			out = append(out, m)
		}
	}
	return out
}

// handleGearGranted 返回该型号的赠送技能与可选技能池。
func (s *Server) handleGearGranted(w http.ResponseWriter, r *http.Request) {
	itemID := strings.TrimSpace(r.URL.Query().Get("item_id"))
	if itemID == "" {
		httpError(w, 400, "缺少 item_id")
		return
	}
	ctx := r.Context()
	info, err := s.gearItemInfo(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if info == nil {
		httpError(w, 404, "装备型号不存在")
		return
	}
	attrs, err := s.db.ItemAttrs(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	granted := make([]grantedSkillRow, 0, 4)
	for _, m := range grantedEntries(attrs) {
		node, _ := m["iiijkdapekg"].(float64)
		level, _ := m["oalocpjcokm"].(float64)
		entry, known := gearSkillPoolByNode(int64(node))
		name := fmt.Sprintf("节点 %d", int64(node))
		if known {
			name = entry.NameZh
		}
		granted = append(granted, grantedSkillRow{
			NodeID: int64(node), Name: name, Level: int64(level),
			MaxLevel: entry.MaxLevel,
		})
	}
	// 同名技能的展示顺序按节点号稳定。
	sort.Slice(granted, func(i, j int) bool { return granted[i].NodeID < granted[j].NodeID })

	pool := make([]grantedSkillPoolEntry, 0, len(gearSkillPool))
	pool = append(pool, gearSkillPool...)
	masteries := make([]grantedMasteryRow, 0, 1)
	for _, m := range grantedMasteryEntries(attrs) {
		cat, _ := m["pihmbmniond"].(float64)
		entry, known := grantedMasteryByCat(int64(cat))
		name := fmt.Sprintf("大类 %d", int64(cat))
		if known {
			name = entry.NameZh
		}
		raw, _ := m["oalocpjcokm"].(float64)
		pct := math.Round(float32FromBits(raw)*100) / 100
		masteries = append(masteries, grantedMasteryRow{Cat: int64(cat), Name: name, Pct: pct, MaxPct: grantedMasteryMaxPct})
	}
	writeJSON(w, map[string]any{
		"item_id":      info.ItemID,
		"name":         info.Name,
		"granted":      granted,
		"pool":         pool,
		"masteries":    masteries,
		"mastery_pool": grantedMasteryPool,
		"has_other":    hasNonGrantModifiers(attrs),
	})
}

// grantedMasteryRow 是界面上的一行"送哪个钓法多少熟练度"。
type grantedMasteryRow struct {
	Cat    int64   `json:"cat"`
	Name   string  `json:"name"`
	Pct    float64 `json:"pct"`
	MaxPct float64 `json:"max_pct"`
}

// hasNonGrantModifiers 提示该型号数组里还有界面上管不了的赠送项（如送某个属性），
// 编辑时会被原样保留。送技能和送大类熟练度已经各自有编辑区，不再算"其它"。
func hasNonGrantModifiers(attrs map[string]any) bool {
	list, _ := attrs["dmcgapifbdm"].([]any)
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok && m["fopbhlmkcpe"] != float64(4) && m["fopbhlmkcpe"] != float64(3) {
			return true
		}
	}
	return false
}

// handleGearGrantedSave 用提交的技能列表替换该型号的赠送技能。
//
// 数组是整体替换的，所以这里必须把非 type=4 的条目（送大类熟练度）原样带回去，
// 否则保存技能会顺手抹掉这根竿的大类加成。
func (s *Server) handleGearGrantedSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ItemID string `json:"item_id"`
		Skills []struct {
			NodeID int64 `json:"node_id"`
			Level  int64 `json:"level"`
		} `json:"skills"`
		// Masteries 缺省表示不动"送大类熟练度"条目（老客户端只提交技能时也走这条），
		// 显式传数组则以它为准，传空数组即取消全部。
		Masteries *[]struct {
			Cat int64   `json:"cat"`
			Pct float64 `json:"pct"`
		} `json:"masteries"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.ItemID) == "" {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	info, err := s.gearItemInfo(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if info == nil {
		httpError(w, 404, "装备型号不存在")
		return
	}
	attrs, err := s.db.ItemAttrs(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}

	// 该型号已有的项优先：liampcgfchp 沿用同一根竿上的取值，最贴近客户端认识的形式。
	existingSeq := map[int64]int64{}
	for _, m := range grantedEntries(attrs) {
		if node, _ := m["iiijkdapekg"].(float64); node > 0 {
			if seq, _ := m["liampcgfchp"].(float64); seq > 0 {
				existingSeq[int64(node)] = int64(seq)
			}
		}
	}

	seen := map[int64]bool{}
	entries := make([]map[string]any, 0, len(req.Skills))
	for _, in := range req.Skills {
		entry, ok := gearSkillPoolByNode(in.NodeID)
		if !ok {
			httpError(w, 400, fmt.Sprintf("技能节点 %d 没有装备赠送过的先例，不能选", in.NodeID))
			return
		}
		if seen[in.NodeID] {
			httpError(w, 400, fmt.Sprintf("技能「%s」重复填写了", entry.NameZh))
			return
		}
		seen[in.NodeID] = true
		if in.Level < 0 || (entry.MaxLevel > 0 && in.Level > entry.MaxLevel) {
			httpError(w, 400, fmt.Sprintf("「%s」等级要在 0–%d 之间，收到 %d", entry.NameZh, entry.MaxLevel, in.Level))
			return
		}
		seq := existingSeq[in.NodeID]
		if seq == 0 {
			seq = entry.DefaultSeq
		}
		if in.Level <= 0 {
			continue // 0 级等于不送，不写进数组
		}
		entries = append(entries, map[string]any{
			"fopbhlmkcpe": float64(4),
			"iiijkdapekg": float64(in.NodeID),
			"oalocpjcokm": float64(in.Level),
			"liampcgfchp": float64(seq),
			"jgjhipncckj": true,
		})
	}

	// 送大类熟练度：一个大类最多一条，序号按大类取固定值，百分比按 f32 位模式存。
	if req.Masteries != nil {
		seenCat := map[int64]bool{}
		for _, in := range *req.Masteries {
			entry, ok := grantedMasteryByCat(in.Cat)
			if !ok {
				httpError(w, 400, fmt.Sprintf("钓法大类 %d 没有装备赠送过的先例，不能选", in.Cat))
				return
			}
			if seenCat[in.Cat] {
				httpError(w, 400, fmt.Sprintf("钓法「%s」重复填写了", entry.NameZh))
				return
			}
			seenCat[in.Cat] = true
			if in.Pct < 0 || in.Pct > grantedMasteryMaxPct {
				httpError(w, 400, fmt.Sprintf("「%s」熟练度要在 0–%d 之间，收到 %v", entry.NameZh, grantedMasteryMaxPct, in.Pct))
				return
			}
			if in.Pct <= 0 {
				continue // 0 等于不送
			}
			entries = append(entries, map[string]any{
				"fopbhlmkcpe": float64(3),
				"pihmbmniond": float64(in.Cat),
				"oalocpjcokm": float64(math.Float32bits(float32(in.Pct))),
				"liampcgfchp": float64(entry.Seq),
				"jgjhipncckj": true,
				"cahhdnicmbn": strings.Repeat("0", 32),
			})
		}
	} else {
		entries = append(entries, grantedMasteryEntries(attrs)...)
	}

	// 保留界面上还管不了的条目（送某个属性之类）。
	list, _ := attrs["dmcgapifbdm"].([]any)
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok && m["fopbhlmkcpe"] != float64(4) && m["fopbhlmkcpe"] != float64(3) {
			entries = append(entries, m)
		}
	}

	patch := map[string]any{"dmcgapifbdm": entries}
	packed, err := json.Marshal(patch)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if err := s.db.MergeItemAttrOverride(ctx, req.ItemID, string(packed), rowNoteOf(ctx, s.db, req.ItemID), adminOf(r)); err != nil {
		httpError(w, gearErrorStatus(err), err.Error())
		return
	}

	// 赠送技能经技能树（311/312）下发，不在装备快照里，所以推技能面板而不是刷物品。
	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_granted", req.ItemID, mustJSON(req))
	aw.push(mustJSON(map[string]any{"op": "refresh_skills", "uid": int64(0)}))
	aw.push(mustJSON(map[string]any{"op": "gear_readout", "item_id": req.ItemID, "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "count": len(entries)})
}

// rowNoteOf 沿用该型号已有覆盖的备注，避免保存技能把备注抹掉。
func rowNoteOf(ctx context.Context, db *store.DB, itemID string) string {
	row, err := db.GetItemAttrOverride(ctx, itemID)
	if err != nil || row == nil {
		return ""
	}
	return row.Note
}

// handleGearGrantedReset 只把赠送技能这一项退回默认，保留同型号其它属性覆盖。
func (s *Server) handleGearGrantedReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ItemID string `json:"item_id"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.ItemID) == "" {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	row, err := s.db.GetItemAttrOverride(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if row != nil {
		patch := map[string]any{}
		if err := json.Unmarshal([]byte(row.AttrsPatch), &patch); err == nil {
			delete(patch, "dmcgapifbdm")
			if len(patch) == 0 {
				err = s.db.DeleteItemAttrOverride(ctx, req.ItemID)
			} else {
				packed, _ := json.Marshal(patch)
				err = s.db.SetItemAttrOverride(ctx, req.ItemID, string(packed), row.Note, row.UpdatedBy)
			}
			if err != nil {
				httpError(w, 500, err.Error())
				return
			}
		}
	}
	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_granted_reset", req.ItemID, "")
	aw.push(mustJSON(map[string]any{"op": "refresh_skills", "uid": int64(0)}))
	aw.push(mustJSON(map[string]any{"op": "gear_readout", "item_id": req.ItemID, "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}
