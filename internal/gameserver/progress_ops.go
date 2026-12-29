package gameserver

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"time"

	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// 进度与钓获结算：
//   - xp 使用累计值，等级由 levelForXp 重算；写点时保证等级不下降，
//     并把 xp 回填到当前等级门槛。
//   - 有效会员与竿体经验加成按基础经验独立计算，随结算回执保存。
//   - 鱼档位由结算尺的达标、奖杯和蓝冠三条重量线决定。

// settleXpResult 保存一次钓获结算的经验分解和结算状态。
type settleXpResult struct {
	bonuses          []catchXPBonus
	droppedCardGUID  string
	premiumXP        int64
	replayed         bool
	baseXP           int64         // 技能倍率后的裸经验（分解中的"基础经验"）
	totalXP          int64         // 310.f0 = 本条鱼总经验
	silver           int64         // 展示用银价（catch_silver_cents 口径，不入账）
	prevBest         int64         // 该鱼种已有纪录重量（813.f6）
	newLevel         int64         // grant 后等级
	totalXp          int64         // grant 后累计经验
	levelsGained     int64         // 本次升级数（310.f1）
	isRecord         bool          // 是否破个人纪录
	skillID          int64         // 310.f2 钓法大类（1 浮钓 / 2 纺车 / 3 底钓 / 11 海钓）
	skillGain        float64       // 310.f3 本次实际熟练度增量
	giftItems        []*store.Item // 本次结算直发的升级礼物（仅非重放；挂 801 f8 奖励列表）
	rarityGifts      []*store.Item // 本次结算新发的「稀有鱼」族奖座（挂 801.f4 来源码 5）
	superRarityGifts []*store.Item // 本次结算新发的「超级稀有鱼」族奖座（另起一行，同来源码）
	waterwayGifts    []*store.Item // 本次结算集齐的水域奖杯（挂 801.f4 来源码 6）
	// 两族判定时的鱼种数：811.f1 的「条数」参数。填 0 客户端会整枚跳过。
	raritySpeciesCount      int64
	superRaritySpeciesCount int64
	qualChanges             map[int64]store.QualificationState // 本尾鱼带来的资格变化（重放时从回执还原）
}

// allGiftItems 汇总本次结算新发的全部礼物（升级礼物 + 两族奖座 + 水域奖杯），
// 供 801.f8 奖励列表与响应后的 4/22 增量共用；返回新切片，不动原字段。
func (r *settleXpResult) allGiftItems() []*store.Item {
	if r == nil {
		return nil
	}
	out := make([]*store.Item, 0, len(r.giftItems)+len(r.rarityGifts)+len(r.superRarityGifts)+len(r.waterwayGifts))
	out = append(out, r.giftItems...)
	out = append(out, r.rarityGifts...)
	out = append(out, r.superRarityGifts...)
	out = append(out, r.waterwayGifts...)
	return out
}

