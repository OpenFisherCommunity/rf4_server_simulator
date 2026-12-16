package paint

import (
	"math"
	"strconv"
	"strings"
	"sync"
)

// HotspotHit 判断落点是否落在某个热点几何内：
// 路亚（Shape="lure"）是以点位为中心、r 为半边长的方块；round 和空 Shape
// 一律按半径 r 的圆处理。空 Shape 不在这里按钓法推断——前端写入口
// （web/paint.js 的 cfgBody）在落库时已按钓法把路亚空形状补成 "lure"，
// 所以判鱼侧拿到的路亚点恒带形状；存量空 Shape 点按圆兜底，不会误判为方块。
// 半径为 0 时按 0 处理（不覆盖任何格子）。
func HotspotHit(fp FixedPoint, wx, wz float64) bool {
	r := fp.Radius
	if r <= 0 {
		return false
	}
	dx := math.Abs(wx - fp.X)
	dz := math.Abs(wz - fp.Z)
	if fp.Shape == "lure" {
		return dx <= r && dz <= r
	}
	return dx*dx+dz*dz <= r*r
}

// HotspotNearest 返回包含该落点、且圆心离它最近的热点下标（-1 = 一个都没命中）。
// 固定点写入时用它判断「这个点属于哪个热点」。热点允许重叠，必须取最近的圆心，
// 否则会被相邻的大热点抢走身份，把两个热点折成一个。
func HotspotNearest(points []FixedPoint, wx, wz float64) int {
	best, bestD := -1, math.Inf(1)
	for i := range points {
		if !HotspotHit(points[i], wx, wz) {
			continue
		}
		d := math.Hypot(wx-points[i].X, wz-points[i].Z)
		if d < bestD {
			best, bestD = i, d
		}
	}
	return best
}

// ActiveHotspotCount 返回这条鱼激活热点（未休眠且半径 > 0）的个数。
// 等于固定点理论上限：一个热点只承载一个固定点。
func ActiveHotspotCount(points []FixedPoint) int {
	n := 0
	for _, fp := range points {
		if fp.Dormant || fp.Radius <= 0 {
			continue
		}
		n++
	}
	return n
}

// CellArea 是单个基础格的面积（平方米）。
const CellArea = CellM * CellM

// FishActivityArea 返回活动区面积（平方米），休眠预算与冷格封顶共用：
//   - global：全图水域格子；
//   - area：只看深度带覆盖的水域格子；
//   - 旧涂格与 deep/DeepMinM 分支已随 PR-4 旧模型删除。
//
// A5 陷阱：InDepthBand 空带返回 true。这里必须先判 len(p.DepthBands)>0，
// 否则没配带的鱼会把全部水域算作活动区（封顶反向放开、预算反向放宽）。
func FishActivityArea(p *FishPaint, water []WaterCell) float64 {
	if p == nil || (p.Mode == "area" && len(p.DepthBands) == 0) {
		return 0
	}
	// 只需要格数，不为每个鱼种再复制整张水域的坐标与权重。
	count := 0
	for _, c := range water {
		if c.Depth <= 0 || (p.Mode == "area" && !p.InDepthBand(c.Depth)) {
			continue
		}
		count++
	}
	return CellArea * float64(count)
}

// HotspotArea 是单个热点的实际覆盖面积：Shape="lure" 方块 4r²，其余（含空 Shape）圆 πr²。
// 热点是真存在于图上的点，面积按几何算，不能用格子数代替（圆面积不是格面积的整倍数）。
func HotspotArea(fp FixedPoint) float64 {
	if fp.Radius <= 0 {
		return 0
	}
	if fp.Shape == "lure" {
		return 4 * fp.Radius * fp.Radius
	}
	return math.Pi * fp.Radius * fp.Radius
}

// hotspotAreaCache 缓存「同一批热点几何」的并集面积：
// 采样不便宜，但热点配置在两次保存之间不变，按几何签名缓存即可，
// 判鱼时只付一次采样成本。
var hotspotAreaCache sync.Map // sig -> float64

