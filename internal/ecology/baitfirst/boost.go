package baitfirst

import (
	"encoding/json"
	"math"
	"strings"
)

// 热点倍率口径（契约出处：specs/changes/hotspot-boost-tier-base/spec.md）：
//   实际倍率 = 该鱼稀有度档位的基础值 ÷ 该鱼昼夜曲线四项系数之和，按两位小数收敛。
//   基础值按权重分档：极其罕见(weight<=5)=6、罕见(weight<=12)=8 两档固定；
//   普通(weight>12)=commonBase，由可调输入 fish_hotspot_boost_base 提供（缺省 15）。
//   6/8 两档不随可调值变化，可调值只影响普通鱼。
//   这是一次性物化计算：初始化、档位/权重变化、昼夜曲线变化或可调基础值变化时
//   算一次，结果落库为固定值供热点接口直接读取；读取路径不重算。
//
// 判鱼链 fishDielWeight 按当前时段取单项并夹到 [0.08,1]、空曲线回退 diel_mask，
// 与本包「全天四项和、缺失回 4」是两套独立契约，用途不同、不互相替代。

const (
	DefaultBoostBase  = 15 // 普通鱼基础值缺省（可调输入 fish_hotspot_boost_base 非法/缺值时回落）
	VeryRareBoostBase = 6  // 极其罕见(weight<=5)基础值，固定
	RareBoostBase     = 8  // 罕见(weight<=12)基础值，固定
	DefaultDielSum    = 4  // 曲线缺失/非法时按全天活跃处理
)

// RarityClassForWeight 按纸面权重算稀有度分档标签：1=极其罕见、2=罕见、4=普通。
// 分档既决定基础值，也作为后台展示标签。
func RarityClassForWeight(weight float64) int64 {
	switch {
	case weight <= 5:
		return 1
	case weight <= 12:
		return 2
	default:
		return 4
	}
}

// BoostBaseForRarity 按稀有度分档返回该档基础值：
// 1=极其罕见→6、2=罕见→8（两档固定），4=普通→commonBase。
// commonBase 是普通鱼的可调基础值（tunable fish_hotspot_boost_base，缺省 15）；
// 非法（NaN/Inf/非正）时回落到 DefaultBoostBase，只影响普通档，不动 6/8 两档。
func BoostBaseForRarity(rarity int64, commonBase float64) float64 {
	if math.IsNaN(commonBase) || math.IsInf(commonBase, 0) || commonBase <= 0 {
		commonBase = DefaultBoostBase
	}
	switch rarity {
	case 1:
		return VeryRareBoostBase
	case 2:
		return RareBoostBase
	default:
		return commonBase
	}
}

// BoostBaseForWeight 按权重直接取该鱼基础值（RarityClassForWeight + BoostBaseForRarity 的封装）。
func BoostBaseForWeight(weight, commonBase float64) float64 {
	return BoostBaseForRarity(RarityClassForWeight(weight), commonBase)
}

// DielCurveSum 返回昼夜四项系数之和，作为热点倍率的除数。
// 曲线为空、非法 JSON（含 NaN/Inf 字面量、数值溢出）或长度不是 4 时按全天活跃
// 处理返回 4；其余情况直接返回四项之和，不做逐项夹取、也不做和的下界收敛。
//
// 取值域 [1,4] 由数据契约保证：每条鱼至少有一个活跃时段且该时段系数非 0，
// 不活跃时段可为 0、单项上限为 1，故四项和不可能小于 1 或大于 4。
// JSON 标准不含 NaN/Inf，json.Unmarshal 对这类字面量直接报错，走解析失败分支；
// 解析成功后 []float64 各元素均为有限数，无需逐项 NaN/Inf 守卫。
func DielCurveSum(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return DefaultDielSum
	}
	var w []float64
	if err := json.Unmarshal([]byte(raw), &w); err != nil || len(w) != 4 {
		return DefaultDielSum
	}
	sum := 0.0
	for _, v := range w {
		sum += v
	}
	return sum
}

// DefaultHotspotBoost 按「档位基础值 ÷ 昼夜四项和」算实际倍率，两位小数收敛。
// base 由 BoostBaseForRarity/BoostBaseForWeight 给出（commonBase 非法已在其内回落）、
// dielSum 由 DielCurveSum 给出（数据契约保证 [1,4]），二者均为可信内部输入，
// 不做 NaN/Inf/非正兜底。
func DefaultHotspotBoost(base, dielSum float64) float64 {
	return round2(base / dielSum)
}
