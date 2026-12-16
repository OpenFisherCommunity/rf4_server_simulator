package paint

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"math/rand"
	"net/http"
	"strconv"
	"strings"

	"rf4server/internal/ecology/baitfirst"
)

// APIError 让 mod 只负责业务语义，HTTP 状态码由 handlers 统一翻译。
type APIError struct {
	Code int
	Msg  string
}

func (e *APIError) Error() string { return e.Msg }

func bad(msg string) error   { return &APIError{Code: 400, Msg: msg} }
func failed(err error) error { return &APIError{Code: 500, Msg: err.Error()} }

// Deps 是服务端原生代码与生态编辑器 mod 的唯一接口面。
// 原生侧只需把这些方法委托给现有 store/队列即可，不需要感知任何编辑算法。
type Deps interface {
	// 鱼群设置
	ListFishPaint(ctx context.Context, loc string) ([]FishPaint, error)
	FishPaintWeightLimit(ctx context.Context, loc string) int
	FishPaintPresets(ctx context.Context, loc string) map[string]int
	FishExists(ctx context.Context, fishKey string) (bool, error)
	SaveFishPaint(ctx context.Context, p *FishPaint, by string) error
	ReplaceFishPaintLoc(ctx context.Context, loc string, rows []FishPaint, boosts map[string]FishBoost, by string) error
	DeleteFishPaint(ctx context.Context, loc, fishKey string) error
	ClearFishPaintLoc(ctx context.Context, loc string) error
	// SetFishPaintFixedPoints/SetFishPaintSharedPoints 只覆盖本鱼的热点几何 JSON，
	// 供「只存热点几何」接口使用；不跨鱼改自身几何。去重收口在 store 侧按库内名额保留。
	SetFishPaintFixedPoints(ctx context.Context, loc, fishKey string, points []FixedPoint, by string) error
	SetFishPaintSharedPoints(ctx context.Context, loc, fishKey string, points []FixedPoint, by string) error
	SetFishPaintGroup(ctx context.Context, loc, fishKey, group string, by string) error
	// FishLayer 返回鱼种静态活跃水层比例 [min,pref,max]（0~1），ok=false 表示无水层数据。
	// 给地图新增鱼时按本图最深处换算默认水层带；判鱼侧不读它。
	FishLayer(ctx context.Context, fishKey string) (min, pref, max float64, ok bool)
	FishPaintGroupFor(ctx context.Context, loc, fishKey string) string
	FishPaintGroupKeys(ctx context.Context, loc, group, exclude string) ([]string, error)
	SetFishPaintZoneEnabled(ctx context.Context, loc, fishKey string, enabled bool) error

	// 水域标记
	ListFishWaterCells(ctx context.Context, loc string) ([]WaterCell, error)
	ReplaceFishWaterCells(ctx context.Context, loc string, cells []WaterCell) error
	// 水域更新后裁剪全域鱼落在水外的热点格
	TrimGlobalHotspotsToWater(ctx context.Context, loc string, cells []WaterCell, by string) (int, int, error)

	// 活跃区
	// 生态化热点区聚团强度（fish_active_boost 真源，保留稀有度分档）
	UpdateFishBoost(ctx context.Context, loc, fishKey string, boost float64, source string) error
	FishBoostFor(ctx context.Context, loc, fishKey string) (boost float64, source string, found bool)
	// 逐鱼基础值：每条鱼自己的被除数，改一条只重算一条，不改全局 tunable。
	FishBoostBaseFor(ctx context.Context, loc, fishKey string) float64
	SetFishBoostBase(ctx context.Context, loc, fishKey string, base float64, by string) error
	// 稀有度手动 3 档覆盖：只改标记不改权重，所有按档位取的参数跟随手动档。0=取消覆盖。
	FishRarityOverrideFor(ctx context.Context, loc, fishKey string) int64
	SetFishRarityOverride(ctx context.Context, loc, fishKey string, rarity int64, by string) error
	// PreviewFishBoost 只读预览按候选 base/rarity 写入后的最终倍率（不落库），
	// 供倍率写入口做冷格下限校验。口径必须与真实写入一致，见 store 侧说明。
	PreviewFishBoost(ctx context.Context, loc, fishKey string, baseOverride float64, rarityOverride int64) float64

	// 渔获热点预标
	Hotspots(ctx context.Context, loc string) ([]HotSpotRow, error)

	// MapHalfWidthM 返回该水域地图半宽（米），给固定点半径做上限。
	// paint 不依赖 fishmaps：由原生侧注入。ok=false（未知地图）时用调用方默认档。
	MapHalfWidthM(ctx context.Context, loc string) (halfWidthM float64, ok bool)

	// 共享设施
	TunableGet(ctx context.Context, key string) (string, bool, error)
	TunableSet(ctx context.Context, key, value, by string) error
	QueuePush(ctx context.Context, payload string) error
	Audit(ctx context.Context, by, action, loc, detail string) error
	Warn(msg string, kv ...any)
	Actor(r *http.Request) string
}

// HotSpot / HotSpotRow 是热点预标返回结构。
type HotSpot struct {
	Spot    string `json:"spot"`
	Catches int64  `json:"catches"`
}

type HotSpotRow struct {
	FishKey string    `json:"fish_key"`
	Spots   []HotSpot `json:"spots"`
}

// Service 承载编辑器全部业务规则；无 DB、无 tunables、无 server 类型依赖。
type Service struct{ Deps Deps }

func NewService(d Deps) *Service { return &Service{Deps: d} }

// ListPaint 返回该水域全部鱼群设置与权重上限/预设。
func (sv *Service) ListPaint(ctx context.Context, loc string) (map[string]any, error) {
	rows, err := sv.Deps.ListFishPaint(ctx, loc)
	if err != nil {
		return nil, failed(err)
	}
	return map[string]any{
		"rows":         rows,
		"weight_limit": PaintWeightCap,
		"presets":      sv.Deps.FishPaintPresets(ctx, loc),
	}, nil
}

// ListBoosts 一次性返回本水域每条已配置鱼的热点倍率与来源。
// 生态编辑器在加载时取回，用来在涂热点/改倍率前即时校验「非热点格不低于 1」。
func (sv *Service) ListBoosts(ctx context.Context, loc string) map[string]any {
	out := map[string]any{}
	rows, err := sv.Deps.ListFishPaint(ctx, loc)
	if err != nil {
		return out
	}
	for _, p := range rows {
		b, source, ok := sv.Deps.FishBoostFor(ctx, loc, p.FishKey)
		if !ok || b <= 0 || math.IsNaN(b) || math.IsInf(b, 0) {
			continue
		}
		out[p.FishKey] = map[string]any{
			"boost":           math.Round(b*100) / 100,
			"base":            math.Round(sv.Deps.FishBoostBaseFor(ctx, loc, p.FishKey)*100) / 100,
			"source":          source,
			"rarity_override": sv.Deps.FishRarityOverrideFor(ctx, loc, p.FishKey),
		}
	}
	return out
}

// fallbackBoost 取该鱼倍率真源；缺失时按全天四项和 4、缺省基础值 DefaultBoostBase=15
// 算兜底（15÷4=3.75），不读 tunable、不写死 12。
// 注意兜底用的是编译期常量，不读 tunable fish_hotspot_boost_base：管理员把该 tunable
// 调离 15 后兜底不会跟随，这是已知差异，只在 fish_active_boost 整行缺失时触发。
// 倍率真源通常不失败（store 内部有 defaultFishActiveBoost 兜底），这里只防极端缺失。
func (sv *Service) fallbackBoost(ctx context.Context, loc, fishKey string) float64 {
	b, _, ok := sv.Deps.FishBoostFor(ctx, loc, fishKey)
	if ok && b > 0 && !math.IsNaN(b) && !math.IsInf(b, 0) {
		return b
	}
	return baitfirst.DefaultHotspotBoost(baitfirst.DefaultBoostBase, 4)
}

