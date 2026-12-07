package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// 装备型号属性覆盖的读写。
//
// 覆盖值落在 main.item_attr_override，由 item_def 的 TEMP 视图合并进 attrs_json
// （见 staticdb.go 的 itemDefViewSQL）。这里只负责把补丁写干净：视图拒绝不了
// 一条坏补丁，所以校验必须在这唯一写入口完成，宁可报错也不要让全库 item_def
// 查询失败。

// ItemAttrOverride 是一条型号覆盖。
type ItemAttrOverride struct {
	ItemID     string  `json:"item_id"`
	AttrsPatch string  `json:"attrs_patch"`
	Note       string  `json:"note"`
	UpdatedBy  string  `json:"updated_by"`
	UpdatedTs  float64 `json:"updated_ts"`
}

// ErrItemNotFound 表示型号不在静态目录里，覆盖无处生效。
var ErrItemNotFound = errors.New("装备型号不存在")

// SetItemAttrOverride 写入一个型号的覆盖补丁。
//
// 校验四件事：型号存在、补丁是 JSON 对象、每个键都已在该型号的静态 attrs 里
// 出现且类型相容、数值键是非负整数位型。attrs_json 的浮点量以 U32 承载 F32
// 位型，把 80.07 直接写进去会被当成位型解析成 1e-43，所以入口就挡住小数。
// 补丁为空或每键都等于静态值时等价于清除覆盖。
func (d *DB) SetItemAttrOverride(ctx context.Context, itemID, patchJSON, note, updatedBy string) error {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ErrItemNotFound
	}
	patch, err := parseAttrPatch(patchJSON)
	if err != nil {
		return err
	}
	if len(patch) == 0 {
		return d.DeleteItemAttrOverride(ctx, itemID)
	}
	staticAttrs, err := d.StaticItemAttrs(ctx, itemID)
	if err != nil {
		return err
	}
	if err := validateAttrPatch(patch, staticAttrs); err != nil {
		return err
	}
	// 只留下真正与静态定义不同的键：界面会把每个输入框的当前值一起提交回来，若照单
	// 全存，等于把这一批静态原值冻在覆盖里——将来换发布包时它们会盖住新版数据，界面
	// 还会显示一个什么都没改的"已调整"。
	patch = filterChangedAttrs(patch, staticAttrs)
	if len(patch) == 0 {
		return d.DeleteItemAttrOverride(ctx, itemID)
	}
	packed, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	_, err = d.SQL.ExecContext(ctx, `
		INSERT INTO item_attr_override(item_id,attrs_patch,note,updated_ts,updated_by)
		VALUES(?,?,?,?,?)
		ON CONFLICT(item_id) DO UPDATE SET
			attrs_patch=excluded.attrs_patch, note=excluded.note,
			updated_ts=excluded.updated_ts, updated_by=excluded.updated_by`,
		itemID, string(packed), strings.TrimSpace(note), float64(time.Now().UnixNano())/1e9, updatedBy)
	return err
}

// MergeItemAttrOverride 只更新补丁里点名的键，保留该型号已有的其它覆盖。
//
// 必须合并而不是整列替换：属性面板和赠送技能编辑各写 attrs_patch 的一部分，若按调用方
// 给的内容整列覆盖，保存技能就会抹掉已改的强度、改强度又会抹掉已加的技能赠送。
func (d *DB) MergeItemAttrOverride(ctx context.Context, itemID, patchJSON, note, updatedBy string) error {
	var incoming map[string]any
	if err := json.Unmarshal([]byte(patchJSON), &incoming); err != nil {
		return fmt.Errorf("属性补丁不是 JSON 对象: %w", err)
	}
	existing, err := d.GetItemAttrOverride(ctx, itemID)
	if err != nil {
		return err
	}
	merged := incoming
	if existing != nil && len(existing.AttrsPatch) > 0 {
		base := map[string]any{}
		if err := json.Unmarshal([]byte(existing.AttrsPatch), &base); err == nil {
			mergeAttrMaps(base, incoming)
			merged = base
		}
	}
	packed, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	return d.SetItemAttrOverride(ctx, itemID, string(packed), note, updatedBy)
}

