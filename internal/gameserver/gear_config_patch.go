package gameserver

// 把装备数值与赠送技能写进客户端配置包，让游戏里的装备详情页显示改过的东西。
//
// 客户端启动时会向 1/4 请求 9 份配置包（LZMA 压缩），其中 type_1 是物品总表。
// 整张表就是一个自描述的 args（code "3942"，一万六千多条物品定义），每条鱼竿是
// wiregen 12046（gihcahlgpkj）对象，字段位置固定：
//
//	f6..f15   详情页那几行数字（Test 上下限、调性、硬度、刚度、MaxLoad、
//	          弯曲系数、灵敏度、竿长、自重），按 rodConfigFields 的顺序排；
//	f20       systemID（就是 cast_10163_M100HH 这种型号键）；
//	f27       dmcgapifbdm 属性修正数组，送技能 / 送熟练度 / 经验加成都在这。
//
// 以前这里是用「出厂值拼特征字节、再往前找最近的块」来定位的，只能改定长的
// 数值区；技能数组是变长的（新增一条就多 27 字节），靠找字节没法插。现在改成
// 直接解整棵树：解码 → 改字段/改数组 → 重新编码。整表解码后再编码能逐字节
// 还原（测试钉住），所以没改到的部分一个字节都不会动，改长度也不会让后面的
// 记录错位。
//
// 定位用的是「静态原值」而不是当前值：每次都从嵌入的原始包出发，所以改多少次、
// 改哪几项都不影响下一次定位。

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/ulikunitz/xz/lzma"

	"rf4server/internal/proto"
)

// gearConfigType 是物品总表所在的配置类型（1/4 的 type 参数）。
const gearConfigType = 1

// 鱼竿物品定义（12046 gihcahlgpkj）在整表里的字段位置。
const (
	gearItemTypeID      = 12046
	gearItemSystemID    = 20 // STR systemID
	gearItemModifiers   = 27 // VAL dmcgapifbdm
	gearValueFieldStart = 6  // 详情页数值区的第一个字段
)

// 渔轮物品定义（12035 okjlamonmoa）。它的数值不像鱼竿那样连成一片：自重、轮型
// 在顶层，最大刹车在刹车片子对象（12033）里，传动比在齿轮组子对象（12037）里，
// 线容量在线杯子对象（12043）里。子对象是内联在记录里的（不是按索引引用），
// 所以直接顺着字段往下写就是详情页读的那份。
const (
	reelItemTypeID   = 12035
	reelItemSystemID = 25 // STR 型号键（bclp_7007）
	reelItemMods     = 32 // VAL dmcgapifbdm
)

// gearItemSpec 说清一类装备怎么在配置表里改：型号键在哪、修正数组在哪、
// attrs_json 的每个键落在第几个字段（嵌套子对象用下标路径表示）。
//
// arrays 是「整数数组」字段（鱼竿 f16 omilihjoenk 这种）：值是整段替换，
// 不走 fields 的单值路径。
type gearItemSpec struct {
	typeID   uint32
	systemID int
	mods     int // 没有修正数组就填 -1
	fields   map[string][]int
	arrays   map[string][]int
}

// 渔轮的配件。它们在物品表里是独立条目（型号就是静态库里的 item_id），同时每条
// 渔轮记录里还内联了一份副本。服务端判定按「实例里装的型号 → item_def 定义」取值，
// 客户端详情页读的却是渔轮记录里的那份副本，所以改配件必须两份一起改。
const (
	wireSpool   = 12043 // 线杯（静态库 category 8）
	wireDrag    = 12033 // 摩擦片（category 9）
	wireGears   = 12037 // 齿轮组（category 52）
	wireBearing = 12032 // 轴承（category 7）
	wireKnob    = 12040 // 握丸（category 34）
	wireOil     = 12042 // 轮油（category 10）
)