// floorExceeded 是冷格下限封顶的唯一判定：cap<=0 视为无约束；
// target 同时高于封顶和当前值才拦（已超限的历史配置仍允许往下调）。
// 启用热点这类"没有下调场景"的入口传 cur=负无穷，使其只判 target>cap。
func floorExceeded(capBoost, cur, target float64) bool {
	return capBoost > 0 && target > capBoost+0.005 && target > cur+0.005
}

// checkBoostFloor 是三个倍率写入口（SetBoost/SetBoostBase/SetRarity）共用的冷格下限护栏。
// target 是本次写入后的最终倍率（SetBoost 直接用入参，另两个入口用 PreviewFishBoost 换算）。
// 拦截条件与旧 SetBoost 内联写法逐字一致：cap>0 且 target 高于封顶、同时高于当前值才拦。
// 后一个条件保留"已超限的历史配置仍允许往下调"的既定口径，避免把用户卡死；配置合法时
// cur<=cap，target>cap 必然 target>cur，两写法等价，差异只发生在已超限态（放行一档）。
// hotspotFloorMaxBoost 按固定点几何重算，见该函数说明。
func (sv *Service) checkBoostFloor(ctx context.Context, loc, fishKey string, p *FishPaint, target float64) error {
	if p == nil {
		return nil
	}
	capBoost := sv.hotspotFloorMaxBoost(ctx, loc, p)
	if capBoost <= 0 {
		return nil
	}
	cur := sv.fallbackBoost(ctx, loc, fishKey)
	if floorExceeded(capBoost, cur, target) {
		return bad("热点倍率上限 " + strconv.FormatFloat(capBoost, 'f', 2, 64) +
			"：再高会让非热点格权重低于 1，请减少热点格或扩大活动区")
	}
	return nil
}

// checkBoostFloorOnActivate 用于「启用热点」这类不写倍率、但会让既有倍率生效的入口。
// 与 checkBoostFloor 共用 hotspotFloorMaxBoost 的封顶判定和文案；区别是这里没有
// "往下调"场景——target 就是当前倍率，checkBoostFloor 的 target>cur 条件永不成立，
// 用它等于不设防，关闭态的鱼开一下开关就能把超限倍率激活（第 3 轮 P3-4）。
func (sv *Service) checkBoostFloorOnActivate(ctx context.Context, loc, fishKey string, p *FishPaint) error {
	if p == nil {
		return nil
	}
	capBoost := sv.hotspotFloorMaxBoost(ctx, loc, p)
	if capBoost <= 0 {
		return nil
	}
	cur := sv.fallbackBoost(ctx, loc, fishKey)
	if floorExceeded(capBoost, math.Inf(-1), cur) {
		return bad("热点倍率上限 " + strconv.FormatFloat(capBoost, 'f', 2, 64) +
			"：再高会让非热点格权重低于 1，请减少热点格或扩大活动区")
	}
	return nil
}

// hotspotFloorMaxBoost 在一条鱼当前鱼群设置下，算出保证非热点格折算后权重
// 不低于 1 的最大倍率。与判鱼 hotspotActivityOf、前端 hotspotFloorInfo 三处同口径：
// 热点面积走 ActiveHotspotArea（0.5 m 并集采样），活动区走 FishActivityArea，
// 权重各乘 p.Weight，minCold 也等于 p.Weight（所有格权重相同）。
// 不用格心命中 HotspotHit 逐格累加——那是离散计数，与判鱼/前端的面积口径分叉，
// 同一配置会算出两个上限（审核 P2-3）。
// 没有有效热点、没有冷格或读不到水纹时返回 0（无约束，不做静默夹取）。
func (sv *Service) hotspotFloorMaxBoost(ctx context.Context, loc string, p *FishPaint) float64 {
	if p == nil || !p.ZoneEnabled {
		return 0
	}
	hot := ActiveHotspotArea(p.EffectiveHotspots())
	if hot <= 0 {
		return 0
	}
	water, _ := sv.Deps.ListFishWaterCells(ctx, loc)
	act := FishActivityArea(p, water)
	if act <= 0 || act <= hot {
		return 0
	}
	w := float64(p.Weight)
	return baitfirst.ClusterMaxBoost(w*act, w*hot, w)
}

// findPaint 取该鱼已落库的配置（用于判断热点格是否有新增）。
func (sv *Service) findPaint(ctx context.Context, loc, fishKey string) *FishPaint {
	rows, err := sv.Deps.ListFishPaint(ctx, loc)
	if err != nil {
		return nil
	}
	for i := range rows {
		if rows[i].FishKey == fishKey {
			return &rows[i]
		}
	}
	return nil
}

// SleptPoint 是一条被预算归一化自动休眠的热点，回传前端用于明确提示
// （哪条鱼的哪个点被休眠），用户可在编辑器里手动重新激活。
type SleptPoint struct {
	Loc     string  `json:"loc,omitempty"`
	FishKey string  `json:"fish_key,omitempty"`
	X       float64 `json:"x"`
	Z       float64 `json:"z"`
	Radius  float64 `json:"radius"`
	// Shared=true 表示被休眠的是同科临时热点（本鱼副本），不是该鱼自己的热点几何。
	Shared bool `json:"shared,omitempty"`
}

// SaveWarning 是一条主记录已落库、但调用方需要知道的部分失败。
// level=error 表示主记录可能暂不生效（缓存失效失败）；
// level=warn 表示同科派生数据未完全同步，下次保存或重启可修正。
type SaveWarning struct {
	Level   string `json:"level"`
	Message string `json:"message"`
}

func saveWarn(level, format string, args ...any) SaveWarning {
	return SaveWarning{Level: level, Message: fmt.Sprintf(format, args...)}
}

// hotspotBudgetExceeded 实现休眠预算口径：
//
//	热点并集面积 × 热点权重(base×boost) > 活动区面积 × 基础权重(base)
//
// 两边 base 相同可约掉，等价于 hotArea × boost > actArea。
// boost 无效时按 1 处理（退化成裸面积比较）。
func hotspotBudgetExceeded(hotArea, actArea, boost float64) bool {
	if math.IsNaN(boost) || math.IsInf(boost, 0) || boost <= 0 {
		boost = 1
	}
	return hotArea*boost > actArea
}

// normalizeHotspotDormancy 在「热点面积×倍率」超出活动区预算时把热点置休眠，
// 直到回到预算内。自身热点与同科临时热点都按正常热点参与预算；优先休眠临时点，
// 这样同科带来的超额不会永久压掉本鱼自己的热点——移出同科清空临时点即可恢复。
// 返回被休眠的点供前端提示；被休眠的自身热点可手动重新激活。
func normalizeHotspotDormancy(p *FishPaint, water []WaterCell, boost float64) []SleptPoint {
	if p == nil || !p.ZoneEnabled {
		return nil
	}
	// 分母与冷格封顶共用 FishActivityArea（复审 P4-1）：global 全图水域、
	// area 只看深度带；旧涂格、auto/band 兼容与 deep/DeepMinM 已随旧模型删除。
	actArea := FishActivityArea(p, water)
	if actArea <= 0 {
		return nil
	}
	guard := len(p.FixedPoints) + len(p.SharedPoints) + 1
	var slept []SleptPoint
	liveIndices := func(points []FixedPoint) []int {
		var live []int
		for i := range points {
			if !points[i].Dormant && points[i].Radius > 0 {
				live = append(live, i)
			}
		}
		return live
	}
	for hotspotBudgetExceeded(ActiveHotspotArea(p.EffectiveHotspots()), actArea, boost) && guard > 0 {
		guard--
		// 先睡临时点：同科热点是外部可撤销的，优先让它承担超额。
		// 同一批次内不区分面积/半径，按随机顺序挑；因此相同输入多次保存可能休眠不同的点。
		sharedLive := liveIndices(p.SharedPoints)
		if len(sharedLive) > 0 {
			idx := sharedLive[rand.Intn(len(sharedLive))]
			fp := &p.SharedPoints[idx]
			fp.Dormant = true
			slept = append(slept, SleptPoint{Loc: p.Loc, FishKey: p.FishKey, X: fp.X, Z: fp.Z, Radius: fp.Radius, Shared: true})
			continue
		}
		ownLive := liveIndices(p.FixedPoints)
		if len(ownLive) == 0 {
			break
		}
		idx := ownLive[rand.Intn(len(ownLive))]
		fp := &p.FixedPoints[idx]
		fp.Dormant = true
		slept = append(slept, SleptPoint{Loc: p.Loc, FishKey: p.FishKey, X: fp.X, Z: fp.Z, Radius: fp.Radius})
	}
	return slept
}

