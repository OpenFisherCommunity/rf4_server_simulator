package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"

	"rf4server/internal/store"
)

// 装备型号数值编辑。
//
// 覆盖写在主库（item_attr_override / reel_spec_override），由 item_def 视图合并生效，
// 服务端与客户端都从这一处取值；保存后向 gameserver 投递 apply_gear_override，把已经
// 躺在背包里的那件一起刷新——型号属性在实例创建时就抄进了快照，不刷新会出现"新买的
// 是新值、手上那件还是旧值"。

// gearScopeClient 表示这个数会写进下发给客户端的装备实例字段（客户端搏鱼／断线按它算）；
// gearScopeServer 表示只在服务端结算里用到（抛投距离、咬口、资格考试等）。
// 两者由实测确定，不是推测：见 internal/gameserver/gear_override_test.go。
//
// scope 只说明这个数进了哪条链，两条链最终都会体现在游戏里：写进实例的会立刻被客户端
// 拿去做搏鱼/断线判定；详情页上那几行数字则来自客户端启动时拉取的物品总表（1/4 的
// type_1），由 gear_config_patch.go 按覆盖表重写后下发，重新进入游戏即可看到。
// 目前只有鱼竿的属性块逐字节核对过，其余类别改了只影响判定。
const (
	gearScopeClient = "client"
	gearScopeServer = "server"

	// gearRootSpecKey 是轮根强度的虚拟键：它不在 attrs_json 里，另存 reel_spec_override。
	gearRootSpecKey = "__root_spec__"

	// gearRodXPBonusKey 是鱼竿经验加成的虚拟键：它不在 attrs_json 顶层，而在
	// dmcgapifbdm 数组里（fopbhlmkcpe=9 的那一项，kdhkgjcjpel 是 F32 位型的加成比率，
	// 0.25/0.5/1 分别对应 25%/50%/100%）。所以不能按普通路径读写，保存时要把整个
	// 数组重建后整体替换。
	gearRodXPBonusKey = "__rod_xp_bonus__"

	// gearRodBigReelKey 是「可装大号鼓轮／电动轮」的虚拟键。客户端装配时拿渔轮的
	// 线杯规格（SpoolSize）去竿的 omilihjoenk 数组里查，查不到就拒绝。枪柄竿出厂只给
	// 8/9/10/21/22（LP 水滴号），电动鼓轮是 18 号，所以默认装不上。这个开关把竿的
	// 允许列表补成船竿那套（4~24），数组字段本身不在普通数值路径上，得单独处理。
	gearRodBigReelKey = "__rod_big_reel__"
)

// rodBigReelSizes 是「允许装大号轮」时补齐的线杯规格。直接照抄船竿/铅鱼竿出厂列表
// （boatr_10213_012 与 pilkr_10208_f88 都是这一串），其中 18 就是电动鼓轮。
var rodBigReelSizes = []int64{4, 5, 6, 7, 23, 24, 21, 22, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20}

// rodElectricSpoolSize 是电动鼓轮（elcon_*）的线杯规格号。
const rodElectricSpoolSize = 18

// rodXPBonusMaxPct 是经验加成的可填上限。游戏里实际只用 25/50/100 这三档，
// 给单机留一点自定义空间，但不至于填出一个离谱的倍率。
const rodXPBonusMaxPct = 200

// washerResync 记录一次摩擦片额定刹车的变化。改配件定义只是第一步，
// 库存轮里的「当前制动力」也要按同一个比例跟上，否则服务端会把它误判成磨损。
type washerResync struct {
	PartID string
	Old    float64
	New    float64
}

// gearAttrSpec 描述一个可改属性的展示方式与存储编码。
type gearAttrSpec struct {
	Key   string  `json:"key"` // attrs_json 路径，支持 mlfjkaoicdn.omghfmdfjpc
	Label string  `json:"label"`
	Unit  string  `json:"unit"`
	F32   bool    `json:"f32"` // 存储是 IEEE-754 位型整数
	Scope string  `json:"scope"`
	Min   float64 `json:"min"`
	Max   float64 `json:"max"`
}