// gearPartSpecs 是渔轮配件的字段落点。型号键的位置每个类型都不一样（线杯在 f7、
// 摩擦片在 f3、齿轮在 f4，通用模板都在 f2），踩错一个就写到别人的字段上。
var gearPartSpecs = []gearItemSpec{
	{typeID: wireSpool, systemID: 7, mods: -1, fields: map[string][]int{
		"gkfbafmbpam": {0}, // 线杯规格
		"dhlkahnodoo": {1}, // 线杯自重（kg）
		"djcepbpigpe": {2}, // 线容量系数
		"ciichedlnjh": {3}, // 线径（百分之一毫米）
		"boejfeemeej": {4}, // 线杯深度/容量附加项
	}},
	{typeID: wireDrag, systemID: 3, mods: -1, fields: map[string][]int{
		"omghfmdfjpc": {0}, // 最大刹车（kg）
		"obifdihmcfn": {8}, // 摩擦片品质
		"dlmaaeecbci": {9}, // 需求等级
	}},
	{typeID: wireGears, systemID: 4, mods: -1, fields: map[string][]int{
		"dpgbopbanal": {0}, // 主传动比
		"ihpehdcihnk": {1}, // 副传动比
		"obifdihmcfn": {9}, // 齿轮品质
	}},
	{typeID: wireBearing, systemID: 2, mods: -1, fields: map[string][]int{
		"obifdihmcfn": {7}, // 轴承品质（影响抛投摩擦）
		"dlmaaeecbci": {8},
	}},
	{typeID: wireKnob, systemID: 2, mods: -1, fields: map[string][]int{
		"obifdihmcfn": {7},
		"dlmaaeecbci": {8},
	}},
	{typeID: wireOil, systemID: 2, mods: -1, fields: map[string][]int{
		"obifdihmcfn": {7}, // 轮油品质
		"dlmaaeecbci": {8},
	}},
}

// reelPartSlots 是渔轮记录里内联的配件子对象：字段下标 + 对应配件类型。
// 顺序与 12035 的字段表一致（f6 线杯、f7 摩擦片、f8 轴承、f9 握丸、f10 轮油、f15 齿轮）。
var reelPartSlots = []struct {
	slot   int
	typeID uint32
}{
	{6, wireSpool},
	{7, wireDrag},
	{8, wireBearing},
	{9, wireKnob},
	{10, wireOil},
	{15, wireGears},
}

// 属性修正数组里的条目类别（dmcgapifbdm[].fopbhlmkcpe）。
const (
	gearModMastery = 3 // 送某钓法大类熟练度百分比
	gearModSkill   = 4 // 送某个技能节点几级
	gearModAttr    = 6 // 送某个属性一个比率（39 件装备带）
	gearModXP      = 9 // 经验加成（228 根竿带）
)

// 修正数组条目的 wire 类型号。四种形态都是「值 + guid + 类别 + 档位 + OPT」。
const (
	wireModMastery = 105 // cnafbppemff: BYTE U32    GUID16 BYTE BYTE OPT
	wireModSkill   = 106 // oeaeokmemfk: U16  U32    GUID16 BYTE BYTE OPT
	wireModAttr    = 108 // kcgnjffmege: U32         GUID16 BYTE BYTE OPT
	wireModXP      = 111 // ffjmgigkjdg: U32         GUID16 U64  BYTE BYTE OPT
)

// gearModLayout 说清某一类条目的值/类别/档位各在第几个字段。
// type=4 比较特殊（节点号和等级两个值），单独处理。
type gearModLayout struct {
	wireType uint32
	valueIdx int
	kindIdx  int
	seqIdx   int
}

var gearModLayouts = map[int]gearModLayout{
	gearModMastery: {wireModMastery, 1, 3, 4},
	gearModXP:      {wireModXP, 0, 3, 4},
	gearModAttr:    {wireModAttr, 0, 2, 3},
}

// configFieldSpec 描述详情页数值区里的一个字段：key 是 attrs_json 的键，size 只在
// 拼锚点时用过，现在按字段位置直接写，保留 size 是为了文档与旧测试可读。
type configFieldSpec struct {
	key  string
	size int
}

// rodConfigFields 与 12046 的 f6..f15 一一对应。
//
// 实测 cast_10163_M100HH 是
// 15.0 / 70.0 / 2 / 7 / 1.0 / 142.0165 / 30.55 / 0.8615 / 3.0 / 183.0。
var rodConfigFields = []configFieldSpec{
	{"dakogfmkclb", 4}, // Test 下限
	{"jfebacgmlmb", 4}, // Test 上限
	{"bmmpdijcjdf", 1}, // 调性
	{"ndpfblpkagj", 1}, // 硬度
	{"lpgpehmjnjc", 4}, // 竿身刚度
	{"kngaaefkpka", 4}, // MaxLoad
	{"gfljbilknnn", 4}, // 竿身弯曲系数
	{"ddebfbbjppk", 4}, // 灵敏度
	{"hkgndoipdlc", 4}, // 竿长
	{"dhlkahnodoo", 4}, // 自重
}

