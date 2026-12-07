package admin

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"rf4server/internal/store"
)

// 竿/轮自带的技能加成。
//
// 每根竿、每只轮"带哪个技能"不是存在装备属性里的数值，而是用属性 fopbhlmkcpe
// （竿型／轮型）去 skill_cast_effect_def 匹配一行（docs/cast-skill-official-effects.md
// 逐字提取自客户端 4.0.25034 文案）。所以编辑技能要另走一套接口。

// gearTypeName 是 fopbhlmkcpe 的取值含义，来源同上文档的「装备类型枚举」表。
var gearTypeName = map[int64]struct {
	rod, reel string
}{
	1:  {"纺车竿", "纺车轮"},
	2:  {"枪柄竿", "水滴轮"},
	3:  {"手竿", "鼓轮"},
	4:  {"博洛尼亚竿", "传统轮"},
	5:  {"赛竿（match）", ""},
	7:  {"飞钓竿", "飞钓轮"},
	8:  {"飞钓竿", ""},
	9:  {"PICKER 竿", ""},
	10: {" feed 法德竿", ""},
	11: {"鲤鱼竿", ""},
	12: {"抽停竿（jerk）", ""},
	13: {"打窝竿（spod）", ""},
	14: {"测竿（mark）", ""},
	15: {"柳叶亮片竿（pilkr）", ""},
	16: {"船用竿", ""},
}

// gearSkillRow 是一行可编辑的技能加成。
type gearSkillRow struct {
	NodeID      int64   `json:"node_id"`
	CatID       int64   `json:"cat_id"`
	Name        string  `json:"name"`
	EffectKey   string  `json:"effect_key"`
	OfficialPct float64 `json:"official_pct"` // 内置种子的每级加成
	CurrentPct  float64 `json:"current_pct"`  // 覆盖后真正生效的每级加成
	OfficialMax int64   `json:"official_max"`
	CurrentMax  int64   `json:"current_max"`
	UnlockPct   float64 `json:"unlock_pct"`
	Enabled     bool    `json:"enabled"`
	Overridden  bool    `json:"overridden"`
}

// gearSkillGate 决定去查哪一类 gate。
func gearSkillGate(category int64) (string, bool) {
	switch category {
	case 3:
		return "rod", true
	case 6:
		return "reel", true
	}
	return "", false
}

// gearTypeNameFor 给出竿型／轮型的中文名，未知值退回原数字。
func gearTypeNameFor(gate string, t int64) string {
	names, ok := gearTypeName[t]
	if !ok {
		return fmt.Sprintf("类型 %d（未登记）", t)
	}
	if gate == "reel" {
		if names.reel != "" {
			return names.reel
		}
		return fmt.Sprintf("轮型 %d", t)
	}
	return names.rod
}

// handleGearSkills 列出该型号自带的技能加成。
func (s *Server) handleGearSkills(w http.ResponseWriter, r *http.Request) {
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
	gate, ok := gearSkillGate(info.Category)
	if !ok {
		// 鱼钩、钓线这些本身不带技能。这是正常状态，返回空列表；当错误抛出去会连累
		// 调用方把整个装备面板一起拦掉。
		writeJSON(w, map[string]any{"item_id": itemID, "name": info.Name, "skills": []gearSkillRow{}})
		return
	}
	attrs, err := s.db.ItemAttrs(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	gateType, has := attrPathValue(attrs, "fopbhlmkcpe")
	if !has {
		writeJSON(w, map[string]any{"item_id": itemID, "gate": gate, "skills": []gearSkillRow{}})
		return
	}
	list, err := s.db.ListGearSkillEffects(ctx, gate, int64(gateType))
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	typeName := gearTypeNameFor(gate, int64(gateType))
	rows := make([]gearSkillRow, 0, len(list))
	for _, e := range list {
		rows = append(rows, gearSkillRow{
			NodeID: e.NodeID, CatID: e.CatID, EffectKey: e.EffectKey,
			Name:        gearSkillLabel(typeName, e.EffectKey),
			OfficialPct: e.OfficialPct, CurrentPct: e.CurrentPct,
			OfficialMax: e.OfficialMax, CurrentMax: e.CurrentMax,
			UnlockPct: e.UnlockPct, Enabled: e.Enabled, Overridden: e.Overridden,
		})
	}
	writeJSON(w, map[string]any{
		"item_id":   itemID,
		"name":      info.Name,
		"gate":      gate,
		"gate_type": int64(gateType),
		"gate_name": gearTypeNameFor(gate, int64(gateType)),
		"skills":    rows,
	})
}

// handleGearSkillSave 覆盖某个技能节点的每级加成与可点等级。
func (s *Server) handleGearSkillSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID      int64    `json:"node_id"`
		PerLevelPct *float64 `json:"per_level_pct"`
		MaxLevel    *float64 `json:"max_level"`
		UnlockPct   *float64 `json:"unlock_pct"`
		Enabled     *bool    `json:"enabled"`
		Note        string   `json:"note"`
	}
	if err := readJSON(r, &req); err != nil || req.NodeID <= 0 {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	patch := store.SkillEffectPatch{
		PerLevelPct: req.PerLevelPct, MaxLevel: req.MaxLevel,
		UnlockPct: req.UnlockPct, Enabled: req.Enabled,
	}
	if err := s.db.SetSkillEffectOverride(ctx, req.NodeID, patch, req.Note, adminOf(r)); err != nil {
		httpError(w, gearErrorStatus(err), err.Error())
		return
	}

	// 技能加成在客户端属于技能树，不在装备快照里；推一次技能面板让在线玩家看到新值。
	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_skill", strconv.FormatInt(req.NodeID, 10), mustJSON(req))
	aw.push(mustJSON(map[string]any{"op": "refresh_skills", "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "node_id": req.NodeID})
}

// handleGearSkillReset 清掉一个技能节点的覆盖。
func (s *Server) handleGearSkillReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		NodeID int64 `json:"node_id"`
	}
	if err := readJSON(r, &req); err != nil || req.NodeID <= 0 {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	if err := s.db.DeleteSkillEffectOverride(ctx, req.NodeID); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_skill_reset", strconv.FormatInt(req.NodeID, 10), "")
	aw.push(mustJSON(map[string]any{"op": "refresh_skills", "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// gearSkillLabel 拼出界面上看得懂的技能名。effect_key 只有少数几种，逐个给中文名，
// 认不出的原样显示，不编一个像样但错的名字。
func gearSkillLabel(typeName, effectKey string) string {
	switch effectKey {
	case "cast_distance":
		return "用" + typeName + "钓鱼 · 投距/准确度"
	case "fish_control":
		return "用" + typeName + "钓鱼 · 鱼的可控性"
	default:
		return typeName + " · " + effectKey
	}
}
