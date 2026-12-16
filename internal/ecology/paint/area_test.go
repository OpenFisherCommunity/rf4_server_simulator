package paint

import (
	"math"
	"testing"
)

// TestDormancyBudgetUsesDepthBands 锁定预算分母口径：区域鱼活动区只由深度带
// 覆盖的水域格决定；带变窄到只剩一格时，超额热点必须休眠。
func TestDormancyBudgetUsesDepthBands(t *testing.T) {
	cells := []WaterCell{{GX: 0, GZ: 0, Depth: 2}, {GX: 1, GZ: 1, Depth: 4}, {GX: 2, GZ: 2, Depth: 10}}
	// 带 [0,5] → 2 格 = 128 m²，热点 π·25≈78.5 → 不休眠。
	wide := &FishPaint{Mode: "area", ZoneEnabled: true, Weight: 30,
		DepthBands:  [][2]float64{{0, 5}},
		FixedPoints: []FixedPoint{{X: 1, Z: 1, Radius: 5, Shape: "round", Active: true}}}
	if got := normalizeHotspotDormancy(wide, cells, 1); len(got) != 0 {
		t.Fatalf("宽活动带不应休眠，实得 %d", len(got))
	}
	// 带 [0,3] → 1 格 = 64 m² < 78.5 → 休眠。
	narrow := &FishPaint{Mode: "area", ZoneEnabled: true, Weight: 30,
		DepthBands:  [][2]float64{{0, 3}},
		FixedPoints: []FixedPoint{{X: 1, Z: 1, Radius: 5, Shape: "round", Active: true}}}
	if got := normalizeHotspotDormancy(narrow, cells, 1); len(got) != 1 {
		t.Fatalf("窄活动带应休眠 1 个超额热点，实得 %d", len(got))
	}
	if !narrow.FixedPoints[0].Dormant {
		t.Fatal("超额热点应被置休眠")
	}
}

// TestFishActivityAreaFollowsWeightAt 锁定预算分母与判鱼同源：
// area 只看带内水域格，空带返回 0；global 取全图水域格。
func TestFishActivityAreaFollowsWeightAt(t *testing.T) {
	cells := []WaterCell{
		{GX: 0, GZ: 0, Depth: 2}, {GX: 1, GZ: 1, Depth: 4}, {GX: 2, GZ: 2, Depth: 10},
		{GX: 3, GZ: 3, Depth: 0}, {GX: 4, GZ: 4, Depth: -1},
	}
	band := &FishPaint{Mode: "area", DepthBands: [][2]float64{{0, 5}}}
	if got := FishActivityArea(band, cells); math.Abs(got-2*CellArea) > 1e-9 {
		t.Fatalf("带内 2 格应算 2 格面积，实得 %v", got)
	}
	// A5 陷阱：空带必须先判 len==0，否则 InDepthBand 空带返回 true 会把全图算进分母。
	empty := &FishPaint{Mode: "area"}
	if got := FishActivityArea(empty, cells); got != 0 {
		t.Fatalf("空带活动区应为 0，实得 %v", got)
	}
	global := &FishPaint{Mode: "global"}
	if got := FishActivityArea(global, cells); math.Abs(got-3*CellArea) > 1e-9 {
		t.Fatalf("global 应 3 格，实得 %v", got)
	}
}

// TestDormancyBudgetAreaNoWater 无水域格时区域鱼活动区为 0，预算整段跳过。
func TestDormancyBudgetAreaNoWater(t *testing.T) {
	p := &FishPaint{Mode: "area", ZoneEnabled: true, DepthBands: [][2]float64{{0, 5}},
		FixedPoints: []FixedPoint{{X: 1, Z: 1, Radius: 5, Shape: "round", Active: true}}}
	if got := normalizeHotspotDormancy(p, nil, 1); len(got) != 0 {
		t.Fatalf("无水域格时不应休眠，实得 %d", len(got))
	}
}