// mergeAttrMaps 把 src 合进 dst；嵌套对象递归合并，数组与标量整体替换。
func mergeAttrMaps(dst, src map[string]any) {
	for k, v := range src {
		if sub, ok := v.(map[string]any); ok {
			if cur, ok := dst[k].(map[string]any); ok {
				mergeAttrMaps(cur, sub)
				continue
			}
		}
		dst[k] = v
	}
}

// DeleteItemAttrOverride 清掉一个型号的覆盖，使其回到静态定义。
func (d *DB) DeleteItemAttrOverride(ctx context.Context, itemID string) error {
	_, err := d.SQL.ExecContext(ctx,
		`DELETE FROM item_attr_override WHERE item_id=?`, strings.TrimSpace(itemID))
	return err
}

// GetItemAttrOverride 取单个型号的覆盖，未覆盖时返回 nil。
func (d *DB) GetItemAttrOverride(ctx context.Context, itemID string) (*ItemAttrOverride, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT item_id, attrs_patch, note, updated_by, updated_ts
		FROM item_attr_override WHERE item_id=?`, strings.TrimSpace(itemID))
	return scanItemAttrOverride(row)
}

// ListItemAttrOverrides 列出所有生效的型号覆盖。
func (d *DB) ListItemAttrOverrides(ctx context.Context) ([]*ItemAttrOverride, error) {
	rows, err := d.SQL.QueryContext(ctx, `
		SELECT item_id, attrs_patch, note, updated_by, updated_ts
		FROM item_attr_override ORDER BY updated_ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*ItemAttrOverride, 0)
	for rows.Next() {
		v := &ItemAttrOverride{}
		if err := rows.Scan(&v.ItemID, &v.AttrsPatch, &v.Note, &v.UpdatedBy, &v.UpdatedTs); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanItemAttrOverride(row rowScanner) (*ItemAttrOverride, error) {
	v := &ItemAttrOverride{}
	err := row.Scan(&v.ItemID, &v.AttrsPatch, &v.Note, &v.UpdatedBy, &v.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// ListItemInstancesByItemID 列出全服范围内该型号的装备实例，含装配在钓组上的
// （container='rig'）和放在屋里的。型号属性变更要落到玩家手上那一件，不能只挑
// 背包。
func (d *DB) ListItemInstancesByItemID(ctx context.Context, itemID string) ([]*Item, error) {
	rows, err := d.SQL.QueryContext(ctx,
		`SELECT `+itemCols+` FROM item WHERE item_id=? ORDER BY uid, guid`, strings.TrimSpace(itemID))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*Item, 0)
	for rows.Next() {
		it := &Item{}
		if err := rows.Scan(&it.GUID, &it.UID, &it.ItemID, &it.NumericID, &it.WireClass,
			&it.TypeID, &it.Container, &it.Slot, &it.RigGUID, &it.Qty, &it.BuyPrice,
			&it.FieldsJSON, &it.Durability, &it.Workmanship, &it.CreatedTS); err != nil {
			return nil, err
		}
		out = append(out, it)
	}
	return out, rows.Err()
}

// staticSchema 给出静态原值所在的 schema：挂载了静态库就是 static，否则 seed 导入
// 的 main 副本即同一份数据。
func (d *DB) staticSchema() string {
	if d.static != nil {
		return "static"
	}
	return "main"
}

// StaticItemAttrs 读取型号的静态原始属性（未叠加覆盖）。
//
// 不能用未限定的 item_def：那是视图，返回的已经是合并值，拿不到"改之前是多少"。
// 运行时静态原值在挂载的 static 库里；不挂静态库的 seed/测试路径下，main.item_def
// 的兼容副本就是同一份数据。schema 名由代码常量决定，不接受外部输入。
func (d *DB) StaticItemAttrs(ctx context.Context, itemID string) (map[string]any, error) {
	schema := d.staticSchema()
	var raw string
	err := d.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(attrs_json,'') FROM `+schema+`.item_def WHERE item_id=?`, itemID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrItemNotFound
	}
	if err != nil {
		return nil, err
	}
	attrs := map[string]any{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
			return nil, fmt.Errorf("解析 %s 的静态属性: %w", itemID, err)
		}
	}
	return attrs, nil
}

// parseAttrPatch 解析属性补丁，空串与空对象都归一成 nil。
func parseAttrPatch(patchJSON string) (map[string]any, error) {
	trimmed := strings.TrimSpace(patchJSON)
	if trimmed == "" || trimmed == "{}" {
		return nil, nil
	}
	var attrs map[string]any
	if err := json.Unmarshal([]byte(trimmed), &attrs); err != nil {
		return nil, fmt.Errorf("属性补丁不是 JSON 对象: %w", err)
	}
	return attrs, nil
}

// validateAttrPatch 要求每个键都在静态属性里已存在且标量类型一致。
//
// 允许嵌套对象：渔轮的刹车在 mlfjkaoicdn.omghfmdfjpc、传动比在
// oiaplokhcii.dpgbopbanal，竿的坯料参数也在子对象里。json_patch 是深合并，只写
// 到的那个子键不会把同层的其他子键带跑。
//
// 只允许改已有的键、不允许新增：客户端按 wire 类的字段表读对象，静态定义里没有
// 的键落不到任何字段上，写了不生效却会在后台显示成"已覆盖"。
func validateAttrPatch(patch, staticAttrs map[string]any) error {
	for key, want := range patch {
		have, ok := staticAttrs[key]
		if !ok {
			return fmt.Errorf("属性 %s 不在该型号的静态定义里，改了也不会生效", key)
		}
		if err := validateAttrValue(key, want, have); err != nil {
			return err
		}
	}
	return nil
}

func validateAttrValue(key string, want, have any) error {
	switch w := want.(type) {
	case map[string]any:
		h, ok := have.(map[string]any)
		if !ok {
			return fmt.Errorf("属性 %s 不是子部件配置，不能按对象覆盖（当前是 %v）", key, have)
		}
		for sub, subWant := range w {
			subHave, exists := h[sub]
			if !exists {
				return fmt.Errorf("属性 %s.%s 不在该型号的静态定义里，改了也不会生效", key, sub)
			}
			if err := validateAttrValue(key+"."+sub, subWant, subHave); err != nil {
				return err
			}
		}
		return nil
	case nil:
		if have != nil {
			return fmt.Errorf("属性 %s 原本是数值，不能改成 null", key)
		}
	case bool:
		if _, ok := have.(bool); !ok {
			return fmt.Errorf("属性 %s 不是布尔值，当前是 %v", key, have)
		}
	case string:
		if _, ok := have.(string); !ok {
			return fmt.Errorf("属性 %s 不是文本，当前是 %v", key, have)
		}
	case []any:
		// 数组只允许整体替换。数组项由调用方按定义形态构造，这里只保证结构是列表。
		// 出厂值可能是 null（部分竿没有赠送技能/加成数组，如 Versus JF70MH）：
		// 配置表 f27 槽位仍然存在，gear_config_patch 能整段重建，所以允许从空新增，
		// 否则这些竿永远改不了。
		if have == nil {
			return nil
		}
		if _, ok := have.([]any); !ok {
			return fmt.Errorf("属性 %s 不是列表，当前是 %v", key, have)
		}
	case float64:
		if _, ok := have.(float64); !ok {
			return fmt.Errorf("属性 %s 不是数值，当前是 %v", key, have)
		}
		if math.IsNaN(w) || math.IsInf(w, 0) || w < 0 || w > math.MaxUint32 || math.Trunc(w) != w {
			return fmt.Errorf("属性 %s 要填整数位型（1117791530 表示 80.07），收到 %v", key, w)
		}
	default:
		return fmt.Errorf("属性 %s 只支持数值、文本、布尔和子部件配置", key)
	}
	return nil
}

// filterChangedAttrs 递归剔除与静态定义一致的键。子部件配置里只要有一个子键真的变了，
// 就只带那个子键下去，其余保持由 json_patch 沿用原值。
func filterChangedAttrs(patch, staticAttrs map[string]any) map[string]any {
	out := make(map[string]any, len(patch))
	for key, want := range patch {
		have, exists := staticAttrs[key]
		if !exists || !sameAttrValue(want, have) {
			out[key] = want
			continue
		}
		wm, wIsMap := want.(map[string]any)
		hm, hIsMap := have.(map[string]any)
		if wIsMap && hIsMap {
			if sub := filterChangedAttrs(wm, hm); len(sub) > 0 {
				out[key] = sub
			}
		}
	}
	return out
}

func sameAttrValue(a, b any) bool {
	al, aIsList := a.([]any)
	bl, bIsList := b.([]any)
	if aIsList || bIsList {
		if !aIsList || !bIsList || len(al) != len(bl) {
			return false
		}
		for i := range al {
			if !sameAttrValue(al[i], bl[i]) {
				return false
			}
		}
		return true
	}
	am, aIsMap := a.(map[string]any)
	bm, bIsMap := b.(map[string]any)
	if aIsMap || bIsMap {
		if !aIsMap || !bIsMap || len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			if !sameAttrValue(v, bm[k]) {
				return false
			}
		}
		return true
	}
	af, aok := a.(float64)
	bf, bok := b.(float64)
	if aok && bok {
		return af == bf
	}
	return a == b
}

// ItemAttrs 读取型号当前生效的属性（已叠加覆盖）。
//
// 走未限定的 item_def，也就是服务端下发与结算用的同一份数据；与 StaticItemAttrs
// 成对，后台据此并列显示"原值 / 现值"。
func (d *DB) ItemAttrs(ctx context.Context, itemID string) (map[string]any, error) {
	var raw string
	err := d.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(attrs_json,'{}') FROM item_def WHERE item_id=?`, itemID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrItemNotFound
	}
	if err != nil {
		return nil, err
	}
	attrs := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &attrs); err != nil {
		return nil, fmt.Errorf("解析 %s 的生效属性: %w", itemID, err)
	}
	return attrs, nil
}

