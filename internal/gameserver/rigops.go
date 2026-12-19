package gameserver

// 竿组装配域。
//
// 物品 GUID 挂到父对象 GUID 上，槽位由物品品类决定。竿实例 f5 的 153 钓组对象
// 是装配数据源，rig 和 rig_component 表由它单向同步。
// 钓线(11)写入 f3，渔轮(6)写入 f4，其余组件写入 f5 的 152 组件表。
// 响应使用 800 容器快照：f0 新增实例，f1 更新实例，f2 移除 GUID。
//
// 请求形状：
//
//	17/1 [容器, 竿guid, 钓组种类]              —— 没有钓组 guid
//	17/2 [容器, 竿guid, 物品容器, 物品guid, int] —— 无槽位
//	17/3 [容器, 竿guid, 槽位品类, 物品guid, int]
//	17/4 [容器, 竿guid]
//	17/6 [容器, 竿guid, 挂饵方式位掩码]
//	16/1 [容器, 父guid, 容器, 物品guid]；15/1 同形但带尾部 int
//	15/2、16/2 与 17/3 同形
//	13/1 [容器, 父guid, 容器, 物品guid]

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"

	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// ---- 常量 ----

const zeroGUID = "00000000000000000000000000000000"

// 命令族号是 set_component 的 parent_type 参数，不是钓组类型。
const (
	familyHanditem = 13
	familyLure     = 15
	familyReel     = 16
	familyRod      = 17
)

// 装配使用的物品品类。
const (
	catReel  = 6  // 渔轮（f4 专用字段）
	catLine  = 11 // 钓线（f3 专用字段）
	catHook  = 12 // 鱼钩
	catLead  = 13 // 前导
	catLure  = 17 // 拟饵
	catBait  = 27 // 鱼饵（不占独立槽，挂饵路径）
	catFloat = 28 // 浮漂（沉底族无此槽）
	catDip   = 58 // 小药/提取物，每次抛竿消耗一份
)

const (
	rigTypeBottomMarker = int64(23)
	bobberTypeMarker    = int64(5)
)

// defaultRigDepthCM 是 153.f4 的默认钓棚深度，单位为厘米。
const defaultRigDepthCM = 100

// rigNameLure 是路亚钓组资源名；路亚钓组的 f4 固定为 0。
const (
	rigTypeLure = int64(5)
	rigNameLure = "rig_Lure"
)

// rigTypeSimpleJig 是 SimpleJig 钓组（rig_SimpleJig）。任务文案里的「Jig Rig」
// 与 5007.Idx9 只给 {6} 的规则都指它，区别于泛称的「one of the Jigging Rigs」。
const rigTypeSimpleJig = int64(6)

// rigTypeMarinePaternoster 是海钓链斗式（rig_MarineBottomPaternoster）。
// 该钓组的三条支线以引线为锚点，拆引线必须级联拆掉支线上的其余组件。
const rigTypeMarinePaternoster = int64(57)

// rigTypeMarineFlyingCollar 是海钓天平钓组（rig_MarineBottomWithFlyingColarLure）。
const rigTypeMarineFlyingCollar = int64(58)

// categorySlotField 标记使用专用字段而不是 f5 组件的品类。
var categorySlotField = map[int64]string{
	catLine: csLine,
	catReel: csReel,
}

// templateExemptCats 是不参与钓组模板槽校验的品类：
// 饵、尖梢、鱼线、渔轮和包装盒由各自的专用路径处理。
var templateExemptCats = map[int64]bool{27: true, 56: true, 11: true, 6: true, 55: true}

// handitemWireClasses 是手持工具的 wire 类；装填引用固定在字段 1。
var handitemWireClasses = map[string]bool{"ifnaghdaolg": true, "iknkgeomkip": true}

const handitemLoadedIdx = 1

// ---- 品类槽位校验 ----

// slotAccepts 定义槽位品类可以接受的物品品类。
var slotAccepts = map[int64]map[int64]bool{
	3:  {4: true, 5: true, 6: true, 47: true},                                                                                              // 鱼竿
	6:  {11: true, 13: true, 15: true, 7: true, 8: true, 9: true, 10: true},                                                                // 渔轮
	11: {12: true, 28: true, 29: true, 17: true, 31: true, 33: true, 13: true, 15: true, 35: true, 27: true},                               // 钓线
	13: {12: true, 28: true, 29: true, 17: true, 31: true, 33: true, 35: true},                                                             // 前导
	15: {12: true, 28: true, 29: true, 17: true, 31: true, 33: true, 35: true},                                                             // 编织前导
	35: {12: true, 27: true, 28: true, 29: true, 17: true, 33: true, 31: true, 20: true, 18: true, 19: true, 46: true, 30: true, 38: true}, // 线组主体
	28: {33: true, 29: true},                                                                                                               // 浮漂
	31: {27: true, 18: true, 19: true, 46: true},                                                                                           // 喂食器
	4:  {5: true},                                                                                                                          // 竿柄
}

// fitsSlot 判断物品品类能否装入槽位。
// 槽位或品类未知时放行；同品类放行；其余情况查询可接受集合。
func fitsSlot(itemCat int64, hasItemCat bool, slot int64) bool {
	if !hasItemCat {
		return true
	}
	allowed := slotAccepts[slot]
	if len(allowed) == 0 {
		return true
	}
	return itemCat == slot || allowed[itemCat]
}

// ---- 钓组槽位模板 ----
//
// 规范索引由 (钓组类型, 品类) 决定。例如前导 13 使用 150 或 175，
// 钩 12 使用 250/251/252，拟饵 17 使用 325/326/327。
// 同品类多槽位的规范索引必须唯一；客户端按索引渲染，重复索引会折叠成同一槽位。
// BottomSimple（12）官方就有引线槽：装引线不得触发自动兼容切换。

type rigSlotTemplate struct {
	Cats []int64
	Idx  int64
}