// persistHotspotDormancy 把预算归一化后的自身/临时热点休眠状态写回库。
// 只写 JSON 列，不动权重、水层、模式、科组等任何逐鱼独立配置。
// 落库前必须重算 Active：它参与序列化与 FixedPointDedupKey，只改 Dormant 会写出
// active:true,dormant:true 的自相矛盾行（铁律 §1.2）；启用/水域/科组/删除/同科重算
// 五条路径都经这里，一处修全覆盖。
func (sv *Service) persistHotspotDormancy(ctx context.Context, loc, fishKey, actor string, p *FishPaint) error {
	sv.refreshFixedPoints(p)
	if err := sv.Deps.SetFishPaintFixedPoints(ctx, loc, fishKey, p.FixedPoints, actor); err != nil {
		return err
	}
	return sv.Deps.SetFishPaintSharedPoints(ctx, loc, fishKey, p.SharedPoints, actor)
}

// normalizeFishBudget 按 fishKey 读取一条鱼的最新配置后重算预算。
// 仅在调用方手里没有已加载配置时使用；同科重算应走 normalizeFishBudgetFor，
// 复用开头一次整表加载的成员对象，避免逐成员再查整表。
func (sv *Service) normalizeFishBudget(ctx context.Context, loc, fishKey, actor string, cells []WaterCell) ([]SleptPoint, error) {
	p := sv.findPaint(ctx, loc, fishKey)
	if p == nil {
		return nil, nil
	}
	return sv.normalizeFishBudgetFor(ctx, p, actor, cells)
}

// normalizeFishBudgetFor 对已加载的一条鱼配置重算自身+临时热点预算并落库。
// p 由调用方一次查好传入（同科成员来自 recomputeGroupShared 开头那次整表加载），
// 避免逐成员再查整表；几何已在加载/normalizeSharedPoints 时归一，与重新读库等价。
// cells 一次查好传入复用；nil 时自行查询兜底。
func (sv *Service) normalizeFishBudgetFor(ctx context.Context, p *FishPaint, actor string, cells []WaterCell) ([]SleptPoint, error) {
	if p == nil {
		return nil, nil
	}
	loc, fishKey := p.Loc, p.FishKey
	if len(cells) == 0 {
		var err error
		cells, err = sv.Deps.ListFishWaterCells(ctx, loc)
		if err != nil {
			return nil, nil
		}
	}
	slept := normalizeHotspotDormancy(p, cells, sv.fallbackBoost(ctx, loc, fishKey))
	if len(slept) == 0 {
		return nil, nil
	}
	for i := range slept {
		slept[i].Loc, slept[i].FishKey = loc, fishKey
	}
	if err := sv.persistHotspotDormancy(ctx, loc, fishKey, actor, p); err != nil {
		return nil, err
	}
	return slept, nil
}

// defaultLayerDepthFor 给一条新鱼按本图活跃水层算默认水层数据：
// 活动带 = [min×maxD, max×maxD]，最爱水深 = pref×maxD 夹在带内，两位小数。
// maxD 取本图已落库水域格的最深处。取不到鱼种层数据或本图水域时返回 ok=false。
func (sv *Service) defaultLayerDepthFor(ctx context.Context, loc, fishKey string) ([][2]float64, float64, bool) {
	minL, prefL, maxL, ok := sv.Deps.FishLayer(ctx, fishKey)
	if !ok {
		return nil, 0, false
	}
	cells, err := sv.Deps.ListFishWaterCells(ctx, loc)
	if err != nil {
		return nil, 0, false
	}
	maxDepth := 0.0
	for _, c := range cells {
		if c.Depth > maxDepth {
			maxDepth = c.Depth
		}
	}
	if maxDepth <= 0 {
		return nil, 0, false
	}
	maxD := maxDepth
	r2 := func(v float64) float64 { return math.Round(v*100) / 100 }
	lo := r2(math.Max(0.01, math.Min(maxD, minL*maxD)))
	hi := r2(math.Max(lo+0.01, math.Min(maxD, maxL*maxD)))
	pref := r2(math.Max(lo, math.Min(hi, prefL*maxD)))
	return [][2]float64{{lo, hi}}, pref, true
}

// sharedPointKey 用几何签名识别同一个临时热点，保留本鱼已经设过的休眠状态。
func sharedPointKey(fp FixedPoint) string {
	return strconv.FormatFloat(roundCoord(fp.X), 'f', 1, 64) + "," +
		strconv.FormatFloat(roundCoord(fp.Z), 'f', 1, 64) + "," +
		strconv.FormatFloat(roundCoord(fp.Radius), 'f', 1, 64) + "," + fp.Shape
}

// recomputeGroupShared 按当前科组重算每条成员的「同科临时热点」：
// 内容 = 同科其它鱼自身激活热点的并集。这些点在本鱼身上按正常热点参与面积并集、
// 预算休眠、零和折算与落点命中；只有归属是可撤销的。
// cells 一次查好后传给全部成员的预算归一；warnSink 收集派生数据失败供调用方回传。
func (sv *Service) recomputeGroupShared(ctx context.Context, loc, group, actor string, cells []WaterCell, warnSink *[]SaveWarning) []SleptPoint {
	group = strings.TrimSpace(group)
	if group == "" {
		return nil
	}
	all, err := sv.Deps.ListFishPaint(ctx, loc)
	if err != nil {
		sv.Deps.Warn("重算同科临时热点失败", "loc", loc, "group", group, "err", err)
		if warnSink != nil {
			*warnSink = append(*warnSink, saveWarn("warn", "同科 %s 临时热点未重算: %v", group, err))
		}
		return nil
	}
	members := make([]FishPaint, 0, len(all))
	for i := range all {
		if strings.TrimSpace(all[i].Group) == group {
			members = append(members, all[i])
		}
	}
	var slept []SleptPoint
	for i := range members {
		prevDormant := make(map[string]bool, len(members[i].SharedPoints))
		for _, fp := range members[i].SharedPoints {
			prevDormant[sharedPointKey(fp)] = fp.Dormant
		}
		shared := make([]FixedPoint, 0)
		for j := range members {
			if i == j {
				continue
			}
			for _, fp := range members[j].FixedPoints {
				if fp.Dormant || fp.Radius <= 0 {
					continue
				}
				fp.Source = "group_shared"
				fp.Dormant = prevDormant[sharedPointKey(fp)]
				shared = append(shared, fp)
			}
		}
		me := members[i]
		me.SharedPoints = shared
		me.NormalizeSharedPoints()
		// 共享点来自其他鱼的自身热点，可能仍是旧库里的超限半径。派生写入前
		// 必须按当前地图半宽重新夹取，否则会绕过 SavePaint/SetFixedPoints 的护栏。
		sv.clampRadiusToMap(ctx, &me)
		if err := sv.Deps.SetFishPaintSharedPoints(ctx, loc, me.FishKey, me.SharedPoints, actor); err != nil {
			sv.Deps.Warn("写同科临时热点失败", "loc", loc, "fish", me.FishKey, "err", err)
			if warnSink != nil {
				*warnSink = append(*warnSink, saveWarn("warn", "同科鱼 %s 的临时热点未写入: %v", me.FishKey, err))
			}
			continue
		}
		more, err := sv.normalizeFishBudgetFor(ctx, &me, actor, cells)
		if err != nil {
			sv.Deps.Warn("同科临时热点预算重算失败", "loc", loc, "fish", me.FishKey, "err", err)
			if warnSink != nil {
				*warnSink = append(*warnSink, saveWarn("warn", "同科鱼 %s 的热点预算未重算: %v", me.FishKey, err))
			}
			continue
		}
		slept = append(slept, more...)
		refreshed := false
		for _, s := range more {
			if !s.Shared {
				refreshed = true
				break
			}
		}
		if refreshed {
			// normalizeFishBudgetFor 已就地更新 me 的自身热点休眠状态并写库，
			// 直接回写 members[i] 供后续成员构造 shared 时跳过已休眠点，无需再查整表。
			members[i] = me
		}
	}
	return slept
}