// GearSkillEffect 是一个 gate 槽位上的技能加成，含官方值与覆盖后的生效值。
type GearSkillEffect struct {
	NodeID      int64   `json:"node_id"`
	CatID       int64   `json:"cat_id"`
	EffectKey   string  `json:"effect_key"`
	OfficialPct float64 `json:"official_pct"`
	CurrentPct  float64 `json:"current_pct"`
	OfficialMax int64   `json:"official_max"`
	CurrentMax  int64   `json:"current_max"`
	UnlockPct   float64 `json:"unlock_pct"`
	Enabled     bool    `json:"enabled"`
	Overridden  bool    `json:"overridden"`
}

// ListGearSkillEffects 按竿型／轮型列出该槽位的技能。
//
// 生效值与 learnedCastSkillPct 用的是同一套 COALESCE 顺序（覆盖 > 种子 > skill_def），
// 后台显示的和游戏里算的不会分成两个数。
func (d *DB) ListGearSkillEffects(ctx context.Context, gateKind string, gateType int64) ([]*GearSkillEffect, error) {
	rows, err := d.SQL.QueryContext(ctx,
		// 未限定 skill_def 走视图 = 覆盖后的生效值；<schema>.skill_def 是官方原值。
		// 两列并列读出来，界面才能同时显示"官方 / 现在"。
		`SELECT d.node_id, d.cat_id, d.effect_key, d.per_level_pct,
		       COALESCE(ov.per_level_pct, d.per_level_pct),
		       COALESCE(osd.max_level, 0), COALESCE(sd.max_level, 0),
		       COALESCE(sd.unlock_pct, 0), COALESCE(sd.enabled, 0),
		       (ov.node_id IS NOT NULL)
		FROM skill_cast_effect_def d
		LEFT JOIN skill_effect_override ov ON ov.node_id = d.node_id
		LEFT JOIN `+d.staticSchema()+`.skill_def osd ON osd.cat_id = d.cat_id AND osd.node_id = d.node_id
		LEFT JOIN skill_def sd ON sd.cat_id = d.cat_id AND sd.node_id = d.node_id
		WHERE d.gate_kind=? AND d.gate_type=?
		ORDER BY d.cat_id, d.node_id`, gateKind, gateType)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*GearSkillEffect, 0)
	for rows.Next() {
		v := &GearSkillEffect{}
		var enabled, overridden int64
		if err := rows.Scan(&v.NodeID, &v.CatID, &v.EffectKey, &v.OfficialPct, &v.CurrentPct,
			&v.OfficialMax, &v.CurrentMax, &v.UnlockPct, &enabled, &overridden); err != nil {
			return nil, err
		}
		v.Enabled = enabled != 0
		v.Overridden = overridden != 0
		out = append(out, v)
	}
	return out, rows.Err()
}