// reelConfigFields 是 12035 的字段落点。键名沿用 attrs_json 里的写法，
// 嵌套的用点号分隔（后台保存的就是这种嵌套对象）。
//
// 实测 bclp_7007 是：轮型 2、线杯规格 8、自重 0.179kg、最大刹车 9kg、
// 传动比 8.3、线容量系数 125、需要等级 25。
var reelConfigFields = map[string][]int{
	"fopbhlmkcpe":             {0},     // 轮型（决定自带哪个技能）
	"gkfbafmbpam":             {1},     // 线杯规格
	"dhlkahnodoo":             {3},     // 渔轮自重（kg）
	"dakogfmkclb":             {11},    // 面板以「克」显示的那一项（基础制动力）
	"dlmaaeecbci":             {31},    // 需要的角色等级
	"dlfjnokncfl.gkfbafmbpam": {6, 0},  // 线杯规格（线杯件）
	"dlfjnokncfl.dhlkahnodoo": {6, 1},  // 线杯自重（kg）
	"dlfjnokncfl.djcepbpigpe": {6, 2},  // 线容量系数（决定详情页「线径 / 容量 m」）
	"mlfjkaoicdn.omghfmdfjpc": {7, 0},  // 最大刹车（kg）
	"oiaplokhcii.dpgbopbanal": {15, 0}, // 主传动比
	"oiaplokhcii.ihpehdcihnk": {15, 1}, // 副传动比
}

// gearItemSpecs 是当前支持重写详情页的物品类型：整件装备 + 渔轮配件。
// 加新类型时在这里登记一条，并在对应的 xxxConfigFields 里把 attrs 键对到字段路径上。
var gearItemSpecs = func() []gearItemSpec {
	out := []gearItemSpec{
		{
			typeID:   gearItemTypeID,
			systemID: gearItemSystemID,
			mods:     gearItemModifiers,
			fields:   rodFieldPaths(),
			arrays:   rodArrayPaths,
		},
		{
			typeID:   reelItemTypeID,
			systemID: reelItemSystemID,
			mods:     reelItemMods,
			fields:   reelConfigFields,
		},
	}
	return append(out, gearPartSpecs...)
}()

// rodFieldPaths 把 rodConfigFields 的顺序翻译成字段路径（f6、f7…）。
func rodFieldPaths() map[string][]int {
	out := make(map[string][]int, len(rodConfigFields))
	for i, spec := range rodConfigFields {
		out[spec.key] = []int{gearValueFieldStart + i}
	}
	return out
}

// rodArrayPaths 是鱼竿上的整数数组字段。
//
// omilihjoenk（f16）是「允许安装的渔轮线杯规格」白名单：纺车竿是 1/2/21，
// 枪柄竿是 8/9/10/21/22，船竿/铅鱼竿才是 4~24 全给。客户端装配时拿轮的
// SpoolSize 在这个列表里查，查不到就拒绝装配。电动鼓轮是 18 号，所以出厂
// 枪柄竿装不上——把 18 补进列表就放开了。
var rodArrayPaths = map[string][]int{
	"omilihjoenk": {16},
}

// gearConfigCache 缓存重写后的配置包，避免每次请求都解压 2.2MB 再压缩。
type gearConfigCache struct {
	mu    sync.Mutex
	stamp string // 覆盖表指纹；相同就复用
	blob  []byte
	sha   string
}