func areaSig(points []FixedPoint) string {
	var b strings.Builder
	for _, fp := range points {
		if fp.Dormant || fp.Radius <= 0 {
			continue
		}
		b.WriteString(strconv.FormatFloat(fp.X, 'f', 1, 64))
		b.WriteByte(',')
		b.WriteString(strconv.FormatFloat(fp.Z, 'f', 1, 64))
		b.WriteByte(',')
		b.WriteString(strconv.FormatFloat(fp.Radius, 'f', 1, 64))
		if fp.Shape == "lure" {
			b.WriteByte('L')
		} else {
			b.WriteByte('C')
		}
		b.WriteByte(';')
	}
	return b.String()
}

// maxUnionSampleCells 是并集采样的包围盒格数上限（0.5 m 网格）。
// 热点跨度很大时包围盒面积按跨度平方增长，全量采样会拖慢判鱼热路径；超过此上限
// 退化为「逐热点面积求和」：高估重叠区（把重叠算多次），但成本 O(n) 且与跨度无关。
// 正常热点半径 ≤200 m、有限个点时包围盒远小于此值，仍走精确采样。
const maxUnionSampleCells = 4_000_000

// ActiveHotspotArea 是这条鱼所有激活热点的面积，重叠区域只算一次。
// 圆/方块混合没有解析并集公式，这里按 0.5 m 网格采样估算，精度受采样分辨率限制；
// 结果按几何签名缓存，避免判鱼热路径重复采样。包围盒超过 maxUnionSampleCells
// 时退化为逐热点面积求和（高估重叠，但不会随跨度平方增长）。
func ActiveHotspotArea(points []FixedPoint) float64 {
	sig := areaSig(points)
	if sig == "" {
		return 0
	}
	if v, ok := hotspotAreaCache.Load(sig); ok {
		return v.(float64)
	}
	live := make([]FixedPoint, 0, len(points))
	for _, fp := range points {
		if fp.Dormant || fp.Radius <= 0 {
			continue
		}
		live = append(live, fp)
	}
	var area float64
	switch len(live) {
	case 0:
		area = 0
	case 1:
		area = HotspotArea(live[0])
	default:
		// 圆和方块都是 ±r 的包围盒（方块 r 就是半边长）。
		minX, minZ := math.Inf(1), math.Inf(1)
		maxX, maxZ := math.Inf(-1), math.Inf(-1)
		for _, fp := range live {
			r := fp.Radius
			minX = math.Min(minX, fp.X-r)
			minZ = math.Min(minZ, fp.Z-r)
			maxX = math.Max(maxX, fp.X+r)
			maxZ = math.Max(maxZ, fp.Z+r)
		}
		const step = 0.5
		spanX, spanZ := maxX-minX, maxZ-minZ
		// 格数按包围盒估算，提前截断防止极端跨度把采样拖成平方级。
		if (spanX/step+1)*(spanZ/step+1) > maxUnionSampleCells {
			for _, fp := range live {
				area += HotspotArea(fp)
			}
		} else {
			hits := 0
			// 圆和方块在中心水平线上最宽。先排除整列都碰不到的热点，
			// 保留原网格起点和步长，边界格仍由 HotspotHit 判定。
			column := make([]FixedPoint, 0, len(live))
			for x := minX + step/2; x < maxX; x += step {
				column = column[:0]
				for i := range live {
					if HotspotHit(live[i], x, live[i].Z) {
						column = append(column, live[i])
					}
				}
				if len(column) == 0 {
					continue
				}
				for z := minZ + step/2; z < maxZ; z += step {
					for i := range column {
						if HotspotHit(column[i], x, z) {
							hits++
							break
						}
					}
				}
			}
			area = float64(hits) * step * step
		}
	}
	hotspotAreaCache.Store(sig, area)
	return area
}