// ---- 技能效果覆盖 ----

// SkillEffectOverride 是一个技能节点的加成覆盖。nil 表示沿用官方数值。
//
// 单独一张表的原因：skill_cast_effect_def 每次启动会被内置种子重写，skill_def 又是
// 只读静态表。接在唯一读取口 learnedCastSkillPct 上。
type SkillEffectOverride struct {
	NodeID      int64    `json:"node_id"`
	PerLevelPct *float64 `json:"per_level_pct"`
	MaxLevel    *int64   `json:"max_level"`
	UnlockPct   *float64 `json:"unlock_pct"`
	Enabled     *bool    `json:"enabled"`
	Note        string   `json:"note"`
	UpdatedBy   string   `json:"updated_by"`
	UpdatedTs   float64  `json:"updated_ts"`
}

// SkillEffectPatch 是一次技能覆盖写入；nil 的字段沿用官方值。全为 nil 表示清除覆盖。
type SkillEffectPatch struct {
	PerLevelPct *float64
	MaxLevel    *float64
	UnlockPct   *float64
	Enabled     *bool
}

// SetSkillEffectOverride 写入技能覆盖；四项都留空即清除。
func (d *DB) SetSkillEffectOverride(ctx context.Context, nodeID int64, patch SkillEffectPatch, note, updatedBy string) error {
	if nodeID <= 0 {
		return fmt.Errorf("技能节点号无效: %d", nodeID)
	}
	if err := validateOptionalPct(patch.PerLevelPct, 500, "每级加成", "百分比"); err != nil {
		return err
	}
	if err := validateOptionalPct(patch.UnlockPct, 100, "解锁要求", "熟练度百分比"); err != nil {
		return err
	}
	if patch.MaxLevel != nil {
		v := *patch.MaxLevel
		if math.IsNaN(v) || v < 0 || v > 50 || math.Trunc(v) != v {
			return fmt.Errorf("可点等级要填 0–50 之间的整数，收到 %v", v)
		}
	}
	// 与官方值相同的项一律不落覆盖：界面会把每一项都提交回来，照单全存等于把这一批
	// 官方数值冻进覆盖表，将来技能种子或静态目录更新时它们会盖住新数据，还会显示成一堆
	// 什么都没改的"已覆盖"。反过来，玩家把某项填回官方值就等于清掉那一项。
	official, err := d.officialSkillEffect(ctx, nodeID)
	if err != nil {
		return err
	}
	if official == nil {
		return fmt.Errorf("技能节点 %d 不在内置效果表里", nodeID)
	}
	if patch.PerLevelPct != nil && *patch.PerLevelPct == official.PerLevelPct {
		patch.PerLevelPct = nil
	}
	if patch.MaxLevel != nil && *patch.MaxLevel == float64(official.MaxLevel) {
		patch.MaxLevel = nil
	}
	if patch.UnlockPct != nil && *patch.UnlockPct == official.UnlockPct {
		patch.UnlockPct = nil
	}
	if patch.Enabled != nil && *patch.Enabled == (official.Enabled != 0) {
		patch.Enabled = nil
	}
	if patch.PerLevelPct == nil && patch.MaxLevel == nil && patch.UnlockPct == nil && patch.Enabled == nil {
		return d.DeleteSkillEffectOverride(ctx, nodeID)
	}
	var maxInt *int64
	if patch.MaxLevel != nil {
		v := int64(*patch.MaxLevel)
		maxInt = &v
	}
	var enabled *int64
	if patch.Enabled != nil {
		v := int64(0)
		if *patch.Enabled {
			v = 1
		}
		enabled = &v
	}
	_, err = d.SQL.ExecContext(ctx, `
		INSERT INTO skill_effect_override(node_id,per_level_pct,max_level,unlock_pct,enabled,note,updated_ts,updated_by)
		VALUES(?,?,?,?,?,?,?,?)
		ON CONFLICT(node_id) DO UPDATE SET
			per_level_pct=excluded.per_level_pct, max_level=excluded.max_level,
			unlock_pct=excluded.unlock_pct, enabled=excluded.enabled,
			note=excluded.note, updated_ts=excluded.updated_ts, updated_by=excluded.updated_by`,
		nodeID, patch.PerLevelPct, maxInt, patch.UnlockPct, enabled, strings.TrimSpace(note),
		float64(time.Now().UnixNano())/1e9, updatedBy)
	return err
}