// gearConfigStamp 汇总覆盖表的当前状态：覆盖了哪些型号、每个型号改了什么。
// 只要后台保存过一次，指纹就会变，下一次请求自然会拿到新包。
func (s *Server) gearConfigStamp(ctx context.Context) (string, error) {
	rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT item_id, attrs_patch FROM item_attr_override ORDER BY item_id`)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var b strings.Builder
	for rows.Next() {
		var id, patch string
		if err := rows.Scan(&id, &patch); err != nil {
			return "", err
		}
		b.WriteString(id)
		b.WriteByte('=')
		b.WriteString(patch)
		b.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	sum := sha1.Sum([]byte(b.String()))
	return hex.EncodeToString(sum[:]), nil
}

// gearConfigBlob 返回要下发的配置包。type_1 会按覆盖表重写数值与技能数组，
// 其余类型原样返回。
func (s *Server) gearConfigBlob(ctx context.Context, typ int) ([]byte, error) {
	raw, err := configBlob(typ)
	if err != nil || typ != gearConfigType || s.DB == nil {
		return raw, err
	}
	blob, _, err := s.rebuildGearConfig(ctx, raw)
	if err != nil {
		// 改不了就退回原包：客户端至少还能正常进游戏，日志里留痕。
		s.log.Warn("配置包重写失败，回退出厂数据", "err", err)
		return raw, nil
	}
	return blob, nil
}

// gearConfigSHA 返回 type_1 当前应下发的 SHA1；没有覆盖时就是嵌入包的原值。
func (s *Server) gearConfigSHA(ctx context.Context) string {
	if s.DB == nil {
		return ""
	}
	raw, err := configBlob(gearConfigType)
	if err != nil {
		return ""
	}
	_, sha, err := s.rebuildGearConfig(ctx, raw)
	if err != nil {
		return ""
	}
	return sha
}

// rebuildGearConfig 按覆盖表重写 type_1，返回新包与其 SHA1。
func (s *Server) rebuildGearConfig(ctx context.Context, raw []byte) ([]byte, string, error) {
	stamp, err := s.gearConfigStamp(ctx)
	if err != nil {
		return nil, "", fmt.Errorf("读取覆盖表: %w", err)
	}
	c := &s.gearCfg
	c.mu.Lock()
	if c.stamp == stamp && c.blob != nil {
		blob, sha := c.blob, c.sha
		c.mu.Unlock()
		return blob, sha, nil
	}
	c.mu.Unlock()

	// 出厂包也要重写：所有竿的 f16 在这里统一放开，否则单支补白名单会漏型号。

	if len(raw) < 13 {
		return nil, "", fmt.Errorf("配置包头不足 13 字节")
	}
	data, err := decompressConfig(raw)
	if err != nil {
		return nil, "", err
	}
	patched, changed, err := s.patchGearConfig(ctx, data)
	if err != nil {
		return nil, "", err
	}
	if changed == 0 {
		sum := sha1.Sum(raw)
		sha := hex.EncodeToString(sum[:])
		c.mu.Lock()
		c.stamp, c.blob, c.sha = stamp, raw, sha
		c.mu.Unlock()
		s.log.Info("装备覆盖未命中任何属性块，沿用出厂配置包")
		return raw, sha, nil
	}
	blob, err := compressConfig(patched, raw[:13])
	if err != nil {
		return nil, "", err
	}
	sum := sha1.Sum(blob)
	sha := hex.EncodeToString(sum[:])
	c.mu.Lock()
	c.stamp, c.blob, c.sha = stamp, blob, sha
	c.mu.Unlock()
	s.log.Info("装备数值与技能已写进客户端配置表", "型号数", changed, "原包", len(raw), "新包", len(blob))
	return blob, sha, nil
}

// emptyPatchStamp 是覆盖表为空时的指纹（空串的 sha1）。
func emptyPatchStamp() string {
	sum := sha1.Sum(nil)
	return hex.EncodeToString(sum[:])
}

// gearPatchRow 是覆盖表里的一行，已拆成「数值」「整数数组」「属性修正数组」三部分。
type gearPatchRow struct {
	itemID  string
	values  map[string]int64
	arrays  map[string][]uint64
	mods    []gearModifier
	hasMods bool
}

// gearModifier 是 dmcgapifbdm 数组里的一条。
//
//	type=4（送技能）：node 是技能节点号，level 是等级，seq 是 liampcgfchp 档位；
//	type=3（送熟练度）：cat 是钓法大类，bits 是百分比比率的 f32 位型，seq 同上；
//	type=9（经验加成）等尚未逆向的类别只按类别原样搬旧条目。
type gearModifier struct {
	kind  int
	node  int
	level int
	bits  uint32
	seq   int
	cat   int
}

// patchGearConfig 把覆盖写进解压后的整张物品表，返回改动过的型号数。
func (s *Server) patchGearConfig(ctx context.Context, data []byte) ([]byte, int, error) {
	tbl := s.Table()
	if tbl == nil {
		return nil, 0, fmt.Errorf("协议表未初始化")
	}
	rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT item_id, attrs_patch FROM item_attr_override ORDER BY item_id`)
	if err != nil {
		return nil, 0, fmt.Errorf("读取覆盖表: %w", err)
	}
	var patchRows []gearPatchRow
	for rows.Next() {
		var id, rawPatch string
		if err := rows.Scan(&id, &rawPatch); err != nil {
			rows.Close()
			return nil, 0, err
		}
		row, err := parseConfigPatch(id, rawPatch)
		if err != nil || (len(row.values) == 0 && len(row.arrays) == 0 && !row.hasMods) {
			continue
		}
		patchRows = append(patchRows, row)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	// 即使没有任何按型号覆盖，也要继续：f16 的全局放开对所有竿生效。
	// 解整表：一个 args 装着一万六千多条物品定义。
	root, _, err := proto.DecodeValue(data, 0, tbl)
	if err != nil {
		return nil, 0, fmt.Errorf("解析物品表: %w", err)
	}
	if root.Kind != proto.KindArgs {
		return nil, 0, fmt.Errorf("物品表根节点不是数组（实际 %s）", root.Kind)
	}

	// 按类型分桶：渔轮和鱼竿的型号键不会重名，但字段布局完全不同，混在一张
	// map 里会拿鱼竿的定义去改渔轮。
	byID := make(map[uint32]map[string]*proto.Value, len(gearItemSpecs))
	for _, spec := range gearItemSpecs {
		byID[spec.typeID] = make(map[string]*proto.Value, 1100)
	}
	tpl := make(map[uint32]*proto.Value, 4)
	for _, it := range root.Items {
		if it == nil || it.Kind != proto.KindObj {
			continue
		}
		spec := gearSpecForType(it.TypeID)
		if spec == nil || len(it.Fields) <= spec.systemID {
			continue
		}
		if sid := it.Fields[spec.systemID].Str; sid != nil && *sid != "" {
			byID[spec.typeID][*sid] = it
		}
		if spec.mods < 0 || len(it.Fields) <= spec.mods {
			continue
		}
		if arr := it.Fields[spec.mods].Val; arr != nil && arr.Kind == proto.KindArgs {
			for _, el := range arr.Items {
				if el == nil || el.Kind != proto.KindObj || len(el.Fields) < 5 {
					continue
				}
				switch el.TypeID {
				case wireModSkill, wireModMastery, wireModAttr, wireModXP:
					if tpl[el.TypeID] == nil {
						tpl[el.TypeID] = el
					}
				}
			}
		}
	}

	// 配件的覆盖单独拎一份：配件在表里是独立条目，但每条渔轮记录里还内联了一份
	// 副本，客户端详情页读的是那份副本。只改独立条目，服务端判定会变、详情页不动。
	partPatches := make(map[uint32]map[string]map[string]int64, len(gearPartSpecs))
	for _, pr := range patchRows {
		for i := range gearPartSpecs {
			spec := &gearPartSpecs[i]
			if _, ok := byID[spec.typeID][pr.itemID]; !ok {
				continue
			}
			m := partPatches[spec.typeID]
			if m == nil {
				m = make(map[string]map[string]int64)
				partPatches[spec.typeID] = m
			}
			m[pr.itemID] = pr.values
		}
	}
	// 配件覆盖放在最后统一刷进内联副本：轮自己的补丁可能还留着旧的嵌套值
	// （早期版本从渔轮面板改刹车就是这么存的），配件是这些参数的唯一出处，
	// 必须最后写入才不会被旧数据盖掉。
	changed := 0
	for _, pr := range patchRows {
		touched := false
		for _, spec := range gearItemSpecs {
			it := byID[spec.typeID][pr.itemID]
			if it == nil {
				continue
			}
			for key, v := range pr.values {
				path, ok := spec.fields[key]
				if !ok {
					continue
				}
				if !writeFieldPath(it, path, uint64(v)) {
					s.log.Warn("配置表里该字段不存在，跳过", "item_id", pr.itemID, "key", key)
					continue
				}
				touched = true
			}
			for key, list := range pr.arrays {
				path, ok := spec.arrays[key]
				if !ok {
					continue
				}
				if !writeFieldArray(it, path, list) {
					s.log.Warn("配置表里该数组字段不存在，跳过", "item_id", pr.itemID, "key", key)
					continue
				}
				touched = true
			}
			if pr.hasMods && spec.mods >= 0 {
				field := &it.Fields[spec.mods]
				var oldItems []*proto.Value
				code := "31"
				if field.Val != nil && field.Val.Kind == proto.KindArgs {
					oldItems = field.Val.Items
					if field.Val.Code != nil && *field.Val.Code != "" {
						code = *field.Val.Code
					}
				}
				items, err := buildGearModifierItems(pr.mods, oldItems, tpl)
				if err != nil {
					// 单件装备失败不能拖垮整张表：保留出厂条目，日志留痕。
					s.log.Warn("属性修正数组重建失败，保留出厂条目", "item_id", pr.itemID, "err", err)
				} else {
					field.Val = &proto.Value{Kind: proto.KindArgs, Code: &code, Items: items}
					touched = true
				}
			}
			break
		}
		if !touched {
			missing := true
			for _, spec := range gearItemSpecs {
				if byID[spec.typeID][pr.itemID] != nil {
					missing = false
					break
				}
			}
			if missing {
				s.log.Warn("配置表中找不到该型号，跳过", "item_id", pr.itemID)
			}
			continue
		}
		changed++
	}
	if len(partPatches) > 0 {
		s.syncReelPartCopies(byID[reelItemTypeID], partPatches)
	}

	// 装配两道门放到最后统一强制放开，压过一切后台覆盖旧值：
	//   竿 f16 omilihjoenk = 线杯规格 1~24（含电动轮的 16/17/18）
	//   轮 f22 ofkojnmjcnh = 可装竿型 1~16（含 Match 5 / Picker 9）
	// 之前放在覆盖循环之前，后台改过的竿会因覆盖表里的旧数组（缺规格 8 等）
	if changed == 0 {
		return data, 0, nil
	}

	out, err := proto.EncodeValue(root, tbl)
	if err != nil {
		return nil, 0, fmt.Errorf("重新编码物品表: %w", err)
	}
	return out, changed, nil
}

