package gameserver

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"math"

	"rf4server/internal/proto"
	"rf4server/internal/wiregen"
)

const effectiveSkillCap = 110.0

// effectiveFishingEffects 分开保存永久能力和当前竿的临时加成。
type effectiveFishingEffects struct {
	Mastery     map[int64]float64
	GearMastery map[int64]float64
	Learned     map[int64]int64
	GearNodes   map[int64]int64
}

func (e effectiveFishingEffects) mastery(catID int64) float64 {
	return clampFloat(e.Mastery[catID]+e.GearMastery[catID], 0, effectiveSkillCap)
}

func isHanditemSkill(nodeID int64) bool {
	switch nodeID {
	case 330, 530, 331, 531: // 弹弓、眼镜蛇
		return true
	default:
		return false
	}
}

// 只有弹弓和眼镜蛇可由任一钓法解锁。其他共享等级的节点仍有各自的门槛。
func (nd skillNodeDef) unlockCategories() []int64 {
	if isHanditemSkill(nd.NodeID) {
		return []int64{1, 3}
	}
	return []int64{nd.CatID}
}

func (e effectiveFishingEffects) unlocked(nd skillNodeDef) bool {
	for _, cat := range nd.unlockCategories() {
		if nodeUnlocked(nd, e.Mastery[cat], e.GearMastery[cat]) {
			return true
		}
	}
	return false
}

// 收竿只返回当前钓法。另一页的工具刚解锁时才需要补推整树。
func (s *Server) handitemUnlockedByGain(catID int64, effects effectiveFishingEffects, gain float64) bool {
	if gain <= 0 || (catID != 1 && catID != 3) {
		return false
	}
	before := effects
	before.Mastery = maps.Clone(effects.Mastery)
	before.Mastery[catID] -= gain
	for _, nd := range s.skillDefsOfCat(catID) {
		if isHanditemSkill(nd.NodeID) && effects.unlocked(nd) && !before.unlocked(nd) {
			return true
		}
	}
	return false
}

func (e effectiveFishingEffects) nodeLevel(nd skillNodeDef) int64 {
	learned := max(0, e.Learned[nd.NodeID])
	if learned > nd.MaxLevel {
		learned = nd.MaxLevel
	}
	total := learned + e.GearNodes[nd.NodeID]
	if total > nd.MaxLevel {
		total = nd.MaxLevel
	}
	return total
}

func skillHandKey(uid int64) string {
	return fmt.Sprintf("skill_hand:%d", uid)
}

// 水中各竿会独立更新快照，最后更新的竿不一定在手上。空串代表已放竿。
func (s *Server) saveSkillHand(uid int64, gear string) {
	if s.DB == nil {
		return
	}
	ctx, cancel := newDBContext()
	defer cancel()
	key := skillHandKey(uid)
	if prev, ok, _ := s.DB.KVGet(ctx, key); ok && prev == gear {
		return
	}
	if err := s.DB.KVSet(ctx, key, gear); err != nil {
		s.log.Warn("保存手持竿技能状态失败", "uid", uid, "err", err)
	}
}

func (s *Server) currentSkillGear(ctx context.Context, uid int64, gears ...string) string {
	if len(gears) > 0 {
		return gears[0]
	}
	var held string
	var known bool
	if s.DB != nil {
		var err error
		held, known, err = s.DB.KVGet(ctx, skillHandKey(uid))
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.log.Warn("读取手持竿技能状态失败", "uid", uid, "err", err)
			return ""
		}
		if known {
			if held == "" {
				return ""
			}
			// 重连时先恢复快照。原竿键仍可存在，但有效装备可能已被清空。
			s.fishingState(uid)
		}
	}
	s.fishMu.Lock()
	if !known {
		held = s.heldFishingRods[uid]
	}
	st := s.fishStates[uid][held]
	s.fishMu.Unlock()
	if st != nil {
		st.mu.Lock()
		gear := st.GearGuid
		st.mu.Unlock()
		return gear
	}
	if !known && s.DB != nil {
		if saved, err := s.DB.LoadFishingState(ctx, uid); err == nil && saved != nil {
			return saved.GearGUID
		}
	}
	return ""
}