// skillOfficialValues 是技能节点的官方数值，用来判断某项是否等于"没改"。
type skillOfficialValues struct {
	PerLevelPct float64
	MaxLevel    int64
	UnlockPct   float64
	Enabled     int64
}

// officialSkillEffect 读一个技能节点的官方值：每级加成来自 skill_cast_effect_def（种子
// 重写的就是它），等级/解锁/开放来自未合并覆盖的静态 skill_def。
func (d *DB) officialSkillEffect(ctx context.Context, nodeID int64) (*skillOfficialValues, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT d.per_level_pct, COALESCE(sd.max_level, 0), COALESCE(sd.unlock_pct, 0), COALESCE(sd.enabled, 0)
		FROM skill_cast_effect_def d
		LEFT JOIN `+d.staticSchema()+`.skill_def sd ON sd.node_id = d.node_id
		WHERE d.node_id=? LIMIT 1`, nodeID)
	var pct float64
	var maxLevel int64
	var unlock float64
	var enabled int64
	err := row.Scan(&pct, &maxLevel, &unlock, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &skillOfficialValues{PerLevelPct: pct, MaxLevel: maxLevel, UnlockPct: unlock, Enabled: enabled}, nil
}

func validateOptionalPct(v *float64, max float64, label, unit string) error {
	if v == nil {
		return nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 || *v > max {
		return fmt.Errorf("%s要填 0–%v 之间的%s，收到 %v", label, max, unit, *v)
	}
	return nil
}

func (d *DB) GetSkillEffectOverride(ctx context.Context, nodeID int64) (*SkillEffectOverride, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT node_id, per_level_pct, max_level, unlock_pct, enabled, note, updated_by, updated_ts
		FROM skill_effect_override WHERE node_id=?`, nodeID)
	return scanSkillEffectOverride(row)
}

