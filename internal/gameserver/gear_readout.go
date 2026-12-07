package gameserver

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"

	"rf4server/internal/store"
)

// 装备数值的展示元数据：把混淆属性键翻成玩家看得懂的一行。
//
// 这些值也会写进客户端的物品总表、让详情页显示新数字（见 gear_config_patch.go），
// 但那张表只在客户端启动时拉一次。要让玩家在游戏里立刻看到改了什么，仍用文字推到
// 屏幕上更快——见 gear_readout_push.go。这里只负责"哪个键叫什么、单位是什么、怎么解码"。

// gearReadoutField 是数值表里的一行。
type gearReadoutField struct {
	key   string
	label string
	unit  string
	f32   bool
}

// gearReadoutFields 按类别列出有意义的项；没登记的类别只列强度。
var gearReadoutFields = map[int64][]gearReadoutField{
	3: {
		{"kngaaefkpka", "额定强度", "kg", true},
		{"ndpfblpkagj", "硬度", "", false},
		{"bmmpdijcjdf", "调性", "", false},
		{"dakogfmkclb", "Test 下限", "g", true},
		{"jfebacgmlmb", "Test 上限", "g", true},
		{"dhlkahnodoo", "自重", "g", true},
		{"hkgndoipdlc", "竿长", "m", true},
		{"ddebfbbjppk", "灵敏度", "", true},
		{"fopbhlmkcpe", "竿型", "", false},
		{"dlmaaeecbci", "需求等级", "级", false},
	},
	6: {
		{"mlfjkaoicdn.omghfmdfjpc", "最大刹车", "kg", true},
		{"oiaplokhcii.dpgbopbanal", "传动比", ":1", true},
		{"dlfjnokncfl.djcepbpigpe", "线杯容量", "m", true},
		{"dhlkahnodoo", "自重", "g", true},
		{"dlmaaeecbci", "需求等级", "级", false},
	},
	12: {
		{"kngaaefkpka", "钩子强度", "kg", true},
		{"gkfbafmbpam", "钩号", "号", false},
		{"najajfakhdo", "钩条长度", "mm", true},
	},
	11: {
		{"kngaaefkpka", "线拉力", "kg", true},
		{"ciichedlnjh", "线径", "mm", true},
		{"ljnnpokapig", "轴线长度", "m", true},
	},
	13: {
		{"mbnambppbom.kngaaefkpka", "内嵌线拉力", "kg", true},
		{"lbadjgllglo.kngaaefkpka", "连接件拉力", "kg", true},
		{"mbnambppbom.ciichedlnjh", "内嵌线径", "mm", true},
		{"hkgndoipdlc", "长度", "cm", true},
	},
	15: {
		{"kngaaefkpka", "前导拉力", "kg", true},
		{"ciichedlnjh", "线径", "mm", true},
	},
	57: {
		{"kngaaefkpka", "铅芯拉力", "kg", true},
		{"ciichedlnjh", "线径", "mm", true},
	},
}

var gearReadoutFallback = []gearReadoutField{{"kngaaefkpka", "强度/拉力", "kg", true}}

// 枚举值翻成玩家看得懂的话（含义取自 wiregen 对客户端枚举的实测注释）。
var rodStiffnessNames = map[int64]string{1: "极轻", 2: "轻", 3: "中轻", 4: "中", 5: "中硬", 6: "硬", 7: "极硬"}
var rodActionNames = map[int64]string{1: "慢调", 2: "中调", 3: "快调", 4: "超快调"}
var rodTypeName = map[int64]string{1: "纺车", 2: "枪柄", 3: "手竿", 4: "博洛尼亚", 5: "match", 6: "飞钓", 9: "picker", 10: "法德", 11: "鲤鱼", 12: "jerk", 13: "打窝", 15: "pilkr", 16: "船用"}

// gearReadoutValue 按 a.b 路径取一项并解码；f32 键存的是 IEEE-754 位模式整数。
func gearReadoutValue(attrs map[string]any, f gearReadoutField) (float64, bool) {
	var raw any = attrs
	for _, part := range strings.Split(f.key, ".") {
		m, ok := raw.(map[string]any)
		if !ok {
			return 0, false
		}
		raw, ok = m[part]
		if !ok {
			return 0, false
		}
	}
	v, ok := raw.(float64)
	if !ok || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	if !f.f32 {
		return v, true
	}
	if v <= 0 || v > math.MaxUint32 {
		return 0, false
	}
	out := float64(math.Float32frombits(uint32(v)))
	if math.IsNaN(out) || math.IsInf(out, 0) {
		return 0, false
	}
	return out, true
}

// gearReadoutPlain 渲染一个值：整数不挂小数点，枚举给中文名。
func gearReadoutPlain(f gearReadoutField, v float64) string {
	switch f.key {
	case "ndpfblpkagj":
		n := int64(v)
		if name, ok := rodStiffnessNames[n]; ok {
			return strconv.FormatInt(n, 10) + " " + name
		}
		return "未登记"
	case "bmmpdijcjdf":
		n := int64(v)
		if name, ok := rodActionNames[n]; ok {
			return strconv.FormatInt(n, 10) + " " + name
		}
	case "fopbhlmkcpe":
		if name, ok := rodTypeName[int64(v)]; ok {
			return name
		}
	}
	if !f.f32 {
		return strconv.FormatInt(int64(v), 10)
	}
	// 整数就别挂小数点，读起来像数字而不是测量值。
	if math.Abs(v-math.Round(v)) < 1e-3 {
		return strconv.FormatInt(int64(math.Round(v)), 10) + suffix(f.unit)
	}
	return fmt.Sprintf("%.3f", v) + suffix(f.unit)
}

func suffix(unit string) string {
	if unit == "" {
		return ""
	}
	return " " + unit
}

// gearCatalogName 取装备的中文显示名，查不到就退回型号串。
func gearCatalogName(ctx context.Context, db *store.DB, itemID string) string {
	var zh string
	if err := db.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(name_zh,'') FROM item_catalog WHERE item_id=?`, itemID).Scan(&zh); err != nil || zh == "" {
		return itemID
	}
	return zh
}