// grantXpMonotonic 增加累计经验并重算等级，保证等级不下降。
// 返回新等级、累计经验和本次提升的等级数。
func (s *Server) grantXpMonotonic(ctx context.Context, uid, xpGain int64) (int64, int64, int64) {
	p, err := s.DB.EnsureProfile(ctx, uid)
	if err != nil {
		return 1, 0, 0
	}
	oldLevel := p.Level
	newXp := p.XP + xpGain
	newLevel := levelForXp(newXp)
	// 重算等级只升不降，避免档案中的 xp 与 level 不一致时降级。
	if newLevel < oldLevel {
		newLevel = oldLevel
	}
	if newLevel > maxLevel {
		newLevel = maxLevel
	}
	// xp 不得低于当前等级门槛，否则后续按 xp 重算会再次降级。
	if b := baseXp(newLevel); newXp < b {
		newXp = b
	}
	_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE profile SET xp=?, level=?, updated_ts=? WHERE uid=?`,
		newXp, newLevel, float64(time.Now().Unix()), uid)
	_ = s.DB.AddTxn(ctx, uid, "xp", "", "", 0, 0,
		fmt.Sprintf("xp+%d level %d->%d", xpGain, oldLevel, newLevel))
	return newLevel, newXp, max(0, newLevel-oldLevel)
}

// settleCatchXP 计算并持久化一条钓获的经验、熟练度、纪录和装备磨损。
// 经验依次经过技能倍率和单调入账；prevBest 在写入 catch_log 前读取。
func (s *Server) settleCatchXP(ctx context.Context, uid int64, f *RolledFish, rigType int64) *settleXpResult {
	r, _ := s.settleCatchXPWithQualifications(ctx, uid, f, rigType, nil)
	return r
}

// settleCatchXPWithQualifications 在成功结算时一并返回本尾鱼的资格变化。
// ev 为 nil 时跳过资格判定（普通结算调用方）。
func (s *Server) settleCatchXPWithQualifications(ctx context.Context, uid int64, f *RolledFish, rigType int64, ev *qualificationEvent) (*settleXpResult, map[int64]store.QualificationState) {
	r, err := s.settleCatchOnceWithQualification(ctx, uid, f, rigType, ev)
	if err != nil {
		s.log.Warn("钓获结算未保存", "err", err)
		return nil, nil
	}
	st := s.fishingStateForFish(uid, f)
	st.mu.Lock()
	f.XP, f.Silver = r.totalXP, r.silver
	st.mu.Unlock()
	return r, r.qualChanges
}

// 磨损槽位使用 item category，而不是客户端序号。鱼线与前导按承力线计算，
// 钩、拟饵和浮漂分别使用各自的磨损率。
var persistedSlotWearKey = map[int64]string{
	catLine:  "line",
	catLead:  "line",
	catHook:  "hook",
	catLure:  "lure",
	catBait:  "bait",
	catFloat: "float",
	catReel:  "reel",
}

func (s *Server) wearRigForCatchPersisted(ctx context.Context, rigGUID string) {
	if rigGUID == "" || s.DB == nil {
		return
	}
	applyWear := func(row *store.Item, key string, amount float64, slot, ordinal int64) {
		if row == nil || amount <= 0 {
			return
		}
		before := row.Durability
		newD := math.Max(0, before-amount)
		if math.Abs(newD-before) < 1e-9 {
			return
		}
		if err := s.persistItemDurability(ctx, row, newD); err != nil {
			s.log.Warn("钓获磨损写库失败", "guid", shortGUID(row.GUID), "err", err)
			return
		}
		detail := damageDetailJSON(map[string]any{"slot": slot, "ordinal": ordinal, "category": key})
		if err := s.DB.AddItemDamageLog(ctx, store.ItemDamageLog{
			UID: row.UID, ItemGUID: row.GUID, ItemID: row.ItemID, Event: damageEventWear,
			BeforeDurability: ptrFloat64(before), AfterDurability: ptrFloat64(newD), DetailJSON: detail,
		}); err != nil {
			s.log.Warn("钓获磨损历史写库失败", "guid", shortGUID(row.GUID), "err", err)
		}
		s.log.Info("钓获磨损", "guid", shortGUID(row.GUID), "slot", slot,
			"ordinal", ordinal, "类别", key, "耐久", fmt.Sprintf("%.4f->%.4f", before, newD))
	}

	comps, err := s.DB.ListRigComponents(ctx, rigGUID)
	if err == nil {
		seen := map[string]bool{}
		for _, c := range comps {
			if c.GUID == "" || seen[c.GUID] {
				continue
			}
			seen[c.GUID] = true
			key, ok := persistedSlotWearKey[c.Slot]
			if !ok {
				key = "default"
			}
			row, rerr := s.DB.GetItemByGUID(ctx, c.GUID)
			if rerr != nil || row == nil {
				continue
			}
			applyWear(row, key, wearPerCatch[key], c.Slot, c.Ordinal)
		}
	}
	// 鱼竿本体不按钓获次数扣耐久。它的显示值来自竿坯（没有竿坯的
	// 老型号才回退到导环），受力磨损在搏鱼秒数通道中单独落到子件。
}

// persistItemDurability 同步 item.durability、fields_json 与版本戳；
// 只更新列会在后续物品快照中被字段值覆盖。
func (s *Server) persistItemDurability(ctx context.Context, row *store.Item, durability float64) error {
	if durability < 0 {
		durability = 0
	}
	if durability > 1 {
		durability = 1
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil {
		return err
	}
	idx := fieldIdxByCS(row.WireClass, csDurability)
	if idx >= 0 {
		// 字段已是目标值时 setWireFloat 返回 false，不能当成写入失败：
		// 版本戳仍要推进，否则客户端按版本比较跳过配置替换，继续用旧强度。
		switch fieldOpAt(row.WireClass, idx) {
		case "FLOAT", "DOUBLE", "U32":
			setWireFloat(fields, row.WireClass, idx, durability)
		default:
			return fmt.Errorf("耐久字段写入失败: class=%s idx=%d", row.WireClass, idx)
		}
	}
	bumpCreatedTicks(fields, row.WireClass)
	fj, err := FieldsToJSON(fields)
	if err != nil {
		return err
	}
	if err := s.DB.UpdateItemFields(ctx, row.GUID, fj, row.Qty, durability, row.Workmanship, row.RigGUID); err != nil {
		return err
	}
	row.FieldsJSON = fj
	row.Durability = durability
	return nil
}

// stLocOf、stSpotOf、stGearOf 分别读取玩家位置、钓点和手持钓组。
func stLocOf(s *Server, uid int64) string {
	st := s.stateFor(uid)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.Loc
}

func stSpotOf(s *Server, uid int64) int64 {
	st := s.stateFor(uid)
	st.mu.Lock()
	defer st.mu.Unlock()
	return int64(st.Spot)
}

func stGearOf(s *Server, uid int64) string {
	st := s.stateFor(uid)
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.GearGuid
}

// speciesFightStatics 保存 813 结算使用的鱼种搏斗静态值；
// 第五项单独作为随机缩放的基础值。
var speciesFightStatics = map[string][6]int64{
	"crucian": {300, 1900, 3200, 3998, 3996, 3954},
	"c.roach": {220, 1200, 2000, 2498, 2100, 2473},
	"perch":   {280, 1600, 2700, 3477, 3000, 3312},
	"s.bream": {140, 800, 1200, 1396, 1296, 1205},
}

var speciesFightStaticsDefault = [6]int64{280, 1600, 2700, 3477, 3000, 3312}

// settleStatics 返回 813 结算块使用的鱼种静态组。
//
// 已知鱼种沿用内置值；其余鱼种按 species_weight 的奖杯线/蓝冠线推导，
// 避免回落到默认组（鲈鱼）导致结算界面把别的鱼的重量标准显示出来。
func (s *Server) settleStatics(ctx context.Context, species string) [6]int64 {
	// 调试开关：settle_scale_debug>=1 时对所有鱼种发固定假值，
	// 用于判断客户端结算比例尺是否读取服务端 813 的 f0..f3。
	if s.tunableF("settle_scale_debug", 0) >= 1 {
		return [6]int64{111, 222, 333, 444, 555, 666}
	}
	if st, ok := speciesFightStatics[species]; ok {
		return st
	}
	f1, f2 := int64(1600), int64(2700)
	if s.DB != nil {
		_, tro, sup := s.DB.GradeLines(ctx, species)
		if tro != nil && *tro > 0 {
			f1 = *tro
		}
		if sup != nil && *sup > 0 {
			f2 = *sup
		}
	}
	if f2 <= f1 {
		f2 = f1 * 5 / 3
	}
	// 达标线优先用 Wiki 的 Record（绿旗）实测值；没有数据时回退到内置表，
	// 最后才按奖杯线比例估算（仅用于缺少公开数据的鱼种）。
	f0 := int64(0)
	if v := fishRecordWeight(species); v > 0 {
		f0 = v
	} else if st, ok := speciesFightStatics[species]; ok {
		f0 = st[0]
	} else {
		f0 = int64(math.Round(float64(f1) * 0.173))
	}
	f3 := int64(math.Round(float64(f2) * 1.25))
	f4 := int64(math.Round(float64(f2) * 1.1))
	f5 := int64(math.Round(float64(f2) * 1.2))
	return [6]int64{f0, f1, f2, f3, f4, f5}
}

// 一竿只有一张结算卡。每尾鱼的回执独立去重，重试时也可能只有副鱼新入账。
func (r *settleXpResult) freshSkillGain(extras ...*settleXpResult) float64 {
	var gain float64
	if !r.replayed {
		gain = r.skillGain
	}
	for _, extra := range extras {
		if !extra.replayed && extra.skillID == r.skillID {
			gain += extra.skillGain
		}
	}
	return gain
}

// buildSettle813 构造 813 搏斗统计块：f8 是 310 经验块，f9 是 25 鱼条目。
// 310.f1 保存本次升级数，310.f6 保存加成分解，813.f4 由第五项静态值随机缩放。
func (s *Server) buildSettle813(ctx context.Context, uid int64, f *RolledFish, r *settleXpResult, extras ...*settleXpResult) *proto.Value {
	statics := s.settleStatics(ctx, f.Species)
	f4 := int64(float64(statics[4]) * (0.9 + rand.Float64()*0.2)) // 向下取整
	// 813.f7(iageilabecd) 客户端在结算弹窗「放生」按钮旁显示成"+xx XP"，
	// 是放生可得经验预览，不是银币分。用结算经验 × release_xp_ratio，与实际放生入账一致。

	// 310 经验块：f0=总经验，f1=升级数，f2=钓法大类，f3=熟练度增量，f6=加成分解。
	// 重放回执只还原事实，不能再次触发熟练度提示；满级后尤其会误弹旧的 +0.x = 100%。
	levelsGained := int64(0)
	skillGain := r.freshSkillGain(extras...)
	skillID := r.skillID
	if !r.replayed {
		levelsGained = max(0, r.levelsGained)
	}
	if skillGain <= 0 {
		// 无熟练度可报（满级钳到 0 / 回执重放）：310.f2 归零 = 官服「无技能大类」
		// 语义（官服抓包 n=18 中 7 行 f2=0）。客户端技能加成行按 f2 驱动，f2=0
		// 整行不渲染；只发 f3=0 会渲染出「+0 = 100%」。801.f6 的 312 当前技能
		// 面板仍用 r.skillID，不受影响。
		skillID = 0
	}
	bonuses := proto.Args(proto.S("31"))
	for _, bonus := range r.bonuses {
		bonuses.Items = append(bonuses.Items, wiregen.MustMakeObj("ffjmgigkjdg", map[int]*proto.Value{
			0: proto.F32(float32(bonus.Multiplier)),
			1: proto.Guid(bonus.GUID),
			2: proto.U64(uint64(bonus.XP)),
			3: proto.U32(9),
			4: proto.U32(bonus.Kind),
			5: proto.U32(1),
		}))
	}
	if r.premiumXP > 0 {
		bonuses.Items = append(bonuses.Items, wiregen.MustMakeObj("ffjmgigkjdg", map[int]*proto.Value{
			0: proto.F32(1),
			1: proto.Guid(zeroGUID),
			2: proto.U64(uint64(r.premiumXP)),
			3: proto.U32(9),
			4: proto.U32(4),
		}))
	}
	obj310 := wiregen.MustMakeObj("kegeppimjbm", map[int]*proto.Value{
		0: proto.U64(uint64(r.totalXP)),
		1: proto.U32(uint32(levelsGained)),
		2: proto.U32(uint32(skillID)),
		3: proto.F32(float32(skillGain)),
		4: proto.Null(),
		5: proto.U32(uint32(max(0, r.levelsGained))),
		6: bonuses,
	})
	keep25 := s.buildPending25(f, s.fishingStateForFish(uid, f), s.currentLevel(uid))
	// 鱼卡 f14 必须与 obj310.f0（r.totalXP，含 xp_gain/会员/加成）同口径。
	// buildPending25 传的 f.XP 在这条重放路径上可能是旧值/裸值，这里用结算结果的
	// 权威 totalXP 覆盖 e.XP，保证"+xx经验"提示 == 实际入账经验。
	if r.totalXP > 0 {
		xpForCard := r.totalXP
		if xpForCard > 0xffff {
			xpForCard = 0xffff // f14 是 U16，防溢出回绕
		}
		keep25.Fields[14].Num = ptrU64(uint64(xpForCard))
	}
	// ndiejnnioni.f0..f6 必须按 U32 克重编码；写成 F32 位型会导致客户端显示错误。
	return wiregen.MustMakeObj("ndiejnnioni", map[int]*proto.Value{
		0: proto.U32(uint32(statics[0])),
		1: proto.U32(uint32(statics[1])),
		2: proto.U32(uint32(statics[2])),
		3: proto.U32(uint32(statics[3])),
		4: proto.U32(uint32(f4)),
		5: proto.U32(uint32(statics[5])),
		6: proto.U32(uint32(r.prevBest)),
		7: proto.U64(uint64(releaseXPForCard(s, r.totalXP))),
		8: obj310,
		9: keep25,
	})
}

// fishingEndSettle 处理 14/4 收竿结算；空竿或未刺中时返回空结算 801。
func (s *Server) fishingEndSettle(ctx *Ctx) ([]byte, bool) {
	if !s.requireDB(ctx) {
		return nil, false
	}
	uid := ctx.Sess.Userid
	st := s.fishingStateForRequest(ctx)
	st.finishMu.Lock()
	defer st.finishMu.Unlock()
	st.mu.Lock()
	st.cancelBiteTimerLocked()
	st.CastActive = false
	pending := st.Pending
	hooked := st.Hooked
	rigType := st.RigType
	gearGUID := st.GearGuid
	bait := catchBaitItem(pending, st.Bait)
	// 成就 210「抛掷装备 PVA 棒的钓组」：PVA 棒是挂在钓组上的饵料载荷（品类 30），
	// 不是钓组类型，没法像 206/211 那样近似成 rigType。判据取本杆入水扣料结果，
	// 由 14/7/14/3 的入水扣料写进状态，这里只读。
	pvaLoaded := st.PVAReady
	st.mu.Unlock()
	// 收竿即终局：先把这一竿累计的渔轮磨损落库。
	dbCtx, cancelDB := newDBContext()
	s.settleFightReelWearState(dbCtx, st, uid, "14/4")
	cancelDB()

	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	castProf := s.castDistanceForRig(cctx, uid, gearGUID, rigType)
	hasFish := pending != nil && hooked

	if pending != nil && !hooked {
		// 咬饵≠咬钩（2026-11-16 两阶段模型收敛）：未刺中的鱼从未真正
		// 挂牢，官方对此无播报载体——玩家侧只有饵收回的动画。静默离场。
		ctx.Log.Info("14/4 未刺中收竿：咬饵未咬钩，官方静默",
			"fish", shortGUID(pending.FishGUID), "species", pending.Species)
	}
	settlement := reelInSettlement{
		uid: uid, pending: pending, rigType: rigType, gearGUID: gearGUID, hasFish: hasFish,
	}
	if hasFish && floatRigTypes[rigType] {
		settlement.sandwichBaits = s.sandwichBaitsForCatch(cctx, pending)
	}
	if hasFish {
		if !s.settlePrimaryOnReelIn(ctx, cctx, st, &settlement) {
			return nil, true
		}
	}
	s.settleReelInExtrasAndAwards(ctx, cctx, st, &settlement)
	if hasFish {
		settlement.stats813 = s.buildSettle813(cctx, uid, pending, settlement.res, settlement.extraResults...)
		cat := settlement.res.skillID
		effects, _ := s.effectiveFishingSkills(cctx, uid)
		settlement.skill312 = s.skillCategory312(cat, effects)
		gain := settlement.res.freshSkillGain(settlement.extraResults...)
		settlement.refreshSkills = s.sharedSkillUnlockedByGain(cat, effects, gain)
	}

	// 801 即使空竿也返回完整对象，f0/f6/f7 为 null。
	f0 := proto.Null()
	if hasFish {
		f0 = proto.Args(proto.S("174"), settlement.stats813)
	}
	f6 := proto.Null()
	if hasFish && settlement.skill312 != nil {
		f6 = proto.Args(proto.S("121"), settlement.skill312)
	}
	f7 := proto.Null()
	if hasFish && settlement.profileTree != nil {
		f7 = settlement.profileTree
	}
	grants := s.buildReelInGrants(ctx, cctx, &settlement)
	if grants == nil {
		return nil, true
	}
	giftRows := s.buildReelInGiftRows(ctx, cctx, &settlement)
	obj801, err := wiregen.MakeObj("caagocpofin", map[int]*proto.Value{
		0:  f0,
		1:  proto.U32(proto.F32Bits(float32(castProf.DistanceM))),
		2:  proto.U32(f32Const801F2),
		3:  s.build5003FromStates(settlement.qualChanges, s.buildSeason5012()),
		4:  giftRows,
		5:  proto.Null(),
		6:  f6,
		7:  f7,
		8:  grants,
		9:  proto.Args(proto.S("61")),
		10: proto.Null(),
	})
	if err != nil {
		return nil, false
	}
	body, err := proto.EncodeValue(obj801, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}

	s.pushReelInProgress(ctx, &settlement)
	s.evaluateReelInAchievements(ctx, cctx, &settlement, castProf, bait, pvaLoaded)
	s.syncReelInRewards(ctx, cctx, &settlement)
	s.reloadReelInBait(ctx, cctx, uid, gearGUID)
	return body, true
}

// reelInSettlement 保存本杆快照和各阶段结果，供 801 和响应后的推送共用。
type reelInSettlement struct {
	uid      int64
	pending  *RolledFish
	rigType  int64
	gearGUID string
	hasFish  bool

	res           *settleXpResult
	stats813      *proto.Value
	profileTree   *proto.Value
	skill312      *proto.Value
	refreshSkills bool
	sandwichBaits bool
	qualChanges   map[int64]store.QualificationState
	extraResults  []*settleXpResult
	qualCups      []*store.Item
	stageGifts    []*store.Item
	extraGifts    []*store.Item
	cardGUIDs     []string
}

func (s *Server) settlePrimaryOnReelIn(ctx *Ctx, cctx context.Context, st *FishState, r *reelInSettlement) bool {
	uid, pending, rigType, gearGUID := r.uid, r.pending, r.rigType, r.gearGUID
	// 扣饵在搏鱼终局执行：客户端发 14/4 时已离开搏鱼态，此时扣饵推送
	// （4/21 + 竿树重建 4/22）不会再打断搏鱼 ctor。与 14/12/14/5/14/6
	// 共享 txn(uid,'bait_bite',FishGUID) 幂等键（specs/changes/bait-consume-fight-end）。
	if err := s.consumeHookedBait(ctx.Sess, pending, gearGUID); err != nil {
		ctx.Log.Warn("收竿结算鱼饵扣减失败", "fish", pending.FishGUID, "err", err)
	}
	// 资格事件在结算前用咬钩快照装配；判定与经验/回执在同一事务提交。
	// 达标当尾的结算响应即带完成（增量下发），重放从回执还原同一增量。
	ev := s.qualificationEventForCatch(cctx, pending, rigType)
	res, qualChanges := s.settleCatchXPWithQualifications(cctx, uid, pending, rigType, &ev)
	if res == nil {
		ctx.ReplyFailure("System.IO.IOException", "钓获结算未能保存，请重试")
		return false
	}
	r.res, r.qualChanges = res, qualChanges
	// 钓获磨损（拟饵、浮漂）在结算事务里只写了库：客户端手里的耐久还是上一份
	// 物品快照，磨穿那一刻它自己不知道，会继续发 14/1/14/2（issue #1015
	// 「只有大退才认」）。这里补推刚磨过的拟饵新树——和扣饵同一个窗口
	// （14/4 已离开搏鱼态），只推物品子树，不重建竿线全量树。
	// 注意：客户端游戏内并不显示拟饵损坏（无 HUD 提示、不弹通知），推送只是
	// 让耐久显示值与服务端一致，别指望它替玩家报警。
	if lure := s.mountedLureGUID(cctx, gearGUID); lure != "" {
		ctx.Sess.Push4_22ItemGUIDs([]string{lure})
	}
	r.profileTree, _ = s.BuildProfile307W(cctx, uid, s.profileClockBase(cctx, uid))
	st.mu.Lock()
	st.LastSkill = res.skillID
	st.mu.Unlock()
	// 奖杯/蓝冠与破纪录经聊天频道播报；普通鱼由结算卡展示。
	if !res.replayed {
		s.notifyFishLanded(ctx.Sess, pending, res.isRecord)
	}
	return true
}

func (s *Server) settleReelInExtrasAndAwards(ctx *Ctx, cctx context.Context, st *FishState, r *reelInSettlement) {
	uid, rigType, gearGUID := r.uid, r.rigType, r.gearGUID
	hasFish, res, qualChanges := r.hasFish, r.res, r.qualChanges
	// 多钩：客户端把 14/4 当成"本杆结束"（收竿后立刻重新抛投），所以本杆
	// 其余的鱼不能在收竿之后再接管，必须在这里一并结算；入护/放生跟着玩家
	// 对主鱼的同一个 14/5/14/6 选择走（见 FishState.Batch）。
	// 额外鱼的结算结果要并进 801 的奖励列表与结算后的推送，否则升级礼物、
	// 交易卡、稀有鱼奖座只入库不告知玩家。
	var extraResults []*settleXpResult
	if hasFish {
		_, extraResults = s.settleExtraOnReelIn(ctx.Sess, cctx, uid, st, rigType)
	} else if dropped := dropExtraFish(st); dropped > 0 {
		// 主鱼咬钩未刺中就收竿：本杆没有有效渔获，额外鱼同样按脱落处理，
		// 不能留到 14/5 被当成"入护"结掉。
		ctx.Log.Info("14/4 未刺中收竿：额外鱼一并脱落", "rod", shortGUID(gearGUID), "条数", dropped)
	}
	// 同一任务的后续鱼包含累计进度，覆盖主鱼的旧值后一次下发。
	for _, extra := range extraResults {
		for id, state := range extra.qualChanges {
			if qualChanges == nil {
				qualChanges = make(map[int64]store.QualificationState)
			}
			qualChanges[id] = state
		}
	}
	if hasFish && len(qualChanges) > 0 {
		// 最后一项也可能由额外鱼完成；所有鱼结算后巡检，发杯仍按 kv 幂等。
		r.qualCups = s.ensureQualificationCups(cctx, uid)
		if !res.replayed {
			r.stageGifts = s.ensureEventStageGifts(cctx, uid)
		}
	}
	r.extraResults, r.qualChanges = extraResults, qualChanges
}

// buildReelInGrants 构造 801.f8，返回 nil 表示已回复卡片错误。
func (s *Server) buildReelInGrants(ctx *Ctx, cctx context.Context, r *reelInSettlement) *proto.Value {
	uid, hasFish, res := r.uid, r.hasFish, r.res
	extraResults, qualCups, stageGifts := r.extraResults, r.qualCups, r.stageGifts
	// 801 继承的 f8 是本次获得的物品。仅发送 4/22 不会把物品加入钓获结果的
	// 奖励列表；重放已入册的卡片也不能把它移回散卡库存。
	// 升级礼物与钓获卡片同列：礼物行来自结算直发（非重放才有）。
	// 多钩额外鱼的奖励（升级礼物 / 交易卡 / 稀有鱼奖座）由 14/4 一并结算，
	// 但它们的 801 行与 4/22 推送同样要补，否则物品只入库、玩家看不到。
	extraGifts := extraSettleGifts(extraResults)
	grants := proto.Args(proto.S("61"))
	if hasFish && res != nil {
		for _, row := range res.allGiftItems() {
			if row == nil {
				continue
			}
			if tree, terr := s.ItemToTree(cctx, row); terr == nil {
				grants.Items = append(grants.Items, tree)
			}
		}
	}
	for _, row := range extraGifts {
		if row == nil {
			continue
		}
		if tree, terr := s.ItemToTree(cctx, row); terr == nil {
			grants.Items = append(grants.Items, tree)
		}
	}
	for _, row := range qualCups {
		if tree, terr := s.awardItemTree(cctx, row); terr == nil {
			grants.Items = append(grants.Items, tree)
		}
	}
	for _, row := range stageGifts {
		if tree, terr := s.ItemToTree(cctx, row); terr == nil {
			grants.Items = append(grants.Items, tree)
		}
	}
	cardGUIDs := []string{}
	if hasFish && res != nil {
		cardGUIDs = append(cardGUIDs, res.droppedCardGUID)
	}
	cardGUIDs = append(cardGUIDs, extraDroppedCards(extraResults)...)
	for _, cardGUID := range cardGUIDs {
		if cardGUID == "" {
			continue
		}
		card, err := s.DB.GetItemByGUID(cctx, cardGUID)
		if err != nil {
			ctx.ReplyFailure("System.IO.IOException", "钓获卡片未能读取，请重试")
			return nil
		}
		if card.UID == uid && card.Container == tradingCardContainer {
			tree, err := s.ItemToTree(cctx, card)
			if err != nil {
				ctx.ReplyFailure("System.IO.IOException", "钓获卡片未能显示，请重试")
				return nil
			}
			grants.Items = append(grants.Items, tree)
		}
	}
	r.extraGifts, r.cardGUIDs = extraGifts, cardGUIDs
	return grants
}

func (s *Server) buildReelInGiftRows(ctx *Ctx, cctx context.Context, r *reelInSettlement) *proto.Value {
	uid, hasFish, res := r.uid, r.hasFish, r.res
	extraResults, qualCups, stageGifts := r.extraResults, r.qualCups, r.stageGifts
	// 礼物行：801.f4 = 811 数组（args 173）。升级礼物 / 稀有鱼 / 水域奖杯走 giftRows811
	// 的 gift811Line；分支杯自带 f4=14 投影，用 qualificationGiftLine 单独构造后作为额外
	// 的 811 元素追加到同一个数组。客户端 GameResult 按来源码各渲染礼物卡；无礼物保持
	// null（官服未升级样本形态）。
	giftRows := proto.Null()
	if hasFish && res != nil {
		lines := make([]gift811Line, 0, 4)
		if len(res.giftItems) > 0 {
			lines = append(lines, gift811Line{source: giftSourceNewLevel, param: res.newLevel, items: res.giftItems})
		}
		// 稀有鱼 / 超级稀有鱼各一行：客户端按来源码画卡，同一次结算两族都跨档时
		// 是两张卡（各自带「条数」参数），不能合并——合并后第二族就拿不到自己的
		// 鱼种数，卡片说明会显示成另一族的进度。
		if len(res.rarityGifts) > 0 {
			lines = append(lines, gift811Line{source: giftSourceTrophyCountReached,
				param: res.raritySpeciesCount, items: res.rarityGifts})
		}
		if len(res.superRarityGifts) > 0 {
			lines = append(lines, gift811Line{source: giftSourceTrophyCountReached,
				param: res.superRaritySpeciesCount, items: res.superRarityGifts})
		}
		// 水域奖杯：文案「捕获了该水域的所有稀有鱼」，没有占位参数（f1 留 1 而非 0，
		// 避免被当成「无参数行」跳过）。
		if len(res.waterwayGifts) > 0 {
			lines = append(lines, gift811Line{source: giftSourceTrophyTableCollected,
				param: 1, items: res.waterwayGifts})
		}
		// 实机校准开关（默认关）：把 sources 里每个码都挂一行，让玩家钓任意一尾
		// 就能在结算界面同时看到多张卡，用来确定「捕获了数条稀有鱼」到底是几号。
		if dbg := s.debugGiftRows(cctx, uid); len(dbg) > 0 {
			lines = append(lines, dbg...)
			ctx.Log.Info("801.f4 附带调试礼物行", "uid", uid, "rows", len(dbg))
		}
		// 多钩额外鱼在同一杆里升级/跨奖座档时，卡也得弹出来：同源合并成一行，
		// 参数取最大值，避免一杆弹出多张同源卡。
		lines = append(lines, extraGift811Lines(extraResults)...)
		if len(lines) > 0 {
			if rows, rerr := s.giftRows811(cctx, lines); rerr != nil {
				ctx.Log.Warn("礼物行构造失败（801.f4 置空）", "err", rerr)
			} else {
				giftRows = rows
			}
		}
		// 分支杯：自带 f4=14 的裸 811 行，追加到同一个 args(811)，不替换上面各行。
		if len(qualCups) > 0 {
			if line, lerr := s.qualificationGiftLine(cctx, qualCups); lerr != nil {
				ctx.Log.Warn("资格奖杯礼物行构造失败", "err", lerr)
			} else if line != nil {
				giftRows = append811Row(giftRows, line)
			}
		}
		// 阶段礼物：普通商品走正常物品树，不能使用分支奖杯的 f4=14 奖赏投影。
		if len(stageGifts) > 0 {
			if line, lerr := s.giftRows811(cctx, []gift811Line{{
				source: giftSourceGameEvent,
				param:  1,
				items:  stageGifts,
			}}); lerr != nil {
				ctx.Log.Warn("阶段礼物礼物行构造失败", "err", lerr)
			} else if line != nil && line.Kind != proto.KindNull {
				// giftRows811 已经返回 args(173) 容器；合并容器元素，不能
				// 把整个 args(173) 再作为一个 811 元素嵌进去。
				giftRows = append811Rows(giftRows, line)
			}
		}
	}
	return giftRows
}

func (s *Server) pushReelInProgress(ctx *Ctx, r *reelInSettlement) {
	hasFish, res, extraResults := r.hasFish, r.res, r.extraResults
	// Announce one final level for the whole catch batch, including extra hooks.
	if hasFish && res != nil {
		var level int64
		fresh, leveledUp := false, false
		for _, result := range append([]*settleXpResult{res}, extraResults...) {
			if result == nil || result.replayed {
				continue
			}
			fresh = true
			leveledUp = leveledUp || result.levelsGained > 0
			level = max(level, result.newLevel)
		}
		if leveledUp {
			ctx.Sess.Push2_6(max(1, level-1))
			ctx.Sess.pushLevelUpChat(level)
		} else if r.refreshSkills {
			ctx.AfterResponse(func() { ctx.Sess.Push2_4SkillTree("跨钓法技能解锁") })
		}
		if fresh {
			ctx.Sess.Push2_1()
		}
	}
}

func (s *Server) evaluateReelInAchievements(ctx *Ctx, cctx context.Context, r *reelInSettlement, castProf castDistanceProfile, bait string, pvaLoaded bool) {
	uid, pending, rigType := r.uid, r.pending, r.rigType
	hasFish, res := r.hasFish, r.res
	// 上鱼事件交给成就规则判断一次；2/8 弹窗排在 801 应答之后。
	// 连续上鱼数只有真正结算（非回执重放）才算一条；中断已在计数器写入处清零。
	if hasFish {
		// 竿型/轮型只认本杆解析成功的装备：竿 GUID 无效时 castDistanceForRig 会回退
		// 到背包里的任意一支竿算投距，那支竿不是玩家这一杆的竿，不能拿它判成就。
		var achRodType, achReelType int64
		if castProf.RodParsed {
			achRodType, achReelType = castProf.RodType, castProf.ReelType
		}
		var streak int64
		var streakErr error
		if res != nil && !res.replayed {
			streak, streakErr = s.bumpCatchStreak(uid)
		} else {
			streak, streakErr = s.catchStreakCount(cctx, uid)
		}
		if streakErr != nil {
			// 读取/累加故障不能当成 0 或沿用旧值判定，否则会静默漏判或误判 904。
			ctx.Log.Warn("连续上鱼计数读取失败，跳过成就判定", "uid", uid, "err", streakErr)
		} else {
			// 901-903 的已用钓组集合：上鱼成功路径落库本杆钓组类型，再读回
			// 全量集合装配事件（Check 不查库）。回执重放不重复记一条集合。
			if !res.replayed {
				s.recordRigUsed(cctx, uid, rigType)
			}
			usedRigs := s.usedRigTypes(cctx, uid)
			// 106/108 浮钓技能解锁型能力：浮钓族钓组上，按本次竿上的饵/浮漂判。
			var achFloatMastery float64
			achFloatMastery, _ = s.DB.GetSkillPoints(cctx, uid, 1) // cat=1 浮钓
			sandwich, glowBobber := false, false
			if floatRigTypes[rigType] {
				sandwich = r.sandwichBaits
				glowBobber = s.rodGlowBobber(cctx, r.gearGUID)
			}
			s.evaluateAchievements(ctx, achievementEvent{
				Kind: evFishLanded, WeightG: pending.WeightG, RigType: rigType, Bait: bait,
				RodType: achRodType, ReelType: achReelType,
				Streak: streak, PVALoaded: pvaLoaded, UsedRigs: usedRigs,
				FloatMastery: achFloatMastery, SandwichBaits: sandwich, GlowBobber: glowBobber,
			})
		}
	}
}

func (s *Server) syncReelInRewards(ctx *Ctx, cctx context.Context, r *reelInSettlement) {
	uid, hasFish, res := r.uid, r.hasFish, r.res
	cardGUIDs, extraGifts := r.cardGUIDs, r.extraGifts
	qualCups, stageGifts := r.qualCups, r.stageGifts
	for _, cardGUID := range cardGUIDs {
		if cardGUID == "" {
			continue
		}
		if card, err := s.DB.GetItemByGUID(cctx, cardGUID); err == nil && card.UID == uid && card.Container == tradingCardContainer {
			// 单条 4/22 增量不足以刷新开着的卡牌列表（upsert 不替换本地已有
			// 物品、视图重建滞后一代，2026-11-08 实机）：改走收藏册全量先删
			// 后推两代重同步（见 trading_card_sync.go）。主鱼与额外鱼同一杆
			// 都掉卡时只需要重同步一次。
			sess := ctx.Sess
			ctx.AfterResponse(func() { s.resyncTradingCardsTwice(sess, uid) })
			break
		}
	}
	// 礼物 4/22 与卡片同步：801 响应发送后再更新背包缓存，避免与结算快照竞态。
	if hasFish && res != nil {
		gifts := append(res.allGiftItems(), extraGifts...)
		if len(gifts) > 0 {
			ctx.AfterResponse(func() {
				for _, row := range gifts {
					if row != nil {
						s.pushItemUpdate(uid, row)
					}
				}
			})
		}
	}
	if len(qualCups) > 0 {
		cups := qualCups
		ctx.AfterResponse(func() {
			for _, row := range cups {
				s.pushAwardUpdate(uid, row)
			}
		})
	}
	if len(stageGifts) > 0 {
		gifts := stageGifts
		ctx.AfterResponse(func() {
			for _, row := range gifts {
				s.pushItemUpdate(uid, row)
			}
		})
	}
}

func (s *Server) reloadReelInBait(ctx *Ctx, cctx context.Context, uid int64, gearGUID string) {
	// 收竿时补挂同种库存，供客户端校验下一次抛竿；搏鱼中不补挂。
	// 补挂后的钓组和背包数量在收竿、入护或放生响应发送后同步，避免结算覆盖数量更新。
	if gearGUID != "" {
		if change, rerr := s.reloadBaitForCast(cctx, uid, gearGUID); rerr != nil {
			ctx.Log.Warn("收竿后补饵失败", "rod", shortGUID(gearGUID), "err", rerr)
		} else {
			ctx.Sess.finishCastSupplies(cctx, gearGUID, &change)
			if len(change.Updated) > 0 || len(change.Removed) > 0 {
				sess := ctx.Sess
				ctx.AfterResponse(func() { sess.pushBaitChange(change) })
			}
			// 水中扣饵的竿树可能已被客户端缓存。没有备用饵时也要在
			// 收竿后发更高版本的实际钓组，让 HUD 清掉旧饵图标。
			if change.unfilledHook && !containsGUID(change.Updated, gearGUID) {
				s.pushRodModelRefresh(ctx, gearGUID)
			}
		}
	}
}