// buildGearModifierItems 按覆盖表重建修正数组。
//
// 已逆向的类别（技能、熟练度、经验加成、送属性）用表里现成的同类条目当模板——
// 字段形态、guid、OPT 这些直接照抄，只换值/类别/档位，所以新增一条不会凭空编出
// 客户端不认识的结构。剩下的未知类别从旧数组原样搬一条；找不到就跳过这一条，
// 不让它拖累同一次保存里的技能改动。
func buildGearModifierItems(mods []gearModifier, old []*proto.Value, tpl map[uint32]*proto.Value) ([]*proto.Value, error) {
	out := make([]*proto.Value, 0, len(mods))
	used := make([]bool, len(old))
	for _, m := range mods {
		switch m.kind {
		case gearModSkill:
			t := tpl[wireModSkill]
			if t == nil {
				return nil, fmt.Errorf("物品表里没有可参照的技能条目")
			}
			el := cloneGearValue(t)
			setFieldNum(&el.Fields[0], uint64(m.node))
			setFieldNum(&el.Fields[1], uint64(m.level))
			setFieldNum(&el.Fields[3], gearModSkill)
			setFieldNum(&el.Fields[4], uint64(m.seq))
			out = append(out, el)
			continue
		}
		if lay, ok := gearModLayouts[m.kind]; ok && tpl[lay.wireType] != nil {
			el := cloneGearValue(tpl[lay.wireType])
			setFieldNum(&el.Fields[lay.valueIdx], uint64(m.bits))
			setFieldNum(&el.Fields[lay.kindIdx], uint64(m.kind))
			setFieldNum(&el.Fields[lay.seqIdx], uint64(m.seq))
			// 送熟练度的 wire 条目第 0 格就是钓法大类（pihmbmniond）。
			// 之前照抄模板没改这一格：后台选纺车、模板是海洋时，游戏里
			// 就一直显示海洋加成。类别必须跟覆盖表一起写，不能留在模板上。
			if m.kind == gearModMastery && len(el.Fields) > 0 {
				setFieldNum(&el.Fields[0], uint64(m.cat))
			}
			out = append(out, el)
			continue
		}
		// 没逆向的类别：按类别从旧数组搬一条。
		picked := false
		for i, el := range old {
			if used[i] || el == nil || el.Kind != proto.KindObj {
				continue
			}
			if int(fieldNum(el, 3)) != m.kind && int(fieldNum(el, 2)) != m.kind {
				continue
			}
			used[i] = true
			out = append(out, cloneGearValue(el))
			picked = true
			break
		}
		if !picked {
			continue
		}
	}
	return out, nil
}