// ListSkillEffectOverrides 列出所有被改过的技能节点。
func (d *DB) ListSkillEffectOverrides(ctx context.Context) ([]*SkillEffectOverride, error) {
	rows, err := d.SQL.QueryContext(ctx, `
		SELECT node_id, per_level_pct, max_level, unlock_pct, enabled, note, updated_by, updated_ts
		FROM skill_effect_override ORDER BY node_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*SkillEffectOverride, 0)
	for rows.Next() {
		v, err := scanSkillEffectOverride(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (d *DB) DeleteSkillEffectOverride(ctx context.Context, nodeID int64) error {
	_, err := d.SQL.ExecContext(ctx, `DELETE FROM skill_effect_override WHERE node_id=?`, nodeID)
	return err
}

func scanSkillEffectOverride(row rowScanner) (*SkillEffectOverride, error) {
	v := &SkillEffectOverride{}
	var enabled *int64
	err := row.Scan(&v.NodeID, &v.PerLevelPct, &v.MaxLevel, &v.UnlockPct, &enabled,
		&v.Note, &v.UpdatedBy, &v.UpdatedTs)
	if err == nil && enabled != nil {
		on := *enabled != 0
		v.Enabled = &on
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

// ---- 渔轮轮根规格覆盖 ----

// ReelSpecOverride 是一个渔轮型号的轮根覆盖。RootSpec 为 nil 表示沿用内置表。
//
// 轮根强度不在 item_def.attrs_json 里（来自 internal/gameserver/assets/
// reel_strength.json），所以它和型号属性分开存。基础制动力不在这里：它就是 attrs
// 里摩擦片的 omghfmdfjpc，走 item_attr_override，两个入口会撞车。
type ReelSpecOverride struct {
	ItemID    string   `json:"item_id"`
	RootSpec  *float64 `json:"root_spec"`
	Note      string   `json:"note"`
	UpdatedBy string   `json:"updated_by"`
	UpdatedTs float64  `json:"updated_ts"`
}

// SetReelSpecOverride 写入轮根覆盖；留空即清除，回到内置规格表。
func (d *DB) SetReelSpecOverride(ctx context.Context, itemID string, rootSpec *float64, note, updatedBy string) error {
	itemID = strings.TrimSpace(itemID)
	if itemID == "" {
		return ErrItemNotFound
	}
	if err := validateReelSpec(rootSpec); err != nil {
		return err
	}
	if rootSpec == nil {
		return d.DeleteReelSpecOverride(ctx, itemID)
	}
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO reel_spec_override(item_id,root_spec,note,updated_ts,updated_by)
		VALUES(?,?,?,?,?)
		ON CONFLICT(item_id) DO UPDATE SET
			root_spec=excluded.root_spec, note=excluded.note,
			updated_ts=excluded.updated_ts, updated_by=excluded.updated_by`,
		itemID, *rootSpec, strings.TrimSpace(note),
		float64(time.Now().UnixNano())/1e9, updatedBy)
	return err
}