// SetGroup 加入/退出同科。加入时按自身面积权重校验并自动休眠超额热点；
// 退出时清空该鱼全部临时热点、重算自身热点有效性，并更新旧科组其它成员的临时热点。
func (sv *Service) SetGroup(ctx context.Context, loc, fishKey, group, actor string) ([]SleptPoint, error) {
	loc, fishKey, group = strings.TrimSpace(loc), strings.TrimSpace(fishKey), strings.TrimSpace(group)
	if loc == "" || fishKey == "" {
		return nil, bad("参数错误：缺少水域或鱼种")
	}
	if len([]rune(group)) > 32 {
		return nil, bad("分组名不能超过 32 字")
	}
	p := sv.findPaint(ctx, loc, fishKey)
	if p == nil {
		return nil, bad("该鱼还没有鱼群设置: " + fishKey)
	}
	oldGroup := strings.TrimSpace(p.Group)
	if oldGroup == group {
		return nil, nil
	}
	if err := sv.Deps.SetFishPaintGroup(ctx, loc, fishKey, group, actor); err != nil {
		return nil, failed(err)
	}
	// 一次取全图水纹，供本鱼预算归一与两次同科重算共用；
	// 成员循环里 recomputeGroupShared 会把它透传给每个成员，避免逐成员重复扫描。
	cells, _ := sv.Deps.ListFishWaterCells(ctx, loc)
	var slept []SleptPoint
	np := *p
	np.Group = group
	if group == "" {
		if err := sv.Deps.SetFishPaintSharedPoints(ctx, loc, fishKey, nil, actor); err != nil {
			return nil, failed(err)
		}
		np.SharedPoints = nil
		if len(cells) > 0 {
			more := normalizeHotspotDormancy(&np, cells, sv.fallbackBoost(ctx, loc, fishKey))
			for i := range more {
				more[i].Loc, more[i].FishKey = loc, fishKey
			}
			if len(more) > 0 {
				if err := sv.persistHotspotDormancy(ctx, loc, fishKey, actor, &np); err != nil {
					return nil, failed(err)
				}
				slept = append(slept, more...)
			}
		}
	} else {
		slept = append(slept, sv.recomputeGroupShared(ctx, loc, group, actor, cells, nil)...)
	}
	if oldGroup != "" && oldGroup != group {
		slept = append(slept, sv.recomputeGroupShared(ctx, loc, oldGroup, actor, cells, nil)...)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_group_change", loc,
		"fish="+fishKey+" old="+oldGroup+" group="+group+" slept="+strconv.Itoa(len(slept)))
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return slept, nil
}

// warnHotspotWater 检查这条鱼的热点几何是否落在已涂水域内。
// 热点来自真实鱼实测数据，水深是模拟值，因此这里只返回告警、绝不硬拦写入
// （§1.2 数据来源口径）。全域/区域鱼同判，不再有 mode=="area" 早退。
func (sv *Service) warnHotspotWater(ctx context.Context, p *FishPaint) []string {
	if p == nil {
		return nil
	}
	hotspots := p.EffectiveHotspots()
	if len(hotspots) == 0 {
		return nil
	}
	cells, err := sv.Deps.ListFishWaterCells(ctx, p.Loc)
	if err != nil {
		return []string{"水纹读取失败，热点落水检查跳过: " + err.Error()}
	}
	water := make(map[[2]int]struct{}, len(cells))
	for _, c := range cells {
		if c.Depth > 0 {
			water[[2]int{c.GX, c.GZ}] = struct{}{}
		}
	}
	if len(water) == 0 {
		return nil // 没有已涂水域时整图按水域处理
	}
	var outside [][2]int
	for _, hs := range hotspots {
		g := [2]int{int(math.Floor(hs.X / CellM)), int(math.Floor(hs.Z / CellM))}
		if _, ok := water[g]; !ok {
			outside = append(outside, g)
		}
	}
	if len(outside) == 0 {
		return nil
	}
	return []string{"热点中心落在已涂水域之外（不影响保存）: " + formatPoints(outside)}
}

// 编辑器只传 0.1 米精度的热点中心。按位置匹配旧记录，不能按数组下标匹配，
// 因为删除、重排和批量拖动都会改变下标。半径和玩家站位不影响渔获来源。
func reconcileCatchPositions(points, old []FixedPoint) {
	positions := make(map[[2]float64][][2]float64)
	for _, fp := range old {
		if x, z, ok := fp.CatchPosition(); ok {
			key := [2]float64{roundCoord(x), roundCoord(z)}
			positions[key] = append(positions[key], [2]float64{x, z})
		}
	}
	for i := range points {
		fp := &points[i]
		if strings.TrimSpace(fp.Source) != "catch_table" {
			continue
		}
		key := [2]float64{roundCoord(fp.X), roundCoord(fp.Z)}
		matches := positions[key]
		if len(matches) == 0 || !fp.XPresent || !fp.ZPresent {
			fp.Source, fp.catchXZ = "manual", nil
			continue
		}
		fp.catchXZ, positions[key] = &matches[0], matches[1:]
	}
}