func (s *Server) effectiveFishingSkills(ctx context.Context, uid int64, gears ...string) (effectiveFishingEffects, error) {
	e := effectiveFishingEffects{Mastery: map[int64]float64{}, GearMastery: map[int64]float64{}, Learned: map[int64]int64{}, GearNodes: map[int64]int64{}}
	if s == nil || s.DB == nil {
		return e, nil
	}
	points, err := s.DB.ListSkills(ctx, uid)
	if err != nil {
		return e, err
	}
	for cat, value := range points {
		if !math.IsNaN(value) && !math.IsInf(value, 0) {
			e.Mastery[cat] = clampFloat(value, 0, profCap)
		}
	}
	e.Learned, err = s.DB.ListSkillNodes(ctx, uid)
	if err != nil {
		return e, err
	}
	gear := s.currentSkillGear(ctx, uid, gears...)
	if gear == "" || gear == zeroGUID {
		return e, nil
	}
	rod, err := s.DB.GetItemByGUID(ctx, gear)
	if err != nil {
		// 钓位引用可能悬空（历史遗留/异常路径删除装备），按无竿处理而非
		// 整个技能树失败——5/1 失败回兜底空包会让客户端卡登录。
		if errors.Is(err, sql.ErrNoRows) {
			return e, nil
		}
		return e, err
	}
	if rod == nil || rod.UID != uid || rod.Durability <= 0 {
		return e, nil
	}
	def, err := s.itemDefForRow(ctx, rod)
	if err != nil {
		return e, err
	}
	if def == nil || def.Category != gearCatRod {
		return e, nil
	}
	entries, _ := defAttrs(def)["dmcgapifbdm"].([]any)
	for _, raw := range entries {
		mod, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		switch mod["fopbhlmkcpe"] {
		case float64(3):
			cat := skillModifierInt(mod["pihmbmniond"])
			value, valid := decodeU32F32(mod["oalocpjcokm"])
			if cat > 0 && valid && value > 0 && !math.IsNaN(value) && !math.IsInf(value, 0) {
				e.GearMastery[cat] = math.Min(effectiveSkillCap, e.GearMastery[cat]+value)
			}
		case float64(4):
			node, level := skillModifierInt(mod["iiijkdapekg"]), skillModifierInt(mod["oalocpjcokm"])
			if node > 0 && level > 0 {
				// 装备赠级独立于玩家投入的技能点。
				e.GearNodes[node] += level
			}
		}
	}
	if len(e.GearNodes) > 0 {
		ident, err := s.DB.LoadSkillIdentity(ctx)
		if err != nil {
			return e, err
		}
		e.GearNodes = ident.Project(e.GearNodes)
	}
	return e, nil
}

func skillModifierInt(raw any) int64 {
	v, ok := raw.(float64)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > math.MaxInt32 || v != math.Trunc(v) {
		return 0
	}
	return int64(v)
}

func (s *Server) skillCategory312(catID int64, effects effectiveFishingEffects) *proto.Value {
	catNodes := proto.Args(proto.S("122"))
	for _, nd := range s.skillDefsOfCat(catID) {
		level := effects.nodeLevel(nd)
		catNodes.Items = append(catNodes.Items,
			wiregen.MustMakeObj("bmdafhbpfci", map[int]*proto.Value{
				0: proto.U32(uint32(nd.NodeID)),
				1: proto.U32(f32bitsOf(nd.UnlockPct)),
				2: proto.U32(uint32(nd.MaxLevel)),
				3: proto.U32(uint32(level)),
				4: proto.U32(f32bitsOf(nd.EffectPct)),
				5: proto.U32(uint32(nd.GroupID)),
				6: proto.U32(boolU32(effects.unlocked(nd))),
			}))
	}
	return wiregen.MustMakeObj("kmepameiibi", map[int]*proto.Value{
		0: proto.U32(uint32(catID)),
		1: proto.F32(float32(effects.Mastery[catID])),
		2: proto.F32(float32(effects.GearMastery[catID])),
		3: catNodes,
	})
}