var rigSlotTemplates = map[int64][]rigSlotTemplate{
	1:  {{[]int64{28}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // FloatSimple
	2:  {{[]int64{28}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // FloatBolognese
	3:  {{[]int64{28}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // FloatSlider
	4:  {{[]int64{28}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // FloatLiveFish
	5:  {{[]int64{13}, 150}},                                                                                                     // Lure（拟饵走挂饵路径）
	6:  {{[]int64{13}, 150}, {[]int64{12}, 250}},                                                                                 // SimpleJig
	7:  {{[]int64{13}, 150}, {[]int64{29}, 200}, {[]int64{33}, 325}, {[]int64{12}, 250}},                                         // Texas
	8:  {{[]int64{13}, 150}, {[]int64{29}, 200}, {[]int64{12}, 250}},                                                             // DropShot
	9:  {{[]int64{29}, 200}, {[]int64{33}, 325}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                         // Carolina
	10: {{[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // ThreeWay
	11: {{[]int64{13}, 150}, {[]int64{12}, 250}},                                                                                 // Wacky
	12: {{[]int64{47}, 100}, {[]int64{29, 31}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                     // BottomSimple（沉子/喂食器共用槽；引线槽为官方行为）
	13: {{[]int64{47}, 100}, {[]int64{12}, 250}},                                                                                 // BottomPaternoster
	14: {{[]int64{47}, 100}, {[]int64{12}, 250}},                                                                                 // BottomInline
	15: {{[]int64{47}, 100}, {[]int64{12}, 250}},                                                                                 // BottomLoop（无食笼）
	16: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{31}, 200}, {[]int64{12}, 250}},                                         // BottomMethod
	17: {{[]int64{47}, 100}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                         // BottomLiveFish
	18: {{[]int64{38}, 200}},                                                                                                     // BottomFeedRocket
	19: {{[]int64{44}, 125}, {[]int64{13}, 150}},                                                                                 // SbirolinoLure
	20: {{[]int64{44}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // SbirolinoSoftPlastic
	21: {{[]int64{28}, 125}, {[]int64{13}, 150}, {[]int64{12}, 250}},                                                             // FloatWaggler
	22: {{[]int64{13}, 150}},                                                                                                     // JerkbaitRig
	23: {{[]int64{28}, 125}, {[]int64{29}, 200}},                                                                                 // BottomMarker
	24: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomHair（鲤族）
	25: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomSnowman
	26: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomPopup
	27: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomHingedStiff
	28: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomChod
	29: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // BottomMaggot
	30: {{[]int64{28}, 125}, {[]int64{12}, 250}},                                                                                 // （30 簇）
	31: {{[]int64{28}, 125}, {[]int64{12}, 250}},                                                                                 // FloatCarpPopUp
	32: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{31}, 200}, {[]int64{12}, 250}},                                         // BottomMethodPopUp
	33: {{[]int64{11}, 0}, {[]int64{69}, 150}, {[]int64{70}, 151}, {[]int64{13}, 152}},                                           // （33 簇，海竿三钩位）
	34: {{[]int64{47}, 100}, {[]int64{57}, 175}, {[]int64{29}, 200}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}}, // （34 簇）
	35: {{[]int64{13}, 150}},                                                                                                     // （35 簇）
	50: {{[]int64{13}, 175}, {[]int64{17}, 300}, {[]int64{17}, 325}, {[]int64{17}, 326}, {[]int64{12}, 250}},                     // 海竿：柳叶亮片 300 + 基本吸引成分 325 + 钓钩吸引成分 326
	51: {{[]int64{13}, 175}, {[]int64{17}, 300}, {[]int64{17}, 325}, {[]int64{17}, 326}, {[]int64{12}, 250}},
	52: {{[]int64{13}, 175}, {[]int64{17}, 300}, {[]int64{17}, 325}, {[]int64{17}, 326}, {[]int64{12}, 250}},
	53: {{[]int64{13}, 175}, {[]int64{17}, 300}, {[]int64{17}, 325}, {[]int64{17}, 326}},
	54: {{[]int64{13}, 175}, {[]int64{17}, 300}, {[]int64{17}, 325}, {[]int64{17}, 326}},
	55: {{[]int64{13}, 175}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{17}, 325}, {[]int64{12}, 250}, {[]int64{13}, 151}, {[]int64{17}, 326}, {[]int64{12}, 251}}, // 海竿双路亚
	56: {{[]int64{13}, 175}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{17}, 325}, {[]int64{12}, 250}, {[]int64{13}, 151}, {[]int64{17}, 326}, {[]int64{12}, 251}},
	// 57 = rig_MarineBottomPaternoster（海钓链斗式/串钩）。主前导 175 +
	// 海沉子 200 + 三组支线，每组各自占一组独立的引线/钩/饵/吸引成分索引。
	// 2026-11-14 实机日志客户端上报：13/175（减震引线）、13/150~152（海洋引线）、
	// 12/250~252（海钩）、17/300~302（拟饵）、17/325~327（吸引成分：
	// Fire stick / Fire tube / Color beads）、29/200（海沉子）。
	//
	// 2026-12-11 实机日志补齐了客户端的真实槽位含义（竿 3cdbfe32）：
	//   * 「海钩或 Gummi Makk」= 250~252，同一位既放海钩(12)也放弓角软饵(17)；
	//   * 「拟饵或海饵」    = 300~302，同一位既放拟饵(17)也放天然饵(27)；
	//   * 「吸引成分」      = 325~327，只放 17 类的荧光管/彩珠。
	// 缺任一段都会把客户端上报的索引改写掉：
	//   - 弓角 17/250 被按序号兜底到 326，与吸引成分同索引互顶（装弓角掉荧光管）；
	//   - 海饵 27/301 被无条件写成 350，客户端在 300 段看不到这一行，既装不上也拆不掉。
	// 品类 17 的三段索引必须全部声明；品类 27 声明饵位段，不得落到 350。
	57: {{[]int64{13}, 175}, {[]int64{29}, 200},
		{[]int64{13}, 150}, {[]int64{12}, 250},
		{[]int64{13}, 151}, {[]int64{12}, 251},
		{[]int64{13}, 152}, {[]int64{12}, 252},
		{[]int64{17}, 300}, {[]int64{17}, 301}, {[]int64{17}, 302},
		{[]int64{27}, 300}, {[]int64{27}, 301}, {[]int64{27}, 302},
		{[]int64{17}, 325}, {[]int64{17}, 326}, {[]int64{17}, 327},
		{[]int64{17}, 250}, {[]int64{17}, 251}, {[]int64{17}, 252}},
	// 天平钓组的硅胶海虫和鱼柳条共用一个饵位，换装时须退回原组件。
	rigTypeMarineFlyingCollar: {{[]int64{13}, 175}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}, {[]int64{catLure, catBait}, 300}},
	59:                        {{[]int64{13}, 175}, {[]int64{29}, 200}, {[]int64{13}, 150}, {[]int64{12}, 250}, {[]int64{12}, 251}, {[]int64{12}, 252}},
}

// canonicalRigIndex 保存钓组类型未知时使用的全局兜底索引。
// 已知品类使用固定索引，其余品类按模板出现顺序补齐。
var canonicalRigIndex = func() map[int64]int64 {
	m := map[int64]int64{28: 125, 12: 250, 27: 350, 17: 300, 13: 150}
	types := make([]int64, 0, len(rigSlotTemplates))
	for rt := range rigSlotTemplates {
		types = append(types, rt)
	}
	sort.Slice(types, func(i, j int) bool { return types[i] < types[j] })
	for _, rt := range types {
		for _, tpl := range rigSlotTemplates[rt] {
			for _, c := range tpl.Cats {
				if _, special := categorySlotField[c]; special {
					continue // 钓线/渔轮走 f3/f4，不进 f5
				}
				if _, ok := m[c]; !ok {
					m[c] = tpl.Idx
				}
			}
		}
	}
	return m
}()

// 海洋底部双支线的钩 250/251 对应饵 350/351，链斗式的钩 250–252 对应饵 300–302。
func hasFixedMarineBaitSlots(rigType int64) bool {
	return rigType == 55 || rigType == 56 || rigType == rigTypeMarinePaternoster
}

// 单钩双饵和海洋底部双支线都显式区分 350/351。其他多钩钓组仍按钩饵映射。
func hasIndexedBaitPair(rigType int64) bool {
	if rigType == rigTypeMarineFlyingCollar {
		return false
	}
	return rigType == 55 || rigType == 56 || len(slotIndicesFor(rigType, catHook)) <= 1
}

// 固定饵位和对应的海钩按模板索引编号，其他组件仍按数组顺序编号。
func usesFixedSlotOrdinal(rigType, category int64) bool {
	switch category {
	case catHook:
		return hasFixedMarineBaitSlots(rigType)
	case catBait:
		return rigType == rigTypeMarinePaternoster || hasIndexedBaitPair(rigType)
	}
	return false
}

// fixedMarineBranchOrdinal 返回海钓固定支线组件的支线序号。
// 组件 ordinal 还要保证同一支线上的饵、拟饵和吸引成分互不覆盖，
// 因此这里只用于钩饵关联，不能直接替代 rigCompKey 的组件序号。
func fixedMarineBranchOrdinal(rigType, category, extra int64) (int64, bool) {
	switch rigType {
	case 55, 56:
		switch category {
		case catHook:
			if extra >= 250 && extra <= 251 {
				return extra - 250, true
			}
		case catBait:
			if extra >= 350 && extra <= 351 {
				return extra - 350, true
			}
		case catLure:
			if extra >= 325 && extra <= 326 {
				return extra - 325, true
			}
		}
	case rigTypeMarinePaternoster:
		switch category {
		case catHook:
			if extra >= 250 && extra <= 252 {
				return extra - 250, true
			}
		case catBait:
			if extra >= 300 && extra <= 302 {
				return extra - 300, true
			}
		case catLure:
			// 300–302 是「拟饵或海饵」，325–327 是吸引成分。
			// 250–252 是钩位本身，由 Gummi 自带钩决定，不映射到兄弟支线。
			if extra >= 300 && extra <= 302 {
				return extra - 300, true
			}
			if extra >= 325 && extra <= 327 {
				return extra - 325, true
			}
		}
	}
	return 0, false
}

func marineHookSlotLure(rigType, extra int64) bool {
	return rigType == rigTypeMarinePaternoster && extra >= 250 && extra <= 252
}

// slotIndicesFor 返回指定钓组类型和品类对应的规范索引列表。
// 模板声明的槽位优先；模板没声明饵位的钓组沿用 350/351 双饵约定。
func slotIndicesFor(rigType, category int64) []int64 {
	tpl := rigSlotTemplates[rigType]
	var out []int64
	for _, s := range tpl {
		for _, c := range s.Cats {
			if c == category {
				out = append(out, s.Idx)
			}
		}
	}
	if len(out) > 0 {
		return out
	}
	if category == catBait && rigType != 0 && hasIndexedBaitPair(rigType) {
		return []int64{350, 351}
	}
	return nil
}

// baitSlotBase 返回该钓组天然饵位索引的起点。
// 声明了饵位段的钓组用它的首索引（rig57 为 300），其余沿用 350。
func baitSlotBase(rigType int64) int64 {
	if idxs := slotIndicesFor(rigType, catBait); len(idxs) > 0 {
		return idxs[0]
	}
	return 350
}

// uniqueIndices 去掉重复的规范索引。
// 鲤鱼钓组（24-29、34）的模板里有两个 {29,200} 沉子位，索引完全一致。
// 客户端按索引而非数组位置渲染组件，第二个实例会叠在同一个槽位上：
// 重量按两份计（甩线时误判超重、播炸线音效），收起一次也只卸掉其中一个。
// 去重后沉子退回单实例，第二次安装按替换处理。
func uniqueIndices(idxs []int64) []int64 {
	if len(idxs) < 2 {
		return idxs
	}
	seen := make(map[int64]struct{}, len(idxs))
	out := make([]int64, 0, len(idxs))
	for _, idx := range idxs {
		if _, ok := seen[idx]; ok {
			continue
		}
		seen[idx] = struct{}{}
		out = append(out, idx)
	}
	return out
}

// dedupeRigSlots 清理重复规范索引：规范索引唯一标识一个槽位，同一槽位
// 只保留一个组件，其余退回背包或来源堆。
//
// 客户端按规范索引渲染 f5 组件，两个组件落在同一索引上会互相覆盖：
// 轻则重量/耐久算两份，重则整条钓组被判定无效（海钓前导重复挂载时，
// 抛竿后客户端立即收回钓组，表现为饵一入水就回到手上）。
// 一个槽位可以声明多个互斥品类，所以去重键是规范索引本身，
// 而不是 (品类, 索引)。
// 冲突时优先保留"原始 Extra 已是当前模板合法索引"的组件（target-valid），
// 其次按 (品类, ordinal) 顺序——换钓组类型后保留的是当前有效组件，
// 而不是旧类型残留的低 ordinal 组件。
// 模板未声明的品类（钩饵 27、路亚/海钓拟饵 17 等）不参与去重，
// 它们的多实例由钩位序和挂饵方式决定。
func dedupeRigSlots(rigType int64, comps map[int64]rigComp, release func(string)) bool {
	keys := make([]int64, 0, len(comps))
	for key := range comps {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		ci, cj := rigCompCategory(keys[i]), rigCompCategory(keys[j])
		if ci != cj {
			return ci < cj
		}
		return rigCompOrdinal(keys[i]) < rigCompOrdinal(keys[j])
	})
	type keptSlot struct {
		key         int64
		guid        string
		targetValid bool
	}
	seen := map[int64]keptSlot{}
	changed := false
	for _, key := range keys {
		comp := comps[key]
		category, ordinal := rigCompCategory(key), rigCompOrdinal(key)
		// 模板没有声明该品类时保留原样：钩饵按钩位序编号，
		// 拟饵的多实例由钓组模板的多个索引（325/326/327）区分。
		if len(slotIndicesFor(rigType, category)) == 0 {
			continue
		}
		index := canonicalIndexForOrdinal(category, comp.Extra, rigType, ordinal)
		targetValid := extraIsTargetIndex(category, comp.Extra, rigType)
		if kept, exists := seen[index]; exists {
			if targetValid && !kept.targetValid {
				// 当前组件才是当前模板合法索引，替换掉旧的。
				delete(comps, kept.key)
				if kept.guid != "" && kept.guid != comp.GUID {
					release(kept.guid)
				}
				seen[index] = keptSlot{key: key, guid: comp.GUID, targetValid: targetValid}
			} else {
				// 都有效/都无效时保留先遍历到的（低品类、低 ordinal）。
				delete(comps, key)
				if comp.GUID != "" && comp.GUID != kept.guid {
					release(comp.GUID)
				}
			}
			changed = true
			continue
		}
		seen[index] = keptSlot{key: key, guid: comp.GUID, targetValid: targetValid}
	}
	return changed
}

// extraIsTargetIndex 判断组件当前 Extra 是否已是钓组模板声明的合法槽位索引。
// 海钓钩位的 1000+ 客户端槽位索引不属于模板，但同样是客户端认定的有效槽位，
// 必须一并认作合法，否则 selectRigTarget 会把它当成无效索引走「找空闲序号」分支。
func extraIsTargetIndex(category, extra, rigType int64) bool {
	if hookSlotIndexNamespace(category, extra) {
		return true
	}
	for _, idx := range slotIndicesFor(rigType, category) {
		if extra == idx {
			return true
		}
	}
	return false
}

// hookSlotIndexNamespace 判断 (品类, 索引) 是否落在客户端的海钓钩位子槽命名空间。
//
// 客户端 RigMarineBase.faocjcaiac 从 1009 起每次 −4 遍历到 1001 构造钩组件，
// 因此 1000 基址上一组钩位是 1001/1005/1009。实机日志进一步确认每组钩位下
// 还有子槽：首钩位加钩上报 1001、首钩位装拟饵上报 1002（2026-11-09 20:57:37
// slot=17 extra=1002）；同一族里 1006/1010 是第二/第三钩位的拟饵子槽。
//
// 拟饵(17)必须一起放行：只放行钩(12) 时，1002 会被 canonicalIndexForOrdinal
// 按 ordinal 改写成 rig 50 的模板首索引 300，与柳叶亮片的 300 撞车——亮片被
// 去重退回背包，客户端在自己的 1002 槽位找不到组件，整组判无效（钩子、鱼片、
// 吸引成分一起变黑）。这是 2026-11-09 实机事故的直接原因。
func hookSlotIndexNamespace(category, extra int64) bool {
	if category != catHook && category != catLure {
		return false
	}
	return extra >= 1000
}

// rigReleased 描述被替换或去重清理的组件的去向：
//   - Returned=true：普通物品退回背包，ReturnTree 是退回后的新树（快照 f1 素材）；
//   - Returned=false：拆分子实例被删除、来源堆加回剩余份数，SourceGUID/SourceTree 用于
//     回包后的来源堆刷新（4/21 移除旧栈 + 4/22 加入新树）。
type rigReleased struct {
	GUID       string
	Returned   bool
	ReturnTree *proto.Value
	SourceGUID string
	SourceTree *proto.Value
}

// releasedReturnTrees 返回退回背包物品的新树（快照 f1 更新段素材）。
func releasedReturnTrees(released []*rigReleased) []*proto.Value {
	var out []*proto.Value
	for _, rel := range released {
		if rel != nil && rel.Returned && rel.ReturnTree != nil {
			out = append(out, rel.ReturnTree)
		}
	}
	return out
}

// queueReleasedStackRefresh 安排拆分子实例来源堆的回包刷新。
// 客户端只对「移除 + 新增」更新背包数量，同 guid 的数量更新会被忽略，
// 因此必须先 4/21 移除旧栈，再 4/22 加入新数量的树。
func (s *Server) queueReleasedStackRefresh(ctx *Ctx, released []*rigReleased) {
	if ctx == nil {
		return
	}
	var guids []string
	var trees []*proto.Value
	seen := map[string]bool{}
	// 同一来源堆可能回收多份饵，最后一棵树才含完整退回数量。
	for i := len(released) - 1; i >= 0; i-- {
		rel := released[i]
		if rel == nil || rel.SourceGUID == "" || rel.SourceTree == nil || seen[rel.SourceGUID] {
			continue
		}
		seen[rel.SourceGUID] = true
		guids = append(guids, rel.SourceGUID)
		trees = append(trees, rel.SourceTree)
	}
	if len(guids) > 0 {
		s.queueStackRefresh(ctx, guids, trees)
	}
}

// normalizeBaitIndexes 把旧档里落在 350 段的天然饵改写到钓组声明的饵位索引。
//
// 链斗式的「拟饵或海饵」位是 300–302，天平的「海虫或鱼柳」位是 300。旧实现把天然饵写成 350，
// 客户端在自己的 300 段找不到组件，表现为饵装不上、界面上也没有这一行，
// 玩家连拆都拆不掉。rig55/56 的 350/351 本身合法，保持不动。
//
// 落位必须挑**空位**：300 常常已被同支线的拟饵/弓角占着，按 ordinal 硬推
// 会和它撞索引，被 dedupeRigSlots 当重复槽退回背包。
func normalizeBaitIndexes(rigType int64, comps map[int64]rigComp) bool {
	idxs := slotIndicesFor(rigType, catBait)
	if len(idxs) == 0 {
		return false
	}
	used := map[int64]bool{}
	var pending []int64
	for key, comp := range comps {
		if rigCompCategory(key) == catBait && !extraIsTargetIndex(catBait, comp.Extra, rigType) {
			pending = append(pending, key)
			continue
		}
		used[canonicalIndexForOrdinal(rigCompCategory(key), comp.Extra, rigType, rigCompOrdinal(key))] = true
	}
	if len(pending) == 0 {
		return false
	}
	sort.Slice(pending, func(i, j int) bool { return rigCompOrdinal(pending[i]) < rigCompOrdinal(pending[j]) })
	for _, key := range pending {
		chosen := idxs[0]
		for _, idx := range idxs {
			if !used[idx] {
				chosen = idx
				break
			}
		}
		used[chosen] = true
		comp := comps[key]
		comp.Extra = chosen
		comps[key] = comp
	}
	return true
}

// canonicalIndex 返回品类在 f5 组件中的规范索引。
// 客户端给出的合法槽位索引会保留；其余情况使用模板规范值。
func canonicalIndex(category, clientIndex int64, rigType int64) int64 {
	c := category
	if rigType != 0 {
		if idxs := slotIndicesFor(rigType, c); len(idxs) > 0 {
			for _, idx := range idxs {
				if clientIndex == idx {
					return idx
				}
			}
			return idxs[0]
		}
	}
	if idx, ok := canonicalRigIndex[c]; ok {
		return idx
	}
	return clientIndex
}

// canonicalIndexForOrdinal 返回同品类第 ordinal 个实例的规范索引。
// 合法客户端索引优先，否则使用模板中对应序号的槽。
func canonicalIndexForOrdinal(category, clientIndex, rigType, ordinal int64) int64 {
	// 天然饵：钓组声明了饵位（rig55/56 的 350/351、rig57 的 300–302）时
	// 以客户端上报的索引为准，否则按序号取模板槽；都没声明时沿用 350。
	if category == catBait && rigType != 0 {
		if idxs := slotIndicesFor(rigType, catBait); len(idxs) > 0 {
			// 350/351 双饵位沿用旧约定：第二份固定 351，旧档两条 350
			// 靠数组次序恢复成 350/351（rig_marine_bottom_bait_test.go）。
			if hasIndexedBaitPair(rigType) {
				if ordinal == 1 {
					return 351
				}
				return 350
			}
			for _, idx := range idxs {
				if clientIndex == idx {
					return idx
				}
			}
			if ordinal >= 0 && ordinal < int64(len(idxs)) {
				return idxs[ordinal]
			}
			return idxs[0]
		}
		return 350
	}
	// 客户端对海钓钩位使用独立的 1000+ 槽位命名空间（实机日志实测
	// 1001/1005/1009 钩位，1002 首钩位拟饵子槽）。它们不属于
	// rigSlotTemplates 里声明的 250/251/252 或 300/325/326，
	// 但客户端按自己的索引渲染：改写成模板首索引会让客户端在自己的槽位上
	// 找不到组件，整组判无效（槽位变灰、钩装不上）。这类索引必须原样保留。
	// 只放行钩(12) 会把拟饵的 1002 改写成 300，与柳叶亮片撞车并把它挤掉，
	// 所以拟饵(17)必须一并放行；其他品类仍走模板规范化。
	if hookSlotIndexNamespace(category, clientIndex) {
		return clientIndex
	}
	if rigType != 0 {
		idxs := slotIndicesFor(rigType, category)
		for _, idx := range idxs {
			if clientIndex == idx {
				return idx
			}
		}
		if ordinal >= 0 && ordinal < int64(len(idxs)) {
			return idxs[ordinal]
		}
	}
	return canonicalIndex(category, clientIndex, rigType)
}

// rigComp 使用 (category, ordinal) 复合键：低 32 位是品类，高 32 位是序号。
const rigCompOrdinalShift = 32

func rigCompKey(category, ordinal int64) int64 {
	return (ordinal << rigCompOrdinalShift) | (category & 0xffffffff)
}

func rigCompCategory(key int64) int64 { return key & 0xffffffff }

func rigCompOrdinal(key int64) int64 { return int64(uint64(key) >> rigCompOrdinalShift) }

// ---- 153 钓组对象的读/写（item_factory 侧）----

// rigComp f5 组件表里的一条 {(品类,ordinal): (组件guid, extra)}。
type rigComp struct {
	Category int64
	Ordinal  int64
	GUID     string
	Extra    int64
}

// rigCompsOf 从竿实例 f5 取出组件 map（item_factory._rig_components_of）。
// 结构：gbbhdkefnkn.f2 = args('81')[] → gcfcdnfmnbh{槽位, guid, extra}。
func rigCompsOf(f5 *proto.Value) map[int64]rigComp {
	out := map[int64]rigComp{}
	if f5 == nil || f5.Kind != proto.KindObj || f5.FieldCount() <= 2 {
		return out
	}
	comps := f5.Fields[2].Val
	if comps == nil {
		return out
	}
	_, rigType, _ := rigIdentity(f5)
	counts := map[int64]int64{}
	for _, it := range comps.Items {
		if it == nil || it.Kind != proto.KindObj {
			continue
		}
		f0, f1, f2 := it.Field(0), it.Field(1), it.Field(2)
		g := f1.GuidHex()
		if g == "" {
			continue
		}
		cat := int64(f0.U32())
		ordinal := counts[cat]
		// 固定支线以槽位确定序号。前面的钩或饵被移除后，后面的支线不能前移。
		if usesFixedSlotOrdinal(rigType, cat) {
			for i, idx := range slotIndicesFor(rigType, cat) {
				if idx == int64(f2.U32()) {
					ordinal = int64(i)
					break
				}
			}
			// 保留旧档中索引重复的组件，交给原有的规范化流程处理。
			for out[rigCompKey(cat, ordinal)].GUID != "" {
				ordinal++
			}
		}
		counts[cat] = ordinal + 1
		out[rigCompKey(cat, ordinal)] = rigComp{
			Category: cat, Ordinal: ordinal, GUID: g, Extra: int64(f2.U32()),
		}
	}
	return out
}

// rigCompKeysOfCategory 返回该品类全部实例键，按 ordinal 升序排列。
func rigCompKeysOfCategory(comps map[int64]rigComp, category int64) []int64 {
	var out []int64
	for key := range comps {
		if rigCompCategory(key) == category {
			out = append(out, key)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return rigCompOrdinal(out[i]) < rigCompOrdinal(out[j])
	})
	return out
}

func deleteRigCategory(comps map[int64]rigComp, category int64) int {
	n := 0
	for _, key := range rigCompKeysOfCategory(comps, category) {
		delete(comps, key)
		n++
	}
	return n
}

func rigCompKeyForGUID(comps map[int64]rigComp, guid string) (int64, rigComp, bool) {
	for key, comp := range comps {
		if comp.GUID == guid {
			return key, comp, true
		}
	}
	return 0, rigComp{}, false
}

// rigIdentity 从竿实例 f5 读取钓组名和类型。
// 类型缺失时 typeOK 为 false，调用方可按竿型派生默认值。
func rigIdentity(f5 *proto.Value) (name string, rigType int64, typeOK bool) {
	if f5 == nil || f5.Kind != proto.KindObj {
		return "", 0, false
	}
	f0 := f5.Field(0)
	name = f0.StrOr()
	if f5.FieldCount() > 1 && f5.Fields[1].Num != nil {
		return name, int64(u64Of(f5.Fields[1].Num)), true
	}
	return name, 0, false
}

// rigDepthOf 从 f5 读取钓棚深度，单位厘米；值不大于 0 时返回 default。
func rigDepthOf(f5 *proto.Value, def int64) int64 {
	if f5 != nil && f5.Kind == proto.KindObj && f5.FieldCount() > 4 && f5.Fields[4].Num != nil {
		if v := int64(u64Of(f5.Fields[4].Num)); v > 0 {
			return v
		}
	}
	return def
}

// defaultDepthFor 返回钓组类型的默认钓棚深度：路亚为 0，其余为 100。
func defaultDepthFor(name string, rigType int64) int64 {
	if name == rigNameLure || (rigType != 0 && rigType == rigTypeLure) {
		return 0
	}
	return defaultRigDepthCM
}

// rigNameForType 返回钓组类型对应的 rig_* 资源名；未知类型返回空字符串。
func rigNameForType(rigType int64) string {
	return rigTypeNames[rigType]
}

// rigCompObj 构造 152 组件对象：槽位、物品 GUID 和附加索引。
func rigCompObj(slot int64, c rigComp) *proto.Value {
	return wiregen.MustMakeObj("gcfcdnfmnbh", map[int]*proto.Value{
		0: proto.U32(uint32(slot)),
		1: proto.Guid(c.GUID),
		2: proto.U32(uint32(c.Extra)),
	})
}

// sortedRigCompItems 按规范索引升序排列组件，并过滤不应进入 f5 的品类。
// 钓线和渔轮使用专用字段；没有浮漂槽的钓组不保留浮漂组件。
func sortedRigCompItems(comps map[int64]rigComp, rigType int64) []*proto.Value {
	keys := make([]int64, 0, len(comps))
	for k := range comps {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		catI, ordI := rigCompCategory(keys[i]), rigCompOrdinal(keys[i])
		catJ, ordJ := rigCompCategory(keys[j]), rigCompOrdinal(keys[j])
		ci := canonicalIndexForOrdinal(catI, comps[keys[i]].Extra, rigType, ordI)
		cj := canonicalIndexForOrdinal(catJ, comps[keys[j]].Extra, rigType, ordJ)
		if ci != cj {
			return ci < cj
		}
		if catI != catJ {
			return catI < catJ
		}
		if ordI != ordJ {
			return ordI < ordJ
		}
		return comps[keys[i]].GUID < comps[keys[j]].GUID
	})
	out := make([]*proto.Value, 0, len(keys))
	for _, k := range keys {
		cat, ordinal := rigCompCategory(k), rigCompOrdinal(k)
		if _, special := categorySlotField[cat]; special {
			continue
		}
		if rigType != 0 && cat == catFloat && len(slotIndicesFor(rigType, catFloat)) == 0 {
			continue
		}
		c := comps[k]
		c.Extra = canonicalIndexForOrdinal(cat, c.Extra, rigType, ordinal)
		out = append(out, rigCompObj(cat, c))
	}
	return out
}

// bobberFitsRig 区分普通浮漂（1..4）与测漂（Marker=5）。
// 测漂只属于 BottomMarker 钓组，普通浮漂不进入该钓组。
func (s *Server) bobberFitsRig(ctx context.Context, rigType int64, row *store.Item) bool {
	if rigType <= 0 {
		return true
	}
	def, err := s.itemDefForRow(ctx, row)
	if err != nil || def == nil {
		return true
	}
	bobberType := itemDefInt(def, "fopbhlmkcpe")
	if bobberType <= 0 || len(slotIndicesFor(rigType, catFloat)) == 0 {
		return true
	}
	isMarker := bobberType == bobberTypeMarker
	if rigType == rigTypeBottomMarker {
		return isMarker
	}
	return !isMarker
}

// buildRig153 构造 153 钓组对象。
// f0 是 rig_* 资源名，f1 是类型，f2 是 args(81) 组件列表；即使为空也必须保留
// args 容器，否则客户端无法解析。f4 是钓棚深度。
func buildRig153(name string, rigType int64, comps map[int64]rigComp, depth int64) *proto.Value {
	return buildRig153WithClip(name, rigType, comps, depth, 0)
}

// ---- 字段写入辅助 ----

// bumpCreatedTicks 将版本戳提高到严格大于当前值。
// 客户端只接受版本戳变大的 4/22 更新，否则会忽略修改。
func bumpCreatedTicks(fields []proto.Field, wireClass string) {
	idx := fieldIdxByCS(wireClass, csCreated)
	if idx < 0 || idx >= len(fields) {
		return
	}
	old := u64Of(fields[idx].Num)
	now := uint64(netTicksNow())
	if now > old {
		fields[idx].Num = ptrU64(now)
	} else {
		fields[idx].Num = ptrU64(old + 1)
	}
}

// saveItemFields 写回字段数组并提高版本戳；其余物品列保持不变。
func (s *Server) saveItemFields(ctx context.Context, row *store.Item, fields []proto.Field) error {
	bumpCreatedTicks(fields, row.WireClass)
	fj, err := FieldsToJSON(fields)
	if err != nil {
		return err
	}
	return s.DB.UpdateItemFields(ctx, row.GUID, fj, row.Qty, row.Durability, row.Workmanship, row.RigGUID)
}

// BackfillRigProjections 以竿实例的 f5/f3/f4 为真源，重建全部 rig_component 派生行。
//
// 历史数据只把装配结果写进了实例字段，派生表为空时修理面板拿不到任何可修组件
// （零件列表与报价都是空）。启动时跑一遍，幂等；失败逐条告警，不再静默丢弃。
func (s *Server) BackfillRigProjections(ctx context.Context) (int, error) {
	if s.DB == nil {
		return 0, fmt.Errorf("数据库未连接")
	}
	guids, err := s.scanItemsByWireClass(ctx, "cnolibojkao")
	if err != nil {
		return 0, err
	}
	done := 0
	for _, g := range guids {
		if err := s.reconcileRigProjection(ctx, g); err != nil {
			s.log.Warn("装配投影回填失败", "rod", shortGUID(g), "err", err)
			continue
		}
		// 顺带把多钩钓组的挂饵记录校正一遍。旧记录可能落在拟饵自带的内嵌钩上
		// （实机 2026-11-13 08:08 额外鱼仍挂在 04047060…，主线钩 250 空置），
		// 只靠出鱼时按需纠正会让重启后的第一竿继续按错记录分组。
		if comps := s.storedRigComponents(ctx, g); len(comps) > 0 &&
			hookPositionsIn(s.rigTypeForWrite(ctx, g), comps) >= 2 {
			if _, err := s.baitHookAssignments(ctx, g, comps, false); err != nil {
				s.log.Warn("挂饵记录校正失败", "rod", shortGUID(g), "err", err)
			}
		}
		done++
	}
	return done, nil
}

// reconcileRigProjection 以实例 f5、f3 和 f4 为数据源，全量重建 rig_component。
// 派生表不反向合并，避免换类型或拆卸后留下失效索引。
func (s *Server) reconcileRigProjection(ctx context.Context, rodGUID string) error {
	_, err := s.editRig(ctx, rodGUID, nil)
	return err
}

// rigProjection derives every slot from the rod snapshot, including its dedicated reel and line fields.
func rigProjection(wireClass string, fields []proto.Field, rig *proto.Value) []store.RigComponent {
	_, rigType, _ := rigIdentity(rig)
	comps := rigCompsOf(rig)
	out := make([]store.RigComponent, 0, len(comps)+2)
	for key, c := range comps {
		if c.GUID == "" {
			continue
		}
		cat, ordinal := rigCompCategory(key), rigCompOrdinal(key)
		if _, special := categorySlotField[cat]; special {
			continue // 线/轮从 f3/f4 补，保持与客户端 153 结构一致
		}
		out = append(out, store.RigComponent{
			Slot: cat, Ordinal: ordinal, GUID: c.GUID,
			Extra: canonicalIndexForOrdinal(cat, c.Extra, rigType, ordinal),
		})
	}
	for _, cat := range []int64{catReel, catLine} {
		csName := categorySlotField[cat]
		sidx := fieldIdxByCS(wireClass, csName)
		if sidx < 0 || sidx >= len(fields) || !validRigGUID(fields[sidx].Hex) {
			continue
		}
		out = append(out, store.RigComponent{Slot: cat, Ordinal: 0, GUID: fields[sidx].Hex})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Extra != out[j].Extra {
			return out[i].Extra < out[j].Extra
		}
		if out[i].Slot != out[j].Slot {
			return out[i].Slot < out[j].Slot
		}
		return out[i].Ordinal < out[j].Ordinal
	})
	return out
}

// cloneFields 深拷贝字段数组，供拆分子实例使用。
func cloneFields(fields []proto.Field) []proto.Field {
	fj, err := FieldsToJSON(fields)
	if err != nil {
		return nil
	}
	out, err := FieldsFromJSON(fj)
	if err != nil {
		return nil
	}
	return out
}

// validRigGUID 判断 GUID 非空且不是全零。
func validRigGUID(g string) bool {
	return g != "" && g != zeroGUID
}

// itemTree 将物品行转换为 wire 树。
func (s *Server) itemTree(ctx context.Context, row *store.Item) (*proto.Value, error) {
	return s.ItemToTree(ctx, row)
}

// itemCategoryOf 返回物品定义中的品类；未知时返回 (0,false)。
func (s *Server) itemCategoryOf(ctx context.Context, it *store.Item) (int64, bool) {
	def, err := s.DB.GetItemDefForItem(ctx, it)
	if err != nil || def == nil {
		return 0, false
	}
	return def.Category, true
}

// stackCountOf 返回计件物品的当前数量；非计件或缺失时返回 1。
func (s *Server) stackCountOf(ctx context.Context, it *store.Item) int64 {
	fields, err := FieldsFromJSON(it.FieldsJSON)
	if err != nil {
		return 1
	}
	q := stackQtyFieldIdx(it.WireClass)
	if q < 0 || q >= len(fields) {
		// 字段缺失时使用定义中的默认数量，仍缺失则返回 1。
		if def, derr := s.DB.GetItemDefForItem(ctx, it); derr == nil && def != nil {
			if v, ok := defAttrU64(def, csQty); ok && v > 1 {
				return int64(v)
			}
		}
		return 1
	}
	if v := int64(u64Of(fields[q].Num)); v > 1 {
		return v
	}
	return 1
}

// setStackCountTx 只更新事务私有的物品副本。调用方在提交后才能推送。
func (s *Server) setStackCountTx(ctx context.Context, tx *sql.Tx, row *store.Item, count int64) error {
	if row == nil || !validRigGUID(row.GUID) || len(row.GUID) != 32 {
		return fmt.Errorf("物品缺失或 GUID 无效")
	}
	if _, err := hex.DecodeString(row.GUID); err != nil {
		return fmt.Errorf("物品 GUID 无效: %w", err)
	}
	count = max(count, 0)
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil {
		return err
	}
	if !setStackCountFields(row.WireClass, fields, count) {
		return fmt.Errorf("数量字段无效: %s", row.ItemID)
	}
	bumpCreatedTicks(fields, row.WireClass)
	fj, err := FieldsToJSON(fields)
	if err != nil {
		return fmt.Errorf("序列化物品字段: %w", err)
	}
	if err := s.DB.UpdateItemFieldsTx(ctx, tx, row.GUID, fj, count, row.Durability, row.Workmanship, row.RigGUID); err != nil {
		return fmt.Errorf("写入物品数量: %w", err)
	}
	row.FieldsJSON = fj
	row.Qty = count
	return nil
}

// clearRigFieldsForBackpack 清理物品快照中的装配引用，使客户端按背包物品解析。
// 调用方负责落库；事务路径随后由 updateItemFieldsTx 更新时间戳。
func clearRigFieldsForBackpack(fields []proto.Field, wireClass string) {
	if p := fieldIdxByCS(wireClass, csParent); p >= 0 && p < len(fields) &&
		(fields[p].Op == "OPTGUID" || fields[p].Op == "GUID16") {
		fields[p].Hex = ""
	}
	if source := fieldIdxByCS(wireClass, csSplitSource); source >= 0 && source < len(fields) {
		fields[source].Hex = ""
	}
	if sidx := fieldIdxByCS(wireClass, csSlotEnum); sidx >= 0 && sidx < len(fields) && fieldOpAt(wireClass, sidx) == "BYTE" {
		fields[sidx].Num = ptrU64(rootItemStorageKind(wireClass))
	}
}

// splitSourceGUID 返回拆分子实例的来源堆 GUID。
func splitSourceGUID(row *store.Item) string {
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil {
		return ""
	}
	i := fieldIdxByCS(row.WireClass, csSplitSource)
	if i < 0 || i >= len(fields) {
		return ""
	}
	if fields[i].Op != "OPTGUID" && fields[i].Op != "GUID16" {
		return ""
	}
	return fields[i].Hex
}

// setHanditemLoadedRef 将手持工具字段 f1 设为当前装填物 GUID；空字符串表示清空。
// 客户端通过该字段判断装填状态。
func (s *Server) setHanditemLoadedRef(ctx context.Context, parentGUID, itemGUID string) {
	if parentGUID == "" {
		return
	}
	row, err := s.DB.GetItemByGUID(ctx, parentGUID)
	if err != nil || row == nil || !handitemWireClasses[row.WireClass] {
		return
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil || len(fields) <= handitemLoadedIdx {
		return
	}
	if fields[handitemLoadedIdx].Op != "OPTGUID" {
		s.log.Warn("手持物装填引用未写：布局与预期不符", "item", row.ItemID, "wire", row.WireClass)
		return
	}
	fields[handitemLoadedIdx].Hex = itemGUID
	s.saveItemFields(ctx, row, fields)
}

// handitemLoadedGuid 返回手持工具当前装填物的 GUID。
func (s *Server) handitemLoadedGuid(ctx context.Context, parentGUID string) string {
	if parentGUID == "" {
		return ""
	}
	row, err := s.DB.GetItemByGUID(ctx, parentGUID)
	if err != nil {
		return ""
	}
	return handitemLoadedGUIDFromRow(row)
}

func handitemLoadedGUIDFromRow(row *store.Item) string {
	if row == nil || !handitemWireClasses[row.WireClass] {
		return ""
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil || len(fields) <= handitemLoadedIdx {
		return ""
	}
	g := fields[handitemLoadedIdx].Hex
	if g == zeroGUID {
		return ""
	}
	return g
}

// ---- 装配与拆卸 ----

// rigSetOpts 保存装配操作的选项。
type rigSetOpts struct {
	KeepRebait        bool // 自动补挂成功后由调用方删除原请求。
	ParentType        int  // 命令族号（13/15/16/17），不是钓组种类
	EnforceCategory   bool // 显式槽位 ≠ 物品品类时用 fits_slot 校验（17/3/单测路径）
	SplitStack        bool // 计件物品挂载拆分（钓竿必须拆分；手持工具例外）
	HanditemFullStack bool // 手持工具 13/x：创建装填子实例（缺省只装一发）
}

// rigSetResult 保存装配结果和 800 快照素材。
type rigSetResult struct {
	Rejected     bool
	Err          error  // 持久化或提交后快照失败，禁止回退到整件挂装或成功快照
	MountedGUID  string // 实际挂进钓组的 guid（计件拆分时 = 子实例，非调用方原 guid）
	ReplacedGUID string // 被替换卸下的旧组件 guid
	// ReplacedToBackpack 是被替换后退回背包的旧组件 guid（仅退回背包分支赋值）。
	// 手持工具换弹需要它做「移除+重加」；不复用 ReplacedGUID 是为了不影响
	// 17/2 等既有读者。
	ReplacedToBackpack string
	AddedTrees         []*proto.Value // nil 表示无新增段（非拆分挂载时 f0 为 null）
	UpdatedTrees       []*proto.Value
	RemovedGUIDs       []string
	SourceGUID         string         // 拆分挂载后的来源堆 guid（回包后强制刷新客户端计数）
	SourceTree         *proto.Value   // 来源堆减一后的新树
	Released           []*rigReleased // 去重清理退回的组件（树已并入 UpdatedTrees，来源堆刷新走 queueReleasedStackRefresh）
}

// hasMaterials 判断装配是否产生了新增、更新或移除。
func (r *rigSetResult) hasMaterials() bool {
	return r != nil && (r.AddedTrees != nil || len(r.UpdatedTrees) > 0 || len(r.RemovedGUIDs) > 0)
}

// handled=false 会进入协议兜底并生成成功快照。使用现有失败信封让回执层原样重放。
func replyMountFailure(ctx *Ctx) ([]byte, bool) {
	ctx.ReplyFailure("System.IO.IOException", "装配失败，请刷新背包")
	return nil, true
}

// rigSetComponent 将一个物品装到竿、轮、拟饵或手持工具上。
func (s *Server) rigSetComponent(ctx context.Context, uid int64, parentGUID string, slot int64, itemGUID string, extra int64, opts rigSetOpts) *rigSetResult {
	ctx = s.itemContext(ctx, uid)
	res := &rigSetResult{UpdatedTrees: []*proto.Value{}}
	if !validRigGUID(itemGUID) {
		s.log.Warn("装配被拒：物品 guid 缺失/全零", "parent", shortGUID(parentGUID))
		res.Rejected = true
		return res
	}
	it, err := s.DB.GetItemByGUID(ctx, itemGUID)
	if err != nil || it == nil {
		s.log.Warn("装配被拒：物品不在库中", "item", shortGUID(itemGUID), "parent", shortGUID(parentGUID))
		res.Rejected = true
		res.Err = err
		return res
	}

	itemDef, _ := s.DB.GetItemDefForItem(ctx, it)
	itemCat, hasCat := int64(0), false
	if itemDef != nil {
		itemCat, hasCat = itemDef.Category, true
	}
	if !hasCat && (opts.SplitStack || opts.HanditemFullStack) {
		return &rigSetResult{Rejected: true, Err: fmt.Errorf("无法读取装配物品定义")}
	}
	if s.itemBrokenForMountWithDef(ctx, it, itemDef) {
		s.log.Warn("装配被拒：物品已损坏或鱼线长度耗尽", "item", shortGUID(itemGUID),
			"durability", it.Durability, "category", itemCat)
		res.Rejected = true
		return res
	}
	// 断竿不能继续装配：竿耐久归零后须先修理，再重组线组。
	prow, err := s.DB.GetItemByGUID(ctx, parentGUID)
	if err != nil {
		return &rigSetResult{Rejected: true, Err: err}
	}
	parentDef, _ := s.DB.GetItemDefForItem(ctx, prow)
	if parentDef != nil && parentDef.Category == gearCatRod && prow.Durability <= 0 {
		s.log.Warn("装配被拒：父竿已损坏", "parent", shortGUID(parentGUID),
			"durability", prow.Durability)
		res.Rejected = true
		return res
	}
	if slot <= 0 && hasCat {
		slot = itemCat // 槽位 = 物品品类（17/2 请求无槽位，见模块头注）
	}
	if hasCat && itemCat == catFloat {
		rigType := s.rigTypeOfItem(ctx, prow)
		if !s.bobberFitsRig(ctx, rigType, it) {
			s.log.Warn("装配被拒：浮漂类型与钓组不匹配", "item", shortGUID(itemGUID),
				"rig_type", rigType)
			res.Rejected = true
			return res
		}
	}

	// 显式槽位与物品品类不同时执行 fits_slot 校验；不兼容则不写库。
	// 17/2 不带显式槽位，因此无法执行这项兼容性拒绝。
	if opts.EnforceCategory && hasCat && slot > 0 && slot != itemCat && !fitsSlot(itemCat, hasCat, slot) {
		s.log.Warn("装配被拒：品类不能装入槽位", "item", shortGUID(itemGUID),
			"cat", itemCat, "slot", slot)
		res.Rejected = true
		return res
	}

	// 拟饵的钩位在实例 f0 的出厂钩数组里，不走竿的 f5 组件表。
	// 走通用装配路径只会把钩从背包摘走、拟饵仍显示原钩（换钩无效）。
	if hasCat && itemCat == catHook && isLureRow(prow) {
		return s.lureHookMount(ctx, uid, parentGUID, itemGUID, extra)
	}

	// 当前钓组模板没有该品类槽位时只记录告警，不拒绝装配。
	// 饵、尖梢、线、轮和包装盒本来就不在模板槽中。
	if hasCat && !templateExemptCats[itemCat] {
		if rt := s.rigTypeOfItem(ctx, prow); rt > 0 && len(slotIndicesFor(rt, itemCat)) == 0 {
			s.log.Warn("钓组模板提示：该类型槽位表里没有此品类（组件仍按请求安装）",
				"rig_type", rt, "cat", itemCat)
		}
	}

	// 计件换装需先退后拆。整件换装也必须把旧件、新件和父件一起提交。
	var n int64
	if (opts.SplitStack || opts.HanditemFullStack) && countableCategories[itemCat] {
		n = 1
		if itemCat == catBait && opts.SplitStack {
			n = s.baitHookCount(ctx, parentGUID, it)
		}
	}
	result, err := s.mountStack(ctx, uid, parentGUID, itemGUID, slot, extra, n, opts)
	if err != nil {
		s.log.Warn("装配失败", "item", shortGUID(itemGUID), "err", err)
		if result != nil {
			result.Err = err
			return result
		}
		return &rigSetResult{Rejected: true, Err: err}
	}
	return result
}

// storedRigComponents 读取竿实例 f5 中的组件；非竿或无 f5 时返回空 map。
func (s *Server) storedRigComponents(ctx context.Context, rodGUID string) map[int64]rigComp {
	row, err := s.DB.GetItemByGUID(ctx, rodGUID)
	if err != nil || row == nil {
		return map[int64]rigComp{}
	}
	fields, err := FieldsFromJSON(row.FieldsJSON)
	if err != nil {
		return map[int64]rigComp{}
	}
	idx := fieldIdxByCS(row.WireClass, csRigObject)
	if idx < 0 || idx >= len(fields) || fields[idx].Val == nil {
		return map[int64]rigComp{}
	}
	return rigCompsOf(fields[idx].Val)
}

func selectRigTarget(comps map[int64]rigComp, rt, slot int64, itemGUID string, extra int64, limit int) (int64, string) {
	if key, comp, ok := rigCompKeyForGUID(comps, itemGUID); ok {
		return rigCompOrdinal(key), comp.GUID
	}
	if _, special := categorySlotField[slot]; special {
		if comp, ok := comps[rigCompKey(slot, 0)]; ok {
			return 0, comp.GUID
		}
		return 0, ""
	}
	// 模板声明了饵位（rig55/56 的 350/351、rig57 的 300–302）时走通用路径：
	// 同索引换饵、新索引分配空闲序号。只有未声明饵位的旧钓组沿用
	// 「350+序号」的兼容规则，避免把第二份饵并进第一饵。
	if slot == catBait && len(slotIndicesFor(rt, catBait)) == 0 {
		ordinal := int64(0)
		if slotCount := int64(baitSlotCount(rt)); extra > 350 && extra < 350+slotCount {
			ordinal = extra - 350
		}
		return ordinal, comps[rigCompKey(slot, ordinal)].GUID
	}
	idxs := uniqueIndices(slotIndicesFor(rt, slot))
	limit = max(limit, len(idxs), 1)
	// 统计同品类已装件数与已占用的序号。
	// f5 数组顺序由规范索引决定，读回时 rigCompsOf 按同品类出现次序重新编号，
	// 所以写入序号必须是「未被占用的最小序号」，不能直接用槽位在模板中的位置：
	// 模板有空洞时（已有 300 与 326、缺 325），325 在模板里的位置是 1，
	// 而读回给 326 的序号也是 1，于是 325 会被当成「同槽换件」把 326 顶掉——
	// 基本吸引成分与钓钩吸引成分互相顶掉正是这样发生的。
	count := 0
	used := map[int64]bool{}
	for key, comp := range comps {
		if rigCompCategory(key) != slot {
			continue
		}
		used[rigCompOrdinal(key)] = true
		// 1000+ 是钩位子槽命名空间（倒钓臂展开的 1002/1006/1010 等），
		// 模板只声明 300/325/326 三个普通拟饵族槽，子槽不占这份额度。
		// 把它们计入 count 会让 count 恒大于 limit，普通索引全部落到
		// 「替换 ordinal=0」分支：装亮片/吸引成分时后一件顶掉前一件
		// （2026-11-22 22:53 实机：325 → 300 → 326 → 300 全部写 ordinal=0）。
		if hookSlotIndexNamespace(slot, comp.Extra) {
			continue
		}
		count++
	}
	freeOrdinal := func() int64 {
		for ord := int64(0); ; ord++ {
			if !used[ord] {
				return ord
			}
		}
	}
	// 海钓钩位的 1000+ 客户端槽位索引是独立命名空间，不受模板声明的
	// 槽位个数限制：模板只声明了 250 一个钩位，但倒钓臂展开后客户端会
	// 用 1001/1005/1009 等索引装多个钩；每个钩位下还带拟饵子槽（1002/1006/
	// 1010）。若沿用 len(idxs) 当上限，第二件就会被判「无空闲槽」而顶掉
	// 第一件（三个钩位都装不上，或拟饵把亮片顶掉）。
	highIndexSlot := hookSlotIndexNamespace(slot, extra)
	if extra != 0 {
		// 同一规范索引已装：走替换，保留其序号与原组件 GUID。
		for key, c := range comps {
			if rigCompCategory(key) != slot {
				continue
			}
			if canonicalIndexForOrdinal(slot, c.Extra, rt, rigCompOrdinal(key)) == extra {
				return rigCompOrdinal(key), c.GUID
			}
		}
		// 与 rigCompsOf 一致，先装后面的支线时也要保留钩、饵的实际序号。
		if usesFixedSlotOrdinal(rt, slot) {
			for ordinal, idx := range idxs {
				if idx == extra {
					return int64(ordinal), ""
				}
			}
		}
		// 空闲槽位：写入未占用的序号，实际索引仍由 extra 决定。
		if (highIndexSlot || extraIsTargetIndex(slot, extra, rt)) && (highIndexSlot || count < limit) {
			return freeOrdinal(), ""
		}
	}
	if count < limit {
		return freeOrdinal(), ""
	}
	// 没有空闲槽时替换序号 0。
	return 0, comps[rigCompKey(slot, 0)].GUID
}

func (s *Server) rigTypeForWrite(ctx context.Context, rodGUID string) int64 {
	if row, err := s.DB.GetItemByGUID(ctx, rodGUID); err == nil && row != nil {
		if rt := s.rigTypeOfItem(ctx, row); rt > 0 {
			return rt
		}
	}
	return 0
}

func placeRigComponent(comps map[int64]rigComp, curType int64, comp rigComp, release func(string)) {
	key := rigCompKey(comp.Category, comp.Ordinal)
	if existingKey, _, ok := rigCompKeyForGUID(comps, comp.GUID); ok {
		key = existingKey
	}
	next := rigComp{
		Category: comp.Category, Ordinal: rigCompOrdinal(key), GUID: comp.GUID,
		Extra: canonicalIndexForOrdinal(comp.Category, comp.Extra, curType, rigCompOrdinal(key)),
	}
	// 正常装配到共用槽位时，新组件必须替换该规范索引上的旧组件。
	// 先去重兜底会按品类顺序保留旧组件并丢弃刚装的新组件，表现为
	// “装配成功但没换上去”。这里在写入新组件前清掉所有同索引
	// 占用者，确保最后一次装配生效。
	for otherKey, other := range comps {
		if otherKey == key {
			continue
		}
		otherCat, otherOrdinal := rigCompCategory(otherKey), rigCompOrdinal(otherKey)
		if len(slotIndicesFor(curType, otherCat)) == 0 {
			continue
		}
		if canonicalIndexForOrdinal(otherCat, other.Extra, curType, otherOrdinal) != next.Extra {
			continue
		}
		delete(comps, otherKey)
		if other.GUID != "" && other.GUID != next.GUID {
			release(other.GUID)
		}
	}
	comps[key] = next
}

func fitMountedRig(def *store.ItemDef, comps map[int64]rigComp) (int64, bool) {
	fitted, ok := firstCompatibleRigType(rodRigAllowed[rodDefRodType(def)], comps)
	if ok {
		for key, c := range comps {
			c.Extra = canonicalIndexForOrdinal(rigCompCategory(key), c.Extra, fitted, rigCompOrdinal(key))
			comps[key] = c
		}
	}
	return fitted, ok
}

// rigDetachResult 保存拆卸结果和 800 快照素材。
// 客户端按 f0、f1、f2 顺序处理快照，f2 会从物品索引删除 GUID：
//   - 退回背包的普通物品树放入 f1，其 GUID 不能进入 f2；
//   - 整条删除的拆分子实例 GUID 进入 f2，来源堆增加后的树放入 f1。
type rigDetachResult struct {
	CompGUID     string       // 被拆下的组件 guid
	DeletedGUID  string       // 整条删除的子实例 guid（f2 移除段素材；退回路径为空）
	ReturnedTree *proto.Value // 退回背包物品的新树（f1 更新段素材）
	RefundTree   *proto.Value // 拆出厂钩物化退包的新物品树（新 guid → f0 新增段素材）
	SourceTree   *proto.Value // 拆分子实例来源堆 +1 后的新树（f1 更新段素材）
	SourceGUID   string       // 拆分子实例的来源堆 guid（回包后强制刷新客户端计数）
}

// trees 是应进入 f1 的物品树。
func (r *rigDetachResult) trees() []*proto.Value {
	if r == nil {
		return nil
	}
	var out []*proto.Value
	if r.ReturnedTree != nil {
		out = append(out, r.ReturnedTree)
	}
	if r.SourceTree != nil {
		out = append(out, r.SourceTree)
	}
	return out
}

// removedGUIDs 是应进入 f2 的 GUID，仅包含整条删除的子实例。
func (r *rigDetachResult) removedGUIDs() []string {
	if r == nil || r.DeletedGUID == "" {
		return nil
	}
	return []string{r.DeletedGUID}
}

// rigRemoveComponent 按槽位拆下该品类的第一件组件。
func (s *Server) rigRemoveComponent(ctx context.Context, uid int64, parentGUID string, slot int64) *rigDetachResult {
	return s.rigRemoveComponentInstance(ctx, uid, parentGUID, slot, "", 0)
}

// rigRemoveComponentInstance 处理 17/3，优先按请求中的 GUID 或序号定位组件；
// 两者都缺失时才拆该品类第一件，避免误删同品类其他实例。
// 返回主拆卸结果；级联拆下的子件见 rigRemoveComponentInstanceAll。
func (s *Server) rigRemoveComponentInstance(ctx context.Context, uid int64, parentGUID string, slot int64, itemGUID string, extra int64) *rigDetachResult {
	results := s.rigRemoveComponentInstanceAll(ctx, uid, parentGUID, slot, itemGUID, extra)
	if len(results) == 0 {
		return nil
	}
	return results[0]
}

func (s *Server) rigRemoveComponentInstanceAll(ctx context.Context, uid int64, parentGUID string, slot int64, itemGUID string, extra int64) []*rigDetachResult {
	results, err := s.detachRig(ctx, uid, parentGUID, rigDetachRequest{slot: slot, guid: itemGUID, extra: extra})
	if err != nil {
		s.log.Warn("拆卸失败", "parent", shortGUID(parentGUID), "err", err)
	}
	return results
}

func (s *Server) rigRemoveItemComponent(ctx context.Context, uid int64, parentGUID, itemGUID string) *rigDetachResult {
	return s.rigRemoveComponentInstance(ctx, uid, parentGUID, 0, itemGUID, 0)
}

func (s *Server) rigRemoveAll(ctx context.Context, uid int64, parentGUID string) []*rigDetachResult {
	results, err := s.detachRig(ctx, uid, parentGUID, rigDetachRequest{all: true})
	if err != nil {
		s.log.Warn("全拆失败", "parent", shortGUID(parentGUID), "err", err)
	}
	return results
}

// ---- 钓组类型与兼容性矫正 ----

func (s *Server) rigSetType(ctx context.Context, uid int64, rodGUID string, rigType int64, collect ...*[]*rigReleased) bool {
	released, ok, err := s.setPlayerRigType(ctx, uid, rodGUID, rigType)
	if err != nil {
		s.log.Warn("换型失败", "rod", shortGUID(rodGUID), "err", err)
		return false
	}
	for _, c := range collect {
		if c != nil {
			*c = append(*c, released...)
		}
	}
	return ok
}

// 17/1 保留兼容性拒绝与持久化失败的区别。
func (s *Server) setPlayerRigType(ctx context.Context, uid int64, rodGUID string, rigType int64) ([]*rigReleased, bool, error) {
	ctx = s.itemContext(ctx, uid)
	if !validRigGUID(rodGUID) {
		return nil, false, nil
	}
	row, err := s.DB.GetItemByGUID(ctx, rodGUID)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if row.UID != uid {
		return nil, false, nil
	}
	def, err := s.DB.GetItemDefForItem(ctx, row)
	if err != nil {
		return nil, false, err
	}
	if def == nil || def.Category != gearCatRod {
		return nil, false, nil
	}
	if allowed, known := rodRigAllowed[rodDefRodType(def)]; known && len(allowed) > 0 && !allowedContains(allowed, rigType) {
		return nil, false, nil
	}
	released, err := s.changeRigType(ctx, uid, rodGUID, rigType, true)
	return released, err == nil, err
}

// 玩家换型只保留竿侧部件；旧档类型校正仍按原规则保留兼容配件。
func transitionRigComponents(fromType, toType int64, comps map[int64]rigComp, playerSwitch bool, release func(string)) {
	if fromType == toType {
		return
	}
	keys := make([]int64, 0, len(comps))
	for key := range comps {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		ci, cj := rigCompCategory(keys[i]), rigCompCategory(keys[j])
		if ci != cj {
			return ci < cj
		}
		return rigCompOrdinal(keys[i]) < rigCompOrdinal(keys[j])
	})
	for _, key := range keys {
		comp, exists := comps[key]
		if !exists {
			continue
		}
		category, ordinal := rigCompCategory(key), rigCompOrdinal(key)
		if playerSwitch {
			// f3/f4 的主线和轮保持原样。部分竿还在 f5 中列出竿体组件。
			switch category {
			case catLead:
				// 主前导（震子线）占 175；同品类的 150~152 是随钓组卸下的支线。
				if comp.Extra == 175 && extraIsTargetIndex(catLead, 175, toType) {
					continue
				}
			case catLine, catReel, reelPartCatRodBlank, reelPartCatRodHandle, reelPartCatGuides, 56, 55: // 灵敏梢、包装盒
				continue
			}
		} else if !hookSlotIndexNamespace(category, comp.Extra) && rigComponentSharedByTypes(fromType, toType, category) {
			// 共同槽位也必须使用新模板的索引。
			if len(slotIndicesFor(toType, category)) > 0 {
				comp.Extra = canonicalIndexForOrdinal(category, comp.Extra, toType, ordinal)
				comps[key] = comp
			}
			continue
		}
		delete(comps, key)
		release(comp.GUID)
	}
}

func rigComponentSharedByTypes(fromType, toType, category int64) bool {
	if category == catBait {
		return len(slotIndicesFor(fromType, catHook)) > 0 && len(slotIndicesFor(toType, catHook)) > 0
	}
	if templateExemptCats[category] {
		return true
	}
	// 静态表没有描述的扩展组件不能安全判断归属，维持旧行为而不强制退回。
	if _, known := canonicalRigIndex[category]; !known {
		return true
	}
	return len(slotIndicesFor(fromType, category)) > 0 && len(slotIndicesFor(toType, category)) > 0
}

func (s *Server) rigTypeExplicit(ctx context.Context, rodGUID string) bool {
	if s.DB == nil || rodGUID == "" {
		return false
	}
	v, err := s.DB.GetRodSetting(ctx, rodGUID, "rig_type_explicit")
	return err == nil && v == "1"
}

// correctStaleRigType 在实例或索引中的钓组类型不兼容竿型时，
// 按竿定义派生默认类型并落库。合法且由玩家显式选择的类型保持不变。
func (s *Server) correctStaleRigType(ctx context.Context, rigGUID string) {
	if rigGUID == "" {
		return
	}
	row, err := s.DB.GetItemByGUID(ctx, rigGUID)
	if err != nil || row == nil {
		return
	}
	def, derr := s.DB.GetItemDefForItem(ctx, row)
	if derr != nil || def == nil {
		return
	}
	allowed, ok := rodRigAllowed[rodDefRodType(def)]
	if !ok || len(allowed) == 0 {
		return // 未知竿型不过滤（与矩阵口径一致）
	}
	rowType := int64(0)
	if rt, found, gerr := s.DB.GetRigType(ctx, rigGUID); gerr == nil && found {
		rowType = rt
	}
	instType := int64(-1) // -1 = 实例 f5 无类型
	if fields, ferr := FieldsFromJSON(row.FieldsJSON); ferr == nil {
		if idx := fieldIdxByCS(row.WireClass, csRigObject); idx >= 0 && idx < len(fields) {
			if f5 := fields[idx].Val; f5 != nil && f5.FieldCount() > 1 && f5.Fields[1].Num != nil {
				instType = int64(u64Of(f5.Fields[1].Num))
			}
		}
	}
	badRow := !allowedContains(allowed, rowType)
	badInst := instType >= 0 && !allowedContains(allowed, instType)
	if !badRow && !badInst {
		return
	}
	newType := int64(0)
	if instType >= 0 && !badInst {
		// 实例类型合法时以实例为准，不回退玩家的选择。
		newType = instType
	} else {
		newType = s.defaultRigForInstance(ctx, s.DB.SQL, row)
		if !allowedContains(allowed, newType) {
			newType = allowed[0] // 双保险：派生值也必须合法
		}
	}
	if badInst {
		// 同步实例的名称和类型，必要时移除浮漂组件。
		if _, err := s.changeRigType(ctx, row.UID, rigGUID, newType, false); err != nil {
			s.log.Warn("矫正钓组失败", "rod", shortGUID(rigGUID), "err", err)
			return
		}
	} else if badRow || rowType != newType {
		if err := s.DB.UpdateRigType(ctx, rigGUID, newType); err != nil {
			s.log.Warn("矫正钓组索引失败", "rod", shortGUID(rigGUID), "err", err)
			return
		}
	}
	s.log.Info("竿陈旧钓组类型矫正", "rod", shortGUID(rigGUID),
		"row_type", rowType, "inst_type", instType, "new_type", newType)
}

// rigTypeFitsInstalledComps 判断已装组件是否都能放入当前钓组模板。
// 未知品类和模板豁免品类不参与判断。
func rigTypeFitsInstalledComps(rigType int64, comps map[int64]rigComp) bool {
	perCategory := map[int64]int{}
	for key := range comps {
		perCategory[rigCompCategory(key)]++
	}
	for cat, count := range perCategory {
		if templateExemptCats[cat] {
			continue
		}
		if _, known := canonicalRigIndex[cat]; !known {
			continue
		}
		if len(slotIndicesFor(rigType, cat)) < count {
			return false
		}
	}
	return true
}

// firstCompatibleRigType 按竿型允许顺序返回第一个能容纳全部已装组件的钓组。
func firstCompatibleRigType(allowed []int64, comps map[int64]rigComp) (int64, bool) {
	for _, rt := range allowed {
		if rigNameForType(rt) == "" {
			continue
		}
		if rigTypeFitsInstalledComps(rt, comps) {
			return rt, true
		}
	}
	return 0, false
}

func allowedContains(allowed []int64, v int64) bool {
	for _, a := range allowed {
		if a == v {
			return true
		}
	}
	return false
}

// ---- 装配快照 ----

// buildRigSnapshot800 由三段素材构造 800 容器快照：
// f0 是新增物品，f1 是更新物品，f2 是移除的 GUID；空段为 null。
func buildRigSnapshot800(added []*proto.Value, updated []*proto.Value, removed []string) *proto.Value {
	f0 := proto.Null()
	if len(added) > 0 {
		f0 = proto.Args(proto.S("61"), added...)
	}
	f1 := proto.Null()
	if len(updated) > 0 {
		f1 = proto.Args(proto.S("61"), updated...)
	}
	f2 := proto.Null()
	if len(removed) > 0 {
		f2 = proto.GuidArr(removed)
	}
	return build800(f0, f1, f2)
}

// buildRigSnapshotForParent 根据数据库中的装备状态构造快照：
// 竿进入 f1，物品进入 f0，移除的 GUID 进入 f2。
// released 可选（variadic 保持旧调用点兼容）：去重退回背包物品的树并入 f1，
// 让客户端立即看到组件回到背包，避免残留"已挂载"显示。
func (s *Server) buildRigSnapshotForParent(ctx context.Context, parentGUID, itemGUID, removedGUID string, released ...[]*rigReleased) *proto.Value {
	var added []*proto.Value
	var updated []*proto.Value
	var removed []string
	if parentGUID != "" {
		if row, err := s.DB.GetItemByGUID(ctx, parentGUID); err == nil && row != nil {
			if t, terr := s.itemTree(ctx, row); terr == nil {
				updated = append(updated, t)
			}
		}
	}
	if itemGUID != "" {
		if row, err := s.DB.GetItemByGUID(ctx, itemGUID); err == nil && row != nil {
			if t, terr := s.itemTree(ctx, row); terr == nil {
				added = append(added, t)
			}
		}
	}
	if removedGUID != "" {
		removed = append(removed, removedGUID)
	}
	for _, group := range released {
		updated = append(updated, releasedReturnTrees(group)...)
		for _, rel := range group {
			if rel != nil && !rel.Returned {
				removed = append(removed, rel.GUID)
			}
		}
	}
	return buildRigSnapshot800(added, updated, removed)
}

// queueSourceStackRefresh 在响应写回后强制刷新来源堆的客户端计数。
// 客户端只对「移除 + 新增」更新背包数量，同 guid 的数量更新会被忽略；
// 因此退回拆分子实例后要先 4/21 移除旧栈，再用 4/22 重新加入新数量的树。
func (s *Server) queueSourceStackRefresh(ctx *Ctx, results ...*rigDetachResult) {
	if ctx == nil {
		return
	}
	var guids []string
	var trees []*proto.Value
	seen := map[string]bool{}
	for _, res := range results {
		if res == nil || res.SourceGUID == "" || res.SourceTree == nil || seen[res.SourceGUID] {
			continue
		}
		seen[res.SourceGUID] = true
		guids = append(guids, res.SourceGUID)
		trees = append(trees, res.SourceTree)
	}
	if len(guids) == 0 {
		return
	}
	s.queueStackRefresh(ctx, guids, trees)
}

// queueStackRefresh 在回包后「先移除再重新加入」背包栈，强制客户端采用新数量。
func (s *Server) queueStackRefresh(ctx *Ctx, guids []string, trees []*proto.Value) {
	if ctx == nil || len(guids) == 0 || len(trees) == 0 {
		return
	}
	sess := ctx.Sess
	ctx.AfterResponse(func() {
		sess.Push4_21(guids)
		sess.Push(4, 22, proto.Args(proto.S("61"), trees...))
	})
}

// queueSplitSourceRefresh 在回包后刷新拆分挂载的来源堆计数。
func (s *Server) queueSplitSourceRefresh(ctx *Ctx, res *rigSetResult) {
	if res == nil || res.SourceGUID == "" || res.SourceTree == nil {
		return
	}
	s.queueStackRefresh(ctx, []string{res.SourceGUID}, []*proto.Value{res.SourceTree})
}

// buildDetachSnapshot 构造单件拆卸的响应快照：
// f1 包含退回树和竿，f2 包含整条删除的子实例 GUID。
func (s *Server) buildDetachSnapshot(ctx context.Context, parentGUID string, res *rigDetachResult) *proto.Value {
	var updated []*proto.Value
	updated = append(updated, res.trees()...)
	if parentGUID != "" {
		if row, err := s.DB.GetItemByGUID(ctx, parentGUID); err == nil && row != nil {
			if t, terr := s.itemTree(ctx, row); terr == nil {
				updated = append(updated, t)
			}
		}
	}
	return buildRigSnapshot800(nil, updated, res.removedGUIDs())
}

// buildDetachSnapshotAll 构造全部拆卸的响应快照：f1 包含全部退回树和竿。
func (s *Server) buildDetachSnapshotAll(ctx context.Context, parentGUID string, results []*rigDetachResult) *proto.Value {
	var updated []*proto.Value
	var removed []string
	for _, r := range results {
		updated = append(updated, r.trees()...)
		removed = append(removed, r.removedGUIDs()...)
	}
	if parentGUID != "" {
		if row, err := s.DB.GetItemByGUID(ctx, parentGUID); err == nil && row != nil {
			if t, terr := s.itemTree(ctx, row); terr == nil {
				updated = append(updated, t)
			}
		}
	}
	return buildRigSnapshot800(nil, updated, removed)
}

// buildRigSnapshotFull 构造 15/x、16/x、13/x 返回的全量快照。
func (s *Server) buildRigSnapshotFull(ctx context.Context, uid int64, detached ...*rigDetachResult) *proto.Value {
	out, _ := s.loadContainerItemTrees(ctx, uid, []string{"backpack", "rig"}, s.itemTree)
	// 合堆后旧装填物已不在全量列表里，客户端仍需明确移除它。
	var removed []string
	for _, r := range detached {
		removed = append(removed, r.removedGUIDs()...)
	}
	if len(removed) > 0 {
		return build800(out, proto.Args(proto.S("61")), proto.GuidArr(removed))
	}
	return build800(out, proto.Null(), proto.Null())
}

// ---- 当前钓组的 157 对象 ----
//
// 14/2 和 4/22 共用。数据源是手持竿的实例树：f0 竿坯、f1 手柄、f2 竿座、
// f3 线、f4 轮、f5 钓组。渲染时重建 f5：
//   * 组件按规范索引升序排列，线和轮不进入 152 表；
//   * 不兼容的类型按竿型派生默认值；
//   * 沉底钓组移除浮漂，路亚钓组深度固定为 0。
// 实例 f5 是装配数据源，这里只做渲染期规范化。

// liveRig153 根据实例 f5 重建 153 钓组对象。
func (s *Server) liveRig153(ctx context.Context, row *store.Item, storedF5 *proto.Value) *proto.Value {
	comps := rigCompsOf(storedF5)
	name, curType, typeOK := rigIdentity(storedF5)
	if def, derr := s.DB.GetItemDefForItem(ctx, row); derr == nil && def != nil {
		if allowed, ok := rodRigAllowed[rodDefRodType(def)]; ok && len(allowed) > 0 {
			if !typeOK || !allowedContains(allowed, curType) {
				// 类型缺失或不兼容时按竿定义派生默认类型，并同步资源名。
				curType = s.defaultRigForInstance(ctx, s.DB.SQL, row)
				if mapped := rigNameForType(curType); mapped != "" {
					name = mapped
				}
			}
		}
	}
	depth := rigF5Depth(storedF5, name, curType)
	if name == rigNameLure || (curType != 0 && curType == rigTypeLure) {
		depth = 0 // 路亚钓组没有钓棚深度
	}
	clipM := rigClipOf(storedF5)
	if saved, ok := s.savedReelClipM(ctx, row.GUID); ok {
		clipM = saved
	}
	return rigF5Rebuild(storedF5, name, curType, comps, depth, clipM)
}

// buildRigObject 构造当前钓组的 157 对象。
// 找不到竿物品行时使用兜底形状，包含数字 ID、工艺和耐久。
func (s *Server) buildRigObject(ctx context.Context, uid int64, gear string) *proto.Value {
	rodRow, rodGUID := s.rodRowForRigObject(ctx, uid, gear)
	if rodRow == nil {
		return s.rigItem157Fallback(ctx, uid, gear)
	}
	tree, err := s.itemTree(ctx, rodRow)
	if err != nil || tree == nil || tree.Kind != proto.KindObj || tree.FieldCount() <= 5 {
		return s.rigItem157Fallback(ctx, uid, rodGUID)
	}
	// 渲染期重建 f5；不能返回 null，否则客户端会清空插槽列表。
	storedF5 := tree.Fields[5].Val
	if storedF5 == nil || storedF5.Kind != proto.KindObj {
		storedF5 = s.defaultRig153(ctx, rodRow)
	} else {
		storedF5 = s.liveRig153(ctx, rodRow, storedF5)
	}
	out := *tree
	out.Fields = append([]proto.Field(nil), tree.Fields...)
	out.Fields[5] = proto.Field{Op: "VAL", Val: storedF5}
	return &out
}

// rodRowForRigObject 返回当前手持竿；没有手持竿时回退到背包或钓组中的第一支竿。
func (s *Server) rodRowForRigObject(ctx context.Context, uid int64, gear string) (*store.Item, string) {
	if gear != "" {
		if row, err := s.DB.GetItemByGUID(ctx, gear); err == nil && row != nil {
			return row, gear
		}
	}
	rows, _ := s.DB.ListItemsByContainersOrdered(ctx, uid, []string{"backpack", "rig"})
	rodPrefixes := []string{"tele_", "spin_", "cast_", "match_", "feed_"}
	for _, row := range rows {
		if row == nil {
			continue
		}
		if row.WireClass == "cnolibojkao" {
			return row, row.GUID
		}
		for _, p := range rodPrefixes {
			if strings.HasPrefix(row.ItemID, p) {
				return row, row.GUID
			}
		}
	}
	return nil, ""
}

// rigItem157Fallback 在没有竿实例行时构造兜底 157 对象。
// f3 是线，f5 是默认钓组，f10 是实例 GUID，f12 是容器，
// f13 是数字 ID，f14/f15 是工艺和耐久。
func (s *Server) rigItem157Fallback(ctx context.Context, uid int64, rigGUID string) *proto.Value {
	if rigGUID == "" {
		rigGUID = zeroGUID
	}
	var rigNID uint64
	var work, dur float64 = 1.0, 1.0
	var comps map[int64]rigComp
	var name string
	var rigType int64 = 1
	row, err := s.DB.GetItemByGUID(ctx, rigGUID)
	if err == nil && row != nil {
		if row.NumericID > 0 {
			rigNID = uint64(row.NumericID)
		}
		work, dur = row.Workmanship, row.Durability
		if fields, ferr := FieldsFromJSON(row.FieldsJSON); ferr == nil {
			if idx := fieldIdxByCS(row.WireClass, csRigObject); idx >= 0 && idx < len(fields) {
				if f5 := fields[idx].Val; f5 != nil && f5.Kind == proto.KindObj {
					comps = rigCompsOf(f5)
					n, t, ok := rigIdentity(f5)
					if n != "" {
						name = n
					}
					if ok && t > 0 {
						rigType = t
					}
				}
			}
		}
	}
	if len(comps) == 0 {
		comps = map[int64]rigComp{
			28: {GUID: "28000000000000000000000000000001", Extra: 125},
			12: {GUID: "12000000000000000000000000000001", Extra: 250},
			27: {GUID: "27000000000000000000000000000001", Extra: 350},
		}
		rigType = 1
		name = "rig_FloatSimple"
	}
	lineGUID := ""
	if g, gerr := s.DB.GetItemGUIDByRigSlot(ctx, rigGUID, 11); gerr == nil {
		lineGUID = g
	}
	clipM := int64(0)
	if saved, ok := s.savedReelClipM(ctx, rigGUID); ok {
		clipM = saved
	}
	f5 := buildRig153Full(name, rigType, comps, defaultDepthFor(name, rigType), clipM,
		s.baitMountFor(ctx, rigGUID), baitMountAvailForRig(rigType, 0))
	vals := map[int]*proto.Value{
		3:  proto.Guid(lineGUID),
		5:  f5,
		10: proto.Guid(rigGUID),
		12: proto.U32(0), // f12 容器枚举：0=背包
		13: proto.U32(uint32(rigNID)),
		14: proto.F32(float32(work)),
		15: proto.F32(float32(dur)),
		16: proto.U32(0), 17: proto.U32(0), 18: proto.U32(0),
		21: proto.U32(0), 22: proto.U32(0),
	}
	return wiregen.MustMakeObj("cnolibojkao", vals)
}

// ---- 请求参数扫描 ----
//
// 深度扫描按 DFS 前序读取 args 和嵌套容器中的值节点；
// 对象字段节点不参与 GUID 和整数过滤。

func rigScanValues(v *proto.Value, guids *[]string, ints *[]uint64) {
	if v == nil {
		return
	}
	switch v.Kind {
	case proto.KindGuid:
		if v.Hex != "" {
			*guids = append(*guids, v.Hex)
		}
	case proto.KindU32, proto.KindU64, proto.KindDateTime:
		*ints = append(*ints, v.Num)
	case proto.KindGuidArr:
		for _, it := range v.Items {
			if it != nil && it.Hex != "" {
				*guids = append(*guids, it.Hex)
			}
		}
	case proto.KindArgs, proto.KindValList, proto.KindArray, proto.KindU32Arr:
		for _, it := range v.Items {
			rigScanValues(it, guids, ints)
		}
	case proto.KindObj:
		// 对象字段不进入 GUID 和整数扫描。
	}
}

// rigCompArgs 解析装配请求中的 GUID 和整数列表。
func rigCompArgs(tree *proto.Value) (guids []string, ints []uint64) {
	rigScanValues(tree, &guids, &ints)
	return guids, ints
}

func shortGUID(g string) string {
	if len(g) > 8 {
		return g[:8]
	}
	return g
}

// ---- 命令处理器（13/x、15/x、16/x、17/x）----

func registerRigHandlers(d *Dispatch) {
	d.Register(13, 1, hHanditemSetComp)    // handitem/set_comp 装填（fire-and-forget+推送）
	d.Register(13, 2, hHanditemRemoveComp) // handitem/remove_comp 按物品 guid 拆
	d.Register(13, 3, hHanditemRemoveAll)  // handitem/remove_all 全拆
	d.Register(15, 1, hLureSetComp)        // lure/set_comp
	d.Register(15, 2, hLureRemoveComp)     // lure/remove_comp（显式槽位）
	d.Register(16, 1, hReelSetComp)        // reel/set_comp
	d.Register(16, 2, hReelRemoveComp)     // reel/remove_comp（显式槽位）
	d.Register(17, 1, hRigSetType)         // rod/set_rig 钓组类型
	d.Register(17, 2, hRodSetComp)         // rod/set_comp 安装配件（无槽位）
	d.Register(17, 3, hRodRemoveComp)      // rod/remove_comp 拆卸（显式槽位）
	d.Register(17, 4, hRigRemoveAll)       // rod/remove_all 全拆
	d.Register(17, 6, hRigBaitMount)       // rod/set_baitmount 挂饵方式
	d.Register(17, 7, hRodTake)            // rod/take 取竿到手上（158 手持上下文）
	d.Register(17, 8, hRodPut)             // rod/put 放竿，不结束这根竿的抛投
	d.Register(13, 4, hHanditemPrepare)    // handitem/prepare 手持物拿到手上（158）
	d.Register(13, 7, hHanditemSetDist)    // handitem/set_dist 手持物距离（158）
}

// hRodPut 是 fire-and-forget。竿仍在水中，继续保留自己的鱼和计时器；
// 放竿不修改背包或钓组，不能用全量物品同步重建客户端的水中装备。
func hRodPut(ctx *Ctx) ([]byte, bool) {
	srv, uid := ctx.Sess.Srv, ctx.Sess.Userid
	st := srv.fishingStateForRequest(ctx)
	st.mu.Lock()
	gear, pending, hooked := st.GearGuid, st.Pending, st.Hooked
	st.mu.Unlock()
	// 旧竿的延迟通知不能清掉新竿的加成。未知 GUID 也不能用请求路由的兜底竿。
	guids := deepGUIDs(ctx.Tree)
	if gear != "" && (len(guids) == 0 || strings.EqualFold(guids[0], gear)) {
		pushCtx, cancel := ctx.Sess.newPushContext()
		current := srv.currentSkillGear(pushCtx, uid)
		cancel()
		if current == gear {
			effectsCtx, cancelEffects := ctx.Sess.newPushContext()
			effects, _ := srv.effectiveFishingSkills(effectsCtx, uid, gear)
			cancelEffects()
			srv.saveSkillHand(uid, "")
			// 17/8 无响应，直接清除客户端技能树中上一支竿的临时加成。
			if len(effects.GearMastery) > 0 || len(effects.GearNodes) > 0 {
				ctx.Sess.Push2_4SkillTree("放竿")
			}
		}
	}
	fish := ""
	if pending != nil {
		fish = shortGUID(pending.FishGUID)
	}
	ctx.Log.Info("放竿：保留水中状态", "rod", shortGUID(gear), "fish", fish, "hooked", hooked)
	return nil, true
}

// hHanditemPrepare 处理 13/4，将手持物拿到手上并返回 158 手持上下文。
// 响应必须包含有效钓组 GUID，否则客户端会丢失钓组状态。
func hHanditemPrepare(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids := deepGUIDs(ctx.Tree)
	gear := ""
	if len(guids) > 0 {
		gear = guids[0]
	}
	st := srv.selectFishingRod(ctx.Sess.Userid, gear)
	st.mu.Lock()
	if gear != "" {
		st.GearGuid = gear // 13/7 读它，不写会让后续 set_dist 回全零
	}
	cur := st.GearGuid
	depthCM := st.DepthCM
	rigType := st.RigType
	st.mu.Unlock()
	if rigType == 0 && cur != "" {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		row, getErr := srv.DB.GetItemByGUID(pushCtx, cur)
		cancelPush()
		if getErr == nil && row != nil {
			pushCtx, cancelPush := ctx.Sess.newPushContext()
			rigType = srv.rigTypeOfItem(pushCtx, row)
			cancelPush()
			st.mu.Lock()
			st.RigType = rigType
			st.mu.Unlock()
		}
	}
	body := castReady158(ctx, cur, depthCM, rigType)
	if body == nil {
		return nil, false
	}
	ctx.Log.Info("手持物准备", "gear", shortGUID(cur))
	return body, true
}

// hHanditemSetDist 处理 13/7，设置手持物距离并返回 158 手持上下文。
func hHanditemSetDist(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	st := srv.stateFor(ctx.Sess.Userid)
	st.mu.Lock()
	gear := st.GearGuid
	depthCM := st.DepthCM
	rigType := st.RigType
	st.mu.Unlock()
	if rigType == 0 && gear != "" {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		row, getErr := srv.DB.GetItemByGUID(pushCtx, gear)
		cancelPush()
		if getErr == nil && row != nil {
			pushCtx, cancelPush := ctx.Sess.newPushContext()
			rigType = srv.rigTypeOfItem(pushCtx, row)
			cancelPush()
			st.mu.Lock()
			st.RigType = rigType
			st.mu.Unlock()
		}
	}
	body := castReady158(ctx, gear, depthCM, rigType)
	if body == nil {
		return nil, false
	}
	return body, true
}

// castReady158 构造 158 手持上下文，供 14/1 和 17/7 共用。
// f0 是钓组 GUID，f1 是投掷距离，f2 是水深，f3 是当前线末端钩的 GUID。
// f3 为空或错误时客户端会认为装备未组装，后续 14/1 不会发出。
func castReady158(ctx *Ctx, gear string, depthCM int64, rigType int64) []byte {
	depthBits := castDepthBits
	if depthCM > 0 {
		depthBits = proto.F32Bits(float32(depthCM) / 100.0)
	}
	hookGUID := ""
	if gear != "" {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		hookGUID = ctx.Sess.Srv.mountedHookGuid(pushCtx, gear)
		cancelPush()
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	profile := ctx.Sess.Srv.castDistanceForRig(pushCtx, ctx.Sess.Userid, gear, rigType)
	cancelPush()
	obj := wiregen.MustMakeObj("lfnjkiffphn", map[int]*proto.Value{
		0: proto.Guid(guidOrZero(gear)),
		1: proto.U32(proto.F32Bits(float32(profile.DistanceM))),
		2: proto.U32(depthBits),
		3: proto.Guid(guidOrZero(hookGUID)),
	})
	body, err := proto.EncodeValue(obj, ctx.Sess.Table())
	if err != nil {
		return nil
	}
	overTest := profile.RodTestMaxG > 0 && profile.PayloadWeightG > profile.RodTestMaxG
	payloadTestRatio := 0.0
	if profile.RodTestMaxG > 0 {
		payloadTestRatio = profile.PayloadWeightG / profile.RodTestMaxG
	}
	ctx.Log.Info("抛投距离计算", "rod", shortGUID(gear), "reel", shortGUID(profile.ReelGUID),
		"distance_m", math.Round(profile.DistanceM*100)/100,
		"base_m", math.Round(profile.BaseM*100)/100,
		"action", profile.CastAction, "power", profile.CastPower,
		"reel_type", profile.ReelType, "spool_size", profile.SpoolSize,
		"spool_capacity_m", math.Round(profile.SpoolCapacityM*100)/100,
		"spool_fill", math.Round(profile.SpoolFill*1000)/1000,
		"rod_length_m", math.Round(profile.RodLengthM*100)/100,
		"rod_action", profile.RodAction,
		"rod_stiffness", profile.RodStiffness,
		"rod_sensitivity", math.Round(profile.RodSensitivity*1000)/1000,
		"rod_test_g", fmt.Sprintf("%.1f-%.1f", profile.RodTestMinG, profile.RodTestMaxG),
		"line_diameter_mm", math.Round(profile.LineDiameterMM*1000)/1000,
		"line_length_m", math.Round(profile.LineLengthM*100)/100,
		"line_material", profile.LineMaterial,
		"line_stretch", math.Round(profile.LineStretch*1000)/1000,
		"line_density_gpm", math.Round(profile.LineLinearDensityGPM*1000)/1000,
		"line_running_weight_g", math.Round(profile.LineRunningWeightG*1000)/1000,
		"rig_weight_g", math.Round(profile.RigWeightG*100)/100,
		"bait_item", profile.BaitItemID,
		"bait_weight_g", math.Round(profile.BaitWeightG*100)/100,
		"payload_g", math.Round(profile.PayloadWeightG*100)/100,
		"payload_parts", profile.PayloadParts,
		"rod_over_test", overTest,
		"payload_to_test_max", math.Round(payloadTestRatio*1000)/1000,
		"weight_factor", math.Round(profile.WeightFactor*1000)/1000,
		"skill_cat", profile.SkillCategory, "skill_mastery", profile.SkillMastery,
		"skill_cast_pct", math.Round(profile.SkillCastPct*1000)/1000,
		"skill_factor", math.Round(profile.SkillFactor*1000)/1000,
		"special_skill_factor", math.Round(profile.SpecialSkillFactor*1000)/1000,
		"player_primary", math.Round(profile.PlayerPrimary*1000)/1000,
		"player_secondary", math.Round(profile.PlayerSecondary*1000)/1000,
		"friction", math.Round(profile.Friction*1000)/1000,
		"efficiency", math.Round(profile.Efficiency*1000)/1000,
		"bearing_quality", profile.BearingQuality, "oil_quality", profile.OilQuality,
		"line_limit_m", profile.LineLimitM, "clip_m", profile.ClipLimitM)
	return body
}

// guidOrZero 将空 GUID 编码为 32 个零。
// 空字符串会产生零长度 GUID，客户端无法将其解析为 Guid.Empty。
func guidOrZero(h string) string {
	if h == "" {
		return "00000000000000000000000000000000"
	}
	return h
}

// prepareCastRodLocked 在同一把竿锁内保留旧档钓深、校正钓组，再取最终的鱼层输入。
// 17/12 也持此锁写 f5。尖梢更新的 4/22 必须由调用方在解锁后推送。
func (s *Server) prepareCastRodLocked(ctx *Ctx, st *FishState, gear string) (row *store.Item, tipRepaired bool, err error) {
	dbCtx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	row, err = s.DB.GetItemByGUID(dbCtx, gear)
	if err != nil || row == nil || row.Durability <= 0 {
		return row, false, err
	}
	if category, ok := s.itemCategoryOf(dbCtx, row); row.UID != ctx.Sess.Userid || !ok || category != gearCatRod {
		st.RigType = s.rigTypeOfItem(dbCtx, row)
		return row, false, nil
	}
	if st.DepthCM > 0 && floatRigTypes[s.defaultRigForInstance(dbCtx, s.DB.SQL, row)] {
		if depth, ok := storedRodDepth(row); ok && depth == 0 {
			// 旧库只有每竿快照保存过钓深，ensureRig 创建默认 f5 前先补回。
			if !s.rodRigSetDepthRow(dbCtx, row, st.DepthCM) {
				ctx.Log.Warn("旧档钓深未能写回竿实例", "竿", shortGUID(gear))
			}
		}
	}
	tipRepaired = s.ensureRig(dbCtx, ctx.Sess.Userid, gear)
	row, err = s.DB.GetItemByGUID(dbCtx, gear)
	if err != nil || row == nil {
		return row, tipRepaired, err
	}
	st.RigType = s.rigTypeOfItem(dbCtx, row)
	if floatRigTypes[st.RigType] {
		if depth, ok := storedRodDepth(row); ok {
			if depth > 0 {
				st.DepthCM = depth
			} else if st.DepthCM <= 0 {
				st.DepthCM = defaultRigDepthCM
			}
		}
	}
	return row, tipRepaired, nil
}

func storedRodDepth(row *store.Item) (int64, bool) {
	fields, err := FieldsFromJSON(row.FieldsJSON)
	idx := fieldIdxByCS(row.WireClass, csRigObject)
	if err != nil || idx < 0 || idx >= len(fields) {
		return 0, false
	}
	return rigDepthOf(fields[idx].Val, 0), true
}

// hRodTake 处理 17/7，将指定竿拿到手上并返回 158 手持上下文。
// 请求参数是竿 GUID。会话中的 gear_guid 必须同步更新，后续 14/1、14/2 依赖它。
func hRodTake(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids := deepGUIDs(ctx.Tree)
	rod := ""
	if len(guids) > 0 {
		rod = guids[0]
	}
	st := srv.stateFor(ctx.Sess.Userid)
	if !srv.pendingCatchAllowsCast(ctx, st) {
		return nil, true
	}
	st = srv.selectFishingRod(ctx.Sess.Userid, rod)
	st.mu.Lock()
	if rod != "" {
		st.GearGuid = rod
	}
	gear := st.GearGuid
	depthCM := st.DepthCM
	rigType := st.RigType
	st.mu.Unlock()

	if gear == "" {
		// 没有可取竿时返回全零 GUID。
		if body := castReady158(ctx, "", depthCM, rigType); body != nil {
			return body, true
		}
		return nil, false
	}
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	row, err := srv.DB.GetItemByGUID(pushCtx, gear)
	cancelPush()
	category, categoryKnown := int64(0), false
	if row != nil {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		category, categoryKnown = srv.itemCategoryOf(pushCtx, row)
		cancelPush()
	}
	if err != nil || row == nil || row.UID != ctx.Sess.Userid || row.Durability <= 0 || !categoryKnown || category != gearCatRod {
		st.mu.Lock()
		st.GearGuid = ""
		st.mu.Unlock()
		ctx.Log.Info("取竿被拒：鱼竿无效或已损坏", "rod", shortGUID(gear))
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, false
	}
	// 水域装备限制：当前地图禁用的竿不可取（客户端库存格已灰置时
	// 正常走不到这里，兜底直发消息的情况）。
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	reason := srv.placeRodViolation(pushCtx, ctx.Sess.Userid, gear)
	cancelPush()
	if reason != "" {
		st.mu.Lock()
		st.GearGuid = ""
		st.mu.Unlock()
		ctx.Log.Info("17/7 被拒：装备限制", "rod", shortGUID(gear), "reason", reason)
		if body := castReady158(ctx, "", depthCM, 0); body != nil {
			return body, true
		}
		return nil, false
	}
	// 先读取本竿的钓深，再补旧竿的默认钓组，避免丢失旧快照上的设置。
	st.mu.Lock()
	row, tipRepaired, err := srv.prepareCastRodLocked(ctx, st, gear)
	depthCM, rigType = st.DepthCM, st.RigType
	st.mu.Unlock()
	if err != nil || row == nil {
		ctx.ReplyFailure("System.IO.IOException", "鱼竿状态未能读取，请重试")
		return nil, true
	}
	if tipRepaired {
		ctx.Sess.Push4_22Full()
	}
	body := castReady158(ctx, gear, depthCM, rigType)
	if body == nil {
		return nil, false
	}
	ctx.AfterResponse(func() { ctx.Sess.Push2_4SkillTree("取竿") })
	rodLabel := shortGUID(gear)
	pushCtx, cancelPush = ctx.Sess.newPushContext()
	hook := srv.mountedHookGuid(pushCtx, gear)
	cancelPush()
	ctx.Log.Info("取竿", "rod", rodLabel, "hook", shortGUID(hook))
	return body, true
}

// hRodSetComp 处理 17/2：
// [容器, 竿 GUID, 物品容器, 物品 GUID, int]，槽位由物品品类推导。
// 响应必须是 800 快照；裸 args 无法通过客户端类型转换。
func hRodSetComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 2 {
		// 参数缺失时记录原始 body，便于核对请求形状。
		ctx.Log.Warn("17/2 guid 不足", "guids", len(guids), "ints", len(ints),
			"tree_nil", ctx.Tree == nil, "body", hexHead(ctx.Body, 64))
		return emptyArgsBody(), true
	}
	parentGUID, itemGUID := guids[0], guids[1]
	extra := int64(0)
	if len(ints) > 2 {
		extra = int64(ints[2])
	} else if len(ints) > 1 {
		extra = int64(ints[1])
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	// 注意：官服允许装配限制渔轮（>6000 型在铜壶可装但不可抛），
	// 这里不做水域装备校验；拦截统一放在 14/2 抛竿入口。
	res := srv.rigSetComponent(cctx, ctx.Sess.Userid, parentGUID, 0, itemGUID, extra,
		rigSetOpts{ParentType: familyRod, EnforceCategory: true, SplitStack: true})
	if res.Err != nil {
		return replyMountFailure(ctx)
	}
	var snap *proto.Value
	if res.hasMaterials() {
		snap = buildRigSnapshot800(res.AddedTrees, res.UpdatedTrees, res.RemovedGUIDs)
	} else {
		snap = srv.buildRigSnapshotForParent(cctx, parentGUID, itemGUID, res.ReplacedGUID)
	}
	body, err := proto.EncodeValue(snap, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueSplitSourceRefresh(ctx, res)
	srv.queueReleasedStackRefresh(ctx, res.Released)
	// 17/2 是通用的“装到竿上”路径，渔轮也能走这里。装轮后同样要补推
	// 竿树：800 f1 不重建竿建模，换轮后客户端仍按旧轮建模（理由见
	// hReelSetComp）。
	if res != nil && !res.Rejected && res.MountedGUID != "" {
		if row, gerr := srv.DB.GetItemByGUID(cctx, res.MountedGUID); gerr == nil && row != nil {
			if cat, ok := srv.itemCategoryOf(cctx, row); ok && cat == catReel {
				srv.pushRodModelRefresh(ctx, parentGUID)
			}
		}
	}
	return body, true
}

// hRodRemoveComp 处理 17/3：
// [容器, 竿 GUID, 槽位品类, 物品 GUID, int]。
// 响应为 800 快照：退回物品进入 f1，只有整条删除的子实例进入 f2。
func hRodRemoveComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		ctx.Log.Warn("17/3 guid 不足", "guids", len(guids), "body", hexHead(ctx.Body, 64))
		return emptyArgsBody(), true
	}
	slot := int64(0)
	if len(ints) > 1 {
		slot = int64(ints[1])
	}
	itemGUID := ""
	if len(guids) > 1 {
		itemGUID = guids[1]
	}
	extra := int64(0)
	if len(ints) > 2 {
		extra = int64(ints[2])
	}
	parentGUID := guids[0]
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	// 级联拆下的支线子件必须和引线一起进同一个 800 快照，
	// 否则客户端只在竿树上看到它们消失，背包却不刷新。
	results, err := srv.detachRig(cctx, ctx.Sess.Userid, parentGUID, rigDetachRequest{slot: slot, guid: itemGUID, extra: extra})
	if err != nil {
		ctx.Log.Warn("拆卸失败", "parent", shortGUID(parentGUID), "err", err)
		return replyMountFailure(ctx)
	}
	var res *rigDetachResult
	if len(results) > 0 {
		res = results[0]
	}
	var snap *proto.Value
	if len(results) > 1 {
		snap = srv.buildDetachSnapshotAll(cctx, parentGUID, results)
	} else {
		snap = srv.buildDetachSnapshot(cctx, parentGUID, res)
	}
	body, err := proto.EncodeValue(snap, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueSourceStackRefresh(ctx, results...)
	// 800 f1 只更新物品数据，客户端的竿 3D 建模不在 f1 原位更新时重建——
	// 装轮可见是随后 17/7 取竿的 158 重建在起作用，拆轮没有后续取竿，模型
	// 就把轮留在竿上（线上 2026-11-12 实锤：17/3 已回 f4=空的竿树，建模仍挂轮）。
	// 拆卸真实改动了装配，回包后按工坊口径补推 4/22 竿树，客户端按版本戳
	// 更大的新快照重建模型（02ed55c 同因同修法）。
	if res != nil {
		srv.pushRodModelRefresh(ctx, parentGUID)
	}
	return body, true
}

// hRigRemoveAll 处理 17/4：[容器, 竿 GUID]。
// f1 包含全部退回树和竿，f2 只包含整条删除的子实例。
func hRigRemoveAll(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, _ := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		return emptyArgsBody(), true
	}
	parentGUID := guids[0]
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	results, err := srv.detachRig(cctx, ctx.Sess.Userid, parentGUID, rigDetachRequest{all: true})
	if err != nil {
		ctx.Log.Warn("拆卸失败", "parent", shortGUID(parentGUID), "err", err)
		return replyMountFailure(ctx)
	}
	body, err := proto.EncodeValue(
		srv.buildDetachSnapshotAll(cctx, parentGUID, results), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueSourceStackRefresh(ctx, results...)
	// 与 17/3 同因：全拆后竿模型不随 800 f1 重建，回包后补推 4/22 竿树。
	if len(results) > 0 {
		srv.pushRodModelRefresh(ctx, parentGUID)
	}
	return body, true
}

// pushRodModelRefresh 回包后抬版本戳并补推 4/22 竿树，驱动客户端重建竿建模。
// 800 f1 的竿树已把拆卸落库时的版本戳发给客户端，而客户端只接受版本戳严格
// 变大的 4/22 更新（bumpCreatedTicks 口径），且 f1 应用与推送处理存在竞态：
// 推送树与 f1 同版本会被按「版本未变」丢弃（线上 2026-11-12 实锤：多次拆轮
// 仅一次消失，成功那次是推送赶在 f1 应用前被处理）。推送前再抬一次版本戳
// 并落库，保证 4/22 的树严格新于 f1，重建不再依赖竞态。
func (s *Server) pushRodModelRefresh(ctx *Ctx, rodGUID string) {
	ctx.AfterResponse(func() {
		pctx, cancel := ctx.Sess.newPushContext()
		defer cancel()
		// 延迟刷新不能把并发换装之前的 f5 写回。
		if err := s.bumpRodVersion(pctx, ctx.Sess.Userid, rodGUID); err != nil {
			s.log.Warn("装配已提交，竿版本刷新失败", "rod", shortGUID(rodGUID), "err", err)
			return
		}
		ctx.Sess.Push4_22ItemGUIDs([]string{rodGUID})
	})
}

// hRigSetType 处理 17/1：[容器, 竿 GUID, 钓组类型]。
// 请求没有钓组 GUID；类型缺失时使用 1。
func hRigSetType(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		return emptyArgsBody(), true
	}
	rodGUID := guids[0]
	rigType := int64(1)
	if len(ints) > 0 {
		if v := int64(ints[len(ints)-1]); v > 0 && v <= 255 {
			rigType = v
		}
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	released, ok, err := srv.setPlayerRigType(cctx, ctx.Sess.Userid, rodGUID, rigType)
	if err != nil {
		ctx.Log.Warn("换型失败", "rod", shortGUID(rodGUID), "err", err)
		return replyMountFailure(ctx)
	}
	if !ok {
		ctx.Log.Warn("17/1 竿不属于当前玩家，已忽略", "竿", shortGUID(rodGUID))
		return emptyArgsBody(), true
	}
	body, err := proto.EncodeValue(
		srv.buildRigSnapshotForParent(cctx, rodGUID, "", "", released), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueReleasedStackRefresh(ctx, released)
	return body, true
}

// hRigBaitMount 处理 17/6：[容器, 竿 GUID, BaitMountType 位掩码]。
// 第三个参数不是物品 GUID；请求只有容器号时不写入。
func hRigBaitMount(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		return emptyArgsBody(), true
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	if len(ints) > 1 {
		rodGUID := guids[0]
		if srv.ownedRodRow(cctx, ctx.Sess.Userid, rodGUID) == nil {
			ctx.Log.Warn("17/6 竿不属于当前玩家，已忽略", "竿", shortGUID(rodGUID))
			return emptyArgsBody(), true
		}
		mask := clampBaitMount(int64(ints[len(ints)-1]))
		// 客户端 17/6 只带一个整数，没有语义名；落库前先记一条。
		ctx.Log.Info("17/6 挂饵方式", "rod", shortGUID(rodGUID), "mask", mask, "guids", len(guids), "ints", len(ints))
		_ = srv.DB.UpsertRodSetting(cctx, rodGUID, baitMountSettingKey, strconv.FormatInt(mask, 10))
		if err := srv.applyRigBaitMount(cctx, rodGUID, mask); err != nil {
			ctx.Log.Warn("写入挂饵方式失败", "rod", shortGUID(rodGUID), "mask", mask, "err", err)
		}
	}
	body, err := proto.EncodeValue(srv.buildRigSnapshotFull(cctx, ctx.Sess.Userid), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// hLureSetComp 处理 15/1：[容器, 父 GUID, 容器, 物品 GUID, int]。
// 尾部 int 是 0 基槽位下标（客户端 dump：agfonbnkeoh.dihplofkffm 按
// 数组 Length 循环 new ogilnngmlnp(父, i)，i 即下标；发送端
// bbpmdcodcee.hbckkobipmd 把它作为最后一个参数）。旧实现读 ints[1]
// ——那是容器枚举，永远解析不中，多槽拟饵只能换活动钩 0。
// 返回全量快照；钩的列表归属回包后用 4/21+4/22 重建。
func hLureSetComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 2 {
		return emptyArgsBody(), true
	}
	extra := int64(0)
	if len(ints) > 0 {
		extra = int64(ints[len(ints)-1])
	}
	ctx.Log.Info("15/1 拟饵换钩请求", "lure", shortGUID(guids[0]), "hook", shortGUID(guids[1]), "ints", ints)
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	res := srv.rigSetComponent(cctx, ctx.Sess.Userid, guids[0], 0, guids[1], extra,
		rigSetOpts{ParentType: familyLure, EnforceCategory: true, SplitStack: true})
	if res.Err != nil {
		return replyMountFailure(ctx)
	}
	// 三段增量响应（与 17/2 装配件同构）：f0=新装钩树+出厂钩退包新物品，
	// f1=拟饵/退回旧钩树。全量快照会把同 guid 树放进 f0 新增段，客户端
	// 面板与背包都不按预期刷新（rigops.go 13/1 教训）。
	var snap *proto.Value
	if res.hasMaterials() {
		snap = buildRigSnapshot800(res.AddedTrees, res.UpdatedTrees, res.RemovedGUIDs)
	} else {
		snap = srv.buildRigSnapshotFull(cctx, ctx.Sess.Userid)
	}
	body, err := proto.EncodeValue(snap, ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueSplitSourceRefresh(ctx, res)
	srv.queueReleasedStackRefresh(ctx, res.Released)
	// 被替换的玩家钩（带物品行）从拟饵挪回背包：f1 更新段不重建列表
	// 归属，补一次 4/21+4/22。新装钩由响应 f0 完成归属重建、出厂钩退包
	// 是新 guid 走 f0——这两者绝不能推送：重加新装钩会让客户端把它挂回
	// 背包（v4 实测），清合成 GUID 会让注册表查不到重物化的钩。
	if res.ReplacedGUID != "" {
		for _, t := range res.UpdatedTrees {
			if treeRootGUID(t) == res.ReplacedGUID {
				srv.queueStackRefresh(ctx, []string{res.ReplacedGUID}, []*proto.Value{t})
				break
			}
		}
	}
	return body, true
}

// hLureRemoveComp 处理 15/2：[容器, 父 GUID, 槽位品类, 物品 GUID, int]。
// 槽位品类取第二个整数；返回全量快照。
func hLureRemoveComp(ctx *Ctx) ([]byte, bool) {
	return hRigRemoveCompFamily(ctx, false)
}

// hReelSetComp 处理 16/1：[容器, 父 GUID, 容器, 物品 GUID]，不带槽位。
func hReelSetComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, _ := rigCompArgs(ctx.Tree)
	if len(guids) < 2 {
		return emptyArgsBody(), true
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	res := srv.rigSetComponent(cctx, ctx.Sess.Userid, guids[0], 0, guids[1], 0,
		rigSetOpts{ParentType: familyReel, EnforceCategory: true, SplitStack: true})
	if res.Err != nil {
		return replyMountFailure(ctx)
	}
	body, err := proto.EncodeValue(srv.buildRigSnapshotFull(cctx, ctx.Sess.Userid), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	srv.queueSplitSourceRefresh(ctx, res)
	srv.queueReleasedStackRefresh(ctx, res.Released)
	// 全量快照把竿树放进 f0 新增段，客户端不据此重建竿建模：电轮换成
	// 普通轮后客户端仍停在电动模式，必须收起再取竿（17/7 重建 158）才
	// 清掉（实机：其它轮换电轮实时生效，反向不生效）。与 17/3 拆轮同因
	// 同修法（见 hRodRemoveComp），回包后补推版本戳更大的 4/22 竿树。
	if res != nil && !res.Rejected && res.MountedGUID != "" {
		srv.pushRodModelRefresh(ctx, guids[0])
	}
	return body, true
}

// hReelRemoveComp 处理 16/2：[容器, 父 GUID, 槽位品类, 物品 GUID]。
func hReelRemoveComp(ctx *Ctx) ([]byte, bool) {
	return hRigRemoveCompFamily(ctx, true)
}

// hRigRemoveCompFamily 供 15/2 和 16/2 共用，读取第二个整数作为槽位品类。
// refreshRodModel 为 true 时（16/2 拆轮）回包后补推竿树：客户端竿建模
// 不随 800 快照重建，拆轮后模型把轮留在竿上（见 hRodRemoveComp）。
func hRigRemoveCompFamily(ctx *Ctx, refreshRodModel bool) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, ints := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		ctx.Log.Warn("17/3 guid 不足", "guids", len(guids), "body", hexHead(ctx.Body, 64))
		return emptyArgsBody(), true
	}
	slot := int64(0)
	if len(ints) > 1 {
		slot = int64(ints[1])
	}
	// 请求带物品 GUID 时按 GUID 精确拆（15/2 换钩/拆钩必须拆指定那颗），
	// 不带 GUID 时退回按槽位拆第一件。
	itemGUID := ""
	if len(guids) > 1 {
		itemGUID = guids[1]
	}
	extra := int64(0)
	if len(ints) > 2 {
		extra = int64(ints[2])
	}
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	results, err := srv.detachRig(cctx, ctx.Sess.Userid, guids[0], rigDetachRequest{slot: slot, guid: itemGUID, extra: extra})
	if err != nil {
		ctx.Log.Warn("拆卸失败", "parent", shortGUID(guids[0]), "err", err)
		return replyMountFailure(ctx)
	}
	var res *rigDetachResult
	if len(results) > 0 {
		res = results[0]
	}
	// 16/2 拆轮：快照只更新物品数据，竿建模不重建，模型会把轮留在竿上。
	// 真实拆下一件后补推 4/22 竿树（17/3 同因同修法）。
	if refreshRodModel && res != nil {
		srv.pushRodModelRefresh(ctx, guids[0])
	}
	// 拟饵拆钩走三段增量（与 17/3 同构）：f1=拟饵+退回钩树刷新详情面板
	// 与背包；f0=出厂钩退包的新物品；f2 为空（退回不删除）。全量快照的
	// 同 guid f0 段不刷新客户端；对正展示中的拟饵发 4/21 移除则会把
	// 详情页弹回背包界面（2026-11-09 两轮实机验证）。
	var snap *proto.Value
	if res != nil && isLureGUID(cctx, srv, guids[0]) {
		detachTrees := srv.lureDetachTrees(cctx, guids[0], res)
		var added []*proto.Value
		if res.RefundTree != nil {
			added = append(added, res.RefundTree)
		}
		snap = buildRigSnapshot800(added, detachTrees, res.removedGUIDs())
		body, err := proto.EncodeValue(snap, ctx.Sess.Table())
		if err != nil {
			return nil, false
		}
		// 仅当被拆的是玩家钩（带物品行、ReturnedTree 非空）时补 4/21+4/22
		// 重进背包列表——f1 更新段不重建列表归属。拟饵树、出厂钩合成 GUID、
		// 退包新实例一律不推：拟饵重加会弹掉详情页、清合成 GUID 会让注册
		// 表查不到重物化的钩（v1/v4 两轮实测）。
		if res.ReturnedTree != nil && res.CompGUID != "" {
			srv.queueStackRefresh(ctx, []string{res.CompGUID}, []*proto.Value{res.ReturnedTree})
		}
		return body, true
	}
	body, err := proto.EncodeValue(srv.buildRigSnapshotFull(cctx, ctx.Sess.Userid), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	return body, true
}

// treeRootGUID 提取树根对象的 GUID 字段；读不出返回空串。
func treeRootGUID(t *proto.Value) string {
	if t == nil || t.Kind != proto.KindObj {
		return ""
	}
	if i := fieldIdxByCS(t.Class, csGUID); i >= 0 && i < len(t.Fields) && t.Fields[i].Hex != "" {
		return t.Fields[i].Hex
	}
	return ""
}

// isLureGUID 判断 guid 是否为拟饵实例（读不到或非拟饵返回 false）。
func isLureGUID(ctx context.Context, srv *Server, guid string) bool {
	row, err := srv.DB.GetItemByGUID(ctx, guid)
	return err == nil && isLureRow(row)
}

// lureTreeByGUID 重新读取拟饵实例的完整树；读不到返回 nil。
func (s *Server) lureTreeByGUID(ctx context.Context, guid string) *proto.Value {
	row, err := s.DB.GetItemByGUID(ctx, guid)
	if err != nil || row == nil {
		return nil
	}
	t, err := s.itemTree(ctx, row)
	if err != nil {
		return nil
	}
	return t
}

// lureDetachTrees 组装 15/2 拟饵拆钩响应的 f1 更新段：退回钩树 + 拟饵树。
func (s *Server) lureDetachTrees(ctx context.Context, lureGUID string, res *rigDetachResult) []*proto.Value {
	updated := res.trees()
	if t := s.lureTreeByGUID(ctx, lureGUID); t != nil {
		updated = append(updated, t)
	}
	return updated
}

// hHanditemSetComp 处理 13/1：[容器, 父 GUID, 容器, 物品 GUID]。
// 缺省只装一发，其余留背包，抛后自动补填；handitem_load_one=0 回退整堆装填。
// 该命令无需客户端回包，
// 物品变化通过 4/22 和 4/21 推送；响应仍保留完整增量结构。
func hHanditemSetComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, _ := rigCompArgs(ctx.Tree)
	if len(guids) < 2 {
		return srv.rigFullSnapshotBody(ctx), true
	}
	parentGUID, itemGUID := guids[0], guids[1]
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	res := srv.rigSetComponent(cctx, ctx.Sess.Userid, parentGUID, 0, itemGUID, 0,
		rigSetOpts{ParentType: familyHanditem, EnforceCategory: true,
			SplitStack: false, HanditemFullStack: true})
	if res.Err != nil {
		return replyMountFailure(ctx)
	}
	if res.hasMaterials() {
		srv.pushHanditemInventory(ctx, res, itemGUID)
		refresh := srv.tunableF("handitem_switch_refresh", 1) != 0
		if refresh {
			srv.queueReleasedStackRefresh(ctx, res.Released)
		}
		// 返回三段增量：f0 新子实例，f1 来源堆和父对象，f2 移除项。
		// 不能返回全量快照。
		snap := buildRigSnapshot800(res.AddedTrees, res.UpdatedTrees, res.RemovedGUIDs)
		// 客户端只在创建时建立父子归属，同 guid 的数量更新会被忽略：被替换
		// 下来的旧弹药只作为 f1 更新回传时，弹药格里仍留着它（2026-11-07 实测
		// 连装两袋后格子里出现两份、切换看起来无效）。回包后用 4/21 移除 +
		// 4/22 重加把它真正落回背包；tunable handitem_switch_refresh 缺省开。
		if res.ReplacedToBackpack != "" && refresh {
			if prev, perr := srv.DB.GetItemByGUID(cctx, res.ReplacedToBackpack); perr == nil && prev != nil {
				if t, terr := srv.itemTree(cctx, prev); terr == nil {
					srv.queueStackRefresh(ctx, []string{res.ReplacedToBackpack}, []*proto.Value{t})
					srv.log.Info("13/1 替换旧弹药：回包后移除+重加", "old", shortGUID(res.ReplacedToBackpack),
						"parent", shortGUID(parentGUID))
				}
			}
		}
		body, err := proto.EncodeValue(snap, ctx.Sess.Table())
		if err != nil {
			return nil, false
		}
		return body, true
	}
	return srv.rigFullSnapshotBody(ctx), true
}

// pushHanditemInventory 将挂载产生的物品变化通过 4/22 和 4/21 推送。
// 替换组件时来源堆已在 updated_trees 中；首次装填需要显式读取一次，
// 来源堆已删除时自动跳过。
func (s *Server) pushHanditemInventory(ctx *Ctx, res *rigSetResult, sourceGUID string) {
	add := res.AddedTrees
	upd := res.UpdatedTrees
	rem := res.RemovedGUIDs
	if sourceGUID != "" {
		pushCtx, cancelPush := ctx.Sess.newPushContext()
		defer cancelPush()
		if src, err := s.DB.GetItemByGUID(pushCtx, sourceGUID); err == nil && src != nil {
			pushCtx, cancelPush := ctx.Sess.newPushContext()
			defer cancelPush()
			if t, terr := s.itemTree(pushCtx, src); terr == nil {
				upd = append(append([]*proto.Value{}, upd...), t)
			}
		}
	}
	if len(add)+len(upd) > 0 {
		items := append(append([]*proto.Value{}, add...), upd...)
		ctx.Sess.Push(4, 22, proto.Args(proto.S("61"), items...))
	}
	if len(rem) > 0 {
		ctx.Sess.Push(4, 21, proto.Args(proto.S("524"), proto.GuidArr(rem)))
	}
	ctx.Log.Info("13/1 推背包增量", "added", len(add), "updated", len(upd), "removed", len(rem))
}

// hHanditemRemoveComp 处理 13/2：[容器, 父 GUID, 物品 GUID]。
// 请求不含槽位，按物品 GUID 反查槽位；返回全量快照。
func hHanditemRemoveComp(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, _ := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		return emptyArgsBody(), true
	}
	itemGUID := ""
	if len(guids) > 1 {
		itemGUID = guids[1]
	}
	return srv.detachHanditem(ctx, guids[0], rigDetachRequest{guid: itemGUID})
}

// hHanditemRemoveAll 处理 13/3，返回全量快照。
func hHanditemRemoveAll(ctx *Ctx) ([]byte, bool) {
	srv := ctx.Sess.Srv
	if !srv.requireDB(ctx) {
		return nil, false
	}
	guids, _ := rigCompArgs(ctx.Tree)
	if len(guids) < 1 {
		return emptyArgsBody(), true
	}
	return srv.detachHanditem(ctx, guids[0], rigDetachRequest{all: true})
}

func (s *Server) detachHanditem(ctx *Ctx, parent string, req rigDetachRequest) ([]byte, bool) {
	cctx, cancel := ctx.Sess.newPushContext()
	defer cancel()
	results, err := s.detachRig(cctx, ctx.Sess.Userid, parent, req)
	if err != nil {
		ctx.Log.Warn("拆卸失败", "parent", shortGUID(parent), "err", err)
		return replyMountFailure(ctx)
	}
	body, err := proto.EncodeValue(s.buildRigSnapshotFull(cctx, ctx.Sess.Userid, results...), ctx.Sess.Table())
	if err != nil {
		return nil, false
	}
	s.queueSourceStackRefresh(ctx, results...)
	return body, true
}

// rigFullSnapshotBody 返回全量快照；编码失败时返回空 args。
func (s *Server) rigFullSnapshotBody(ctx *Ctx) []byte {
	pushCtx, cancelPush := ctx.Sess.newPushContext()
	snap := s.buildRigSnapshotFull(pushCtx, ctx.Sess.Userid)
	cancelPush()
	body, err := proto.EncodeValue(snap, ctx.Sess.Table())
	if err != nil {
		return emptyArgsBody()
	}
	return body
}

// hexHead 返回字节切片前 n 字节的十六进制文本。
func hexHead(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return fmt.Sprintf("%x", b)
}

// baitSlotCount 返回补饵记录要遍历的饵位数量。
func baitSlotCount(rigType int64) int {
	return max(2, len(slotIndicesFor(rigType, catHook)))
}

// baitSlotCountIn 是 baitSlotCount 的运行时版本：饵位数量必须覆盖实际钩位，
// 否则钩序号大于 1 的钩上断饵后，rebait:<钩序号> 记录永远读不到、补不上饵。
func baitSlotCountIn(rigType int64, comps map[int64]rigComp) int {
	return max(2, hookPositionsIn(rigType, comps))
}

// hookPositionsFor 返回钓组模板声明的钩位数量。
//
// 只数 catHook 槽位。拟饵族（catLure=17）在同一品类下同时承载“亮片”和
// “基本吸引成分/钓钩吸引成分/鱼片”这些挂件，海钓铁板族因此有 300+325+
// 326+327 多个拟饵槽位，但钩位始终只有一个。把拟饵槽位数并进来会把单钩
// 铁板竿误判成多钩：挂饵分组被拆碎，判鱼时每组各选一次。
//
// 这是静态上限；运行时钩位数见 hookPositionsIn。
func hookPositionsFor(rigType int64) int {
	n := len(slotIndicesFor(rigType, catHook))
	if n < 1 {
		return 1
	}
	return n
}

// hookPositionsIn 返回运行时钩位数：模板声明数与 f5 实际已装钩组件的较大者。
//
// 海钓倒钓臂展开后，客户端会往 f5 里装 250/1001/1005/1009 多条 catHook
// 组件（logs/gameserver.log 2026-11-09 10:26:54–10:28:59 实测四条共存）。
// 服务端没有单独的“倒钓臂已展开”开关事件：钩组件本身就是运行时状态，
// 因此钩位数只能按实际组件数取，不能只看 rigSlotTemplates（rig 50/51
// 模板只声明 250 一个钩位）。只看模板会把多钩当单钩：所有饵并进第一枚钩，
// 其余钩永远不判鱼、不吃饵、断件也不算。
//
// 取较大者是为了兼容模板已声明多钩位的钓组（如 rig 59 的 250/251/252）：
// 钩还没装满时不能因为实际少了几条就把上限缩小。
func hookPositionsIn(rigType int64, comps map[int64]rigComp) int {
	n := hookPositionsFor(rigType)
	if k := len(rigCompKeysOfCategory(comps, catHook)); k > n {
		return k
	}
	return n
}