// SavePaint 保存一条鱼的鱼群设置，并按分组规则同步同科鱼的活跃区模式与固定点位。
// 除落库外还做三件兼容期保护：
//  1. 水深活动带/偏爱水深为空时回填库内旧值，全新鱼按本图活跃水层换算默认值；
//  2. 同科临时热点不随前端 JSON 上送，科组未变则继承库内副本；
//  3. 按「热点面积×倍率 > 活动区面积」自动休眠超额热点，返回被休眠的点供前端提示。
//
// 返回的 slept 是本次被自动休眠的热点列表；warnings 收集主记录已落库但未能同步的部分。
// 分级：本鱼数据写失败（含清临时热点）与校验失败直接返回 error，不进 warnings；
// 同科派生数据同步失败记 warn；缓存失效指令推送失败记 error 级 warning（主记录已落库，
// 但页面可能仍读旧缓存，调用方须提示刷新）。出错时 slept/warnings 为 nil。
func (sv *Service) SavePaint(ctx context.Context, p *FishPaint, actor string) ([]SleptPoint, []SaveWarning, error) {
	exists, err := sv.Deps.FishExists(ctx, p.FishKey)
	if err != nil {
		return nil, nil, failed(err)
	}
	if !exists {
		return nil, nil, bad("未知鱼种: " + p.FishKey)
	}
	old := sv.findPaint(ctx, p.Loc, p.FishKey)
	var previous []FixedPoint
	if old != nil {
		previous = old.FixedPoints
	}
	reconcileCatchPositions(p.FixedPoints, previous)
	var warnings []SaveWarning
	// 水纹全图查询一次，供本鱼预算归一与两次同科重算共用（海图 94830 格，避免逐成员重查）。
	cells, cellsErr := sv.Deps.ListFishWaterCells(ctx, p.Loc)
	if cellsErr != nil {
		// 水纹读不到时活动区面积为 0，休眠预算会整段跳过；主记录仍可保存，但要告知。
		warnings = append(warnings, saveWarn("warn", "水纹读取失败，热点休眠预算未执行: %v", cellsErr))
		sv.Deps.Warn("水纹读取失败", "loc", p.Loc, "err", cellsErr)
	}
	// 水深活动带 / 偏爱水深：老前端不携带这两个键时，空值按「未配置」继承旧行
	// （保护历史数据）；整行保存显式带键时（UnmarshalJSON 置 Provided），
	// 空数组/0 就是清空意图，不再被旧值顶回——与 fixed/shared 四列同口径。
	needBands := !p.DepthBandsProvided && len(p.DepthBands) == 0
	needPref := !p.PrefDepthProvided && p.PrefDepth <= 0
	if needBands || needPref {
		if old != nil {
			if needBands {
				p.DepthBands = old.DepthBands
			}
			if needPref {
				p.PrefDepth = old.PrefDepth
			}
		} else if needBands && needPref {
			if bands, pref, ok := sv.defaultLayerDepthFor(ctx, p.Loc, p.FishKey); ok {
				p.DepthBands = bands
				p.PrefDepth = pref
			}
		}
	}
	// 同科临时热点不随前端 JSON 上送：科组没变就继承库里的本鱼副本（含本鱼自己的休眠标记）；
	// 科组变了则先清空，保存后再按新科组重算。继承必须在夹半径和封顶检查之前，
	// 否则旧共享点会绕过地图半宽上限，也不进入本次冷格封顶计算。
	if old != nil && strings.TrimSpace(old.Group) == strings.TrimSpace(p.Group) {
		p.SharedPoints = old.SharedPoints
	} else {
		p.SharedPoints = nil
	}
	// 后续落水检查/预算/封顶都基于夹后半径，自身点和继承的共享点必须同批处理。
	sv.clampRadiusToMap(ctx, p)
	limit := PaintWeightCap
	if p.Weight < 1 || p.Weight > limit {
		return nil, nil, bad("基础权重需在 1–" + strconv.Itoa(limit) + " 之间")
	}
	for _, msg := range sv.warnHotspotWater(ctx, p) {
		warnings = append(warnings, saveWarn("warn", "%s", msg))
	}
	// 热点几何变化（或从关闭状态启用）时校验最低权重：非热点格不得低于 1。
	// 之前已经落库的违规配置不因此卡死，用户缩小热点或降倍率仍可保存。
	// 注意（审核 P1「保存清空旧热点格」）：PR-4 起热点唯一来源是固定点几何，
	// cells_json / zone_cells_json 已删，本函数按 areaSig(EffectiveHotspots()) 比较
	// 新旧几何，不再有 NormalizeZoneCells / sameZoneCells 那类「前端没传涂格就把旧格清空」
	// 的路径；保存一条鱼不会抹掉其它鱼或其它点位的热点。
	if p.ZoneEnabled && len(p.EffectiveHotspots()) > 0 {
		oldSig := ""
		if old != nil {
			oldSig = areaSig(old.EffectiveHotspots())
		}
		if old == nil || !old.ZoneEnabled || oldSig != areaSig(p.EffectiveHotspots()) {
			if capBoost := sv.hotspotFloorMaxBoost(ctx, p.Loc, p); capBoost > 0 {
				if b := sv.fallbackBoost(ctx, p.Loc, p.FishKey); b > capBoost+0.005 {
					return nil, nil, bad("热点区已达下限：当前倍率 " + strconv.FormatFloat(b, 'f', 2, 64) +
						" 会让非热点格权重低于 1（最多 " + strconv.FormatFloat(capBoost, 'f', 2, 64) +
						" 倍），请减少热点格或降低倍率")
				}
			}
		}
	}
	// 按「热点面积×倍率 > 活动区面积」自动休眠若干热点，回到预算内并回传提示。
	// 复用上面那次水纹查询，不再逐成员重查。
	var slept []SleptPoint
	if len(cells) > 0 {
		boost := sv.fallbackBoost(ctx, p.Loc, p.FishKey)
		for _, s := range normalizeHotspotDormancy(p, cells, boost) {
			s.Loc, s.FishKey = p.Loc, p.FishKey
			slept = append(slept, s)
		}
	}
	// 切到「区域」时校验热点面积不超出活动区可承载量。
	if old != nil && old.Mode != p.Mode && p.Mode == "area" {
		if p.ZoneEnabled && ActiveHotspotCount(p.EffectiveHotspots()) > 0 {
			capBoost := sv.hotspotFloorMaxBoost(ctx, p.Loc, p)
			b := sv.fallbackBoost(ctx, p.Loc, p.FishKey)
			if floorExceeded(capBoost, math.Inf(-1), b) {
				limit := strconv.FormatFloat(capBoost, 'f', 2, 64)
				return nil, nil, bad("切到「区域」失败：热点面积已超出活动区可承载量（当前倍率 " +
					strconv.FormatFloat(b, 'f', 2, 64) + "，最多 " + limit + " 倍）。" +
					"请先扩大水深活动带或缩小热点半径，热点与活动区都不会被改动")
			}
		}
	}
	// 热点几何可能刚被手改：按当前开关/休眠/半径重算 Active。
	sv.refreshFixedPoints(p)
	if err := sv.Deps.SaveFishPaint(ctx, p, actor); err != nil {
		return nil, nil, bad(err.Error())
	}
	// 自身几何/权重/水层按 (loc,fish_key) 逐鱼独立；同科只同步「临时热点」与
	// ZoneEnabled 开关；临时热点按正常热点参与全部计算。
	group := strings.TrimSpace(p.Group)
	if group == "" {
		// 本鱼自己的临时热点属于本鱼数据，清不掉就报 error，不静默。
		if err := sv.Deps.SetFishPaintSharedPoints(ctx, p.Loc, p.FishKey, nil, actor); err != nil {
			return slept, warnings, failed(err)
		}
	} else {
		slept = append(slept, sv.recomputeGroupShared(ctx, p.Loc, group, actor, cells, &warnings)...)
		peers, e := sv.Deps.FishPaintGroupKeys(ctx, p.Loc, group, p.FishKey)
		if e != nil {
			warnings = append(warnings, saveWarn("warn", "读取同科鱼失败，科组开关未同步: %v", e))
			sv.Deps.Warn("同步同科活跃区配置失败", "loc", p.Loc, "group", group, "err", e)
		} else {
			for _, peer := range peers {
				if e := sv.Deps.SetFishPaintZoneEnabled(ctx, p.Loc, peer, p.ZoneEnabled); e != nil {
					warnings = append(warnings, saveWarn("warn", "同科鱼 %s 的活跃区开关未同步: %v", peer, e))
					sv.Deps.Warn("同步同科活跃区开关失败", "loc", p.Loc, "fish", peer, "err", e)
				}
			}
		}
	}
	if old != nil && strings.TrimSpace(old.Group) != "" && strings.TrimSpace(old.Group) != group {
		slept = append(slept, sv.recomputeGroupShared(ctx, p.Loc, strings.TrimSpace(old.Group), actor, cells, &warnings)...)
	}
	if err := sv.Deps.Audit(ctx, actor, "fish_paint_save", p.Loc,
		"fish="+p.FishKey+" mode="+p.Mode+" weight="+strconv.Itoa(p.Weight)+
			" zone_enabled="+strconv.FormatBool(p.ZoneEnabled)+" spots="+strconv.Itoa(len(p.FixedPoints))+
			" slept="+strconv.Itoa(len(slept))); err != nil {
		warnings = append(warnings, saveWarn("warn", "审计记录失败: %v", err))
	}
	// 缓存失效失败主记录已落库，但页面可能读到旧值，记 error 级 warning 提示刷新。
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": p.Loc})
	if err := sv.Deps.QueuePush(ctx, string(payload)); err != nil {
		warnings = append(warnings, saveWarn("error", "缓存刷新指令未送达，页面可能显示旧数据: %v", err))
	}
	return slept, warnings, nil
}