// syncReelPartCopies 把配件的覆盖写进每条渔轮记录里内联的副本。
//
// 客户端详情页不查配件目录，它读的是渔轮记录里那一份（出厂时从配件复制的）。
// 所以改了线杯/摩擦片/齿轮的目录条目，还得把这些轮里装着同型号的副本一起改，
// 否则「买了新线杯是新的、出厂装的那只还是旧值」。
func (s *Server) syncReelPartCopies(reels map[string]*proto.Value, partPatches map[uint32]map[string]map[string]int64) {
	touched := 0
	for _, it := range reels {
		for _, slot := range reelPartSlots {
			patches := partPatches[slot.typeID]
			if len(patches) == 0 || slot.slot >= len(it.Fields) {
				continue
			}
			child := it.Fields[slot.slot].Val
			if child == nil || child.Kind != proto.KindObj {
				continue
			}
			spec := gearSpecForType(slot.typeID)
			if spec == nil || spec.systemID >= len(child.Fields) {
				continue
			}
			key := child.Fields[spec.systemID].Str
			if key == nil {
				continue
			}
			vals, ok := patches[*key]
			if !ok {
				continue
			}
			for k, v := range vals {
				path, ok := spec.fields[k]
				if !ok {
					continue
				}
				if writeFieldPath(child, path, uint64(v)) {
					touched++
				}
			}
		}
	}
	if touched > 0 {
		s.log.Info("配件参数已同步到渔轮内联副本", "写入字段数", touched)
	}
}