// TestWeightAtDepthBands 深度带口径：带内权重、带外 0、水深未知放行、全域鱼在场。
func TestWeightAtDepthBands(t *testing.T) {
	p := FishPaint{Enabled: true, Mode: "area", Weight: 40, DepthBands: [][2]float64{{0, 5}}}
	if got := WeightAt(p, true, 3); got != 40 {
		t.Fatalf("带内应返回权重 40，实得 %v", got)
	}
	if got := WeightAt(p, true, 6); got != 0 {
		t.Fatalf("带外应返回 0，实得 %v", got)
	}
	if got := WeightAt(p, false, 0); got != 40 {
		t.Fatalf("水深未知放行，实得 %v", got)
	}
	p.DepthBands = nil
	if got := WeightAt(p, false, 0); got != 0 {
		t.Fatalf("空带应返回 0，实得 %v", got)
	}
	global := FishPaint{Enabled: true, Mode: "global", Weight: 12}
	if got := WeightAt(global, true, 99); got != 12 {
		t.Fatalf("全域鱼应返回权重，实得 %v", got)
	}
}

// 本文件锁定 area.go 的几何口径：Shape 显式语义、整数米直方图、
// deep 活动区过滤与重叠热点并集采样。

func TestAreaHotspotHitShapes(t *testing.T) {
	round := FixedPoint{X: 10, Z: 10, Radius: 5, Shape: "round"}
	if !HotspotHit(round, 15, 10) {
		t.Fatal("round 圆边界应命中")
	}
	if HotspotHit(round, 15.01, 10) {
		t.Fatal("round 圆外不应命中")
	}
	if HotspotHit(round, 14.9, 14.9) {
		t.Fatal("round 不应命中方块角")
	}

	lure := FixedPoint{X: 10, Z: 10, Radius: 5, Shape: "lure"}
	if !HotspotHit(lure, 14.9, 14.9) {
		t.Fatal("lure 方块角应命中")
	}
	if HotspotHit(lure, 15.1, 15.1) {
		t.Fatal("lure 方块外不应命中")
	}

	// 空 Shape 的契约是「按圆处理」，不在这里按钓法推断。
	empty := FixedPoint{X: 10, Z: 10, Radius: 5}
	if HotspotHit(empty, 14.9, 14.9) {
		t.Fatal("空 Shape 按圆：方块角不应命中")
	}
	if !HotspotHit(empty, 14.9, 10) {
		t.Fatal("空 Shape 按圆：圆内应命中")
	}
	if HotspotHit(FixedPoint{X: 10, Z: 10, Radius: 0}, 10, 10) {
		t.Fatal("半径 0 不覆盖任何点")
	}
}

func TestAreaHotspotNearestAndCount(t *testing.T) {
	pts := []FixedPoint{
		{X: 0, Z: 0, Radius: 10},
		{X: 8, Z: 0, Radius: 10},
	}
	if i := HotspotNearest(pts, 9, 0); i != 1 {
		t.Fatalf("重叠热点应取最近圆心: got %d, want 1", i)
	}
	if i := HotspotNearest(pts, 100, 0); i != -1 {
		t.Fatalf("未命中应返回 -1: got %d", i)
	}
	withSleep := []FixedPoint{
		{Radius: 5}, {Radius: 0}, {Radius: 5, Dormant: true}, {Radius: 5},
	}
	if got := ActiveHotspotCount(withSleep); got != 2 {
		t.Fatalf("ActiveHotspotCount: got %d, want 2", got)
	}
}