// SetZoneEnabled 即时打开/关闭一条鱼的活跃区，推 rebuild 后立即生效。
// 启用分支走与 SavePaint 同一套护栏（第 3 轮 P3-4）：超限倍率直接拒、超预算先休眠，
// 避免"关着的鱼开一下开关"绕过预算与封顶。关闭分支保持轻量，不做任何计算。
// 返回本次被休眠的点供前端提示（与 SavePaint 同形状），关闭时恒为 nil。
func (sv *Service) SetZoneEnabled(ctx context.Context, loc, fishKey string, enabled bool, actor string) ([]SleptPoint, error) {
	loc = strings.TrimSpace(loc)
	fishKey = strings.TrimSpace(fishKey)
	if loc == "" || fishKey == "" {
		return nil, bad("参数错误：缺少水域或鱼种")
	}
	var slept []SleptPoint
	var p *FishPaint
	if enabled {
		p = sv.findPaint(ctx, loc, fishKey)
		if p == nil {
			return nil, bad("该鱼还没有鱼群设置")
		}
		// 护栏函数都先看 ZoneEnabled，存库里是关闭态会直接短路；
		// 先用"即将启用"的配置副本算，但封顶被拒时不写 zone_enabled。
		p.ZoneEnabled = true
		if err := sv.checkBoostFloorOnActivate(ctx, loc, fishKey, p); err != nil {
			return nil, err
		}
		cells, _ := sv.Deps.ListFishWaterCells(ctx, loc)
		cur := sv.fallbackBoost(ctx, loc, fishKey)
		for _, s := range normalizeHotspotDormancy(p, cells, cur) {
			s.Loc, s.FishKey = loc, fishKey
			slept = append(slept, s)
		}
	}
	// 先落休眠再开开关（窄写，只写两张 JSON 列）：休眠写失败时开关保持关闭，
	// 不会出现"开关已开、休眠未落库"的越权态；若开关写失败，最多留下已休眠但未启用，安全。
	// 跨调用无事务，二选一：反过来先开开关会更糟（超限倍率被激活但休眠没落库）。
	// 极端失败下允许 active 先于 zone_enabled 为真（库里 active:true / zone_enabled:0，
	// 即 N1 的反方向瞬时窗口）；这是可接受的降级态，下次保存鱼群设置 refreshFixedPoints 自动纠正。
	if enabled && len(slept) > 0 {
		if err := sv.persistHotspotDormancy(ctx, loc, fishKey, actor, p); err != nil {
			return nil, failed(err)
		}
	}
	if err := sv.Deps.SetFishPaintZoneEnabled(ctx, loc, fishKey, enabled); err != nil {
		return nil, failed(err)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_zone_enabled", loc,
		"fish="+fishKey+" enabled="+strconv.FormatBool(enabled)+" slept="+strconv.Itoa(len(slept)))
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return slept, nil
}

// SetBoost 即时写一条鱼的热点区聚团强度（fish_active_boost 真源）。
// 只有基础权重/格权重受 PaintWeightCap=199 限制；倍率本身不设固定上限，
// 但已有热点区时按「非热点格折算后权重不得低于 1」动态封顶。
func (sv *Service) SetBoost(ctx context.Context, loc, fishKey string, boost float64, actor string) error {
	loc = strings.TrimSpace(loc)
	fishKey = strings.TrimSpace(fishKey)
	if loc == "" || fishKey == "" {
		return bad("参数错误：缺少水域或鱼种")
	}
	if math.IsNaN(boost) || math.IsInf(boost, 0) || boost <= 0 {
		return bad("热点倍率需为大于 0 的有限数值")
	}
	// 已有生效热点区时拦住会把非热点格拉到 1 以下的倍率；
	// 历史上已超限的配置仍允许往下调（不把用户卡死）。三入口同一判定，见 checkBoostFloor。
	if err := sv.checkBoostFloor(ctx, loc, fishKey, sv.findPaint(ctx, loc, fishKey), boost); err != nil {
		return err
	}
	if err := sv.Deps.UpdateFishBoost(ctx, loc, fishKey, boost, actor); err != nil {
		return failed(err)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_hotspot_boost", loc,
		"fish="+fishKey+" boost="+strconv.FormatFloat(boost, 'f', 2, 64))
	// 与 SetBoostBase / SetRarity 同口径：推 invalidate_fish_paint 让 gameserver
	// 同时清 fishPaintCache 与 fishBoostCache，倍率改动即时生效。
	// 旧 op invalidate_fish_active_zones 已随旧活跃区重掷链删除，mailbox 落到
	// default 只打「未知管理指令」，不会清倍率缓存（审核 P2-2）。
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return nil
}

// SetBoostBase 只改一条鱼的倍率基础值：后端按该鱼昼夜曲线重算它自己的倍率并落库。
// 不写全局 tunable、不重算其它鱼；6/8 两档同样可以逐鱼改。
func (sv *Service) SetBoostBase(ctx context.Context, loc, fishKey string, base float64, actor string) error {
	loc = strings.TrimSpace(loc)
	fishKey = strings.TrimSpace(fishKey)
	if loc == "" || fishKey == "" {
		return bad("参数错误：缺少水域或鱼种")
	}
	if base <= 0 || math.IsNaN(base) || math.IsInf(base, 0) {
		return bad("倍率基础值需为大于 0 的有限数值")
	}
	// 与 SetBoost 同一冷格下限护栏：先预览按新 base 写入后的最终倍率（rarity 不变，传 -1）。
	target := sv.Deps.PreviewFishBoost(ctx, loc, fishKey, base, -1)
	if err := sv.checkBoostFloor(ctx, loc, fishKey, sv.findPaint(ctx, loc, fishKey), target); err != nil {
		return err
	}
	if err := sv.Deps.SetFishBoostBase(ctx, loc, fishKey, base, actor); err != nil {
		return failed(err)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_boost_base", loc,
		"fish="+fishKey+" base="+strconv.FormatFloat(base, 'f', 2, 64))
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return nil
}

// SetRarity 手动指定一条鱼的稀有度档位（3 档自由度）：只改标记不改权重，
// 所有按档位取的参数（基础值 6/8/15、展示标签）跟随手动档。0=取消覆盖按权重分档。
func (sv *Service) SetRarity(ctx context.Context, loc, fishKey string, rarity int64, actor string) error {
	loc = strings.TrimSpace(loc)
	fishKey = strings.TrimSpace(fishKey)
	if loc == "" || fishKey == "" {
		return bad("参数错误：缺少水域或鱼种")
	}
	if rarity != 0 && rarity != 1 && rarity != 2 && rarity != 4 {
		return bad("稀有度只能是 1/2/4 或 0")
	}
	// 与 SetBoost 同一冷格下限护栏：预览按新档位写入后的最终倍率（base 不变，传 0）。
	// SetRarity(0) 取消覆盖、方向不定，靠 target 与 cur 比较天然处理，不做硬拦。
	target := sv.Deps.PreviewFishBoost(ctx, loc, fishKey, 0, rarity)
	if err := sv.checkBoostFloor(ctx, loc, fishKey, sv.findPaint(ctx, loc, fishKey), target); err != nil {
		return err
	}
	if err := sv.Deps.SetFishRarityOverride(ctx, loc, fishKey, rarity, actor); err != nil {
		return failed(err)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_rarity_override", loc,
		"fish="+fishKey+" rarity="+strconv.FormatInt(rarity, 10))
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return nil
}

// GetBoost 读一条鱼当前聚团强度真源。
func (sv *Service) GetBoost(ctx context.Context, loc, fishKey string) (float64, bool) {
	b, _, ok := sv.GetBoostInfo(ctx, loc, fishKey)
	return b, ok
}

// GetBoostInfo 连同来源一起返回，供生态编辑器区分默认分档与手改值：
// 没有热点区时对默认分档显示倍率 1，手改过的值照常显示、照常参与计算。
func (sv *Service) GetBoostInfo(ctx context.Context, loc, fishKey string) (float64, string, bool) {
	return sv.Deps.FishBoostFor(ctx, strings.TrimSpace(loc), strings.TrimSpace(fishKey))
}

