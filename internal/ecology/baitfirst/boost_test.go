package baitfirst

import (
	"math"
	"testing"
)

func TestRarityClassForWeight(t *testing.T) {
	cases := []struct {
		weight float64
		want   int64
	}{
		{-1, 1}, {0, 1}, {5, 1},
		{5.01, 2}, {12, 2},
		{12.01, 4}, {13, 4}, {199, 4},
		{math.NaN(), 4}, {math.Inf(1), 4}, {math.Inf(-1), 1},
	}
	for _, c := range cases {
		if got := RarityClassForWeight(c.weight); got != c.want {
			t.Errorf("weight=%v class=%d want %d", c.weight, got, c.want)
		}
	}
}

func TestBoostBaseForRarityAndWeight(t *testing.T) {
	// 6/8 两档固定，不受 commonBase 影响；普通档取 commonBase，非法回落到 15。
	cases := []struct {
		name       string
		rarity     int64
		commonBase float64
		want       float64
	}{
		{"极其罕见固定6", 1, 15, 6},
		{"极其罕见不随可调值变", 1, 20, 6},
		{"罕见固定8", 2, 15, 8},
		{"罕见不随可调值变", 2, 20, 8},
		{"普通取可调值15", 4, 15, 15},
		{"普通取可调值20", 4, 20, 20},
		{"普通可调值0回落15", 4, 0, 15},
		{"普通可调值负回落15", 4, -3, 15},
		{"普通可调值NaN回落15", 4, math.NaN(), 15},
		{"普通可调值Inf回落15", 4, math.Inf(1), 15},
		{"非法档按普通档取可调值", 9, 18, 18},
	}
	for _, c := range cases {
		if got := BoostBaseForRarity(c.rarity, c.commonBase); got != c.want {
			t.Errorf("%s: rarity=%d base=%v common=%v want %v", c.name, c.rarity, got, c.commonBase, c.want)
		}
	}
	weightCases := []struct {
		weight, commonBase, want float64
	}{
		{5, 20, 6},   // 极其罕见固定，不受可调值影响
		{12, 20, 8},  // 罕见固定
		{13, 15, 15}, // 普通取可调值
		{13, 22, 22}, // 普通取可调值
		{13, 0, 15},  // 非法回落
		{13, math.NaN(), 15},
	}
	for _, c := range weightCases {
		if got := BoostBaseForWeight(c.weight, c.commonBase); got != c.want {
			t.Errorf("weight=%v common=%v base=%v want %v", c.weight, c.commonBase, got, c.want)
		}
	}
}

func TestDielCurveSum(t *testing.T) {
	// 直接求四项之和：不逐项夹取、不按下界收敛。取值域 [1,4] 由数据契约保证
	// （每条鱼至少一个活跃时段且非 0、单项上限 1），函数只做解析有效性修正。
	cases := []struct {
		name string
		raw  string
		want float64
	}{
		{"四段满值", "[1,1,1,1]", 4},
		{"常规曲线", "[1,0.5,0.25,0.75]", 2.5},
		{"现网最低曲线", "[1,0.14,0.11,0.09]", 1.34},
		{"仅一段活跃", "[1,0,0,0]", 1},
		{"夜行曲线", "[1,0.2,0.1,0.3]", 1.6},
		{"空串按全天活跃", "", 4},
		{"非法JSON按全天活跃", "not-json", 4},
		{"长度错误按全天活跃", "[1,1,1]", 4},
		// JSON 标准不含 NaN/Inf，以下字面量都在 json.Unmarshal 阶段报错，
		// 走解析失败分支返回 4，不是运行时 NaN/Inf 判断。数值溢出同理。
		{"非法JSON含NaN按全天活跃", "[1,1,1,NaN]", 4},
		{"非法JSON含Inf按全天活跃", "[1,1,1,Inf]", 4},
		{"非法JSON数值溢出按全天活跃", "[1,1,1,1e400]", 4},
	}
	for _, c := range cases {
		got := DielCurveSum(c.raw)
		if math.Abs(got-c.want) > 1e-9 {
			t.Errorf("%s: sum=%v want %v", c.name, got, c.want)
		}
	}
}

func TestDefaultHotspotBoost(t *testing.T) {
	// 入参均为可信内部值（档位基础值 + DielCurveSum 的数据契约 [1,4]），
	// 无兜底分支；直接除后两位小数收敛。
	cases := []struct {
		base, sum, want float64
	}{
		{6, 4, 1.5},
		{8, 2, 4},
		{15, 4, 3.75},
		{15, 3, 5},
		{15, 1, 15},       // 数据契约下界和=1（仅一段活跃的鱼）→ 封顶倍率
		{15, 1.34, 11.19}, // 现网最低真实曲线，两位小数收敛
		{20, 2, 10},       // 普通档可调基础值 20 参与除法
		{6, 1, 6},
		{8, 1, 8},
	}
	for _, c := range cases {
		if got := DefaultHotspotBoost(c.base, c.sum); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("base=%v sum=%v boost=%v want %v", c.base, c.sum, got, c.want)
		}
	}
}