func TestAreaHotspotAreaAndUnion(t *testing.T) {
	lure := FixedPoint{X: 0, Z: 0, Radius: 5, Shape: "lure"}
	if got := HotspotArea(lure); math.Abs(got-100) > 1e-9 {
		t.Fatalf("lure 面积: got %v, want 100", got)
	}
	round := FixedPoint{X: 0, Z: 0, Radius: 5, Shape: "round"}
	wantRound := math.Pi * 25
	if got := HotspotArea(round); math.Abs(got-wantRound) > 1e-9 {
		t.Fatalf("round 面积: got %v, want %v", got, wantRound)
	}
	if got := HotspotArea(FixedPoint{X: 0, Z: 0, Radius: 5}); math.Abs(got-wantRound) > 1e-9 {
		t.Fatalf("空 Shape 应按圆算面积: got %v, want %v", got, wantRound)
	}

	// 两个半径 5、圆心距 5 的圆：解析并集 = 两圆面积 - 重叠面积。
	a := FixedPoint{X: 0, Z: 0, Radius: 5}
	b := FixedPoint{X: 5, Z: 0, Radius: 5}
	overlap := 2*25*math.Acos(0.5) - 0.5*5*math.Sqrt(4*25-25)
	analytic := 2*math.Pi*25 - overlap
	got := ActiveHotspotArea([]FixedPoint{a, b})
	if math.Abs(got-analytic) > 10 {
		t.Fatalf("重叠并集面积: got %v, want ~%v", got, analytic)
	}
	if again := ActiveHotspotArea([]FixedPoint{a, b}); again != got {
		t.Fatalf("缓存命中结果不一致: %v / %v", got, again)
	}
	if got := ActiveHotspotArea(nil); got != 0 {
		t.Fatalf("空热点并集面积应为 0: %v", got)
	}
}

func TestAreaUnionMatchesFullGrid(t *testing.T) {
	// 两侧热点之间有空列，中间圆与方块相交，边界恰好落在采样中心。
	points := []FixedPoint{
		{X: -25.5, Z: 1.5, Radius: 2},
		{X: 0.25, Z: -0.25, Radius: 3, Shape: "lure"},
		{X: 2.75, Z: 0.75, Radius: 3.5, Shape: "round"},
		{X: 40, Z: -9, Radius: 1.5, Shape: "lure"},
		{X: 15, Z: 0, Radius: 6, Dormant: true},
	}
	// 原始逐格扫描，活动热点包围盒为 [-27.5, 41.5] × [-10.5, 4.25]。
	var want float64
	for x := -27.5 + 0.25; x < 41.5; x += 0.5 {
		for z := -10.5 + 0.25; z < 4.25; z += 0.5 {
			for _, fp := range points {
				if !fp.Dormant && HotspotHit(fp, x, z) {
					want += 0.25
					break
				}
			}
		}
	}
	if got := ActiveHotspotArea(points); got != want {
		t.Fatalf("混合热点并集面积 = %v，整图逐格采样 = %v", got, want)
	}
}

func TestAreaUnionSampleCapFallback(t *testing.T) {
	// P2-3：包围盒采样格数超上限时退化为逐热点面积求和，避免跨度平方级采样。
	// 两点相距 (1000,1000)，半径 5 → 包围盒约 1010×1010 m，0.5m 格 ≈ 408 万格 > 400 万。
	far := []FixedPoint{
		{X: 0, Z: 0, Radius: 5, Shape: "round"},
		{X: 1000, Z: 1000, Radius: 5, Shape: "round"},
	}
	want := 2 * math.Pi * 25 // 相距远、无重叠，退化求和 = 两圆面积之和
	got := ActiveHotspotArea(far)
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("退化求和面积: got %v, want %v", got, want)
	}
	if again := ActiveHotspotArea(far); again != got {
		t.Fatalf("退化分支缓存不一致: %v / %v", got, again)
	}

	// 未超上限的重叠热点仍走精确采样（扣掉重叠），不能被退化逻辑误伤。
	near := []FixedPoint{
		{X: 0, Z: 0, Radius: 5, Shape: "round"},
		{X: 5, Z: 0, Radius: 5, Shape: "round"},
	}
	overlap := 2*25*math.Acos(0.5) - 0.5*5*math.Sqrt(4*25-25)
	analytic := 2*math.Pi*25 - overlap
	if gotNear := ActiveHotspotArea(near); math.Abs(gotNear-analytic) > 10 {
		t.Fatalf("精确采样分支被破坏: got %v, want ~%v", gotNear, analytic)
	}
}