// DeletePaint / ClearPaint 删除配置后推细粒度缓存失效指令。
func (sv *Service) DeletePaint(ctx context.Context, loc, fishKey, actor string) error {
	old := sv.findPaint(ctx, loc, fishKey)
	if err := sv.Deps.DeleteFishPaint(ctx, loc, fishKey); err != nil {
		return failed(err)
	}
	// 同科成员不再能共享这条鱼的热点，更新其余成员的热点表。
	// 预取一次水纹供成员预算归一复用，避免逐成员重复全图扫描。
	if old != nil && strings.TrimSpace(old.Group) != "" {
		cells, _ := sv.Deps.ListFishWaterCells(ctx, loc)
		sv.recomputeGroupShared(ctx, loc, strings.TrimSpace(old.Group), actor, cells, nil)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_paint_delete", loc, "fish="+fishKey)
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return nil
}

func (sv *Service) ClearPaint(ctx context.Context, loc, actor string) error {
	if err := sv.Deps.ClearFishPaintLoc(ctx, loc); err != nil {
		return failed(err)
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_paint_clear", loc, "")
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return nil
}

// ListWater 返回该水域标记与该图最深水深。
// max_depth 取「库里已落库的水域格」的最大值：编辑器深度计的底端刻度就该是这张图
// 自己的最深处，而不是所有地图共用一个常量，也不能被尚未保存的涂抹带偏。
func (sv *Service) ListWater(ctx context.Context, loc string) (map[string]any, error) {
	rows, err := sv.Deps.ListFishWaterCells(ctx, loc)
	if err != nil {
		return nil, failed(err)
	}
	maxDepth := 0.0
	for _, c := range rows {
		if c.Depth > maxDepth {
			maxDepth = c.Depth
		}
	}
	return map[string]any{"rows": rows, "max_depth": maxDepth}, nil
}

// validWaterKinds 是四种合法水域类型。
var validWaterKinds = map[string]bool{"river": true, "sea": true, "pond": true, "dead": true}

// SaveWater 校验并整图替换水域标记；depth<=0 视为擦除。
// 返回 (有效水域格数, 被裁剪的水外热点格数, error)。
func (sv *Service) SaveWater(ctx context.Context, loc string, cells []WaterCell, actor string) (int, int, error) {
	clean := make([]WaterCell, 0, len(cells))
	seen := make(map[[2]int]bool, len(cells))
	for _, c := range cells {
		if c.GX < -FishCellAbsMax || c.GX > FishCellAbsMax || c.GZ < -FishCellAbsMax || c.GZ > FishCellAbsMax {
			return 0, 0, bad("水域格子坐标超出合理范围（±" + strconv.Itoa(FishCellAbsMax) + "）")
		}
		if math.IsNaN(c.Depth) || math.IsInf(c.Depth, 0) || c.Depth < 0 || c.Depth > WaterDepthMaxM {
			return 0, 0, bad("水深需在 0–255 米之间（精度到厘米）")
		}
		if !validWaterKinds[c.Kind] {
			return 0, 0, bad("未知水域类型: " + c.Kind)
		}
		k := [2]int{c.GX, c.GZ}
		if seen[k] {
			return 0, 0, bad("水域格子重复")
		}
		seen[k] = true
		if c.Depth > 0 {
			clean = append(clean, c)
		}
	}
	unchanged := false
	if current, err := sv.Deps.ListFishWaterCells(ctx, loc); err == nil {
		unchanged = sameWaterCells(clean, current)
	}
	trimFish, trimCells := 0, 0
	if !unchanged {
		if err := sv.Deps.ReplaceFishWaterCells(ctx, loc, clean); err != nil {
			return 0, 0, failed(err)
		}
		// 水域更新后同步裁剪所有鱼落在水外的固定点，保证热点不留在水外。
		var trimErr error
		trimFish, trimCells, trimErr = sv.Deps.TrimGlobalHotspotsToWater(ctx, loc, clean, actor)
		if trimErr != nil {
			sv.Deps.Warn("裁剪全域鱼水外热点失败", "loc", loc, "err", trimErr)
		}
		// 活动区面积是水纹的函数：水域缩小后原本合格的热点会超预算却保持激活。
		// 对本 loc 有生效几何且热点开着的鱼重算一次（复用上面替换后的 clean，不逐鱼查水纹）。
		// 只置休眠、不自动唤醒：扩水后已休眠的点保持休眠，需前端手动激活（既定设计）。
		if paints, err := sv.Deps.ListFishPaint(ctx, loc); err != nil {
			sv.Deps.Warn("读鱼鱼群设置失败，水域变更后热点预算未重算", "loc", loc, "err", err)
		} else {
			for i := range paints {
				p := &paints[i]
				if !p.ZoneEnabled || len(p.EffectiveHotspots()) == 0 {
					continue
				}
				if _, err := sv.normalizeFishBudgetFor(ctx, p, actor, clean); err != nil {
					sv.Deps.Warn("重算热点休眠预算失败", "loc", loc, "fish", p.FishKey, "err", err)
				}
			}
		}
	}
	_ = sv.Deps.Audit(ctx, actor, "fish_water_save", loc,
		"cells="+strconv.Itoa(len(clean))+" trim_fish="+strconv.Itoa(trimFish)+" trim_cells="+strconv.Itoa(trimCells))
	payloadBytes, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payloadBytes))
	return len(clean), trimCells, nil
}

// sameWaterCells 判断导入内容是否与当前整图一致。内置 00117 固定点含有少量
// 水外实测点；原样回导若被当作修改会触发裁剪并不可逆丢点，因此无变化必须跳过写入。
func sameWaterCells(a, b []WaterCell) bool {
	if len(a) != len(b) {
		return false
	}
	byCell := make(map[[2]int]WaterCell, len(a))
	for _, c := range a {
		byCell[[2]int{c.GX, c.GZ}] = c
	}
	for _, c := range b {
		old, ok := byCell[[2]int{c.GX, c.GZ}]
		if !ok || old.Kind != c.Kind || old.Depth != c.Depth {
			return false
		}
	}
	return true
}

// ZoneEditRequest 是手动移动单块活跃区/调整倍率的请求体。
type ZoneEditRequest struct {
	Loc        string    `json:"loc"`
	FishKey    string    `json:"fish_key"`
	TempWeight *float64  `json:"temp_weight"`
	Cells      *[][2]int `json:"cells"`
	Centers    *[][2]int `json:"centers"`
}

// ListHotspots 返回渔获热点预标数据。
func (sv *Service) ListHotspots(ctx context.Context, loc string, actor string) (map[string]any, error) {
	if loc == "" {
		return nil, bad("参数错误：缺少 loc")
	}
	rows, err := sv.Deps.Hotspots(ctx, loc)
	if err != nil {
		return nil, failed(err)
	}
	return map[string]any{"rows": rows}, nil
}

// FixedPointRow 是一条鱼当前热点（固定点）的读取视图（供鱼群迁徙等外部系统消费）。
// Points 同时包含自身热点与同科临时热点（Source=group_shared），两者在判鱼/预算/折算上等价。
type FixedPointRow struct {
	FishKey string       `json:"fish_key"`
	Enabled bool         `json:"zone_enabled"`
	Regions int          `json:"hotspot_regions"`
	Points  []FixedPoint `json:"points"`
	Outside [][2]int     `json:"outside"`
}

// ListFixedPoints 读本水域所有鱼的热点（含同科临时热点）。Active 在读取时现算。
func (sv *Service) ListFixedPoints(ctx context.Context, loc string) ([]FixedPointRow, error) {
	loc = strings.TrimSpace(loc)
	if loc == "" {
		return nil, bad("参数错误：缺少水域")
	}
	rows, err := sv.Deps.ListFishPaint(ctx, loc)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]FixedPointRow, 0, len(rows))
	for i := range rows {
		p := &rows[i]
		r := FixedPointRow{
			FishKey: p.FishKey,
			Enabled: p.ZoneEnabled,
			Points:  make([]FixedPoint, 0, len(p.FixedPoints)),
			Outside: make([][2]int, 0),
		}
		if p.ZoneEnabled {
			r.Regions = ActiveHotspotCount(p.EffectiveHotspots())
		}
		for _, fp := range append(append([]FixedPoint{}, p.FixedPoints...), p.SharedPoints...) {
			fp.Active = p.ZoneEnabled && !fp.Dormant && fp.Radius > 0
			if fp.Radius <= 0 {
				r.Outside = append(r.Outside, [2]int{fp.GX, fp.GZ})
			}
			r.Points = append(r.Points, fp)
		}
		out = append(out, r)
	}
	return out, nil
}