// gearSpecForType 按 wire 类型号找支持的装备口径；不认识的返回 nil。
func gearSpecForType(typeID uint32) *gearItemSpec {
	for i := range gearItemSpecs {
		if gearItemSpecs[i].typeID == typeID {
			return &gearItemSpecs[i]
		}
	}
	return nil
}

// writeFieldPath 顺着字段路径写一个整数。路径中间要落在对象上：渔轮的刹车/传动比/
// 线容量都在内联子对象里，某一层是 null 就说明这条记录没装配件，直接跳过而不是
// 整条失败。返回是否真的写进去了。
func writeFieldPath(obj *proto.Value, path []int, v uint64) bool {
	if obj == nil || obj.Kind != proto.KindObj || len(path) == 0 {
		return false
	}
	for _, idx := range path[:len(path)-1] {
		if idx < 0 || idx >= len(obj.Fields) {
			return false
		}
		next := obj.Fields[idx].Val
		if next == nil || next.Kind != proto.KindObj {
			return false
		}
		obj = next
	}
	last := path[len(path)-1]
	if last < 0 || last >= len(obj.Fields) {
		return false
	}
	setFieldNum(&obj.Fields[last], v)
	return true
}

// writeFieldArray 整段替换一个整数数组字段（鱼竿的 omilihjoenk、轮的 ofkojnmjcnh）。
// 编码只取元素里的 Num，类型名沿用原值，空数组也能照原样写回。
// 出厂就是 null 的字段（部分轮的 f22）允许从 null 新建数组，类型名由调用方给定。
func writeFieldArray(obj *proto.Value, path []int, vals []uint64) bool {
	return writeFieldArrayTyped(obj, path, vals, "321")
}

func writeFieldArrayTyped(obj *proto.Value, path []int, vals []uint64, defaultType string) bool {
	if obj == nil || obj.Kind != proto.KindObj || len(path) == 0 {
		return false
	}
	for _, idx := range path[:len(path)-1] {
		if idx < 0 || idx >= len(obj.Fields) {
			return false
		}
		next := obj.Fields[idx].Val
		if next == nil || next.Kind != proto.KindObj {
			return false
		}
		obj = next
	}
	last := path[len(path)-1]
	if last < 0 || last >= len(obj.Fields) {
		return false
	}
	f := &obj.Fields[last]
	typeName := defaultType
	if f.Val != nil && f.Val.Kind != proto.KindNull {
		if f.Val.Kind != proto.KindTypedU32Arr {
			return false
		}
		if f.Val.TypeName != "" {
			typeName = f.Val.TypeName
		}
	}
	items := make([]*proto.Value, len(vals))
	for i, v := range vals {
		items[i] = &proto.Value{Kind: proto.KindU32, Num: v}
	}
	f.Val = &proto.Value{Kind: proto.KindTypedU32Arr, TypeName: typeName, Items: items}
	return true
}

// setFieldNum 写一个整数字段；新建指针避免多个字段共用同一个地址。
func setFieldNum(f *proto.Field, v uint64) {
	n := v
	f.Num = &n
}

// fieldNum 取整数字段值，nil 当 0。
func fieldNum(v *proto.Value, idx int) uint64 {
	if v == nil || idx < 0 || idx >= len(v.Fields) || v.Fields[idx].Num == nil {
		return 0
	}
	return *v.Fields[idx].Num
}

// cloneGearValue 深拷贝一棵值树：Num/Str 都是指针，浅拷贝会让两条数据互相改。
func cloneGearValue(v *proto.Value) *proto.Value {
	if v == nil {
		return nil
	}
	cp := *v
	if v.Items != nil {
		cp.Items = make([]*proto.Value, len(v.Items))
		for i, it := range v.Items {
			cp.Items[i] = cloneGearValue(it)
		}
	}
	if v.Fields != nil {
		cp.Fields = make([]proto.Field, len(v.Fields))
		for i, f := range v.Fields {
			nf := f
			if f.Num != nil {
				n := *f.Num
				nf.Num = &n
			}
			if f.Str != nil {
				str := *f.Str
				nf.Str = &str
			}
			nf.Val = cloneGearValue(f.Val)
			cp.Fields[i] = nf
		}
	}
	return &cp
}