func validateReelSpec(v *float64) error {
	if v == nil {
		return nil
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || *v <= 0 || *v > 100000 {
		return fmt.Errorf("轮根强度要填 0–100000 之间的公斤数，收到 %v", *v)
	}
	return nil
}

// GetReelSpecOverride 取单个型号的轮根覆盖，未覆盖时返回 nil。
func (d *DB) GetReelSpecOverride(ctx context.Context, itemID string) (*ReelSpecOverride, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT item_id, root_spec, note, updated_by, updated_ts
		FROM reel_spec_override WHERE item_id=?`, strings.TrimSpace(itemID))
	return scanReelSpecOverride(row)
}

// ListReelSpecOverrides 列出所有生效的轮根覆盖。
func (d *DB) ListReelSpecOverrides(ctx context.Context) ([]*ReelSpecOverride, error) {
	rows, err := d.SQL.QueryContext(ctx, `
		SELECT item_id, root_spec, note, updated_by, updated_ts
		FROM reel_spec_override ORDER BY updated_ts DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*ReelSpecOverride, 0)
	for rows.Next() {
		v, err := scanReelSpecOverride(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// DeleteReelSpecOverride 清除覆盖，回到内置规格表。
func (d *DB) DeleteReelSpecOverride(ctx context.Context, itemID string) error {
	_, err := d.SQL.ExecContext(ctx,
		`DELETE FROM reel_spec_override WHERE item_id=?`, strings.TrimSpace(itemID))
	return err
}

func scanReelSpecOverride(row rowScanner) (*ReelSpecOverride, error) {
	v := &ReelSpecOverride{}
	err := row.Scan(&v.ItemID, &v.RootSpec, &v.Note, &v.UpdatedBy, &v.UpdatedTs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}