// SetFixedPoints 写一条鱼的全部热点（整体替换，空数组表示清空）。
// 每个点必须落在该鱼已有热点的半径内，命中后继承那个热点的半径/形状/休眠标记；
// 库里原本已有多个同热点点时按原有数量放行，额外重复上送忽略。
// 写库后按面积预算自动休眠并推缓存失效，返回写入点与被休眠点。
func (sv *Service) SetFixedPoints(ctx context.Context, loc, fishKey string, points []FixedPoint, actor string) ([]FixedPoint, []SleptPoint, error) {
	loc, fishKey = strings.TrimSpace(loc), strings.TrimSpace(fishKey)
	if loc == "" || fishKey == "" {
		return nil, nil, bad("参数错误：缺少水域或鱼种")
	}
	if len(points) > MaxHotspots {
		return nil, nil, bad("固定点数超过上限 " + strconv.Itoa(MaxHotspots))
	}
	p := sv.findPaint(ctx, loc, fishKey)
	if p == nil {
		return nil, nil, bad("该鱼还没有鱼群设置: " + fishKey)
	}
	if len(points) > 0 && !p.ZoneEnabled {
		return nil, nil, bad("该鱼热点区已关闭，先打开热点开关再写固定点")
	}
	accepted := make([]FixedPoint, 0, len(points))
	outside := make([][2]int, 0)
	usedHost := make(map[int]int, len(points))
	hostQuota := make(map[int]int, len(p.FixedPoints))
	for i := range p.FixedPoints {
		fp := p.FixedPoints[i]
		if fp.Radius <= 0 {
			continue
		}
		// 与下面写点用同一判据补格心：0 是合法世界坐标，只有标志位缺席才算缺坐标。
		// 库里旧点缺 x/z 时 XPresent=false，若按 (0,0) 算配额会把名额算给错误宿主。
		hx, hz := fp.X, fp.Z
		if !fp.XPresent {
			hx = (float64(fp.GX) + 0.5) * CellM
		}
		if !fp.ZPresent {
			hz = (float64(fp.GZ) + 0.5) * CellM
		}
		hostQuota[HotspotNearest(p.FixedPoints, hx, hz)]++
	}
	for _, fp := range points {
		if fp.GX < -FishCellAbsMax || fp.GX > FishCellAbsMax || fp.GZ < -FishCellAbsMax || fp.GZ > FishCellAbsMax {
			return nil, nil, bad("固定点坐标超出合理范围（±" + strconv.Itoa(FishCellAbsMax) + "）")
		}
		// 坐标语义只看 XPresent/ZPresent：显式写的 (0,0) 必须保留，缺字段才回推格心。
		// 之前用 wx==0&&wz==0 会把显式原点搬到 (4,4)，还可能命中错误宿主（第 3 轮 P3-1）。
		wx, wz := fp.X, fp.Z
		if !fp.XPresent {
			wx = (float64(fp.GX) + 0.5) * CellM
		}
		if !fp.ZPresent {
			wz = (float64(fp.GZ) + 0.5) * CellM
		}
		idx := HotspotNearest(p.FixedPoints, wx, wz)
		if idx < 0 {
			outside = append(outside, [2]int{fp.GX, fp.GZ})
			continue
		}
		limit := hostQuota[idx]
		if limit < 1 {
			limit = 1
		}
		if usedHost[idx] >= limit {
			continue
		}
		usedHost[idx]++
		host := p.FixedPoints[idx]
		fp.X, fp.Z = wx, wz
		fp.GX = int(math.Floor(wx / CellM))
		fp.GZ = int(math.Floor(wz / CellM))
		fp.Radius, fp.Shape = host.Radius, host.Shape
		fp.Dormant, fp.Hidden = host.Dormant, host.Hidden
		if fp.PX == 0 && fp.PZ == 0 {
			fp.PX, fp.PZ = host.PX, host.PZ
		}
		if fp.Source == "" {
			fp.Source = "manual"
		}
		fp.Active = true
		accepted = append(accepted, fp)
	}
	if len(outside) > 0 {
		return nil, nil, bad("固定点必须落在该鱼某个热点的半径内，越界点: " + formatPoints(outside))
	}
	// 显式标记本次提供了固定点字段（哪怕 accepted 为空）：store 见到它不再用
	// 库内旧点回填，空数组才能真正清空热点几何。
	reconcileCatchPositions(accepted, p.FixedPoints)
	p.FixedPoints = accepted
	p.FixedPointsProvided = true
	p.NormalizeFixedPoints()
	var slept []SleptPoint
	// 先按地图半宽夹半径：预算与封顶都按半径算面积，必须用夹后口径（与 SavePaint 同序）。
	sv.clampRadiusToMap(ctx, p)
	// 一次取全图水纹：本鱼预算归一与同科重算共用，避免成员循环里重复扫描。
	cells, _ := sv.Deps.ListFishWaterCells(ctx, p.Loc)
	if len(cells) > 0 {
		boost := sv.fallbackBoost(ctx, p.Loc, p.FishKey)
		for _, s := range normalizeHotspotDormancy(p, cells, boost) {
			s.Loc, s.FishKey = p.Loc, p.FishKey
			slept = append(slept, s)
		}
	}
	// 与 persistHotspotDormancy 同理：预算刚把点标成 Dormant，整行保存前必须
	// 同步 Active，否则这里会绕过窄写 helper 写出 active:true,dormant:true。
	sv.refreshFixedPoints(p)
	if err := sv.Deps.SaveFishPaint(ctx, p, actor); err != nil {
		return nil, nil, failed(err)
	}
	slept = append(slept, sv.recomputeGroupShared(ctx, loc, p.Group, actor, cells, nil)...)
	_ = sv.Deps.Audit(ctx, actor, "fish_fixed_points_save", loc,
		"fish="+fishKey+" points="+strconv.Itoa(len(p.FixedPoints))+
			" hotspots="+strconv.Itoa(ActiveHotspotCount(p.EffectiveHotspots()))+
			" slept="+strconv.Itoa(len(slept)))
	payload, _ := json.Marshal(map[string]any{"op": "invalidate_fish_paint", "loc": loc})
	_ = sv.Deps.QueuePush(ctx, string(payload))
	return p.FixedPoints, slept, nil
}

// defaultHalfWidthM 是未知地图（Deps 拿不到半宽）时的保守半径上限。
// 与历史固定上限一致，避免无地图数据时放开到危险尺度。
const defaultHalfWidthM = 200.0

// clampRadiusToMap 按地图半宽把固定点（自身 + 同科临时点）半径夹到上限。
// paint 不 import fishmaps：半宽经 Deps.MapHalfWidthM 注入；拿不到时用 defaultHalfWidthM。
// 只约束半径这一个几何量，不影响热点数量或采样上限（地图可扩展、热点可增长）。
// 必须在写库前调用：store 读侧 normalize 没有 loc 上下文，只做非负与精度归一。
func (sv *Service) clampRadiusToMap(ctx context.Context, p *FishPaint) {
	capM := defaultHalfWidthM
	if v, ok := sv.Deps.MapHalfWidthM(ctx, p.Loc); ok && v > 0 {
		capM = v
	}
	for i := range p.FixedPoints {
		if p.FixedPoints[i].Radius > capM {
			p.FixedPoints[i].Radius = capM
		}
	}
	for i := range p.SharedPoints {
		if p.SharedPoints[i].Radius > capM {
			p.SharedPoints[i].Radius = capM
		}
	}
}

// refreshFixedPoints 保存鱼群设置前按「热点开关 + 未休眠 + 半径有效」重算 Active。
// 自身点与同科临时点都写 JSON 且 Active 参与去重键，两处必须同规则刷新。
func (sv *Service) refreshFixedPoints(p *FishPaint) {
	for i := range p.FixedPoints {
		fp := &p.FixedPoints[i]
		fp.Active = p.ZoneEnabled && !fp.Dormant && fp.Radius > 0
	}
	for i := range p.SharedPoints {
		fp := &p.SharedPoints[i]
		fp.Active = p.ZoneEnabled && !fp.Dormant && fp.Radius > 0
	}
}

func formatPoints(pts [][2]int) string {
	parts := make([]string, 0, len(pts))
	for _, p := range pts {
		parts = append(parts, "("+strconv.Itoa(p[0])+","+strconv.Itoa(p[1])+")")
	}
	return strings.Join(parts, ",")
}