// parseConfigPatch 读覆盖补丁。补丁里存的是位型整数（f32 的 U32 位模式）与枚举值，
// dmcgapifbdm 则是一整个数组（JSON 合并对数组是整体替换）。
//
// 嵌套的子对象（渔轮的 mlfjkaoicdn.omghfmdfjpc 这种）在 attrs_patch 里是真正的嵌套
// JSON 对象，这里按点号展平，和后台界面上写的键名对上。
func parseConfigPatch(itemID, raw string) (gearPatchRow, error) {
	out := gearPatchRow{itemID: itemID, values: map[string]int64{}}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return out, err
	}
	for k, v := range obj {
		switch n := v.(type) {
		case float64:
			out.values[k] = int64(n)
		case int64:
			out.values[k] = n
		case map[string]any:
			flattenPatchValues(k, n, out.values)
		case []any:
			if k == "dmcgapifbdm" {
				mods, err := parseGearModifiers(n)
				if err != nil {
					return out, err
				}
				out.mods = mods
				out.hasMods = true
				continue
			}
			// 其余数组是整数列表（例如鱼竿的 omilihjoenk）。
			list := make([]uint64, 0, len(n))
			for _, el := range n {
				switch num := el.(type) {
				case float64:
					if num < 0 {
						continue
					}
					list = append(list, uint64(num))
				case int64:
					if num < 0 {
						continue
					}
					list = append(list, uint64(num))
				}
			}
			if out.arrays == nil {
				out.arrays = map[string][]uint64{}
			}
			out.arrays[k] = list
		}
	}
	return out, nil
}

// flattenPatchValues 把嵌套对象摊平成 "a.b" 键。深层对象继续往下走。
func flattenPatchValues(prefix string, obj map[string]any, out map[string]int64) {
	for k, v := range obj {
		key := prefix + "." + k
		switch n := v.(type) {
		case float64:
			out[key] = int64(n)
		case int64:
			out[key] = n
		case map[string]any:
			flattenPatchValues(key, n, out)
		}
	}
}

// parseGearModifiers 把 JSON 数组转成修正条目。字段名是协议里的键名。
func parseGearModifiers(list []any) ([]gearModifier, error) {
	out := make([]gearModifier, 0, len(list))
	for _, raw := range list {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		kind := int(jsonNum(m["fopbhlmkcpe"]))
		if kind <= 0 {
			continue
		}
		item := gearModifier{
			kind: kind,
			seq:  int(jsonNum(m["liampcgfchp"])),
			cat:  int(jsonNum(m["pihmbmniond"])),
		}
		switch kind {
		case gearModSkill:
			item.node = int(jsonNum(m["iiijkdapekg"]))
			item.level = int(jsonNum(m["oalocpjcokm"]))
			if item.level <= 0 {
				continue // 0 级等于不送
			}
		case gearModXP:
			// 经验加成的比率存在 kdhkgjcjpel（f32 位型），不是 oalocpjcokm。
			item.bits = uint32(jsonNum(m["kdhkgjcjpel"]))
		default:
			item.bits = uint32(jsonNum(m["oalocpjcokm"]))
		}
		out = append(out, item)
	}
	return out, nil
}

// jsonNum 把 JSON 数字取成整数值。
func jsonNum(v any) float64 {
	if n, ok := v.(float64); ok {
		return n
	}
	return 0
}

// decompressConfig 解开 13 字节头后面那段 LZMA。
func decompressConfig(raw []byte) ([]byte, error) {
	r, err := lzma.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("配置包解压头: %w", err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("配置包解压: %w", err)
	}
	return data, nil
}

// configHeader 用原包的头（前 5 字节：properties + 字典大小）加新的未压缩长度，
// 拼出合法的 .lzma 头。压缩端参数必须与之匹配，否则客户端解码会错。
func configHeader(orig []byte, plainLen int) []byte {
	head := make([]byte, 13)
	copy(head, orig[:5])
	// 长度字段是 little-endian u64。
	for i := 0; i < 8; i++ {
		head[5+i] = byte(uint64(plainLen) >> (8 * i))
	}
	return head
}

// compressConfig 重新压缩。字典大小必须与头里声明的一致（4MB），
// 否则编码器可能引用到解压端窗口之外的字节。
func compressConfig(data []byte, origHeader []byte) ([]byte, error) {
	var buf bytes.Buffer
	cfg := lzma.WriterConfig{
		DictCap: 4 << 20,
	}
	w, err := cfg.NewWriter(&buf)
	if err != nil {
		return nil, fmt.Errorf("配置包压缩器: %w", err)
	}
	if _, err := w.Write(data); err != nil {
		return nil, fmt.Errorf("配置包压缩: %w", err)
	}
	if err := w.Close(); err != nil {
		return nil, fmt.Errorf("配置包压缩收尾: %w", err)
	}
	out := buf.Bytes()
	if len(out) < 13 {
		return nil, fmt.Errorf("压缩结果异常，长度 %d", len(out))
	}
	head := configHeader(origHeader, len(data))
	return append(head, out[13:]...), nil
}