// gearAttrCatalog 按类别登记可改属性。名称与单位沿用 gear_physics.go 里已确认的语义；
// 只登记确认存在的键——静态定义里没有的键落不到任何字段，改了不生效却会显示成"已覆盖"。
var gearAttrCatalog = map[int64][]gearAttrSpec{
	3: { // 鱼竿
		{Key: "fopbhlmkcpe", Label: "竿型（决定自带哪个技能）", Unit: "编号", F32: false, Scope: gearScopeServer, Min: 1, Max: 16},
		{Key: gearRodBigReelKey, Label: "可装大号鼓轮／电动轮（1=允许 0=出厂限制）", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 1},
		{Key: "dlmaaeecbci", Label: "需要的角色等级", Unit: "级", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
		{Key: "kngaaefkpka", Label: "额定强度／最大钓力（随装备下发）", Unit: "kg", F32: true, Scope: gearScopeClient, Min: 0, Max: 2000},
		{Key: "ddebfbbjppk", Label: "灵敏度", Unit: "", F32: true, Scope: gearScopeServer, Min: 0, Max: 1},
		{Key: gearRodXPBonusKey, Label: "经验加成", Unit: "%", F32: false, Scope: gearScopeServer, Min: 0, Max: rodXPBonusMaxPct},
		{Key: "lpgpehmjnjc", Label: "竿身刚度", Unit: "", F32: true, Scope: gearScopeServer, Min: 0, Max: 1},
		{Key: "hkgndoipdlc", Label: "竿长", Unit: "m", F32: true, Scope: gearScopeServer, Min: 0, Max: 20},
		{Key: "dhlkahnodoo", Label: "自重", Unit: "g", F32: true, Scope: gearScopeServer, Min: 0, Max: 5000},
		{Key: "bmmpdijcjdf", Label: "调性（1慢 2中 3快 4超快）", Unit: "档", F32: false, Scope: gearScopeServer, Min: 1, Max: 4},
		{Key: "ndpfblpkagj", Label: "硬度（1软~10硬）", Unit: "档", F32: false, Scope: gearScopeServer, Min: 1, Max: 10},
		{Key: "dakogfmkclb", Label: "测试曲线下限", Unit: "g", F32: true, Scope: gearScopeServer, Min: 0, Max: 50000},
		{Key: "jfebacgmlmb", Label: "测试曲线上限", Unit: "g", F32: true, Scope: gearScopeServer, Min: 0, Max: 50000},
	},
	6: { // 渔轮
		{Key: "fopbhlmkcpe", Label: "轮型（决定自带哪个技能）", Unit: "编号", F32: false, Scope: gearScopeServer, Min: 1, Max: 5},
		{Key: "dlmaaeecbci", Label: "需要的角色等级", Unit: "级", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
		{Key: gearRootSpecKey, Label: "轮根强度（锁轮上限，随装备下发）", Unit: "kg", Scope: gearScopeClient, Min: 0, Max: 2000},
		{Key: "mlfjkaoicdn.omghfmdfjpc", Label: "最大刹车（结算用的锁轮承力）", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
		{Key: "oiaplokhcii.dpgbopbanal", Label: "传动比", Unit: ":1", F32: true, Scope: gearScopeServer, Min: 0, Max: 50},
		{Key: "dlfjnokncfl.djcepbpigpe", Label: "线杯容量", Unit: "m", F32: true, Scope: gearScopeServer, Min: 0, Max: 100000},
		{Key: "dakogfmkclb", Label: "基础制动力", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
	},
	12: { // 鱼钩
		{Key: "fopbhlmkcpe", Label: "钩型（决定咬口档案）", Unit: "编号", F32: false, Scope: gearScopeServer, Min: 1, Max: 40},
		{Key: "gkfbafmbpam", Label: "钩号", Unit: "号", F32: false, Scope: gearScopeServer, Min: 0, Max: 40},
		{Key: "kngaaefkpka", Label: "钩子强度（随装备下发）", Unit: "kg", F32: true, Scope: gearScopeClient, Min: 0, Max: 2000},
		{Key: "najajfakhdo", Label: "钩条长度", Unit: "mm", F32: true, Scope: gearScopeServer, Min: 0, Max: 200},
		{Key: "dlmaaeecbci", Label: "需要的角色等级", Unit: "级", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
	11: { // 钓线
		{Key: "kngaaefkpka", Label: "线拉力（随装备下发）", Unit: "kg", F32: true, Scope: gearScopeClient, Min: 0, Max: 2000},
		{Key: "ciichedlnjh", Label: "线径", Unit: "mm", F32: true, Scope: gearScopeServer, Min: 0, Max: 20},
		{Key: "ljnnpokapig", Label: "轴线长度", Unit: "m", F32: true, Scope: gearScopeServer, Min: 0, Max: 20000},
		{Key: "aomkdnjcgji", Label: "延展率", Unit: "", F32: true, Scope: gearScopeServer, Min: 0, Max: 1},
	},
	// 前导的拉力不在顶层：成品前导 = 内嵌线 + 连接件，承力取两者较小值
	// （gear_physics.go 的 leaderStrengthKg），所以要分别改这两个子件。
	13: {
		{Key: "hkgndoipdlc", Label: "前导长度", Unit: "cm", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
		{Key: "mbnambppbom.kngaaefkpka", Label: "内嵌线拉力", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
		{Key: "lbadjgllglo.kngaaefkpka", Label: "连接件拉力（承力短板）", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
		{Key: "mbnambppbom.ciichedlnjh", Label: "内嵌线线径", Unit: "mm", F32: true, Scope: gearScopeServer, Min: 0, Max: 20},
	},
	15: {
		{Key: "kngaaefkpka", Label: "前导拉力（随装备下发）", Unit: "kg", F32: true, Scope: gearScopeClient, Min: 0, Max: 2000},
		{Key: "ciichedlnjh", Label: "线径", Unit: "mm", F32: true, Scope: gearScopeServer, Min: 0, Max: 20},
		{Key: "ocmbfkebgpp", Label: "材质", Unit: "编号", F32: false, Scope: gearScopeServer, Min: 0, Max: 20},
	},
	57: {
		{Key: "kngaaefkpka", Label: "铅芯拉力（随装备下发）", Unit: "kg", F32: true, Scope: gearScopeClient, Min: 0, Max: 2000},
	},
	// —— 下面是渔轮的配件。渔轮本身只是个壳：最大刹车在摩擦片上、传动比在齿轮组上、
	// 线容量在线杯上。这几类的数值以前只能从「渔轮」那一页隔着改，改的是轮里内联的
	// 那一份副本；这里按配件型号改，所有装它的轮一起变。
	8: { // 线杯
		{Key: "djcepbpigpe", Label: "线容量系数（决定详情页「线径 / 容量 m」）", Unit: "", F32: true, Scope: gearScopeServer, Min: 0, Max: 100000},
		{Key: "dhlkahnodoo", Label: "线杯自重", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 5},
		{Key: "ciichedlnjh", Label: "线径（百分之一毫米）", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 200},
		{Key: "gkfbafmbpam", Label: "线杯规格编号", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 30},
	},
	9: { // 摩擦片
		{Key: "omghfmdfjpc", Label: "最大刹车", Unit: "kg", F32: true, Scope: gearScopeServer, Min: 0, Max: 2000},
		{Key: "obifdihmcfn", Label: "摩擦片品质", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
		{Key: "dlmaaeecbci", Label: "需要的角色等级", Unit: "级", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
	52: { // 齿轮组
		{Key: "dpgbopbanal", Label: "主传动比", Unit: ":1", F32: true, Scope: gearScopeServer, Min: 0, Max: 50},
		{Key: "ihpehdcihnk", Label: "副传动比", Unit: ":1", F32: true, Scope: gearScopeServer, Min: 0, Max: 50},
		{Key: "obifdihmcfn", Label: "齿轮品质", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
	7: { // 轴承
		{Key: "obifdihmcfn", Label: "轴承品质（影响抛投摩擦）", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
		{Key: "dlmaaeecbci", Label: "需要的角色等级", Unit: "级", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
	34: { // 握丸
		{Key: "obifdihmcfn", Label: "握丸品质", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
	10: { // 渔轮油
		{Key: "obifdihmcfn", Label: "轮油品质", Unit: "", F32: false, Scope: gearScopeServer, Min: 0, Max: 100},
	},
}

// reelPartSlots 是渔轮身上六个配件槽：attrs 里的键、界面标签、静态库类别。
// 顺序按玩家在详情页看到的顺序排。
var reelPartSlots = []struct {
	key      string
	label    string
	category int64
}{
	{"dlfjnokncfl", "线杯", 8},
	{"mlfjkaoicdn", "摩擦片", 9},
	{"oiaplokhcii", "齿轮组", 52},
	{"fkmdfljgann", "轴承", 7},
	{"mglgpmpeond", "握丸", 34},
	{"fblnceginlm", "轮油", 10},
}

// gearPartRow 是渔轮面板里「这台轮装的配件」一行。点它能直接跳到那个配件的编辑面板。
type gearPartRow struct {
	Slot       string `json:"slot"`
	Label      string `json:"label"`
	Category   int64  `json:"category"`
	ItemID     string `json:"item_id"`
	Name       string `json:"name"`
	Overridden bool   `json:"overridden"`
	// SharedWith 是装配同款配件的轮子数量。改配件会连带这些轮一起变，
	// 界面要先把这个代价说清楚。
	SharedWith int `json:"shared_with"`
}

// reelPartRedirect 把渔轮面板上的嵌套字段指到真正存这组参数的配件上。
//
// 服务端算锁轮承力、传动比、线容量走的是「这台轮装的那件配件 → 配件定义」，
// 客户端详情页也认配件；只改轮上的内联副本会变成「详情页数字动了、实际没动」。
// 所以从渔轮面板改这几项时，一律落到配件型号的覆盖里。
var reelPartRedirect = map[string]struct {
	slot    string
	partKey string
}{
	"mlfjkaoicdn.omghfmdfjpc": {"mlfjkaoicdn", "omghfmdfjpc"},
	"oiaplokhcii.dpgbopbanal": {"oiaplokhcii", "dpgbopbanal"},
	"oiaplokhcii.ihpehdcihnk": {"oiaplokhcii", "ihpehdcihnk"},
	"dlfjnokncfl.djcepbpigpe": {"dlfjnokncfl", "djcepbpigpe"},
	"dlfjnokncfl.dhlkahnodoo": {"dlfjnokncfl", "dhlkahnodoo"},
	"dlfjnokncfl.gkfbafmbpam": {"dlfjnokncfl", "gkfbafmbpam"},
}

// reelPartID 取渔轮 attrs 里某个槽位装着的配件型号（就是静态库的 item_id）。
func reelPartID(attrs map[string]any, slotKey string) string {
	child, ok := attrs[slotKey].(map[string]any)
	if !ok {
		return ""
	}
	id, _ := child["nhjofmmmngl"].(string)
	return strings.TrimSpace(id)
}

// gearReelParts 从合并后的属性里取出渔轮装的六件配件，并补上名称与「改过没有」。
// 配件型号存在子对象的 nhjofmmmngl 里（就是静态库的 item_id）。
func (s *Server) gearReelParts(ctx context.Context, attrs map[string]any) []gearPartRow {
	out := make([]gearPartRow, 0, len(reelPartSlots))
	ids := make([]any, 0, len(reelPartSlots))
	for _, slot := range reelPartSlots {
		child, ok := attrs[slot.key].(map[string]any)
		if !ok {
			continue
		}
		id, _ := child["nhjofmmmngl"].(string)
		if strings.TrimSpace(id) == "" {
			continue
		}
		out = append(out, gearPartRow{Slot: slot.key, Label: slot.label, Category: slot.category, ItemID: id})
		ids = append(ids, id)
	}
	if len(ids) == 0 {
		return out
	}
	q := `SELECT d.item_id, COALESCE(c.name_zh,c.name,''), (o.item_id IS NOT NULL)
		FROM item_def d
		LEFT JOIN item_catalog c ON c.item_id=d.item_id
		LEFT JOIN item_attr_override o ON o.item_id=d.item_id
		WHERE d.item_id IN (?` + strings.Repeat(",?", len(ids)-1) + `)
		GROUP BY d.item_id`
	rows, err := s.db.SQL.QueryContext(ctx, q, ids...)
	if err != nil {
		return out
	}
	defer rows.Close()
	type meta struct {
		name       string
		overridden bool
	}
	byID := make(map[string]meta, len(ids))
	for rows.Next() {
		var id, name string
		var over bool
		if err := rows.Scan(&id, &name, &over); err != nil {
			return out
		}
		byID[id] = meta{name, over}
	}
	for i := range out {
		if m, ok := byID[out[i].ItemID]; ok {
			out[i].Name = m.name
			out[i].Overridden = m.overridden
		}
	}
	// 顺带数一下这件配件被几台轮装着：改了它会一起变，界面得先说清楚。
	for i := range out {
		key := "$." + out[i].Slot + ".nhjofmmmngl"
		var n int
		if err := s.db.SQL.QueryRow(
			`SELECT COUNT(*) FROM item_def WHERE category=6 AND json_extract(attrs_json, ?)=?`,
			key, out[i].ItemID).Scan(&n); err == nil {
			out[i].SharedWith = n
		}
	}
	return out
}

// gearAttrRow 是界面上的一行。
type gearAttrRow struct {
	Key          string  `json:"key"`
	Label        string  `json:"label"`
	Unit         string  `json:"unit"`
	F32          bool    `json:"f32"`
	Scope        string  `json:"scope"`
	Min          float64 `json:"min"`
	Max          float64 `json:"max"`
	StaticValue  float64 `json:"static_value"`
	CurrentValue float64 `json:"current_value"`
	Overridden   bool    `json:"overridden"`
	// StaticKnown 为 false 表示内置值不在 admin 这一侧（轮根来自 gameserver 的编译期
	// 规格表），界面此时显示"沿用内置规格表"，而不是一个可能过期的数字。
	StaticKnown bool `json:"static_known"`
}

type gearItemInfo struct {
	ItemID     string  `json:"item_id"`
	Name       string  `json:"name"`
	Category   int64   `json:"category"`
	Brand      string  `json:"brand"`
	Strength   float64 `json:"strength"`   // 额定强度/载荷（kg），无则 0
	Drag       float64 `json:"drag"`       // 渔轮最大刹车/线容量系数/传动比（按类别）
	IntValue   int64   `json:"int_value"`  // 轴承/握丸/油这类整数品质值
	RootSpec   float64 `json:"root_spec"`  // 已覆盖的轮根（kg），未覆盖为 0
	Overridden bool    `json:"overridden"` // 该型号存在任一覆盖
	Series     string  `json:"series"`     // 本地化键前缀，游戏里的系列名（segun 这类）
}

// gearItemInfo 按型号取展示信息。未限定的 item_def 走视图，与其它读取路径同一份数据。
func (s *Server) gearItemInfo(ctx context.Context, itemID string) (*gearItemInfo, error) {
	info := &gearItemInfo{}
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT d.item_id, COALESCE(c.name_zh,c.name,''), COALESCE(d.category,0), COALESCE(d.brand,'')
		FROM item_def d LEFT JOIN item_catalog c ON c.item_id=d.item_id
		WHERE d.item_id=?`, itemID).Scan(&info.ItemID, &info.Name, &info.Category, &info.Brand)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return info, nil
}

// encodeGearAttr 把界面上填的公斤数/米数转成存储形态。这是唯一的换算入口：
// attrs_json 的浮点量以 U32 承载 F32 位型，直接把 80.07 写进去会被下游当成位型，
// 读出来是 1e-43 这样的垃圾值。
func encodeGearAttr(spec gearAttrSpec, human float64) (float64, error) {
	if math.IsNaN(human) || math.IsInf(human, 0) {
		return 0, fmt.Errorf("%s 不是有效数值", spec.Label)
	}
	if human < spec.Min || human > spec.Max {
		return 0, fmt.Errorf("%s 必须在 %v~%v %s 之间，收到 %v", spec.Label, spec.Min, spec.Max, spec.Unit, human)
	}
	if !spec.F32 {
		if spec.Key != gearRootSpecKey && math.Trunc(human) != human {
			return 0, fmt.Errorf("%s 只能填整数，收到 %v", spec.Label, human)
		}
		return human, nil
	}
	return float64(math.Float32bits(float32(human))), nil
}

// decodeGearAttr 把存储形态还原成界面显示的数值。
func decodeGearAttr(spec gearAttrSpec, stored float64) float64 {
	if !spec.F32 {
		if math.IsNaN(stored) || math.IsInf(stored, 0) {
			return 0
		}
		return stored
	}
	return float32FromBits(stored)
}

// float32FromBits 按 F32 位型还原。0 与越界值按"该型号没有这个属性"处理；解出
// NaN/Inf 也归零——静态目录里存在这类位型（例如某些件的 0x7Fxxxxxx），而 NaN 会让整个
// JSON 响应编码失败，一行的怪数据不该让属性面板整页打不开。
func float32FromBits(stored float64) float64 {
	if math.IsNaN(stored) || math.IsInf(stored, 0) || stored <= 0 || stored > math.MaxUint32 {
		return 0
	}
	v := float64(math.Float32frombits(uint32(stored)))
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

// attrPathValue 按 a.b 形式取嵌套属性值。
func attrPathValue(attrs map[string]any, path string) (float64, bool) {
	parts := strings.Split(path, ".")
	var cur any = attrs
	for i, part := range parts {
		m, ok := cur.(map[string]any)
		if !ok {
			return 0, false
		}
		v, ok := m[part]
		if !ok {
			return 0, false
		}
		if i == len(parts)-1 {
			f, ok := v.(float64)
			return f, ok
		}
		cur = v
	}
	return 0, false
}

// findGearAttrSpec 在类别清单里按键取规格。
func findGearAttrSpec(category int64, key string) (gearAttrSpec, bool) {
	for _, spec := range gearAttrCatalog[category] {
		if spec.Key == key {
			return spec, true
		}
	}
	return gearAttrSpec{}, false
}

// rodXPBonusEntry 从 dmcgapifbdm 里取经验加成条目（fopbhlmkcpe=9）。
// 没有就返回 nil——该型号出厂不带经验加成，不能凭空造一条塞给客户端。
func rodXPBonusEntry(attrs map[string]any) map[string]any {
	list, _ := attrs["dmcgapifbdm"].([]any)
	for _, raw := range list {
		if m, ok := raw.(map[string]any); ok && m["fopbhlmkcpe"] == float64(9) {
			return m
		}
	}
	return nil
}

// rodReelSizes 读竿的「允许安装的线杯规格」数组（omilihjoenk）。出厂为空数组时
// 返回空切片——客户端此时按竿类内置表走，所以空不等于"什么都能装"。
func rodReelSizes(attrs map[string]any) []int64 {
	raw, ok := attrs["omilihjoenk"].([]any)
	if !ok {
		return nil
	}
	out := make([]int64, 0, len(raw))
	for _, v := range raw {
		if n, ok := v.(float64); ok {
			out = append(out, int64(n))
		}
	}
	return out
}

// rodAllowsBigReel 判断这根竿的允许列表里有没有电动鼓轮的规格号。
func rodAllowsBigReel(attrs map[string]any) bool {
	for _, v := range rodReelSizes(attrs) {
		if v == rodElectricSpoolSize {
			return true
		}
	}
	return false
}

// rodSizesWithBigReel 在现有列表基础上补齐大号规格，保留原顺序并去重。
func rodSizesWithBigReel(cur []int64) []int64 {
	seen := make(map[int64]bool, len(cur)+len(rodBigReelSizes))
	out := make([]int64, 0, len(cur)+len(rodBigReelSizes))
	for _, v := range cur {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, v := range rodBigReelSizes {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// rodXPBonusPct 读经验加成的百分比（0.25 → 25）。第二个返回值表示该型号带这一项：
// 带但比率为 0 也算带，界面可以把它改成 0 来取消加成。
func rodXPBonusPct(attrs map[string]any) (float64, bool) {
	m := rodXPBonusEntry(attrs)
	if m == nil {
		return 0, false
	}
	bits, ok := m["kdhkgjcjpel"].(float64)
	if !ok {
		return 0, false
	}
	rate := float32FromBits(bits)
	if rate <= 0 {
		return 0, true
	}
	return math.Round(rate*100*1000) / 1000, true
}

// rodXPBonusSeqFor 给"出厂不带经验加成"的型号新增条目时选档位。
// 静态目录里 228 根带加成的竿，档位与硬度严格对应：硬度 1 → 档 1（100%）、
// 硬度 2 → 档 2（50%）、硬度 3 及以上 → 档 3（25%）。按这个规则填有依据，
// 不会编出一个从没出现过的组合。
func rodXPBonusSeqFor(attrs map[string]any) int {
	hard, _ := attrs["ndpfblpkagj"].(float64)
	switch hard {
	case 1:
		return 1
	case 2:
		return 2
	default:
		return 3
	}
}

// washerDragValue 读摩擦片当前生效的额定刹车（人看的公斤数，不是位型）。
func (s *Server) washerDragValue(ctx context.Context, partID string) (float64, bool, error) {
	attrs, err := s.db.ItemAttrs(ctx, partID)
	if err != nil || attrs == nil {
		return 0, false, err
	}
	spec, ok := findGearAttrSpec(9, "omghfmdfjpc")
	if !ok {
		return 0, false, fmt.Errorf("摩擦片属性表缺少最大刹车字段")
	}
	raw, ok := attrs["omghfmdfjpc"].(float64)
	if !ok {
		return 0, false, nil
	}
	return decodeGearAttr(spec, raw), true, nil
}

// noteWasherResync 记住一次额定刹车变化；同一配件在一条请求里只记一次。
func (s *Server) noteWasherResync(ctx context.Context, partID string, newDrag float64,
	out *[]washerResync, seen map[string]int) error {
	old, ok, err := s.washerDragValue(ctx, partID)
	if err != nil || !ok {
		return err
	}
	if i, exists := seen[partID]; exists {
		(*out)[i].New = newDrag
		return nil
	}
	if math.Abs(old-newDrag) < 1e-6 {
		return nil
	}
	seen[partID] = len(*out)
	*out = append(*out, washerResync{PartID: partID, Old: old, New: newDrag})
	return nil
}

// handleGearSearch 按中文名/型号/品牌搜索可编辑的装备型号。
func (s *Server) handleGearSearch(w http.ResponseWriter, r *http.Request) {
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	category := int64(0)
	if v := strings.TrimSpace(r.URL.Query().Get("category")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			httpError(w, 400, "类别参数错误")
			return
		}
		if _, ok := gearAttrCatalog[n]; !ok {
			httpError(w, 400, "该装备类别暂不支持编辑")
			return
		}
		category = n
	}
	args := []any{}
	where := "d.category IN ("
	first := true
	for cat := range gearAttrCatalog {
		if !first {
			where += ","
		}
		where += "?"
		args = append(args, cat)
		first = false
	}
	where += ")"
	if category > 0 {
		where = "d.category=?"
		args = []any{category}
	}
	if q != "" {
		// 系列名（segun、turion 这类）存在 kind 字段，玩家认的是它而不是型号串。
		where += " AND (lower(d.item_id) LIKE ? OR lower(COALESCE(c.name_zh,c.name,'')) LIKE ? OR lower(COALESCE(d.brand,'')) LIKE ? OR lower(COALESCE(d.kind,'')) LIKE ?)"
		like := "%" + q + "%"
		args = append(args, like, like, like, like)
	}
	// 一次查完列表要显示的数值，避免逐型号再查一遍。未限定的 item_def 走视图，
	// 所以这里的 strength/drag 已经是叠加覆盖之后的生效值。
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT d.item_id, COALESCE(c.name_zh,c.name,''), d.category, COALESCE(d.brand,''),
		       COALESCE(d.kind,''),
		       COALESCE(json_extract(d.attrs_json,'$.kngaaefkpka'),0),
		       COALESCE(json_extract(d.attrs_json, CASE d.category
		           WHEN 9  THEN '$.omghfmdfjpc'
		           WHEN 52 THEN '$.dpgbopbanal'
		           WHEN 8  THEN '$.djcepbpigpe'
		           ELSE '$.mlfjkaoicdn.omghfmdfjpc' END),0),
		       COALESCE(json_extract(d.attrs_json, CASE d.category
		           WHEN 7 THEN '$.obifdihmcfn'
		           WHEN 34 THEN '$.obifdihmcfn'
		           WHEN 10 THEN '$.obifdihmcfn'
		           ELSE NULL END),0),
		       COALESCE(rs.root_spec,0),
		       (oa.item_id IS NOT NULL OR rs.item_id IS NOT NULL)
		FROM item_def d
		LEFT JOIN item_catalog c ON c.item_id=d.item_id
		LEFT JOIN item_attr_override oa ON oa.item_id=d.item_id
		LEFT JOIN reel_spec_override rs ON rs.item_id=d.item_id
		WHERE `+where+`
		GROUP BY d.item_id ORDER BY MIN(d.numeric_id) LIMIT 60`, args...)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer rows.Close()
	out := make([]gearItemInfo, 0, 32)
	for rows.Next() {
		var it gearItemInfo
		var strengthBits, dragBits float64
		if err := rows.Scan(&it.ItemID, &it.Name, &it.Category, &it.Brand, &it.Series,
			&strengthBits, &dragBits, &it.IntValue, &it.RootSpec, &it.Overridden); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		it.Strength = float32FromBits(strengthBits)
		it.Drag = float32FromBits(dragBits)
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, out)
}

// gearRecentItem 是「最近改过」下拉里的一行。
type gearRecentItem struct {
	ItemID    string  `json:"item_id"`
	Name      string  `json:"name"`
	Category  int64   `json:"category"`
	UpdatedTS float64 `json:"ts"`
}

// handleGearRecent 列出最近改过的型号。服主通常连着调同一批竿，每次都重新搜一遍太慢，
// 所以类别下拉旁边给个直接跳进面板的入口。属性覆盖和渔轮覆盖两张表都算。
func (s *Server) handleGearRecent(w http.ResponseWriter, r *http.Request) {
	category := int64(0)
	if v := strings.TrimSpace(r.URL.Query().Get("category")); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			httpError(w, 400, "类别参数错误")
			return
		}
		category = n
	}
	args := []any{}
	filter := ""
	if category > 0 {
		filter = "WHERE d.category=?"
		args = append(args, category)
	}
	rows, err := s.db.SQL.QueryContext(r.Context(), `
		SELECT d.item_id, COALESCE(c.name_zh,c.name,''), d.category, MAX(o.ts) AS ts
		FROM (
			SELECT item_id, updated_ts AS ts FROM item_attr_override
			UNION ALL
			SELECT item_id, updated_ts AS ts FROM reel_spec_override
			UNION ALL
			SELECT item_id, updated_ts AS ts FROM hook_bite_profile
			  WHERE solid_scale_bp!=10000 OR hold_scale_bp!=10000
			     OR small_fish_floor_bp!=0 OR over_capacity_hold_floor_bp!=0
		) o
		JOIN item_def d ON d.item_id = o.item_id
		LEFT JOIN item_catalog c ON c.item_id = d.item_id
		`+filter+`
		GROUP BY d.item_id
		ORDER BY ts DESC LIMIT 12`, args...)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	defer rows.Close()
	out := make([]gearRecentItem, 0, 8)
	for rows.Next() {
		var it gearRecentItem
		if err := rows.Scan(&it.ItemID, &it.Name, &it.Category, &it.UpdatedTS); err != nil {
			httpError(w, 500, err.Error())
			return
		}
		out = append(out, it)
	}
	if err := rows.Err(); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, out)
}

// handleGearAttrs 返回某型号的可改属性：静态原值、当前生效值、改它影响界面还是只影响结算。
func (s *Server) handleGearAttrs(w http.ResponseWriter, r *http.Request) {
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
	specs, ok := gearAttrCatalog[info.Category]
	if !ok {
		// 类别不在可编辑清单里：给空列表而不是 400。前端一次拉多个接口，把"没有"
		// 当错误会让整个面板打不开。
		specs = nil
	}
	staticAttrs, err := s.db.StaticItemAttrs(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	mergedAttrs, err := s.db.ItemAttrs(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	reelOverride, err := s.db.GetReelSpecOverride(ctx, itemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}

	rows := make([]gearAttrRow, 0, len(specs))
	for _, spec := range specs {
		if spec.Key == gearRootSpecKey {
			row := gearAttrRow{Key: spec.Key, Label: spec.Label, Unit: spec.Unit,
				F32: spec.F32, Scope: spec.Scope, Min: spec.Min, Max: spec.Max}
			if reelOverride != nil && reelOverride.RootSpec != nil {
				row.CurrentValue = *reelOverride.RootSpec
				row.Overridden = true
				row.StaticValue = *reelOverride.RootSpec
			}
			// 内置标称值在 gameserver 的编译期表里，admin 不复制一份：未覆盖时
			// 让界面显示"沿用内置规格表"，而不是一个可能过期的数字。
			rows = append(rows, row)
			continue
		}
		if spec.Key == gearRodXPBonusKey {
			// 经验加成藏在 dmcgapifbdm 数组里，按普通路径取不到。
			// 出厂不带这一条的型号也列出来（值为 0），否则想加的人找不到入口。
			staticPct, _ := rodXPBonusPct(staticAttrs)
			currentPct, _ := rodXPBonusPct(mergedAttrs)
			row := gearAttrRow{
				Key: spec.Key, Label: spec.Label, Unit: spec.Unit, F32: spec.F32,
				Scope: spec.Scope, Min: spec.Min, Max: spec.Max, StaticKnown: true,
				StaticValue: staticPct, CurrentValue: currentPct,
			}
			row.Overridden = row.StaticValue != row.CurrentValue
			rows = append(rows, row)
			continue
		}
		if spec.Key == gearRodBigReelKey {
			// 允许列表是数组，按普通路径取会拿到 nil；这里只看有没有电动鼓轮那一号。
			row := gearAttrRow{
				Key: spec.Key, Label: spec.Label, Unit: spec.Unit, F32: spec.F32,
				Scope: spec.Scope, Min: spec.Min, Max: spec.Max, StaticKnown: true,
			}
			if rodAllowsBigReel(staticAttrs) {
				row.StaticValue = 1
			}
			if rodAllowsBigReel(mergedAttrs) {
				row.CurrentValue = 1
			}
			row.Overridden = row.StaticValue != row.CurrentValue
			rows = append(rows, row)
			continue
		}
		staticStored, hasStatic := attrPathValue(staticAttrs, spec.Key)
		if !hasStatic {
			// 该型号确实没有这个键（例如部分竿不带测试曲线），不列出来。
			continue
		}
		currentStored, hasCurrent := attrPathValue(mergedAttrs, spec.Key)
		if !hasCurrent {
			currentStored = staticStored
		}
		row := gearAttrRow{
			Key: spec.Key, Label: spec.Label, Unit: spec.Unit, F32: spec.F32,
			Scope: spec.Scope, Min: spec.Min, Max: spec.Max, StaticKnown: true,
			StaticValue:  decodeGearAttr(spec, staticStored),
			CurrentValue: decodeGearAttr(spec, currentStored),
		}
		row.Overridden = row.StaticValue != row.CurrentValue
		rows = append(rows, row)
	}

	// 渔轮把参数分放在六个配件上，面板里直接列出来，省得让人猜「刹车改哪去了」。
	var parts []gearPartRow
	if info.Category == 6 {
		parts = s.gearReelParts(ctx, mergedAttrs)
	}

	// 先序列化再写：encodeGearAttr 之后仍可能有异常值（超大位型解出 ±Inf），
	// 而 writeJSON 在写回头之后才失败，界面只会看到一个空白面板。
	payload, err := json.Marshal(map[string]any{
		"item_id":  info.ItemID,
		"name":     info.Name,
		"category": info.Category,
		"brand":    info.Brand,
		"attrs":    rows,
		"parts":    parts,
	})
	if err != nil {
		httpError(w, 500, fmt.Sprintf("序列化属性列表失败: %v", err))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = w.Write(payload)
}

// handleGearAttrSave 保存一个型号的覆盖值，并让 gameserver 刷新已拥有的实例。
//
// values 用界面上的真实数字（公斤、米、克），不是位型；换算只在这里做一次。
func (s *Server) handleGearAttrSave(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ItemID string             `json:"item_id"`
		Note   string             `json:"note"`
		Values map[string]float64 `json:"values"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.ItemID) == "" {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	info, err := s.gearItemInfo(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if info == nil {
		httpError(w, 404, "装备型号不存在")
		return
	}
	if _, ok := gearAttrCatalog[info.Category]; !ok {
		httpError(w, 400, "该装备类别暂不支持编辑")
		return
	}
	if len(req.Values) == 0 {
		httpError(w, 400, "没有要保存的数值")
		return
	}

	staticAttrs, err := s.db.StaticItemAttrs(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	attrPatch := map[string]any{}
	partPatch := map[string]map[string]any{} // 配件型号 -> 覆盖（渔轮面板改的配件参数转写到这里）
	washerResyncs := make([]washerResync, 0, 1)
	washerSeen := make(map[string]int, 1)
	var rootSpec *float64
	var mergedAttrs map[string]any // 只有在要改经验加成或转发配件时才读：需要基于当前生效数组重建
	for key, human := range req.Values {
		spec, known := findGearAttrSpec(info.Category, key)
		if !known {
			// 只接受登记过含义的键：没确认含义就套换算都是猜，界面上也已经不再列出这些
			// 行，这里同步拒绝，免得手工请求绕过界面写进坏数据。
			httpError(w, 400, fmt.Sprintf("属性 %s 未登记含义，不支持编辑", key))
			return
		}
		// 渔轮的刹车/传动比/线容量存在配件上：落到配件型号的覆盖，别写轮自己。
		if red, ok := reelPartRedirect[key]; ok && info.Category == 6 {
			if mergedAttrs == nil {
				mergedAttrs, err = s.db.ItemAttrs(ctx, req.ItemID)
				if err != nil {
					httpError(w, 500, err.Error())
					return
				}
			}
			partID := reelPartID(mergedAttrs, red.slot)
			if partID == "" {
				httpError(w, 400, fmt.Sprintf("这台轮没有装%s，改不了这一项", red.slot))
				return
			}
			stored, err := encodeGearAttr(spec, human)
			if err != nil {
				httpError(w, 400, err.Error())
				return
			}
			if red.partKey == "omghfmdfjpc" {
				if err := s.noteWasherResync(ctx, partID, human, &washerResyncs, washerSeen); err != nil {
					httpError(w, 500, err.Error())
					return
				}
			}
			m := partPatch[partID]
			if m == nil {
				m = map[string]any{}
				partPatch[partID] = m
			}
			m[red.partKey] = stored
			continue
		}
		if spec.Key == gearRootSpecKey {
			if _, err := encodeGearAttr(spec, human); err != nil {
				httpError(w, 400, err.Error())
				return
			}
			v := human
			rootSpec = &v
			continue
		}
		if spec.Key == gearRodXPBonusKey {
			if human < 0 || human > rodXPBonusMaxPct {
				httpError(w, 400, fmt.Sprintf("%s 必须在 0~%d %% 之间，收到 %v", spec.Label, rodXPBonusMaxPct, human))
				return
			}
			if mergedAttrs == nil {
				mergedAttrs, err = s.db.ItemAttrs(ctx, req.ItemID)
				if err != nil {
					httpError(w, 500, err.Error())
					return
				}
			}
			// json_patch 对数组是整体替换，所以必须把技能、送熟练度等条目原样带上，
			// 否则改一次经验加成会把它们一起抹掉。
			list, _ := mergedAttrs["dmcgapifbdm"].([]any)
			next := make([]any, 0, len(list)+1)
			found := false
			for _, raw := range list {
				m, ok := raw.(map[string]any)
				if !ok || m["fopbhlmkcpe"] != float64(9) {
					next = append(next, raw)
					continue
				}
				found = true
				if human <= 0 {
					continue // 0 等于取消这一项的经验加成
				}
				cp := make(map[string]any, len(m))
				for k, v := range m {
					cp[k] = v
				}
				cp["kdhkgjcjpel"] = float64(math.Float32bits(float32(human / 100)))
				next = append(next, cp)
			}
			if !found {
				if human <= 0 {
					continue // 本来就没有、还填 0：没有变化，不必写覆盖
				}
				// 出厂不带加成的型号：按硬度补一条，字段照抄真实条目的形态。
				next = append(next, map[string]any{
					"fopbhlmkcpe": float64(9),
					"liampcgfchp": float64(rodXPBonusSeqFor(mergedAttrs)),
					"kdhkgjcjpel": float64(math.Float32bits(float32(human / 100))),
					"jgjhipncckj": true,
					"cahhdnicmbn": strings.Repeat("0", 32),
					"eockhcinafl": float64(0),
				})
			}
			attrPatch["dmcgapifbdm"] = next
			continue
		}
		if spec.Key == gearRodBigReelKey {
			if mergedAttrs == nil {
				mergedAttrs, err = s.db.ItemAttrs(ctx, req.ItemID)
				if err != nil {
					httpError(w, 500, err.Error())
					return
				}
			}
			// 1 = 补齐大号规格（含 18 号电动鼓轮）；0 = 写回出厂列表恢复限制。
			var next []int64
			if human >= 0.5 {
				next = rodSizesWithBigReel(rodReelSizes(mergedAttrs))
			} else {
				next = rodReelSizes(staticAttrs)
			}
			list := make([]any, len(next))
			for i, v := range next {
				list[i] = float64(v)
			}
			attrPatch["omilihjoenk"] = list
			continue
		}
		if _, has := attrPathValue(staticAttrs, spec.Key); !has {
			httpError(w, 400, fmt.Sprintf("%s（%s）不在该型号的静态定义里", spec.Label, spec.Key))
			return
		}
		stored, err := encodeGearAttr(spec, human)
		if err != nil {
			httpError(w, 400, err.Error())
			return
		}
		if info.Category == 9 && spec.Key == "omghfmdfjpc" {
			if err := s.noteWasherResync(ctx, req.ItemID, human, &washerResyncs, washerSeen); err != nil {
				httpError(w, 500, err.Error())
				return
			}
		}
		// 嵌套键要还原成对象形态交给 json_patch 深合并。
		if strings.Contains(spec.Key, ".") {
			parts := strings.SplitN(spec.Key, ".", 2)
			child, ok := attrPatch[parts[0]].(map[string]any)
			if !ok {
				child = map[string]any{}
			}
			child[parts[1]] = stored
			attrPatch[parts[0]] = child
			continue
		}
		attrPatch[spec.Key] = stored
	}

	packed, err := json.Marshal(attrPatch)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if err := s.db.MergeItemAttrOverride(ctx, req.ItemID, string(packed), req.Note, adminOf(r)); err != nil {
		httpError(w, gearErrorStatus(err), err.Error())
		return
	}
	if rootSpec != nil {
		if err := s.db.SetReelSpecOverride(ctx, req.ItemID, rootSpec, req.Note, adminOf(r)); err != nil {
			httpError(w, 500, err.Error())
			return
		}
	}
	// 转发到配件的那部分单独写：一件配件可能被多个轮共用，改它等于改所有装它的轮。
	partIDs := make([]string, 0, len(partPatch))
	for partID, vals := range partPatch {
		packed, err := json.Marshal(vals)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		if err := s.db.MergeItemAttrOverride(ctx, partID, string(packed), req.Note, adminOf(r)); err != nil {
			httpError(w, 500, fmt.Sprintf("写配件覆盖失败（%s）: %v", partID, err))
			return
		}
		partIDs = append(partIDs, partID)
	}

	// 渔轮上如果还留着旧版的嵌套覆盖（刹车/传动比/线容量），顺手清掉：这些参数的
	// 唯一出处已经是配件，留着只会在配置包里和配件值打架。
	if info.Category == 6 {
		if err := s.dropReelNestedOverrides(ctx, req.ItemID); err != nil {
			s.log.l.Warn("清理渔轮旧版嵌套覆盖失败", "item_id", req.ItemID, "err", err)
		}
	}

	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_attrs", req.ItemID, mustJSON(req))
	for _, partID := range partIDs {
		aw.push(mustJSON(map[string]any{"op": "apply_gear_override", "item_id": partID}))
	}
	// 先让覆盖生效，再把库存轮里的当前制动力按同样比例改过来。两步分开，
	// 是因为 gameserver 读摩擦片额定值走的是覆盖后的 item_def 视图。
	for _, wr := range washerResyncs {
		aw.push(mustJSON(map[string]any{
			"op": "resync_reel_washers", "item_id": wr.PartID,
			"old_drag": wr.Old, "new_drag": wr.New,
		}))
	}
	aw.push(mustJSON(map[string]any{"op": "apply_gear_override", "item_id": req.ItemID}))
	aw.push(mustJSON(map[string]any{"op": "gear_readout", "item_id": req.ItemID, "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true, "item_id": req.ItemID})
}

// dropReelNestedOverrides 删掉渔轮覆盖里指向配件的旧键（mlfjkaoicdn.omghfmdfjpc 等）。
//
// 早期版本从渔轮面板改刹车是写在这里的，但服务端算锁轮承力读的是配件定义，
// 于是留下「详情页显示 199、实际还是 9」的两套数。这些键现在统一走配件覆盖，
// 轮上这一份必须清掉。子对象被删空时连外壳一起删，免得留下空对象。
func (s *Server) dropReelNestedOverrides(ctx context.Context, itemID string) error {
	cur, err := s.db.GetItemAttrOverride(ctx, itemID)
	if err != nil || cur == nil || strings.TrimSpace(cur.AttrsPatch) == "" {
		return err
	}
	var patch map[string]any
	if err := json.Unmarshal([]byte(cur.AttrsPatch), &patch); err != nil {
		return err
	}
	removed := false
	for key := range reelPartRedirect {
		parts := strings.SplitN(key, ".", 2)
		child, ok := patch[parts[0]].(map[string]any)
		if !ok {
			continue
		}
		if _, has := child[parts[1]]; !has {
			continue
		}
		delete(child, parts[1])
		removed = true
		if len(child) == 0 {
			delete(patch, parts[0])
		}
	}
	if !removed {
		return nil
	}
	if len(patch) == 0 {
		return s.db.DeleteItemAttrOverride(ctx, itemID)
	}
	packed, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return s.db.SetItemAttrOverride(ctx, itemID, string(packed), cur.Note, cur.UpdatedBy)
}

// handleGearAttrReset 清除一个型号的全部覆盖并刷新实例。
func (s *Server) handleGearAttrReset(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ItemID string `json:"item_id"`
	}
	if err := readJSON(r, &req); err != nil || strings.TrimSpace(req.ItemID) == "" {
		httpError(w, 400, "参数错误")
		return
	}
	ctx := r.Context()
	info, err := s.gearItemInfo(ctx, req.ItemID)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	// 恢复出厂也是一次额定刹车变化：轮内当前制动力要一起回到出厂值，
	// 否则刚恢复就被旧值/新额定算成磨损。
	var resetWasher *washerResync
	if info != nil && info.Category == 9 {
		old, _, err := s.washerDragValue(ctx, req.ItemID)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		staticAttrs, err := s.db.StaticItemAttrs(ctx, req.ItemID)
		if err != nil {
			httpError(w, 500, err.Error())
			return
		}
		spec, _ := findGearAttrSpec(9, "omghfmdfjpc")
		if raw, has := staticAttrs["omghfmdfjpc"].(float64); has {
			next := decodeGearAttr(spec, raw)
			if math.Abs(old-next) >= 1e-6 {
				resetWasher = &washerResync{PartID: req.ItemID, Old: old, New: next}
			}
		}
	}
	if err := s.db.DeleteItemAttrOverride(ctx, req.ItemID); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	if err := s.db.DeleteReelSpecOverride(ctx, req.ItemID); err != nil {
		httpError(w, 500, err.Error())
		return
	}
	aw := adminWrite{admin: adminOf(r)}
	aw.markBusinessApplied()
	aw.audit("gear_attrs_reset", req.ItemID, "")
	aw.push(mustJSON(map[string]any{"op": "apply_gear_override", "item_id": req.ItemID}))
	if resetWasher != nil {
		aw.push(mustJSON(map[string]any{
			"op": "resync_reel_washers", "item_id": resetWasher.PartID,
			"old_drag": resetWasher.Old, "new_drag": resetWasher.New,
		}))
	}
	aw.push(mustJSON(map[string]any{"op": "gear_readout", "item_id": req.ItemID, "uid": int64(0)}))
	if !s.commitAdmin(ctx, w, aw) {
		return
	}
	writeJSON(w, map[string]any{"ok": true})
}

// handleGearOverrides 列出当前生效的全部覆盖，让界面能说清"现在哪些型号被改过"。
func (s *Server) handleGearOverrides(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	attrs, err := s.db.ListItemAttrOverrides(ctx)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	reels, err := s.db.ListReelSpecOverrides(ctx)
	if err != nil {
		httpError(w, 500, err.Error())
		return
	}
	writeJSON(w, map[string]any{"item_attrs": attrs, "reel_specs": reels})
}

// gearErrorStatus 把 store 的校验错误映射成合适的 HTTP 状态码。
func gearErrorStatus(err error) int {
	if errors.Is(err, store.ErrItemNotFound) {
		return 404
	}
	return 400
}
