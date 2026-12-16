package gameserver

import (
	"context"
	"fmt"
	"math"
	"math/rand"
	"slices"
	"strings"
	"sync"
	"time"

	"rf4server/internal/ecology/baitfirst"
	"rf4server/internal/i18n"
	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// 钓鱼状态、判鱼、咬钩调度和 14/14 推送。

// FishState 保存玩家单根竿的钓鱼状态，重连后继续使用。
type FishState struct {
	mu          fishStateMutex
	finishMu    sync.Mutex
	GearGuid    string
	RigType     int64 // jppmjnahbpo 钓组种类（on_cast 记录；路亚族单独节奏）
	Loc         string
	Spot        uint64
	DepthCM     int64 // 玩家设钓深（17/12 记入；14/1 的 158.f2 透传用）
	ReelSetting int64 // 17/15 收线速度档（路亚族）；摩擦档位见 rod_setting.reel_drag_setting
	// reelWear 是本竿搏鱼期间的渔轮磨损账（泄力打滑 + 锁轮过载）。仅进程内，
	// 落库后清零；口径见 specs/changes/reel-friction-life-model/spec.md。
	reelWear   fightReelWear
	CastActive bool
	CastM      float64 // 本杆 14/2 上报的实际落点距离（米），不是钓具理论最大值
	// PVAReady 是「本杆入水确实消耗掉一份 PVA 棒（品类 30）」的标记，
	// 上鱼事件按它判定成就 210。它与 CastTs 一起随钓鱼快照落库，重启后仍
	// 对应同一杆；新抛投由 resetCast 清零，再由本杆入水扣料重写。
	PVAReady bool
	InWater  bool
	NeedBite bool
	PosX     float64
	PosZ     float64
	HasPos   bool
	// PosSessionID / PosLevel 标记 3/9 位置来自哪次会话、哪张地图；仅进程内，
	// 不进入钓鱼快照，避免重连或换图后把旧坐标当成当前位置。
	PosSessionID uint64
	PosLevel     string
	CastPosX     float64
	CastPosZ     float64
	HasCastPos   bool
	// BoatUntil 是船票租用有效的截止 unix，3/7 验票上船时写入。0 表示本次会话
	// 还没有上船证据，判鱼对“已上船”条件保持中性。
	BoatUntil int64
	// BoatBoardAt / BoatOffAt 是客户端 3/10 boat_use 上报的上船、下船 unix。
	// 3/10 只差请求体尾字节，已用实机样本对位（0x0e 上船、0x0f 下船）。
	BoatBoardAt    int64
	BoatOffAt      int64
	CastTs         time.Time
	FallTs         time.Time
	FallSeen       bool
	RigSettled     bool
	TickSeen       bool
	TickSeq        uint64  // 14/7 f14 客户端 tick 序号（诊断/恢复）
	LastAnim       uint32  // 14/7 f5 上一次的动画位（仅在变更时打日志）
	LureMotionMask uint32  // 14/7 f5 原始拟饵运动位，保留给完整状态映射
	LureAction     string  // 已识别的运动状态；未知时为空
	LureLayer      float64 // 0=水面，1=水底；路亚实时水层
	LureDive       float64 // 仅进程内：当前拟饵名义泳层（loadLureAttributes 的 DiveDepth），0=未知；钳制运动推导值并作抛竿种子
	LureDepthCM    int64   // 14/7 f1 实测绝对饵深（cm），0=未知；每帧覆盖，新一杆清零
	CatchDepthCM   int64   // 本杆海钓渔获深度，独立于路亚运动位回退，供咬钩快照使用
	LureType       string  // 仅进程内：当前拟饵类型名（loadLureAttributes 的 Type，如 jerkbait/pilker），pace 复合分用；随 14/1 播种，换饵不刷新（与 PaceScore 同口径）
	LureStateAt    time.Time
	LureLayerAt    time.Time
	// LureTelemetryLogAt 仅进程内：14/7 实测坐标（f1/f10）调试日志的独立节流戳。
	// 不能复用 LureLayerAt——深度证据帧每帧都会刷新它，1.5s 窗口永远打不开，
	// 自然下沉（f5 恒 0）时就会只剩首帧一条坐标日志。
	LureTelemetryLogAt time.Time
	LurePulseAt        time.Time
	LurePulseCount     int
	LureToggleAt       time.Time
	LureToggleCount    int

	// Marine* 是海钓 50~60 的水层状态机（marine_layer_enabled，默认关）。
	// MarineLayer 0=水面，0.93=贴底活动层；仅进程内，不持久化。
	MarineLayerSeen      bool
	MarineState          int
	MarineLayer          float64
	MarineLayerStart     float64
	MarineLayerBottom    float64
	MarineDescentSeconds float64
	DescentStartAt       time.Time
	DescentStartLayer    float64
	BottomReachedAt      time.Time
	BottomLeftAt         time.Time
	LastBottomBitAt      time.Time
	MarineUniformSince   time.Time
	MarineLayerAt        time.Time
	MarineLastAnim       uint32
	MarineDescentClean   bool
	BottomCycle          int

	PushSent bool
	pushing  *RolledFish // 仅进程内：防止同一尾鱼并发重推
	Hooked   bool
	Resolved bool
	Pending  *RolledFish
	// Extra 是本杆多钩钓组上已咬钩、等待接管搏斗的额外鱼。
	// 每条已各自推过 14/14 并绑定自己的钩位（HookGUID），按先后顺序结算。
	// 仅进程内状态：它们是尚未结算的在途鱼，进程重启即丢，不产生错误渔获。
	Extra []*RolledFish
	// HoldMulti 表示本杆主鱼已结算、但 Extra 里还有鱼没处理：
	// 此时钓组仍视为在水中，下一条由 14/5 / 14/6 提升，玩家不必重新抛竿。
	HoldMulti bool
	// Batch 是 14/4 收竿时已一并结算、等玩家同一次 14/5/14/6 决定的其余鱼。
	//
	// 客户端把 14/4 当作"本杆结束"：收竿后立刻回到手持状态并开始下一次抛投
	// （实机 2026-11-13 15:40:29 收竿、15:40:31 就发 14/1 算抛距），所以逐条
	// 接管搏斗永远接不上。本杆其余鱼只能在收竿时一起结算，入护/放生跟着玩家
	// 对主鱼的同一次选择走。
	Batch          []*RolledFish
	biteTimer      *time.Timer
	pendingTimer   *time.Timer
	castGeneration uint64
	biteTicket     uint64
	pendingTicket  uint64
	PendingRepush  int           // 14/12 f0=3/5/6 连续拒收鱼实体时的重推次数
	EmptyStreak    int           // 连续空轮计数（保底杂口 bite_gate_pity_rounds 用；出鱼即清零，不持久化）
	BiteAt         time.Time     // 原定咬钩绝对时刻；硬重启后据此恢复 timer
	Keepnet        []*RolledFish // 回退缓存（DB 权威）
	Bait           string
	LastSkill      int64       // 本次钓鱼大类（1 浮钓 / 2 纺车）
	Armed          *RolledFish // GM 武装"下一杆必上"（唯一绕过重量上限的路径）
	Bonus          fishingSkillBonus
	persist        fishPersistMeta

	// LureVoid 表示本杆的路亚已经没有下一口了：抛投时掷空了，或者这一杆
	// 已经出过一条鱼。此后不再排咬钩，必须收线重抛（lure_cast_hit_percent
	// 的"一杆一口"）。只对淡水索饵族生效，仅进程内，不进持久化快照。
	LureVoid bool
	// LureWorkAt 是本杆路亚"开始操竿"的时刻（第一次出现 0x400 收线位）。
	// 官方是收线后才给口、静置不派鱼，等待时间因此从收线那一刻算起，
	// 而不是从抛投算起。零值表示还没开始收线。仅进程内，不进持久化快照。
	LureWorkAt time.Time
	// LureTickAt 是最近一帧 14/7 钓组动画上报的到达时刻。玩家松手后客户端会
	// 停发 14/7，LureMotionMask 就冻结在最后一帧（可能是 0x400），单看掩码
	// 会把"已经收手"误判成"仍在操竿"，故操竿判定还要看这一帧够不够新。
	// 只对淡水索饵族生效，仅进程内，不进持久化快照。
	LureTickAt time.Time

	// pace 是饵效控速（bite_pace_enabled，默认关）的一杆因子：对口分、延迟
	// 乘数、底层杆/路亚轮判定概率、打窝压缩。仅进程内：重启后 PaceKnown=false，
	// timer 触发前由 ensurePaceState 惰性重算。语义见 specs/changes/bite-pace/spec.md。
	PaceScore    float64
	PaceFactor   float64
	PaceProb     float64
	PaceLureProb float64
	PaceGround   float64
	PaceTier     int
	PaceKnown    bool
	// PaceLureGroups 仅进程内：路亚族每个钩位的（饵分, 主导拟饵类型）快照。
	// 吸引成分（lureType 17）不参与；每钩独立算复合分取最好。重启恢复时
	// PaceKnown=false，timer 触发前由 ensurePaceState 重算。
	PaceLureGroups []paceLureGroup
	// PaceRearmAt 是上次「动作改善重排」的时刻（2 秒防抖），仅进程内。
	PaceRearmAt time.Time

	// 生态发鱼：排 timer 时预抽的鱼种、空轮标记与三档/路亚检查点。
	// 仅进程内；generation 与本次抛竿一致才生效。
	BaitFirstSpecies     string
	BaitFirstFactor      float64
	BaitFirstGeneration  uint64
	BaitFirstEmpty       bool
	BaitFirstRerollStage int
	BaitFirstRerollBase  time.Time
	// 三档各自已抽次数。每档按自身上限独立走周期：第 n 次到期 = 基准 + n×该档上限，
	// 单档轮空只推进自己，互不干涉，任一档抽中即结束本竿等待。
	BaitFirstTierTries  [3]uint32
	BaitFirstLureReroll bool

	hookedChatFishGUID string // 仅进程内：同一尾鱼的确认与拒收重推共用播报标记。
	// 仅进程内：停摆巡检让出的最近一次记录（原因 + 时刻），只用于日志节流：
	// 轮损 / 钩上无饵的竿会一直在水里躺着，不节流就会每 2 秒刷一行 WARN。
	watchdogSkipAt     time.Time
	watchdogSkipReason string
	// 仅进程内：耐力播报的节流时间与鱼标识，不进持久化快照。
	lastStaminaReportAt time.Time
	lastStaminaFishGUID string
	// 仅进程内：耐力播报开关的缓存。14/8 搏鱼期约 2 秒一帧，开关落 kv，
	// 不缓存就等于每个搏鱼玩家每 2 秒一次单行查询；菜单改设置时清掉重读。
	staminaFlagCached bool
	staminaFlagOn     bool
	// 仅进程内：满红不爆开关的缓存，理由同上（超载积分每帧都要读它）。
	overloadFlagCached bool
	overloadFlagOn     bool
	// 仅进程内：咬断线组的冲刺窗口状态。biteOffLastStamina 是上一条 14/8 的
	// 鱼剩余体力，降幅 > 0 说明这尾鱼在挣扎（见 bite_off.go 顶部说明）；
	// biteOffRollAt 是上次掷骰的时刻，用来限制冲刺判定频率。
	biteOffSeen        bool
	biteOffLastStamina float64
	biteOffRollAt      time.Time
	// biteOffFishGUID 记录上面这份基线属于哪一尾鱼：换鱼必须整体重置，
	// 否则新鱼会继承上一尾鱼的掷骰时刻与体力基准。
	biteOffFishGUID string
	// biteOffDropAccum 是距上次掷骰累计的体力降幅，不是单帧降幅。
	biteOffDropAccum float64
}

// effectiveBaitDepthCMLocked 返回当前有效饵深。手杆从落水开始按固定
// 下沉速度接近调漂深度，到底后保持；底层杆由 rigType 直接锁定底层。
func (st *FishState) effectiveBaitDepthCMLocked(now time.Time) int64 {
	if st == nil {
		return 0
	}
	if rigTypeLureFamily[st.RigType] {
		// 14/7 f10 是当帧钩位的水深，不是整片水域常量；14/7 处理器当场用
		// f1 算出绝对饵深存 LureDepthCM，这里只消费结果，不存 f10 本身。
		if st.LureDepthCM > 0 {
			return st.LureDepthCM
		}
		// 无 f1 证据时退回旧口径：相对水层 × 5m 模型上限，或名义泳层。
		if st.LureLayer > 0 {
			return int64(math.Round(normalizeWaterLayer(st.LureLayer) * 500))
		}
		if st.LureDive > 0 {
			return int64(math.Round(normalizeWaterLayer(st.LureDive) * 500))
		}
		return 250
	}
	target := st.DepthCM
	if target <= 0 {
		target = 300
	}
	start := st.FallTs
	if start.IsZero() {
		start = st.CastTs
	}
	if start.IsZero() {
		return target
	}
	elapsed := now.Sub(start).Seconds()
	if elapsed <= 0 {
		return 0
	}
	depth := int64(math.Round(elapsed * 25)) // 约 0.25 m/s
	if depth > target {
		depth = target
	}
	if depth < 0 {
		depth = 0
	}
	return depth
}

// marineCatchDepthCMLocked 返回海钓渔获的绝对深度：14/7 f1 实测优先，17/12
// 设置值只做无实测时的兜底。非海钓保持调用方传入的原口径。调用方需持有 st.mu。
func marineCatchDepthCMLocked(st *FishState, fallbackCM int64) int64 {
	if st == nil || !marineRigType(st.RigType) {
		return fallbackCM
	}
	if st.CatchDepthCM > 0 {
		return st.CatchDepthCM
	}
	if st.LureDepthCM > 0 {
		return st.LureDepthCM
	}
	if st.DepthCM > 0 {
		return st.DepthCM
	}
	return fallbackCM
}

func (st *FishState) recordLurePulseLocked(now time.Time) {
	if st.LurePulseAt.IsZero() || now.Sub(st.LurePulseAt) > 1500*time.Millisecond {
		st.LurePulseCount = 0
	}
	st.LurePulseAt = now
	st.LurePulseCount++
	st.updateLureActionLocked(now, st.LureMotionMask, st.LureMotionMask)
}

// updateLureActionLocked 优先采用客户端已经算好的 kRigAnimationType_* 位；
// 14/9 右键脉冲用于补齐客户端未放进 14/7 的短抽动作。
func (st *FishState) updateLureActionLocked(now time.Time, previousMask, mask uint32) {
	moving := mask&0x400 != 0
	prevMoving := previousMask&0x400 != 0
	if moving != prevMoving && moving {
		if st.LureToggleAt.IsZero() || now.Sub(st.LureToggleAt) > 6*time.Second {
			st.LureToggleCount = 0
		}
		st.LureToggleAt = now
		st.LureToggleCount++
	}
	pulseRecent := !st.LurePulseAt.IsZero() && now.Sub(st.LurePulseAt) <= 1500*time.Millisecond
	previousAction := st.LureAction
	action := classifyLureMotion(mask)
	if action == "steady" || action == "speed_up" {
		action = ""
	}
	if action == "jig" && st.RigType >= 50 && st.RigType <= 60 {
		action = "marine_jig"
	}
	switch {
	case action != "":
		st.LureAction = action
	case pulseRecent && st.LurePulseCount >= 3:
		st.LureAction = "hard_twitch"
	case pulseRecent && st.LurePulseCount == 2:
		st.LureAction = "jerk"
	case pulseRecent:
		st.LureAction = "twitch"
	case moving && st.LureToggleCount >= 3:
		st.LureAction = "stop_go"
	case moving:
		st.LureAction = "steady"
	default:
		st.LureAction = ""
	}
	if st.LureAction != previousAction {
		st.LureStateAt = now
	}
}

type fishingTimerTicket struct{ generation, sequence uint64 }

// markBoardLocked 记录玩家上船到何时（取船票租用到期时间）。调用方需持有 st.mu。
func (st *FishState) markBoardLocked(unix int64) {
	st.BoatUntil = unix
}

// markBoatClientEventLocked 记录客户端 3/10 boat_use 上报的上船或下船时刻。
// 调用方需持有 st.mu。下船只翻转“是否在船上”，不动船票租期：租期没结束前玩家
// 可以回船上（3/7 会复用同一张票），下一次上船上报会把状态重新置为在船上。
func (st *FishState) markBoatClientEventLocked(nowUnix int64, board bool) {
	if board {
		st.BoatBoardAt = nowUnix
		return
	}
	st.BoatOffAt = nowUnix
}

// onBoatLocked 判断当前是否还在船上。调用方需持有 st.mu。
// known=false 表示本次会话没见过上船流程，调用方不该据此封鱼。
// 优先级：客户端 3/10 实时上报 > 3/7 验票租期。租期已过时即便没收到下船上报
// 也判不在船上（原版此时会把玩家从船上送回岸）。
func (st *FishState) onBoatLocked(nowUnix int64) (on, known bool) {
	if st.BoatUntil == 0 && st.BoatBoardAt == 0 && st.BoatOffAt == 0 {
		return false, false
	}
	if st.BoatUntil > 0 && st.BoatUntil <= nowUnix {
		return false, true
	}
	if st.BoatOffAt > st.BoatBoardAt {
		return false, true
	}
	return true, true
}

func (st *FishState) cancelBiteTimerLocked() {
	if st.biteTimer != nil {
		st.biteTimer.Stop()
		st.biteTimer = nil
	}
	st.biteTicket++
}

func (st *FishState) cancelPendingTimerLocked() {
	if st.pendingTimer != nil {
		st.pendingTimer.Stop()
		st.pendingTimer = nil
	}
	st.pendingTicket++
}

func (s *Server) armBiteTimerLocked(uid int64, st *FishState, due time.Time) {
	st.cancelBiteTimerLocked()
	st.BiteAt = due
	ticket := fishingTimerTicket{st.castGeneration, st.biteTicket}
	st.biteTimer = time.AfterFunc(time.Until(due), func() { s.onRodBiteTimerTicket(uid, st, ticket) })
}

func (s *Server) armPendingTimerLocked(uid int64, st *FishState, delay time.Duration) {
	st.cancelPendingTimerLocked()
	ticket := fishingTimerTicket{st.castGeneration, st.pendingTicket}
	fish := st.Pending
	st.pendingTimer = time.AfterFunc(delay, func() { s.repushRodPendingTicket(uid, st, ticket, fish) })
}

// maxPendingRepush 限制 14/12 f0=3/5/6 连续拒收鱼实体时的重推次数。
// 超过后放弃这尾鱼，避免每 6 秒无限重发 14/14。
const maxPendingRepush = 2

// RolledFish 待结算/已结算的鱼。
type RolledFish struct {
	GearGUID       string // 发鱼时的原竿；切手持竿不能改变这尾鱼的归属。
	HookGUID       string
	HappyHour      bool
	HappyHourKnown bool
	BaitGUIDs      string
	BaitsKnown     bool
	BaitItem       string  // 本次咬钩实际使用的饵（多钩取选中钩位的真实饵）
	BiteQuality    string  // solid / nibble
	HookHoldP      float64 // 钩型保持率；蓝冠天命鱼固定 1
	LuckProtected  bool    // 蓝冠天命保护
	// HookSpawnMatched 记录本尾鱼在发鱼端是否真的经过了钩型软匹配筛选。
	// 抬竿端的钩型几何惩罚只允许作用在被筛选过的鱼上：档位比例独占发鱼权重
	// 或奖杯保底跳过软匹配时，钩型从未参与筛选，抬竿端不得单边惩罚。
	HookSpawnMatched bool
	HookConfirmed    bool // 本尾鱼已经通过首次中钩确认，后续重放不再抽样/扣饵
	HuntStage        int  // 发鱼时的鱼猎阶段；用于结算保底，不随入护时状态变化
	HuntStageKnown   bool
	HuntLoc          string
	HuntSpot         uint64

	FishGUID   string
	Species    string
	Grade      int64
	WeightG    int64
	LengthM    float64
	XP         int64
	Silver     int64
	LocLevel   string
	LocChannel string  // Chat zone at bite time; persisted with the fish.
	Stamina    float64 // obj27#05 搏鱼体力池；0=按体重和已验证兜底比例计算
	Force      float64 // obj27#08 拉力；0=按体重和已验证比例计算
	NamedID    string  // 被命名鱼
	Name       string
	// DepthCM/OnBoat 是咬钩瞬间的钓深与船只状态，只供资格判定读取；随
	// pending_json 持久化，重启恢复后仍按咬钩时条件判定。
	DepthCM int64
	OnBoat  bool
	// Drift 记录咬钩瞬间钓组是否处于顺流移动（14/7 0x40），同样只供资格判定，
	// 并随 pending_json 持久化。
	Drift bool
	// QualBait 是咬钩瞬间的饵属性快照。天然饵会在 14/11 被 consumeHookedBait
	// 删除，14/4 再按 BaitGUIDs 反查只会得到空值，因此必须在咬钩时快照。
	QualBait qualificationBait
	// CastM / IsNight 同样是咬钩快照：抛投距离取本杆实际落点，夜间按咬钩
	// 时刻判定，避免搏鱼跨过 06:00/19:00 后改用结算时间。
	CastM    float64
	IsNight  bool
	BiteUnix int64 // 精确时段资格使用的咬钩时间，随鱼持久化。
	// ModelVariant 这尾鱼在客户端用的 FishFamily 族名（a_salmon_f2 等）；
	// 空=用鱼种默认族。溜鱼 / 结算弹窗 / 渔护 / 鱼卡共用这一个值。
	ModelVariant string
	// NoEntity 表示客户端明确拒收过这尾鱼的实体（14/12 f0=3/5）。鱼确实咬了钩，
	// 只是客户端画不出来：不再重派，但 14/4 照常结算，不能把渔获一起丢掉。
	NoEntity bool
}

// stateFor 按 uid 取/建状态。
func (s *Server) stateFor(uid int64) *FishState {
	st := s.fishingState(uid)
	s.resumeFishingState(st)
	return st
}

// ---- 钓组动画就位位族 ----
// 0x200 水层静止（浮标）、0x800 底部静止（沉底/Feeder）、0x1000 水面静止。
const rigAnimSettledMask = 0x200 | 0x800 | 0x1000

// rigAnimInWaterMask 是“钓组在水中”的基础位族：0x200=MotionlessInWaterColumn、
// 0x400=UniformMotion（收线运动，动态标签）、0x800=MotionlessOnBottom、
// 0x1000=MotionlessOnWaterSurface。朝岸上抛竿不会出现这些位，因此仍能挡住
// “饵落在陆地”。
const rigAnimInWaterMask = 0x200 | 0x400 | 0x800 | 0x1000

// rigAnimDiveBit 是饵/拟饵下沉相位的动画位（0x80000 VerticalDive）。官方抓包
// 2026-11-13：浮钓下沉期上报该位；底钓下沉期实测只有 0x0，它的下沉入水由
// 14/3 证据兜底（见 hFishingFall）。
const rigAnimDiveBit uint32 = 0x80000

// rigAnimLureSinkMask 是路亚族（含海钓铁板 50-54）下沉/底层运动的动画位：
// 0x80000 VerticalDive、0x800000 底上移动（枚举表 DEV 标签实为铁板下沉期的
// 真实动画位）、0x400000 MotionInBottomLayer。官方抓包海钓流（loc12）下沉相位
// 0x800000/0x880000/0x80000 持续 14~26 秒且不含基础位；2026-11-13 实机实测
// 海钓的 14/3 迟至铁板触底才上报（深水下沉 26 秒无口），因此路亚族的下沉期
// 必须由 f5 位本身构成入水证据。
const rigAnimLureSinkMask uint32 = 0x80000 | 0x800000 | 0x400000

// rigAnimInWater 判断 14/7 动画位是否构成“钓组在水中”的证据。
// 基础位族之外：浮钓接受顺流 0x40 与下沉 0x80000（官方抓包浮子流中顺流杆
// 连续上报 0x40/0x2040 达 28~64 秒且不含基础位，官方服照常派鱼；同序列在旧
// 掩码下会卡死 NeedBite）；路亚族接受下沉/底层位（海钓铁板 26 秒下沉期无
// 基础位、14/3 触底才来，淡水路亚下沉同样依赖）。0x0 仍不是证据，挡岸上抛竿。
func rigAnimInWater(anim uint32, rigType int64) bool {
	if anim&rigAnimInWaterMask != 0 {
		return true
	}
	if floatRigTypes[rigType] {
		return anim&(lureMotionDriftBit|rigAnimDiveBit) != 0
	}
	if rigTypeLureFamily[rigType] {
		return anim&rigAnimLureSinkMask != 0
	}
	return false
}

// ---- 咬钩延迟 ----

// PUSH_DELAY_BANDS 四档混合分布（概率, 下限s, 上限s）。
var pushDelayBands = []struct {
	p      float64
	lo, hi float64
}{
	{0.40, 6.0, 10.0},
	{0.40, 10.0, 16.0},
	{0.15, 16.0, 24.0},
	{0.05, 24.0, 35.0},
}

// officialPushDelaySamples 是咬钩延迟样本。运行时过滤低于 6 秒的值，
// 与 14/3 的落水立漂保护一致。
var officialPushDelaySamples = []float64{
	0.52, 1.49, 1.93, 3.48, 3.52, 4.52,
	6.48, 6.7, 7.09, 7.53, 9.51, 9.77, 10.49, 11.53,
	12.1, 12.48, 13.43, 13.5, 17.7, 17.73, 17.79, 21.48,
	21.5, 23.5, 25.35, 25.62, 27.49, 34.47, 38.47, 38.49,
	38.49, 46.6,
}

var officialPushDelayEligible = func() []float64 {
	out := make([]float64, 0, len(officialPushDelaySamples))
	for _, v := range officialPushDelaySamples {
		if v >= 6.0 {
			out = append(out, v)
		}
	}
	return out
}()

func officialPushDelayWith(rng *rand.Rand) float64 {
	if len(officialPushDelayEligible) > 0 {
		if rng == nil {
			return officialPushDelayEligible[rand.Intn(len(officialPushDelayEligible))]
		}
		return officialPushDelayEligible[rng.Intn(len(officialPushDelayEligible))]
	}
	// 数据文件异常时的四档兜底；运行时正常不会走到这里。
	r := rand.Float64()
	if rng != nil {
		r = rng.Float64()
	}
	acc := 0.0
	for _, b := range pushDelayBands {
		acc += b.p
		if r <= acc {
			u := rand.Float64()
			if rng != nil {
				u = rng.Float64()
			}
			v := b.lo + u*(b.hi-b.lo)
			return math.Round(v*100) / 100
		}
	}
	return 10.0
}

func officialPushDelay() float64 { return officialPushDelayWith(nil) }

// biteDelay 依次应用采样、技能加成、范围约束和倍率。
// 路亚使用 1.5~6 秒的短窗，避免 14/14 晚于收线窗口。
func (s *Server) biteDelay(st *FishState, bonuses ...fishingSkillBonus) float64 {
	return s.biteDelayInWeather(st, fishingWeather{}, time.Now(), bonuses...)
}

// biteDelaySettings 是一次咬钩实际使用的参数。全局参数会被水域级 fish_bite_setting 覆盖，
// 延迟采样和落水保护必须共用同一份结果，否则两者会按不同配置工作。
type biteDelaySettings struct {
	fixed    float64
	scale    float64
	maxDelay float64
	lureMax  float64
}

func (s *Server) effectiveBiteDelaySettings(st *FishState) biteDelaySettings {
	cfg := biteDelaySettings{
		fixed:    s.tunableF("bite_delay_fixed", 0),
		scale:    s.tunableF("bite_delay_scale", 1.0),
		maxDelay: s.tunableF("bite_delay_max", 20.0),
		lureMax:  s.tunableF("bite_delay_lure_max", 6.0),
	}
	if st != nil && st.Loc != "" && s.DB != nil {
		biteLoc := st.Loc
		if resolved := s.DB.ResolveStatLoc(s.dbCtx(), biteLoc); resolved != "" {
			biteLoc = resolved
		}
		if setting, err := s.DB.GetFishBiteSetting(s.dbCtx(), biteLoc); err == nil && setting.HasOverride {
			cfg = biteDelaySettings{
				fixed:    setting.BiteDelayFixed,
				scale:    setting.BiteDelayScale,
				maxDelay: setting.BiteDelayMax,
				lureMax:  setting.BiteDelayLureMax,
			}
		}
	}
	return cfg
}

func (s *Server) biteDelayInWeather(st *FishState, weather fishingWeather, now time.Time, bonuses ...fishingSkillBonus) float64 {
	bonus := neutralFishingSkillBonus()
	if len(bonuses) > 0 {
		bonus = bonuses[0]
	}
	cfg := s.effectiveBiteDelaySettings(st)
	if cfg.fixed > 0 {
		return math.Max(0.05, cfg.fixed)
	}
	weatherDelay := s.weatherBiteDelayFactor(st, weather, now)
	// 饵效控速（bite_pace_enabled）只替换非路亚族的采样后处理：乘对口分档位
	// 因子与打窝压缩，按档位等待区间 clamp（好饵默认 6~60s、差饵 20~60s，
	// 海底钓族用海钓窗 3~30s）。路亚族按复合档位（饵分 × 当前动作）取窗：
	// 好档沿用 pace_lure_min/max（默认对齐原版 1.5~6s 收线短窗）并保留
	// bite_delay_lure_max 封顶；中/差档拉长到底钓量级、不再封顶——
	// 「路亚最长等待」在 pace 模式下只管好档。fire 开口率在 rollFishForRig
	// 里按钩位逐组判定（paceHookBiteHits）；等待窗取最好一组。口径见
	// specs/changes/lure-action-pace/spec.md。
	// 调用方需持有 st.mu（查鱼路径的 st 为本地对象，无并发）。
	if st != nil && st.PaceKnown && s.paceEnabled() && !rigTypeLureFamily[st.RigType] {
		return s.paceStandardBiteDelay(officialPushDelay(), weatherDelay, bonus.BiteSpeed,
			st.PaceFactor, st.PaceTier, st.PaceGround, marineRigType(st.RigType), cfg.scale)
	}
	if st != nil && rigTypeLureFamily[st.RigType] {
		lmin, lmax := 1.5, 6.0
		capS := cfg.lureMax
		if st.PaceKnown && s.paceEnabled() {
			combined, _ := st.paceLureCombinedLocked()
			_, _, _, tier := s.paceTierFor(combined)
			lmin, lmax = s.paceLureWindowFor(tier, cfg.lureMax)
			if lmax < lmin {
				lmax = lmin
			}
			if tier < 2 {
				capS = 0 // lureBiteDelay 约定 cap<=0 不封顶
			}
		}
		d := (lmin + rand.Float64()*(lmax-lmin)) * weatherDelay
		return lureBiteDelay(d, bonus.BiteSpeed, capS, cfg.scale)
	}
	d := officialPushDelay() * weatherDelay
	return standardBiteDelay(d, bonus.BiteSpeed, cfg.maxDelay, cfg.scale)
}

// biteFloorDelay 返回落水保护时长。
//
// 浮钓/底钓的基础保护是 6 秒；该值必须跟随 effective bite config，
// 否则把倍率调快后第一轮到点仍会被"落水未满 6 秒"顺延回去，
// 玩家看到的就是固定 6 秒延迟。下限 800ms，避免倍率极小时立刻判鱼。
// 路亚族固定 1.2 秒：拟饵落水即生效，没有"浮标立稳"这一环，也不吃倍率。
func biteFloorDelay(cfg biteDelaySettings, lure bool) time.Duration {
	if cfg.fixed > 0 {
		// fixed 是管理员明确指定的延迟，不能被默认落水保护反向覆盖。
		return time.Duration(math.Max(0.05, cfg.fixed) * float64(time.Second))
	}
	if lure {
		return 1200 * time.Millisecond
	}
	base := 6.0
	if cfg.maxDelay > 0 && cfg.maxDelay < base {
		// 普通竿的上限可能低于默认落水保护；否则 bite_delay_max 永远不会生效。
		base = cfg.maxDelay
	}
	floor := time.Duration(base * float64(time.Second))
	if cfg.scale > 0 {
		scaled := time.Duration(float64(floor) * cfg.scale)
		if scaled < 800*time.Millisecond {
			scaled = 800 * time.Millisecond
		}
		floor = scaled
	}
	return floor
}

func standardBiteDelay(sample, biteSpeed, capS, scale float64) float64 {
	if biteSpeed <= 0 {
		biteSpeed = 1
	}
	d := sample * biteSpeed
	if d < 6.0 {
		d = 6.0
	}
	if capS > 0 && d > capS {
		d = capS
	}
	if scale != 1.0 {
		d *= scale
	}
	return math.Max(0.05, d)
}

func lureBiteDelay(sample, biteSpeed, capS, scale float64) float64 {
	d := math.Max(.8, sample*biteSpeed)
	if capS > 0 && d > capS {
		d = capS
	}
	return math.Max(.8, d*scale)
}

// biteProbabilityForLoc 上鱼概率（默认 1.0 每杆必出）。后台鱼口覆盖优先。
func (s *Server) biteProbabilityForLoc(loc string) float64 {
	p := s.tunableF("bite_probability", 1.0)
	if s.DB != nil && loc != "" {
		biteLoc := loc
		if resolved := s.DB.ResolveStatLoc(s.dbCtx(), biteLoc); resolved != "" {
			biteLoc = resolved
		}
		if setting, err := s.DB.GetFishBiteSetting(s.dbCtx(), biteLoc); err == nil && setting.HasOverride {
			p = setting.BiteProbability
		}
	}
	if p < 0 {
		return 0
	}
	if p > 1 {
		return 1
	}
	return p
}

// ---- 路亚"一杆一口"（lure_cast_hit_percent）----
//
// 路亚是抛一杆等一口：同一次抛投只给一个机会，没口就收线重抛。
// 默认口径下钓组留在水里会无限重排咬钩（见 emptyWeatherBiteLocked 的
// "An empty roll consumes a bite opportunity, not the cast"），一杆于是
// 退化成抛下去就一直在中鱼。
//
// 这里只用一个数表达节奏：抛投时先掷一次"这一杆有没有鱼"，掷中才排咬钩，
// 掷空整杆作废。上鱼率直接写在这个数里，不需要几个系数相乘去猜。
// 默认 0 表示关闭、保持原行为；手竿/浮钓/底钓/海钓不受影响。

// tunableLureCastHitPercent 路亚每杆出鱼率（百分比，0=关闭）。
const tunableLureCastHitPercent = "lure_cast_hit_percent"

// lureCastRate 返回路亚族每杆出鱼率；关闭或非法值返回 0，调用方据此跳过。
// rigTypeLureFamily 含海钓铁板 50~54，那几支有自己的水层开口率模型，
// 套"一杆一口"会改海钓手感，这里一并排除。
func (s *Server) lureCastRate(rigType int64) float64 {
	if !rigTypeLureFamily[rigType] || marineRigType(rigType) {
		return 0
	}
	v := s.tunableF(tunableLureCastHitPercent, 0)
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
		return 0
	}
	if v > 100 {
		v = 100
	}
	return v / 100
}

// rollLureCastLocked 在新抛投时掷一次"这一杆有没有鱼"。
// 返回 false 表示这一杆掷空了：调用方置 LureVoid 并直接结束本杆。
// 未启用（rate<=0）时恒返回 true，保持旧口径。调用方需持有 st.mu。
func (s *Server) rollLureCastLocked(st *FishState) bool {
	rate := s.lureCastRate(st.RigType)
	if rate <= 0 {
		return true
	}
	return rand.Float64() < rate
}

// lureWorking 判断路亚此刻是否真的在"做动作"（收线/抽动/游动）。
// 官方是静置下沉期不派鱼，等 0x400（UniformMotion，客户端"钓组正在移动"位，
// 收线/抽动/拖钓都带上它）出现后 14/14 才到；也就是说要玩家真的在操竿才给口。
// 判定依据的报文见 docs/analysis-inwater-evidence-packet-verification-2026-11-13.md。
func lureWorking(st *FishState) bool {
	if !lureWorkingMask(st.LureMotionMask) {
		return false
	}
	// 掩码是最后一帧 14/7 的值，玩家松手后客户端停发，这一帧会一直留着。
	// 超过 lureTickStale 没收到新帧就认为人已经收手，不再给口。
	return !st.LureTickAt.IsZero() && time.Since(st.LureTickAt) <= lureTickStale
}

// lureTickStale 是 14/7 动画帧的保鲜期。14/7 是每帧上报的钓组动画位，
// 玩家真在收线时帧间隔是亚秒级；一旦收手客户端就停发，掩码冻结在最后一帧，
// 只按掩码判断会一直认为"仍在操竿"。取 3 秒留足偶发丢帧/后台节流的余量，
// 又不至于让冻结的 0x400 长期生效。
const lureTickStale = 3 * time.Second

// lureWorkingMask 是 lureWorking 的动画位版本，供 14/7 处理里直接按本帧位判断。
//
// 抛投入水那一刻客户端会先报 splash(0x20)，下一帧把它并进收线位变成
// 0x420 —— 这一帧带 0x400 但玩家没碰摇杆，只是饵落水后的回摆。入水位
// 一律不算操竿：真操竿的 0x400 不带 splash，且饵的水层已经拉出去。
func lureWorkingMask(mask uint32) bool {
	if mask&0x400 == 0 {
		return false
	}
	return mask&lureMotionEntryBits == 0
}

// lureMotionEntryBits 是抛投入水瞬间客户端附带的姿态位，不代表玩家操竿。
// 0x20=splash：饵落水溅起的回摆，水层停在入水深度。
// 0x8=bottom_contact 不能并入：那是贴底跳底的真实动作。
const lureMotionEntryBits = uint32(0x20)

// lureOneCastMode 返回是否启用了路亚"一杆一口"。
// 只要后台把 lure_cast_hit_percent 设成大于 0（默认 0=关闭），这套规则就打开：
// 抛投时按该百分比掷一次"这杆有没有鱼"，有鱼才排咬钩；没鱼整杆作废必须
// 收线重抛；且一杆最多一条。手竿/浮钓/底钓/海钓（50~60）不受影响。
func (s *Server) lureOneCastMode(rigType int64) bool {
	return s.lureCastRate(rigType) > 0
}

// ensureTunablesLocked 刷新运行参数缓存，同时保留原始字符串与非数值参数。
// 调用方必须持有 s.tunMu。
func (s *Server) ensureTunablesLocked() {
	if s.tunCache != nil && time.Since(s.tunAt) <= 30*time.Second {
		return
	}
	m := map[string]float64{}
	txt := map[string]string{}
	if s.DB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		rows, err := s.DB.SQL.QueryContext(ctx, `SELECT key, value FROM tunables`)
		if err == nil {
			for rows.Next() {
				var k, v string
				if rows.Scan(&k, &v) == nil {
					txt[k] = v
					var f float64
					if jsonFloat(v, &f) == nil {
						m[k] = f
					}
				}
			}
			rows.Close()
		}
		cancel()
	}
	s.tunCache = m
	s.tunText = txt
	s.tunAt = time.Now()
}

// tunableF 运行参数读取（数值，缓存 30s；缺省回退）。
func (s *Server) tunableF(key string, def float64) float64 {
	s.tunMu.Lock()
	defer s.tunMu.Unlock()
	s.ensureTunablesLocked()
	if v, ok := s.tunCache[key]; ok {
		return v
	}
	return def
}

// tunableS 运行参数读取（原始字符串，缓存 30s；缺省回退）。
func (s *Server) tunableS(key, def string) string {
	s.tunMu.Lock()
	defer s.tunMu.Unlock()
	s.ensureTunablesLocked()
	if v, ok := s.tunText[key]; ok {
		return v
	}
	return def
}

func jsonFloat(s string, out *float64) error {
	_, err := fmt.Sscanf(strings.TrimSpace(s), "%g", out)
	return err
}

// ---- 判鱼 ----

type fishPoolEntry struct {
	species       string
	minG, maxG    int64
	valuableLineG int64
}

// 内置鱼池按地点保存鱼种、重量范围和达标线。
var fishPools = map[string][]fishPoolEntry{
	"loc1_02": {
		{"crucian", 150, 900, 400}, {"c.roach", 80, 600, 318},
		{"freshwater_mussel", 30, 150, 80}, {"perch", 100, 800, 340}, {"ruffe", 50, 300, 84},
	},
	"lvl2_01": {
		{"c.roach", 80, 700, 318}, {"perch", 100, 1200, 340}, {"ruffe", 50, 300, 84},
		{"ruffe_n", 50, 300, 84}, {"crucian", 150, 900, 400},
	},
	"level_019_american_pond": {
		{"perch", 100, 1500, 340}, {"c.roach", 80, 600, 318}, {"crucian", 150, 900, 400},
	},
}

var defaultFishPool = []fishPoolEntry{
	{"crucian", 150, 900, 400}, {"c.roach", 80, 600, 318},
	{"perch", 100, 1200, 340}, {"freshwater_mussel", 30, 150, 80},
}

// maxMockWeight 是缺少可信装备物理数据时使用的重量上限。
const maxMockWeight = 650

// verifiedInitialStaminaRatio 来自旧版对真实服务器 14/14 帧的逐字节校准（63g 样本）。
// verifiedForcePerGram（每克 0.00980665）与 2026-11-11 官服 29 条 14/14 A 级样本
// 直接矛盾（官方 f8 = 体重kg × 逐鱼种 k，k ∈ 12.6..20.6，见
// specs/changes/fish-pull-k-table/spec.md），已从 f8 主路径移除，仅作历史口径注记；
// newtonPerKgf 数值上恰为标准换算 9.80665，继续用于结算侧牛↔公斤力换算。
const (
	verifiedStaminaPerGram      = 2.3880400747623083
	verifiedInitialStaminaRatio = 0.5628187656402588
	verifiedForcePerGram        = 0.009806650025503976
	// 默认使用真实样本校准值；需要调整手感时只通过 tunables 显式覆盖，
	// 不再把主观补偿值作为全体鱼的基准。
	defaultFishStaminaScale        = 1.0
	defaultFishInitialStaminaRatio = verifiedInitialStaminaRatio
)

// newtonPerKgf 是 obj27#8 鱼拉力（牛）与公斤力的换算系数（1 kgf = 9.80665 N）。
// f8 的量纲是牛，而渔轮泄力/锁轮承力以公斤计；服务端任何把 f8 拉力与承力公斤数
// 比较的结算都必须先除以它，否则拉力被放大 9.8 倍，小鱼也会把摩擦片当超载烧穿
// （实测 461g 鱼被磨损账记成 6.57kg 拉力）。口径见 specs/changes/reel-wear-pull-unit/spec.md。
const newtonPerKgf = 9.80665

// fishPullFloorN 是 obj27#8 拉力的浮点保护下限（牛）。官方抓包最小样本是 10g 棱鲱
// f8=0.186N，下限只用于防归零；0.5N 的旧下限会把几十克小鱼抬回大鱼量级（PR #516）。
const fishPullFloorN = 0.05

// fishPullCeilingNPerKg 是 obj27#8 拉力的物理上界（牛/公斤体重）。客户端行为 400 的
// 本地兜底行以「鱼刚体质量 × 10~30 × g」为力度上下限（见
// docs/analysis-fish-fight-physics-pull-line-2026-11-07.md §1.3），服务端取 40×g
// 留 1.5 倍余量：官方实测最高仅 25.53N/kg，本上限不影响任何锚点，只兜住 Force 残留、
// tunable 误配或回归导致的数量级异常（几十克小鱼下发几十公斤级的 f8）。
const fishPullCeilingNPerKg = 40 * newtonPerKgf

// fishPullParam 逐鱼种拉力参数：f8 = w_kg × (K0 + Slope·ln(w_kg))（牛）。
// K0 = 1kg 体重时的 k（N/kg）；Slope = k 对 ln(w_kg) 的斜率。
// 2026-11-16/17 断电抢救包 53 条 14/14 A 级样本（累计 84 条）发现鱼种分两类：
//   - 恒 k 类（Slope=0）：海鱼与小型鱼，k 落在离散集合 {17.66, 18.64, 19.62,
//     20.60, 21.58, 22.56, 23.54, 25.53}（= 9.81×{1.8…2.6} 的 0.1 档），同种
//     跨体重档 k 精确不变（coalfish/atl_cod
//     702~5677g 恒 21.58、m_scorpius 205~1142g 恒 17.66、shemaya_cha/tiulka/
//     menek 恒 18.64），疑似服务端曲线池直配幅值；
//   - 变 k 类（Slope 0.23~0.59）：鲤科淡水鱼，k 随体重对数上行，斜率鱼种各异。
//
// Slope<0 = 单样本未标定斜率，回落全局 fishPullLnSlope（鲤科先验 0.35）。
type fishPullParam struct {
	K0    float64
	Slope float64
}

const fishPullLnSlope = 0.35

var fishPullK0 = map[string]fishPullParam{
	// —— 变 k 类（鲤科族，n≥3 跨度足够，自拟合 slope）——
	"perch":   {K0: 17.60, Slope: 0.38}, // 9 样本 93~1070g
	"carp":    {K0: 16.50, Slope: 0.49}, // 7 样本 1063~5710g
	"crucian": {K0: 15.05, Slope: 0.35}, // 6 样本 193~743g
	"c.carp":  {K0: 13.84, Slope: 0.45}, // 4 样本 140~1574g
	"c.roach": {K0: 16.36, Slope: 0.23}, // 3 样本 150~713g
	"rudd":    {K0: 19.24, Slope: 0.53}, // 4 样本 195~402g（2026-11-16 新实测）
	"g_carp":  {K0: 18.79, Slope: 0.23}, // 5 样本 4880~21742g
	"m_carp":  {K0: 16.27, Slope: 0.59}, // 4 样本 2312~5370g；v2.2 已恢复 4 个单样本 f8 锚点
	// —— 单样本（Slope<0 → 全局 0.35；鲤科按鲤科先验）——
	"carp_ghost": {K0: 16.73, Slope: -1}, // 4513g（新）
	"n_carp":     {K0: 16.53, Slope: -1}, // 4405g（新）
	"kw_tench":   {K0: 18.68, Slope: -1}, // 987g（新）
	"c_bleak":    {K0: 18.81, Slope: -1}, // 24g（新；ln 外推远，低置信）
	"a_char":     {K0: 20.07, Slope: -1}, // 415g（鲑科首测，旧路亚包流 3 补挖）
	"gc_smelt":   {K0: 20.15, Slope: -1}, // 772g（同上）
	"n.pike":     {K0: 17.30, Slope: -1},
	"din_l_carp": {K0: 16.94, Slope: -1},
	"b_carp":     {K0: 18.00, Slope: -1},
	"s.bream":    {K0: 13.00, Slope: -1},
	// —— 恒 k 类（海鱼/小型鱼，Slope=0）——
	"coalfish":      {K0: 21.58, Slope: 0}, // 4 样本 702~3027g 精确恒
	"atl_cod":       {K0: 21.58, Slope: 0}, // 2 样本 2674~5677g
	"m_scorpius":    {K0: 17.66, Slope: 0}, // 5 样本 205~1142g
	"shemaya_cha":   {K0: 18.64, Slope: 0}, // 4 样本 117~237g
	"tiulka":        {K0: 18.64, Slope: 0}, // 6 样本 10~13g
	"pumps_sunfish": {K0: 19.62, Slope: 0}, // 2 样本 52g（与 b_gill 同离散值）
	"menek":         {K0: 18.64, Slope: 0}, // 6117g
	"pollachius":    {K0: 22.56, Slope: 0}, // 2387g
	"atl_herring":   {K0: 22.57, Slope: 0}, // 560g
	"makrel":        {K0: 23.54, Slope: 0}, // 1891g
	"cha_herring":   {K0: 25.53, Slope: 0}, // 114g（全表最高）
	"taran":         {K0: 18.64, Slope: 0}, // 611g 实测 k 与离散值精确重合，v2 重估
	"piksha":        {K0: 18.64, Slope: 0}, // 2975g 同上
	"b_gill":        {K0: 19.62, Slope: 0}, // 113g 同上
	"merlang":       {K0: 20.60, Slope: 0}, // 252g 实测 k=20.60=2.1×9.81，落恒 k 离散档
}

// fishPullGroupK0 是未实测鱼种的习性组拉力参数（v2：组值按组内实测成员标定，
// 海鱼类组继承恒 k（Slope=0），鲤科组继承成员自拟合斜率；纯估计组保持全局
// 斜率先验 0.35。离散 k 证据见 fish-pull-k-table spec「v2 增补」。
var fishPullGroupK0 = map[string]fishPullParam{
	"marine_gadid":    {K0: 21.58, Slope: 0},    // 鳕形目（恒k锚 coalfish/atl_cod 21.58；组员无须鳕/蓝鳕/魣鳕/长尾鳕/白姑鱼）
	"marine_pelagic":  {K0: 22.57, Slope: 0},    // 鲱鲭中上层（恒k锚 atl_herring 22.57；组员西鲱/沙丁/竹刀/带鱼/月鱼）
	"marine_rock":     {K0: 17.66, Slope: 0},    // 礁岩底栖/鮋杜父/鳗鳃类（恒k锚 m_scorpius 17.66；鳗/七鳃鳗/蟹虾/pinagor 低置信归入）
	"small_forage":    {K0: 18.64, Slope: 0},    // 小型饵料鱼（恒k锚 tiulka/shemaya_cha 18.64；刺鱼/鮈/鱥/泥鳅/胡瓜鱼）
	"apex":            {K0: 25.53, Slope: 0},    // 鲨/剑鱼/金枪鱼顶级（纯推断取离散上界 25.53，无实测）
	"sunfish":         {K0: 19.62, Slope: 0},    // 太阳鱼科（恒k锚 b_gill/pumps_sunfish 19.62）
	"migratory_roach": {K0: 18.64, Slope: 0},    // 洄游速游拟鲤（恒k锚 taran 18.64）
	"herb_carp":       {K0: 18.79, Slope: 0.23}, // 大型草食/滤食鲤科（变k锚 g_carp 斜率 0.23；鳙鲢/胭脂鱼/鲃）
	"roach_run":       {K0: 16.36, Slope: 0.23}, // 拟鲤族速游（变k锚 c.roach 斜率 0.23）
	"still_carp":      {K0: 15.05, Slope: 0.35}, // 静水鳊鲫（变k锚 crucian {15.05, 0.35}）
	"carp_mid":        {K0: 16.50, Slope: -1},   // 中型力量鲤科（K0 锚 carp 16.50，斜率先验 0.35；锦鲤系/丁鱥/鼓鱼）
	"pond_carp":       {K0: 13.84, Slope: 0.45}, // 小型池塘鲤（变k锚 c.carp {13.84, 0.45}）
	"predator":        {K0: 17.30, Slope: -1},   // 梭形掠食者（K0 锚 n.pike 17.30，斜率先验 0.35）
	"weak_silver":     {K0: 13.00, Slope: -1},   // 小型银色弱鱼/贝类/虾蛙（变k锚 s.bream {13.00, 0.35}；crawfish 无拉力数据按体型归入）
	"salmonid":        {K0: 20.11, Slope: -1},   // 鲑科（按实测成员 a_char/gc_smelt 的 K0 均值标定，斜率仍为先验；crawfish/pinagor 已按习性移出，见 spec v2.1 修正）
	"sturgeon":        {K0: 17.00, Slope: -1},   // 鲟科（纯估计 17.0）
	"catfish":         {K0: 16.00, Slope: -1},   // 鲶科（纯估计 16.0）
	"flatfish":        {K0: 16.00, Slope: -1},   // 比目鱼（纯估计 16.0）
}

// fishPullAlias 皮肤/变种鱼种 → 宿主实测种：变种与宿主同属性，直接继承
// 宿主逐鱼种参数（避免走组表引入斜率偏差）。
var fishPullAlias = map[string]string{
	"carp_albino":   "carp",
	"carp_red":      "carp",
	"common_carp":   "carp",
	"l_carp":        "carp",
	"l_carp_albino": "carp",
	"l_carp_ghost":  "carp",
	"midori_g":      "carp",
	"r_carp":        "carp",
	"r_carp_albino": "carp",
	"r_carp_ghost":  "carp",
	"g_carp_albino": "g_carp",
	"m_carp_albino": "m_carp",
	"m_carp_ghost":  "m_carp",
	"m_carp_red":    "m_carp",
	"n_carp_albino": "n_carp",
	"n_carp_ghost":  "n_carp",
}

// fishPullSpeciesGroup 未实测鱼种 → 习性组（v2 起全覆盖 static 库 249 种，
// 组值见 fishPullGroupK0；皮肤变种走 fishPullAlias 不在此表）。
var fishPullSpeciesGroup = map[string]string{
	"m_molva":             "marine_gadid",
	"macrourus_b":         "marine_gadid",
	"meagre":              "marine_gadid",
	"merluza":             "marine_gadid",
	"molva":               "marine_gadid",
	"poutassou":           "marine_gadid",
	"alfonsino":           "marine_pelagic",
	"b_herring":           "marine_pelagic",
	"b_scabbardfish":      "marine_pelagic",
	"c_herring":           "marine_pelagic",
	"centroloph_n":        "marine_pelagic",
	"k_herring":           "marine_pelagic",
	"lampris_g":           "marine_pelagic",
	"s_saurus":            "marine_pelagic",
	"sardina_p":           "marine_pelagic",
	"ambl_h":              "marine_rock",
	"ambl_r":              "marine_rock",
	"bullhead_syb":        "marine_rock",
	"c_lamprey":           "marine_rock",
	"c_squid":             "marine_rock",
	"chimaera":            "marine_rock",
	"conger":              "marine_rock",
	"ed_crab":             "marine_rock",
	"eel":                 "marine_rock",
	"fe_lamprey":          "marine_rock",
	"himant_g":            "marine_rock",
	"lophius_p":           "marine_rock",
	"lycodes_e":           "marine_rock",
	"lycodes_s":           "marine_rock",
	"polyprion":           "marine_rock",
	"red_fish":            "marine_rock",
	"rk_crab":             "marine_rock",
	"sebastes_m":          "marine_rock",
	"sebastes_n":          "marine_rock",
	"u_lamprey":           "marine_rock",
	"zoarces_v":           "marine_rock",
	"a_smelt":             "small_forage",
	"barb_toni":           "small_forage",
	"e_smelt":             "small_forage",
	"golyan":              "small_forage",
	"gudgeon":             "small_forage",
	"l_minnow":            "small_forage",
	"shemaya":             "small_forage",
	"stickleback_ninesp":  "small_forage",
	"stickleback_ss":      "small_forage",
	"stickleback_threesp": "small_forage",
	"syb_gudgeon":         "small_forage",
	"trib_h":              "small_forage",
	"vjun":                "small_forage",
	"c_anguineus":         "apex",
	"cetorhinus_m":        "apex",
	"katran":              "apex",
	"lamna_n":             "apex",
	"somniosus_m":         "apex",
	"thynnus_t":           "apex",
	"x_gladius":           "apex",
	"black_crappie":       "sunfish",
	"bp_bass":             "sunfish",
	"resfish":             "sunfish",
	"warm":                "sunfish",
	"white_crappie":       "sunfish",
	"alb_barbel":          "herb_carp",
	"bh_carp":             "herb_carp",
	"bl_buffalo":          "herb_carp",
	"buffalo":             "herb_carp",
	"c_nase":              "herb_carp",
	"chukuchan":           "herb_carp",
	"s_carp":              "herb_carp",
	"sh_barbel":           "herb_carp",
	"dace":                "roach_run",
	"e.chub":              "roach_run",
	"kutum":               "roach_run",
	"s.orfe":              "roach_run",
	"sabrefish":           "roach_run",
	"syb_elets":           "roach_run",
	"syb_roach":           "roach_run",
	"v_bream":             "roach_run",
	"vobla":               "roach_run",
	"vyrezub":             "roach_run",
	"b_bream":             "still_carp",
	"bream":               "still_carp",
	"e_bream":             "still_carp",
	"karasekarp":          "still_carp",
	"wa_bream":            "still_carp",
	"c_barbel":            "carp_mid",
	"din_m_carp":          "carp_mid",
	"din_n_carp":          "carp_mid",
	"fwdrum":              "carp_mid",
	"g_tench":             "carp_mid",
	"hi_utsri":            "carp_mid",
	"kohaku":              "carp_mid",
	"m_goshiki":           "carp_mid",
	"n_asagi":             "carp_mid",
	"o_ogon":              "carp_mid",
	"tench":               "carp_mid",
	"yotsushiro":          "carp_mid",
	"a.sleeper":           "predator",
	"agar":                "predator",
	"asp":                 "predator",
	"barsch":              "predator",
	"chan_m":              "predator",
	"d_zubatka":           "predator",
	"e.pikeperch":         "predator",
	"hs_bass":             "predator",
	"lm_b_bass":           "predator",
	"m_zubatka":           "predator",
	"p_zubatka":           "predator",
	"ruffe":               "predator",
	"ruffe_n":             "predator",
	"s_bass":              "predator",
	"sgar":                "predator",
	"sm_bass":             "predator",
	"sp_bass":             "predator",
	"walleye":             "predator",
	"wh_bass":             "predator",
	"zander":              "predator",
	"chlamys_isl":         "weak_silver",
	"dreissena":           "weak_silver",
	"freshwater_mussel":   "weak_silver",
	"frog":                "weak_silver",
	"g_shad":              "weak_silver",
	"mytilus_ed":          "weak_silver",
	"ostrea_ed":           "weak_silver",
	"s_freaks":            "weak_silver",
	"a_grayling":          "salmonid",
	"a_omul":              "salmonid",
	"a_salmon":            "salmonid",
	"b_omul":              "salmonid",
	"bs_salmon":           "salmonid",
	"chartus_kuoriius":    "salmonid",
	"chavycha":            "salmonid",
	"chir":                "salmonid",
	"crawfish":            "weak_silver",
	"dr_char":             "salmonid",
	"golets_lev":          "salmonid",
	"gorbusha":            "salmonid",
	"k_salmon":            "salmonid",
	"keta":                "salmonid",
	"kijuch":              "salmonid",
	"kunja":               "salmonid",
	"l_salmon":            "salmonid",
	"lenok_o":             "salmonid",
	"lenok_t":             "salmonid",
	"malma":               "salmonid",
	"mikija":              "salmonid",
	"muksun":              "salmonid",
	"neiva":               "salmonid",
	"nelma":               "salmonid",
	"nerka":               "salmonid",
	"onkor_m":             "salmonid",
	"onkor_mg":            "salmonid",
	"os_grayling":         "salmonid",
	"palia_kr":            "salmonid",
	"palia_lud":           "salmonid",
	"peled":               "salmonid",
	"pinagor":             "marine_rock",
	"ripus":               "salmonid",
	"riv_brown_trout":     "salmonid",
	"riv_rb_trout":        "salmonid",
	"salvel_l":            "salmonid",
	"sevan_trout":         "salmonid",
	"sig":                 "salmonid",
	"sig_black":           "salmonid",
	"sig_kuor":            "salmonid",
	"sig_ludoga":          "salmonid",
	"sig_o_l":             "salmonid",
	"sig_ostr":            "salmonid",
	"sig_p":               "salmonid",
	"sig_valaam":          "salmonid",
	"sig_vouksa":          "salmonid",
	"sv_sig":              "salmonid",
	"syb_vendace":         "salmonid",
	"taimen":              "salmonid",
	"tugun":               "salmonid",
	"valyok":              "salmonid",
	"vendace":             "salmonid",
	"wfish":               "salmonid",
	"zs_grayling":         "salmonid",
	"beluga":              "sturgeon",
	"ch_beluga":           "sturgeon",
	"kaluga":              "sturgeon",
	"l_sturgeon":          "sturgeon",
	"osetr_balt":          "sturgeon",
	"osetr_ship":          "sturgeon",
	"p_sturgeon":          "sturgeon",
	"r_sturgeon":          "sturgeon",
	"st_sturgeon":         "sturgeon",
	"sterlet":             "sturgeon",
	"syb_sterlet":         "sturgeon",
	"zs_sturgeon":         "sturgeon",
	"a_catfish":           "catfish",
	"burbot":              "catfish",
	"ch_catfish":          "catfish",
	"fhcatfish":           "catfish",
	"w_catfish":           "catfish",
	"w_catfish_a":         "catfish",
	"halibut_b":           "flatfish",
	"halibut_w":           "flatfish",
	"hippoglos_p":         "flatfish",
	"lh_kambala":          "flatfish",
	"sea_kambala":         "flatfish",
	"turbot":              "flatfish",
}

// fishPullGroupFightKey 是 f8 习性组 → f5/f6/f21 组键的跨层映射（PR #516
// 复审 P2-1：组表声明的习性必须驱动全部搏斗层，f8 归组而 f5/f6/f21 落
// default 属跨层漂移）。海组映射为 "marine" 且只在海图判定为真时生效——
// 淡水图的 marine_rock 成员（鳗/七鳃鳗/杜父，见 loc_fish）回落词表，
// 避免淡水鳗鱼吃 8.445/g 的海水耐力。
var fishPullGroupFightKey = map[string]string{
	"marine_gadid":    "marine",
	"marine_pelagic":  "marine",
	"marine_rock":     "marine",
	"flatfish":        "marine",
	"apex":            "apex",
	"small_forage":    "small",
	"sunfish":         "small",
	"migratory_roach": "small",
	"roach_run":       "small",
	"weak_silver":     "small",
	"herb_carp":       "cyprinid",
	"still_carp":      "cyprinid",
	"carp_mid":        "cyprinid",
	"pond_carp":       "cyprinid",
	"predator":        "ambush",
	"salmonid":        "salmonid",
	"sturgeon":        "sturgeon",
	"catfish":         "catfish",
}

// fishPullAliasHost 皮肤变种 → 宿主实测种（一层别名，无环）；非别名原样
// 返回。f5/f6 显式表与组键判定经此继承宿主习性，与 f8 的 fishPullParamFor
// 同源（PR #516 复审 P2-2：别名不得只继承 f8）。
func fishPullAliasHost(species string) string {
	if host, ok := fishPullAlias[strings.ToLower(strings.TrimSpace(species))]; ok {
		return host
	}
	return species
}

// fightGroupKeyFromPullGroup 组表直查：f8 组表声明的习性组决定 f5/f6/f21
// 组键，词表只兜底未入组鱼种。海组（映射值 marine）交回调用方按海图判定，
// 返回 ok=false；淡水判定下的海组成员维持词表既有口径。
func fightGroupKeyFromPullGroup(species string) (string, bool) {
	g, ok := fishPullSpeciesGroup[fishPullAliasHost(species)]
	if !ok {
		return "", false
	}
	key, ok := fishPullGroupFightKey[g]
	if !ok || key == "marine" {
		return "", false
	}
	return key, true
}

// fishPullParamFor 返回鱼种拉力参数：皮肤变种（别名）→ 实测种 → 习性组 →
// fallback。组表 Slope 按组内实测成员标定（海鱼类 0、鲤科类 0.23~0.45），
// 先验组 Slope=-1 回落全局 fishPullLnSlope；fallback Slope=-1 同。
func (s *Server) fishPullParamFor(species string) fishPullParam {
	if host := fishPullAliasHost(species); host != species {
		return s.fishPullParamFor(host) // 皮肤变种继承宿主实测参数（一层别名，无环）
	}
	if p, ok := fishPullK0[species]; ok {
		return p
	}
	if g, ok := fishPullSpeciesGroup[species]; ok {
		if p, ok := fishPullGroupK0[g]; ok {
			return p
		}
	}
	return fishPullParam{K0: s.tunableF("fish_pull_fallback_k", 17.5), Slope: -1}
}

// fishPullK0For 返回鱼种拉力基值（K0）；保留给日志与显示层使用。
func (s *Server) fishPullK0For(species string) float64 {
	return s.fishPullParamFor(species).K0
}

// fishFightPullFor 计算 obj27#8 拉力（牛）：
// f8 = w_kg × (K0(species) + slope·ln(w_kg))，逐鱼种 A 级抓包标定
// （specs/changes/fish-pull-k-table/spec.md）。官方 k 无 archetype 形状，
// 因此 profile 不再参与力的缩放；RolledFish.Force 手动覆盖与
// fight_power_scale 应急缩放保留。
func (s *Server) fightLegacyModel() bool {
	return s.tunableF("fight_legacy_model", 0) != 0
}

func (s *Server) fightOfficialStrength() bool {
	return s.tunableF("fight_official_strength", 0) != 0
}

func (s *Server) fishFightGroupFallback() bool {
	return s.tunableF("fish_fight_group_fallback", 1) != 0
}

func (s *Server) fishFightPullFor(f *RolledFish) float64 {
	if f == nil {
		return 0
	}
	pull := f.Force
	if s.fightLegacyModel() && !s.fightOfficialStrength() {
		if pull <= 0 {
			pull = verifiedForcePerGram * float64(f.WeightG)
		}
		if k := s.tunableF("fight_power_scale", 1.0); k > 0 && k != 1.0 {
			pull = math.Max(fishPullFloorN, math.Round(pull*k*10000)/10000)
		}
		profile := s.fishFightProfileFor(f)
		return fishPullFinalize(pull*profile.ForceScale, f.WeightG)
	}
	if pull <= 0 {
		wKg := math.Max(0.01, float64(f.WeightG)/1000)
		p := s.fishPullParamFor(f.Species)
		slope := p.Slope
		if slope < 0 {
			slope = s.tunableF("fish_pull_ln_slope", fishPullLnSlope)
		}
		pull = wKg * (p.K0 + slope*math.Log(wKg))
	}
	if k := s.tunableF("fight_power_scale", 1.0); k > 0 && k != 1.0 {
		// 与主路径同为浮点保护下限（PR #516 复审 P2-3）：官方 10g
		// 棱鲱 f8=0.186N，scale=0.5 应得 0.093N，0.5N 旧下限会把小鱼抬回。
		pull = math.Max(fishPullFloorN, math.Round(pull*k*10000)/10000)
	}
	// 官方无 0.5N 下限：2026-11-16 抓包 10g 棱鲱 f8=0.186N、24g 欧鲌 0.424N。
	// 下限只防浮点归零。
	return fishPullFinalize(pull, f.WeightG)
}

// fishPullFinalize 是 obj27#8 拉力（牛）的公共收尾：物理上界 → 浮点保护下限 → 四位小数。
//
// 官方与 legacy 两个分支都必须经过它。上界（fishPullCeilingNPerKg）兜的是客户端行为 400
// 兜底行的力度量级：f8 一旦远超「体重×30×g」，力度条就会表现成远大于该体重的鱼。
// legacy 分支同样是 Force 残留、fight_power_scale 误配的入口，漏过收尾会让
// fight_legacy_model=1 时异常 f8 直接下发（PR #645 复审 P2-1）。
func fishPullFinalize(pull float64, weightG int64) float64 {
	wKg := math.Max(0.01, float64(weightG)/1000)
	if pull > wKg*fishPullCeilingNPerKg {
		pull = wKg * fishPullCeilingNPerKg
	}
	return math.Max(fishPullFloorN, math.Round(pull*10000)/10000)
}

// fishFightPullKgfFor 把 27.f8 的鱼拉力（牛）换算成公斤力，供与渔轮泄力、锁轮承力
// （公斤）比较的服务端结算使用。27.f8 下发给客户端必须保持牛，所以换算只发生在
// 结算边界，不回改 fishFightPullFor。
func (s *Server) fishFightPullKgfFor(f *RolledFish) float64 {
	return s.fishFightPullFor(f) / newtonPerKgf
}

// lengthSeed 保存体长公式 k*w^p 的参数。
var lengthSeed = map[string][2]float64{
	"perch":   {0.021948, 0.40868},
	"c.roach": {0.033498, 0.34010},
	"s.bream": {0.066818, 0.20866},
	"crucian": {0.035129, 1.0 / 3.0},
}

// scoreRate 是默认积分率。
func scoreRate(grade int64) float64 {
	switch grade {
	case 1:
		return 2.0
	case 2:
		return 2.6
	case 3:
		return 4.0
	case 4:
		return 6.0
	}
	return 2.0
}

// speciesPushCalib 按鱼种和档位提供 14/14 的积分率与质量系数。
// 未配置时使用通用值。
var speciesPushCalib = map[string]map[int64][2]float64{
	"ruffe":     {2: {0.8625, 0.4}},
	"c.roach":   {1: {1.6825, 0.5}, 2: {2.3515, 0.5}},
	"perch":     {1: {2.8268, 0.7}, 2: {2.4336, 0.8}},
	"c.carp":    {1: {2.6033, 0.4}, 2: {2.7555, 0.4}},
	"crucian":   {1: {0, 0.55}, 2: {1.9721, 0.6}},
	"a.sleeper": {1: {3.241, 0.3}, 2: {4.3602, 0.3}},
	"vjun":      {1: {23.0181, 0.1}},
	"e.chub":    {1: {0, 0.7}, 2: {0, 0.75}},
	"bream":     {2: {0, 0.3}},
	"s.bream":   {2: {0, 0.3}},
}

func pushScoreRate(species string, grade int64) float64 {
	if byGrade := speciesPushCalib[species]; byGrade != nil {
		if v := byGrade[grade]; v[0] > 0 {
			return v[0]
		}
	}
	return scoreRate(grade)
}

func fishQuality(species string, grade int64) float64 {
	if byGrade := speciesPushCalib[species]; byGrade != nil {
		if v := byGrade[grade]; v[1] > 0 {
			return v[1]
		}
	}
	return 0.5
}

// rollFish 优先从静态鱼库判鱼，地点无数据时回退内置鱼池。
// bait 是 14/2 记录的钩上饵 systemID，可影响鱼种权重。
func (s *Server) rollFish(loc string, bait string) *RolledFish {
	return s.rollFishWithRules(loc, bait, 0, fishingSkillBonus{BiteSpeed: 1})
}

// rollFishForRig 是判鱼入口：先按两个调试开关计算有效派鱼上限（默认 0，不截断），
// 再对静态鱼库和内置鱼池应用该上限及奖杯幸运。
func (s *Server) rollFishForRig(ctx context.Context, uid int64, gearGUID, loc, bait string, bonus fishingSkillBonus, contexts ...fishRollContext) *RolledFish {
	c := rollContext(contexts)
	c.loc, c.skill, c.uid = loc, bonus, uid
	c.forRig = s.tunableF("fish_bait_rules_enabled", 0) == 1 || s.tunableF("fish_weather_enabled", 0) == 1 || c.happyBite > 0
	// 只在本次判鱼内复用钓组，下一次抽样仍重新读取实际挂载。
	c.rigType = 0
	var comps map[int64]rigComp
	if s.DB != nil && gearGUID != "" {
		rod, _ := s.DB.GetItemByGUID(ctx, gearGUID)
		if rod != nil && rod.UID != uid {
			return nil
		}
		var f5 *proto.Value
		c.rigType, f5 = s.rigTypeAndObject(ctx, rod)
		comps = rigCompsOf(f5)
	}
	if s.tunableF("fish_weather_enabled", 0) == 1 && s.weatherRigBroken(ctx, uid, gearGUID) {
		return nil
	}
	var groups []baitedHookSet
	if comps != nil {
		groups = s.baitedHookSetsForRig(ctx, gearGUID, comps, c.rigType)
	}
	if len(groups) == 0 {
		if comps != nil {
			c.baits = s.currentBaitsForRig(ctx, comps, c.rigType)
		}
		capKg, ids, weakest := s.gearWeightCapForRig(ctx, uid, gearGUID)
		hookPositions := hookPositionsIn(c.rigType, comps)
		if len(c.baits) > 0 && hookPositions > 1 {
			return nil
		}
		if capKg > 0 {
			// 默认两条截断都关（capKg=0 不进这里）；只有管理员显式打开才会打这条日志。
			strengthOn := s.tunableF("fish_weight_cap", 0) > 0
			entryOn := s.tunableF("hook_entry_cap", 0) > 0
			capRule := "hook_entry"
			switch {
			case strengthOn && entryOn:
				capRule = "strength+hook_entry"
			case strengthOn:
				capRule = "strength"
			}
			s.log.Info("派鱼重量上限", "rod", ids.Rod, "reel", ids.Reel, "line", ids.Line,
				"leader", ids.Leader, "weakest", weakest, "cap_kg", capKg, "rule", capRule)
		}
		return s.rollFishWithRules(loc, bait, capKg, bonus, c)
	}
	// 有实际钩位时逐钩计算上限，无需再为整竿加载一次相同的物理参数。
	spec := s.loadGearSpecForRig(ctx, s.rigGearIDs(ctx, uid, gearGUID), gearGUID)
	rand.Shuffle(len(groups), func(i, j int) { groups[i], groups[j] = groups[j], groups[i] })
	for _, group := range groups {
		selected := spec
		if !s.applyBaitedHookSpec(ctx, group, &selected) {
			continue
		}
		// 每个钩位先取真正参与判鱼的饵：海钓拟饵族里天然饵与彩珠/发光管
		// 只作吸引成分，只剩装饰的钩位直接跳过。
		baits := s.rollBaitsForGroup(ctx, c, group, c.rigType)
		if len(baits) == 0 {
			continue
		}
		c.baits = baits
		// 饵效控速逐钩开口率：直接用当前钩位的饵实时算复合档位并掷骰；
		// 未命中只跳过这个钩位，不影响其它饵。第一口上鱼后直接返回，后续
		// 钩位不再判定（与「上鱼后其它饵跳过」同语义）。
		if c.paceOn && !s.paceHookBiteHits(ctx, c, baits) {
			continue
		}
		c.hook = selected
		f := s.rollFishForHook(loc, s.fishWeightCapKg(selected), bonus, c)
		if f != nil {
			f.HookGUID = group.hookGUID
			f.BaitGUIDs, f.BaitsKnown = strings.Join(group.baitGUIDs, " "), true
			return f
		}
	}
	return nil
}

// rollFishForHook 在已选钩位上判鱼。三明治只抽一次渔获归属，扣饵仍用整组 GUID。
func (s *Server) rollFishForHook(loc string, capKg float64, bonus fishingSkillBonus, c fishRollContext) *RolledFish {
	if len(c.baits) == 0 {
		return nil
	}
	if len(c.baits) > 1 && !slices.ContainsFunc(c.baits, func(id string) bool {
		b, ok := s.cachedBaitDefinition(s.dbCtx(), c, id)
		return ok && b.category == catLure
	}) {
		c.baitScores = make(map[string]baitScores)
	}
	f := s.rollFishWithRules(loc, c.baits[0], capKg, bonus, c)
	if f == nil {
		return nil
	}
	scores := c.baitScores[f.Species]
	switch {
	case len(scores.ids) > 1:
		f.BaitItem = weightedChoice(scores.ids, scores.weights)
	case len(scores.ids) == 1:
		f.BaitItem = scores.ids[0]
	case c.baitScores != nil:
		// 未启用饵效或没有任何偏好资料时，各槽等概率。
		f.BaitItem = c.baits[rand.Intn(len(c.baits))]
	default:
		f.BaitItem = c.baits[0]
	}
	return f
}

// rollBaitsForGroup 返回某个钩位真正参与判鱼的饵。
//
// 海钓拟饵族（rig 50-54）的钩位上可能同时挂天然饵或彩珠/发光管：它们只作
// 吸引成分，不能当成"咬钩的饵"。主鱼路径、多钩额外鱼路径和开口率分母都
// 走这里，保证 BaitItem、QualBait 与扣饵看到的是同一组候选。
// 返回空表示这个钩位只有装饰，不会出鱼，调用方应跳过。
func (s *Server) rollBaitsForGroup(ctx context.Context, c fishRollContext, group baitedHookSet, rigType int64) []string {
	if marineLureRig(rigType) {
		return s.marineLureBaits(ctx, c, group.baits)
	}
	return group.baits
}

// marineBaitHookCount 统计本杆真正可能出鱼的钩位数。
//
// 海钓拟饵族里只挂天然饵/彩珠的装饰钩位不会出鱼，不能计入开口率分母；
// 否则贴底时每多一个装饰钩位都会把有效钩位的开口率再压低一份。
// 判鱼候选的过滤口径与 rollBaitsForGroup 完全一致。
func (s *Server) marineBaitHookCount(ctx context.Context, rigType int64, groups []baitedHookSet) int {
	if !marineLureRig(rigType) {
		return len(groups)
	}
	// 同一批饵在多个钩位重复出现时复用缓存，避免每个钩位都查一次库。
	c := fishRollContext{rigType: rigType, cache: newFishingRollCache()}
	count := 0
	for _, group := range groups {
		if len(s.rollBaitsForGroup(ctx, c, group, rigType)) > 0 {
			count++
		}
	}
	return count
}

// realLureBaits 过滤掉彩珠/发光管这类 lureType=17 的吸引成分，
// 只留下真正会咬钩的拟饵。
func (s *Server) realLureBaits(ctx context.Context, c fishRollContext, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if b, ok := s.cachedBaitDefinition(ctx, c, id); ok && b.lureType == lureTypeAttraction {
			continue
		}
		out = append(out, id)
	}
	return out
}

// marineLureBaits 海钓拟饵族（rig 50-54）的判鱼候选：27 类天然饵只作
// 吸引成分，彩珠/发光管（lureType=17）也不咬钩，只保留真实拟饵。
func (s *Server) marineLureBaits(ctx context.Context, c fishRollContext, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if b, ok := s.cachedBaitDefinition(ctx, c, id); ok &&
			(b.category == catBait || b.lureType == lureTypeAttraction) {
			continue
		}
		out = append(out, id)
	}
	return out
}

// lureFamilyBaits 路亚族判鱼候选：海钓拟饵族 50-54 只保留真实拟饵，
// 其它路亚族沿用原有口径（仅排除 lureType=17 吸引成分）。
func (s *Server) lureFamilyBaits(ctx context.Context, c fishRollContext, ids []string, rigType int64) []string {
	if marineLureRig(rigType) {
		return s.marineLureBaits(ctx, c, ids)
	}
	return s.realLureBaits(ctx, c, ids)
}

func (s *Server) rollFishWithRules(loc, bait string, gearCapKg float64, bonus fishingSkillBonus, contexts ...fishRollContext) *RolledFish {
	c := rollContext(contexts)
	if c.baits == nil {
		c.baits = []string{bait}
	}
	// 硬性鱼口门剔空本图名册时置位：这种杆必须空竿重排，不能落到
	// 内置鱼池兜底去捞不属于本图的鱼。
	gateBlocked := false
	c.gateBlocked = &gateBlocked
	if s.tunableF("fish_bait_rules_enabled", 0) == 1 {
		if s.DB == nil {
			return nil
		}
		ctx, cancel := newDBContext()
		statLoc := s.cachedResolveStatLoc(ctx, c, loc)
		cancel()
		if statLoc == "" {
			return s.rollFishPoolsWithRules(loc, gearCapKg, bonus, c)
		}
		return s.rollFishFromDBWithRules(loc, bait, gearCapKg, bonus, c)
	}
	if s.DB != nil {
		if f := s.rollFishFromDBWithRules(loc, bait, gearCapKg, bonus, c); f != nil {
			return f
		}
		if gateBlocked {
			return nil
		}
		// 已知水域的鱼群无法匹配时保持空竿。
		ctx, cancel := newDBContext()
		roster, err := s.cachedLocRoster(ctx, c, s.cachedResolveStatLoc(ctx, c, loc))
		cancel()
		if err == nil && len(roster) > 0 {
			return nil
		}
	}
	return s.rollFishPoolsWithRules(loc, gearCapKg, bonus, c)
}

// rollFishFromDB 根据静态统计判鱼：地点名册提供鱼种，捕获计数提供权重，
// 饵效调整权重，体重按鱼种分布采样，档位由重量决定，体长由鱼种参数计算。
// 地点无数据时返回 nil，由调用方回退内置鱼池。
func (s *Server) rollFishFromDB(loc, bait string) *RolledFish {
	return s.rollFishFromDBWithRules(loc, bait, 0, fishingSkillBonus{BiteSpeed: 1})
}

func (s *Server) rollFishFromDBWithRules(loc, bait string, gearCapKg float64, bonus fishingSkillBonus, contexts ...fishRollContext) *RolledFish {
	c := rollContext(contexts)
	if c.loc == "" {
		c.loc = loc
	}
	if c.baits == nil {
		c.baits = []string{bait}
	}
	strict := s.tunableF("fish_bait_rules_enabled", 0) == 1
	distribution := s.tunableF("fish_distribution_enabled", 0) == 1
	cctx, cancel := newDBContext()
	defer cancel()
	statLoc := s.cachedResolveStatLoc(cctx, c, loc)
	if statLoc == "" {
		return nil
	}
	s.prepareFishRollRuntime(cctx, &c, statLoc)
	roster, err := s.cachedLocRoster(cctx, c, statLoc)
	if err != nil || len(roster) == 0 {
		return nil
	}
	keys := make([]string, 0, len(roster))
	wts := make([]float64, 0, len(roster))
	for _, r := range roster {
		keys = append(keys, r.FishKey)
		wts = append(wts, r.Catches)
	}
	// 管理后台鱼口覆盖：静态名册保持不变，覆盖值和额外鱼种在运行时叠加。
	// 若所有有效权重都被关成 0，则忽略整组覆盖，避免 weightedChoice 落到
	// 最后一个已禁用的鱼种。
	if s.DB != nil {
		if ovs, oerr := s.DB.FishWeightOverrides(cctx, statLoc); oerr == nil && len(ovs) > 0 {
			seen := make(map[string]int, len(keys))
			for i, key := range keys {
				seen[key] = i
			}
			base := append([]float64(nil), wts...)
			hasPositive := false
			for key, ov := range ovs {
				i, ok := seen[key]
				if !ok {
					keys = append(keys, key)
					wts = append(wts, 0)
					i = len(wts) - 1
					seen[key] = i
				}
				if !ov.Enabled || ov.Weight <= 0 {
					wts[i] = 0
					continue
				}
				wts[i] = ov.Weight
				hasPositive = true
			}
			if !hasPositive && !strict && !distribution && s.tunableF("fish_weather_enabled", 0) != 1 {
				copy(wts, base)
				keys = keys[:len(roster)]
				wts = wts[:len(roster)]
			}
		}
	}
	// 硬性鱼口资格门（bite_gate_enabled，默认关）：拟饵不喂非掠食鱼、
	// 天然饵按攻略+生态双票、水层超界只留极小杂口。剔空整杆走
	// 「本轮无符合条件的鱼」重排。空因写进 c.audit（诊断日志用）。
	markEmpty := func(reason string) {
		if c.audit != nil {
			c.audit.emptyReason = reason
		}
	}
	if gate := s.biteGateConfig(); gate.enabled {
		keys, wts = s.applyBiteGates(cctx, keys, wts, c, gate, statLoc)
		if len(keys) == 0 {
			markEmpty("食性/水层硬门")
			if c.gateBlocked != nil {
				*c.gateBlocked = true
			}
			return nil
		}
	}
	// 区域固定鱼种名册（fish_zone，后台可编辑，默认无配置=不限制）：
	// 落点命中独占区只出名单鱼种，命中增益区名单内加权、名单外打折。
	if zk, zw, hit := s.applyFishZoneRoster(cctx, statLoc, keys, wts, c); hit {
		keys, wts = zk, zw
		if len(keys) == 0 {
			markEmpty("区域名册（独占区无交集）")
			if c.gateBlocked != nil {
				*c.gateBlocked = true
			}
			return nil
		}
	}
	// 生态编辑器：手涂权重覆盖 + 手涂热点零和聚团。二者都只改权重，
	// 不增删鱼种；预抽鱼路径已在候选表里走过同一套链，不能重复作用。
	if pk, pw, hit := s.applyFishPaint(cctx, statLoc, keys, wts, c); hit && c.forcedSpecies == "" {
		keys, wts = pk, pw
		if len(keys) == 0 {
			markEmpty("鱼群设置分布（全被过滤）")
			if c.gateBlocked != nil {
				*c.gateBlocked = true
			}
			return nil
		}
	}
	if c.forcedSpecies == "" {
		s.applyFishHotspot(cctx, statLoc, keys, wts, c)
	}
	interests := map[string]float64{}
	if strict {
		base := map[string]float64{}
		for i, key := range keys {
			base[key] = wts[i]
		}
		keys, wts = s.filterFishBaitSet(statLoc, c.baits, keys, wts, c.now, c)
		if len(keys) == 0 {
			markEmpty("饵料规则（strict）")
			return nil
		}
		for i, key := range keys {
			interests[key] = math.Min(1, wts[i]/base[key]/maxBaitPreference)
		}
	}
	// Regional queries capture bait/skill weights once, then apply the same
	// distribution function to every region without rerunning the DB pipeline.
	if distribution && c.forcedSpecies == "" && (c.query == nil || !c.query.regional) {
		applyFishDistribution(statLoc, keys, wts, c)
		if !slices.ContainsFunc(wts, func(w float64) bool { return w > 0 }) {
			markEmpty("分布散布（本时段本格无鱼）")
			return nil
		}
	}
	for i, key := range keys {
		wts[i] *= s.fishBiteEnvironmentWeight(cctx, key, c)
	}
	applyFishSpotBias(keys, wts, c.runtime.spotPref, c.runtime.spotData)
	// 窝料吸引：把落点格子里那锅料的食性亲和乘到候选权重上。
	// 关掉 groundbait_enabled 时这里一行都不执行。
	s.applyGroundbaitWeight(cctx, &c, keys, wts)
	if !slices.ContainsFunc(wts, func(w float64) bool { return w > 0 }) {
		markEmpty("生态/窝料权重归零")
		return nil
	}
	// companion 周纪录饵效（config bait_pref_scale / bait_pref_weight_shift；
	// 缺表=空，运行中性）。tier：top5=3 / top20=2 / 在列=1 → ×8/×4/×2；
	// 未在列 ×(0.9 - 0.6×覆盖度)（覆盖度 = total_evidence/200，封顶 1）。
	//
	// bait_pref_scale 是「这层效果有多强」的强度系数，必须作用在「与 1 的差距」
	// 上（mult^scale），不能整体乘到每个候选上：所有候选同乘一个常数会在
	// weightedChoice 归一化时约掉，等于配了没效果；只有把 ≥1 的倍率推向更强、
	// 把 <1 的倍率压得更低，才会改变鱼种占比。0 表示整层关闭。
	prefScale := s.tunableF("bait_pref_scale", 1.0)
	var tiers map[string]int64
	if !strict && bait != "" && prefScale > 0 {
		tiers = s.applyCompanionBaitWeights(cctx, c, bait, keys, wts, prefScale)
	}
	// 生态发鱼：鱼种已在排咬钩时按候选表抽定，这里只保留该鱼种走体重/等级链。
	if c.forcedSpecies != "" {
		found := false
		for i, key := range keys {
			if key == c.forcedSpecies {
				wts[i] = 1
				found = true
			} else {
				wts[i] = 0
			}
		}
		if !found {
			return nil
		}
	}
	scale := s.tunableF("fish_weight_scale", 1)
	if scale <= 0 {
		scale = 1
	}
	capG := 0.0
	// gearCapKg 是上层按开关计算好的有效上限；0 表示完全不截断。
	if gearCapKg > 0 {
		capG = gearCapKg * 1000
		if capG < 1 {
			return nil
		}
	}
	if c.query != nil {
		s.captureFishQuery(keys, wts, interests, strict, bonus, c, true, func(key string) fishWeightLaw {
			return s.weightLawDB(cctx, key, s.baitWeightModeForRoll(key, c.baits, c), scale, capG, c)
		})
		return nil
	}
	for range len(keys) {
		if !slices.ContainsFunc(wts, func(w float64) bool { return w > 0 }) {
			return nil
		}
		key := weightedChoice(keys, wts)
		var w, grade int64
		var huntReady fishHuntReadiness
		var hunt *fishHuntState
		hookMatched := false
		if s.huntStateEnabled() && c.uid > 0 {
			func() {
				defer s.lockHunt(c.uid)()
				hunt = s.huntForRoll(cctx, c)
				w, grade, huntReady, hookMatched = s.sampleHuntWeight(cctx, key,
					s.baitWeightModeForRoll(key, c.baits, c), scale, capG, c, hunt)
				if w > 0 {
					s.recordHuntBite(cctx, hunt)
				}
			}()
		} else {
			sample := func() float64 {
				return float64(s.sampleWeightDB(cctx, key, s.baitWeightModeForRoll(key, c.baits, c), scale, capG, c))
			}
			w = int64(s.applyRollTrophyLuck(sample(), bonus.TrophyLuck, sample))
		}
		if w == 0 {
			for i, candidate := range keys {
				if candidate == key {
					wts[i] = 0
				}
			}
			continue
		}
		interest := 1.0
		// 预抽鱼已过食性/昼夜/权重门，这里按中性兴趣放行，避免空轮。
		if strict && c.forcedSpecies == "" {
			interest = interests[key]
		}
		// lurePromised 时这一杆的出鱼率骰已经命中（见 lure_cast_hit_percent）：
		// 接受骰只负责"鱼愿不愿意开口"的相对差异，不能再否决已经承诺的杆。
		if c.forRig && c.forcedSpecies == "" && !c.lurePromised && !c.acceptHappyHourBite(fishingBaitInterest(interest, bonus), s.weatherFishActivity(key, c)) {
			markEmpty("逐鱼吃口骰未过")
			return nil
		}
		if grade <= 0 {
			grade = s.rollGradeForRoll(cctx, key, w, c)
		}
		lk, lp := s.cachedSpeciesLengthKP(cctx, c, key)
		length := speciesLengthM(key, lk, lp, float64(w))
		length = math.Round(length*100000) / 100000
		f := &RolledFish{
			FishGUID:         newFishGUID(),
			Species:          key,
			Grade:            grade,
			WeightG:          w,
			LengthM:          length,
			HookSpawnMatched: hookMatched,
		}
		if hunt != nil {
			f.HuntLoc, f.HuntSpot = hunt.Loc, hunt.Spot
			f.HuntStage = huntReady.Stage
			f.HuntStageKnown = true
		}
		s.applyHookBiteQuality(f, c.hook)
		if tiers[key] > 0 {
			s.log.Info("roll_from_db 命中饵效", "鱼种", key, "重量", w, "tier", tiers[key])
		}
		// 咬钩落点审计：世界坐标 + 40m 网格 + 命中的区域名册（后台划区对账用）。
		// resolveFishZone 与 applyFishZoneRoster 同源（缓存复用），纯查不改判鱼结果。
		s.log.Info("咬钩落点", "鱼种", key, "x", math.Round(c.x), "z", math.Round(c.z),
			"网格", fishArea(statLoc, c), "名册区域", zoneHitNote(s.fishZonesFor(cctx, statLoc), c),
			"海图区号", c.runtime.chartZoneLabel(), "攻略标深", c.runtime.guideSpotLabel())
		if hunt != nil {
			s.log.Info("发鱼阶段", "uid", c.uid, "loc", hunt.Loc, "spot", hunt.Spot,
				"stage", s.fishHuntStageName(huntReady.Mode, huntReady.Stage), "A", roundTo(huntReady.A, 3),
				"E", roundTo(huntReady.E, 3), "G", roundTo(huntReady.G, 3),
				"P", roundTo(huntReady.P, 3), "Q", roundTo(huntReady.Q, 3),
				"grade", grade)
		}
		return f
	}
	return nil
}

// 关闭食性规则时，组合饵按各鱼种的最高偏好档位调整鱼种权重。
// 渔获归属仍按每份饵各自的倍率抽取，不能把组合倍率算给每个槽。
func (s *Server) applyCompanionBaitWeights(ctx context.Context, c fishRollContext, bait string, keys []string, wts []float64, scale float64) map[string]int64 {
	ids := []string{bait}
	if c.baitScores != nil {
		ids = c.baits
	}
	byBait := []map[string]int64{s.cachedBaitTiers(ctx, c, ids[0])}
	for _, id := range ids[1:] {
		byBait = append(byBait, s.cachedBaitTiers(ctx, c, id))
	}
	if !slices.ContainsFunc(byBait, func(tiers map[string]int64) bool { return len(tiers) > 0 }) {
		return nil
	}
	meta := s.cachedCompanionEvidence(ctx, c)
	best := byBait[0]
	if len(ids) > 1 {
		best = make(map[string]int64)
	}
	for i, key := range keys {
		coverage := math.Min(1, float64(meta[key])/200)
		unlisted := 0.9 - 0.6*coverage
		var strongest float64
		for j, id := range ids {
			mult := unlisted
			if tier := byBait[j][key]; tier > 0 {
				if len(ids) > 1 {
					best[key] = max(best[key], tier)
				}
				mult = companionTierMult(tier)
			}
			score := baitPrefScale(mult, scale)
			c.recordBaitScore(key, id, score)
			strongest = max(strongest, score)
		}
		wts[i] *= strongest
	}
	return best
}

// baitPrefScale 把饵效基础倍率按「饵料影响力」拉伸到与 1 的偏差方向。
//
// mult 是这层给出的原倍率（≥1 表示饵对口、<1 表示不对口）；scale>1 让对口鱼
// 更集中、不对口鱼更少，0<scale<1 反过来把差距拉平，scale=0 由调用方整层关闭。
// 直接乘 scale 不行：所有候选同乘一个常数在归一化时会被约掉。
func baitPrefScale(mult, scale float64) float64 {
	if mult <= 0 || scale <= 0 {
		return mult
	}
	if scale == 1 {
		return mult
	}
	return math.Pow(mult, scale)
}

// companionTierMult 将饵效档位转换为权重倍率。
func companionTierMult(tier int64) float64 {
	switch tier {
	case 3:
		return 8.0
	case 2:
		return 4.0
	case 1:
		return 2.0
	}
	return 1.0
}

// baitWeightMode 沿用饵效档位偏移峰值，组合饵取最强证据，缺少证据时保持原分布。
func (s *Server) baitWeightMode(species string, baits []string) float64 {
	return s.baitWeightModeForRoll(species, baits, fishRollContext{})
}

func (s *Server) baitWeightModeForRoll(species string, baits []string, c fishRollContext) float64 {
	if s.DB == nil || s.tunableF("bait_pref_scale", 1) <= 0 {
		return 1
	}
	shift := s.tunableF("bait_pref_weight_shift", 1)
	if shift == 0 {
		return 1
	}
	tier := int64(0)
	seen := map[string]bool{}
	for _, bait := range baits {
		if bait == "" || seen[bait] {
			continue
		}
		seen[bait] = true
		ctx, cancel := newDBContext()
		tier = max(tier, s.cachedBaitTiers(ctx, c, bait)[species])
		cancel()
	}
	if tier < 2 {
		return 1
	}
	mode := 1 + 0.12*float64(tier)*shift
	if mode <= 0 || math.IsNaN(mode) || math.IsInf(mode, 0) {
		return 1
	}
	return mode
}

// weightSkewK 右偏钟形的右尾拉伸系数。
// 过大会把绝大多数体重压到平均值附近；1.6 能让小、中、大个体分布更明显。
const weightSkewK = 1.6

// sampleWeightDB 按鱼种自然体重分布采样。
// 在自然体重范围与装备上限的交集中按对数正态分布采样。
func (s *Server) sampleWeightDB(ctx context.Context, key string, modeMult, scale, capG float64, c fishRollContext) int64 {
	// 控制台可配置的档位比例（未达标/合格/奖杯/蓝冠）优先；
	// 抽样与最终判档必须共用 settleStatics 同一真源，避免鱼档占比失真。
	if s.tunableF("grade_ratio_enabled", 1) == 1 {
		settle := s.cachedSettleStatics(ctx, c, key)
		ratioLines := cachedGradeLines{
			val: &settle[0], trophy: &settle[1], blue: &settle[2],
			lureSizeCM: lureLengthCM(c),
		}
		// 「未达标」档的下界取该鱼种自然最小体重（species_weight.min_g）。
		if minG, ok := s.cachedSpeciesMinG(ctx, c, key); ok {
			ratioLines.minG = &minG
		} else if floor := belowGradeFloorFromVal(settle[0]); floor > 0 {
			// min_g 未登记时用达标线按比例推下界，钳到 [1, 50] g。
			ratioLines.minG = &floor
		}
		if w, ok := s.sampleWeightByGradeRatio(ratioLines, modeMult, scale, capG); ok {
			return w
		}
	}
	model := s.weightModelDB(ctx, key, modeMult, scale, capG, c)
	lo, hi, mu, sd := model.lower, model.upper, model.mu, model.sd
	if hi <= lo {
		return 0
	}
	logLo, logHi := math.Log(lo), math.Log(hi)
	peak := math.Max(logLo, math.Min(logHi, mu))
	peakZ := (peak - mu) / sd
	for range 128 {
		x := logLo + rand.Float64()*(logHi-logLo)
		z := (x - mu) / sd
		if rand.Float64() <= math.Exp((peakZ*peakZ-z*z)/2) {
			scaled := math.Max(1, math.Round(math.Exp(x)*scale))
			if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) {
				continue
			}
			if capG <= 0 || scaled <= capG {
				return int64(scaled)
			}
		}
	}
	return 0
}

// rollGradeDB 根据重量和 species_weight 的三个阈值确定鱼档位。
// trophy_g 是达标线，trophy_line_g 是奖杯线，super_trophy_line_g 是蓝冠线；
// 缺少某个阈值时只使用已有的分界。
func (s *Server) rollGradeDB(ctx context.Context, key string, weightG int64) int64 {
	lines := s.settleStatics(ctx, key)
	return gradeFromLines(&lines[0], &lines[1], &lines[2], weightG)
}

// gradeRatioBand 一个档位的重量区间（g），下界含、上界开。
type gradeRatioBand struct {
	grade  int64
	lo, hi float64
}

// Shared deterministic bands for grade-ratio sampling and read-only inspection.
type fishGradeRatioModel struct {
	bands              []gradeRatioBand
	weights            []float64
	total, scale, capG float64
}

// belowGradeFloorFromVal 由达标线推「未达标」档兜底下界：达标线的 15%，
// 钳到 [1, 50] g。达标线未知（≤0）时返回 0 表示无兜底。
func belowGradeFloorFromVal(valG int64) int64 {
	if valG <= 0 {
		return 0
	}
	f := int64(math.Round(float64(valG) * 0.15))
	if f < 1 {
		f = 1
	}
	if f > 50 {
		f = 50
	}
	return f
}

// lureLengthCM 返回本次中鱼拟饵的长度（厘米）。非拟饵、或非路亚/海钓钓组
// 返回 0；长度区间按 [3, 38] cm 处理。
func lureLengthCM(c fishRollContext) float64 {
	if c.runtime == nil || !c.runtime.lureKnown {
		return 0
	}
	if !rigTypeLureFamily[c.rigType] && !marineRigType(c.rigType) {
		return 0
	}
	return c.runtime.lure.SizeCM
}

// lureLengthFloorFactor 用两段线性曲线把拟饵长度 [3,38]cm 映射为最小鱼
// 重量向达标线抬升的比例，直接控制未达标率：
//
//	3cm  → 0     未达标率保持配置的 grade_pct_below（默认 3%）
//	16cm → 0.95  未达标率约为配置值的 5%
//	38cm → 1     未达标率 0（巨型软饵不再出未达标个体）
//
// 两段内都是线性插值，覆盖 [3,38] 全部长度，而不是只定义三个端点。
func lureLengthFloorFactor(sizeCM float64) float64 {
	switch {
	case sizeCM <= 3:
		return 0
	case sizeCM <= 16:
		return 0.95 * (sizeCM - 3) / 13
	case sizeCM <= 38:
		return 0.95 + 0.05*(sizeCM-16)/22
	default:
		return 1
	}
}

func (s *Server) gradeRatioModel(l cachedGradeLines, modeMult, scale, capG float64) (fishGradeRatioModel, bool) {
	if s.tunableF("grade_ratio_enabled", 1) != 1 {
		return fishGradeRatioModel{}, false
	}
	// 缩放参数不可表示（NaN/Inf/<=0）时按"不可钓"处理，避免溢出成 MinInt64。
	if math.IsNaN(scale) || math.IsInf(scale, 0) || scale <= 0 {
		return fishGradeRatioModel{}, true
	}
	var vf, trof, supf float64
	if l.val != nil {
		vf = float64(*l.val)
	}
	if l.trophy != nil {
		trof = float64(*l.trophy)
	}
	if l.blue != nil {
		supf = float64(*l.blue)
	}
	// 未达标档下界：有鱼种自然最小体重且低于达标线时直接采用；否则与
	// sampleWeightDB 的兜底共用同一口径——达标线的 15%、钳到 [1, 50] g。
	lo := 1.0
	if vf > 0 {
		lo = float64(belowGradeFloorFromVal(int64(math.Round(vf))))
	}
	if l.minG != nil && *l.minG > 0 && float64(*l.minG) < vf {
		lo = float64(*l.minG)
	}
	// 拟饵越长，目标鱼体型越大：把最小鱼重量从兜底向达标线抬升，
	// 并同步压缩未达标档占比，避免"大饵仍频繁出小鱼未达标"。
	lureGain := lureLengthFloorFactor(l.lureSizeCM)
	if lureGain > 0 && vf > lo {
		lo += (vf - lo) * lureGain
	}
	bands := make([]gradeRatioBand, 0, 4)
	if vf > lo {
		bands = append(bands, gradeRatioBand{1, lo, vf}) // 未达标
	}
	qLo, qHi := lo, 0.0
	if vf > 0 {
		qLo = vf
	}
	switch {
	case trof > 0:
		qHi = trof
	case supf > 0:
		qHi = supf * 0.98
	default:
		qHi = qLo * 6
	}
	if qHi > qLo {
		bands = append(bands, gradeRatioBand{2, qLo, qHi}) // 合格
	}
	if trof > 0 && supf > trof {
		bands = append(bands, gradeRatioBand{3, trof, supf}) // 奖杯
	}
	if supf > 0 {
		bands = append(bands, gradeRatioBand{4, supf, supf * 1.15}) // 蓝冠
	}
	if len(bands) == 0 {
		return fishGradeRatioModel{}, false
	}
	// 装备上限远低于该鱼种奖杯线（< 7.2%，与旧标定 lo=M*0.12 同量级）时，
	// 认为该鱼种在当前钓组下不可钓，交给上层换鱼种或空竿。
	if capG > 0 {
		ref := trof
		if ref <= 0 {
			ref = supf
		}
		if ref > 0 && capG/scale < ref*0.072 {
			return fishGradeRatioModel{}, true
		}
	}
	w := map[int64]float64{
		1: s.tunableF("grade_pct_below", 3) * (1 - lureGain),
		2: s.tunableF("grade_pct_qualified", 87.5),
		3: s.tunableF("grade_pct_trophy", 9),
		4: s.tunableF("grade_pct_super", 0.5),
	}
	usable := make([]gradeRatioBand, 0, len(bands)) // 档位比例是后台配置的绝对占比：饵效倍率只影响鱼种和体重分布，
	// 不得再把“合格”份额挪给“奖杯”，否则实际上星率会高于面板显示值。
	_ = modeMult

	wts := make([]float64, 0, len(bands))
	total := 0.0
	for _, b := range bands {
		if capG > 0 && capG/scale < b.lo*0.999 {
			continue // 装备上限够不到该档起点
		}
		if w[b.grade] <= 0 {
			continue
		}
		usable = append(usable, b)
		wts = append(wts, w[b.grade])
		total += w[b.grade]
	}
	if len(usable) == 0 || total <= 0 {
		return fishGradeRatioModel{}, false
	}
	return fishGradeRatioModel{bands: usable, weights: wts, total: total, scale: scale, capG: capG}, true
}

func (s *Server) sampleWeightByGradeRatio(l cachedGradeLines, modeMult, scale, capG float64) (int64, bool) {
	model, handled := s.gradeRatioModel(l, modeMult, scale, capG)
	if !handled || model.total <= 0 {
		return 0, handled
	}
	usable, wts, total := model.bands, model.weights, model.total
	r := rand.Float64() * total
	idx := len(usable) - 1
	for i, ww := range wts {
		if r < ww {
			idx = i
			break
		}
		r -= ww
	}
	b := usable[idx]
	a, z := b.lo, b.hi
	if a < 1 {
		a = 1
	}
	if capG > 0 && z > capG/scale {
		z = capG / scale
	}
	var base float64
	if z > a*1.0001 {
		base = math.Exp(math.Log(a) + rand.Float64()*(math.Log(z)-math.Log(a)))
	} else {
		base = a
	}
	val := math.Max(1, math.Round(base*scale))
	if capG > 0 && val > capG {
		val = math.Round(capG)
	}
	if math.IsNaN(val) || math.IsInf(val, 0) || val >= float64(math.MaxInt64) {
		return 0, true
	}
	return int64(val), true
}

func (s *Server) rollGradeForRoll(ctx context.Context, key string, weightG int64, c fishRollContext) int64 {
	lines := s.cachedSettleStatics(ctx, c, key)
	return gradeFromLines(&lines[0], &lines[1], &lines[2], weightG)
}

// gradeFromLines 根据重量和档位线判定档位。
// trophy 与 super 重合时不存在 3 档区间。
func gradeFromLines(val, tro, sup *int64, weightG int64) int64 {
	if tro != nil && sup != nil && *sup <= *tro {
		sup = nil
	}
	if val != nil && weightG < *val {
		return 1
	}
	if tro != nil && weightG < *tro {
		return 2
	}
	if sup != nil && weightG < *sup {
		return 3
	}
	if val == nil && tro == nil && sup == nil {
		return 1
	}
	if tro == nil {
		return 2
	}
	if sup == nil {
		return 3
	}
	return 4
}

// weightedChoice 按权重选择鱼种。
func weightedChoice(keys []string, wts []float64) string {
	total := 0.0
	for _, w := range wts {
		if w > 0 {
			total += w
		}
	}
	if total <= 0 {
		return keys[rand.Intn(len(keys))]
	}
	r := rand.Float64() * total
	var acc float64
	for i, w := range wts {
		if w <= 0 {
			continue
		}
		acc += w
		if r <= acc {
			return keys[i]
		}
	}
	return keys[len(keys)-1]
}

// rollFishPools 在静态鱼库无数据时使用内置鱼池。
func (s *Server) rollFishPools(loc string) *RolledFish {
	return s.rollFishPoolsWithRules(loc, 0, fishingSkillBonus{BiteSpeed: 1})
}

func (s *Server) rollFishPoolsWithRules(loc string, gearCapKg float64, bonus fishingSkillBonus, contexts ...fishRollContext) *RolledFish {
	c := rollContext(contexts)
	c.loc, c.skill = loc, bonus
	runtimeCtx, cancelRuntime := newDBContext()
	s.prepareFishRollRuntime(runtimeCtx, &c, loc)
	cancelRuntime()
	strict := s.tunableF("fish_bait_rules_enabled", 0) == 1
	pool := fishPools[loc]
	if len(pool) == 0 {
		pool = defaultFishPool
	}
	if s.tunableF("fish_distribution_enabled", 0) == 1 {
		return nil
	}
	scale := s.tunableF("fish_weight_scale", 1)
	if scale <= 0 {
		scale = 1
	}
	capG := 0.0
	// 同上：没有生效上限（gearCapKg<=0）时不截断，鱼池按原分布投放。
	if gearCapKg > 0 {
		capG = poolWeightCapG(gearCapKg, bonus.FightTolerance)
		if capG > 0 {
			eligible := make([]fishPoolEntry, 0, len(pool))
			for _, entry := range pool {
				if float64(entry.minG)*scale < capG {
					eligible = append(eligible, entry)
				}
			}
			pool = eligible
			if len(pool) == 0 {
				return nil
			}
		}
	}
	keys := make([]string, len(pool))
	wts := make([]float64, len(pool))
	for i, p := range pool {
		keys[i] = p.species
		ctx, cancel := newDBContext()
		wts[i] = s.fishBiteEnvironmentWeight(ctx, p.species, c)
		cancel()
	}
	if gate := s.biteGateConfig(); gate.enabled {
		ctx, cancel := newDBContext()
		keys, wts = s.applyBiteGates(ctx, keys, wts, c, gate, "")
		cancel()
		if len(keys) == 0 {
			return nil
		}
	}
	if !slices.ContainsFunc(wts, func(w float64) bool { return w > 0 }) {
		return nil
	}
	interest := 1.0
	if strict && c.baits != nil {
		keys, wts = s.filterFishBaitSet("", c.baits, keys, wts, c.now, c)
		if len(keys) == 0 {
			return nil
		}
	}
	if c.query != nil {
		interests := map[string]float64{}
		if strict {
			for i, key := range keys {
				interests[key] = math.Min(1, wts[i]/maxBaitPreference)
			}
		}
		s.captureFishQuery(keys, wts, interests, strict, bonus, c, false, func(key string) fishWeightLaw {
			for _, entry := range pool {
				if entry.species == key {
					return s.poolWeightLaw(entry, scale, capG, c)
				}
			}
			return fishWeightLaw{}
		})
		return nil
	}
	key := weightedChoice(keys, wts)
	if strict {
		for i := range keys {
			if keys[i] == key {
				interest = math.Min(1, wts[i]/maxBaitPreference)
				break
			}
		}
	}
	e := pool[0]
	for _, p := range pool {
		if p.species == key {
			e = p
			break
		}
	}
	if c.forRig && !c.lurePromised && !c.acceptHappyHourBite(fishingBaitInterest(interest, bonus), s.weatherFishActivity(e.species, c)) {
		return nil
	}
	// 饵效移动自然峰值，装备只限制可采样的重量范围。
	minG, maxG := float64(e.minG), float64(e.maxG)
	mode := minG + (maxG-minG)*0.3
	mode = math.Max(minG, math.Min(maxG, mode*s.baitWeightModeForRoll(e.species, c.baits, c)))
	upper := maxG
	if capG > 0 {
		upper = math.Min(upper, capG/scale)
	}
	sample := func() float64 { return triangular(minG, maxG, mode, upper) }
	w := s.applyRollTrophyLuck(sample(), bonus.TrophyLuck, sample)
	if w == 0 {
		return nil
	}
	scaled := math.Max(1, math.Round(w*scale))
	if math.IsNaN(scaled) || math.IsInf(scaled, 0) || scaled >= float64(math.MaxInt64) || (capG > 0 && scaled > capG) {
		return nil
	}
	weightG := int64(scaled)
	// 有 species_weight 档位线时按重量判档；缺表时使用内置 valuable 线。
	grade := s.poolGradeForRoll(e, weightG, c)
	// 体长
	lp, ok := lengthSeed[e.species]
	if !ok || lp[0] == 0 {
		lp = [2]float64{defaultSpeciesLengthK, defaultSpeciesLengthP}
	}
	lp[0], lp[1] = calibratedLengthKP(e.species, lp[0], lp[1])
	length := speciesLengthM(e.species, lp[0], lp[1], float64(weightG))
	length = math.Round(length*100000) / 100000

	f := &RolledFish{
		FishGUID: newFishGUID(),
		Species:  e.species,
		Grade:    grade,
		WeightG:  weightG,
		LengthM:  length,
	}
	// 备用池保留原有重量与判档方式，只补齐鱼猎记账和发鱼快照。
	if s.huntStateEnabled() && c.uid > 0 {
		defer s.lockHunt(c.uid)()
		ctx, cancel := newDBContext()
		defer cancel()
		h := s.huntForRoll(ctx, c)
		ready := s.fishHuntReadiness(ctx, f.Species, c, h)
		s.recordHuntBite(ctx, h)
		f.HuntLoc, f.HuntSpot = h.Loc, h.Spot
		f.HuntStage, f.HuntStageKnown = ready.Stage, true
	}
	return f
}

func poolWeightCapG(gearCapKg, fightTolerance float64) float64 {
	if gearCapKg > 0 {
		return gearCapKg * 1000
	}
	return float64(maxMockWeight) * (1.0 + math.Max(0, fightTolerance))
}

// applyTrophyLuck 按技能概率将鱼提升一档，最高为 4 档；无加成时保持原档位。
func applyTrophyLuck(weight, luck float64, sample func() float64) float64 {
	if luck > 0 && rand.Float64() < luck {
		return math.Max(weight, sample())
	}
	return weight
}

// applyRollTrophyLuck 统一按发鱼模式决定奖杯幸运是否参与；档位比例是总开关，
// 开启后任何旧加成都不能改写配置的四档份额。
func (s *Server) applyRollTrophyLuck(weight, luck float64, sample func() float64) float64 {
	if s.gradeRatioEnabled() {
		return weight
	}
	return applyTrophyLuck(weight, luck, sample)
}

func triangular(min, max, mode float64, upperBounds ...float64) float64 {
	r := rand.Float64()
	if len(upperBounds) > 0 && upperBounds[0] < max {
		upper := upperBounds[0]
		if upper <= min {
			return 0
		}
		var cdf float64
		if upper <= mode {
			cdf = (upper - min) * (upper - min) / ((max - min) * (mode - min))
		} else {
			cdf = 1 - (max-upper)*(max-upper)/((max-min)*(max-mode))
		}
		r *= cdf
	}
	if r < (mode-min)/(max-min) {
		return min + math.Sqrt(r*(max-min)*(mode-min))
	}
	return max - math.Sqrt((1-r)*(max-min)*(max-mode))
}

// poolGrade 优先使用 species_weight 档位线；缺表时使用内置池的 valuable 线。
func (s *Server) poolGrade(e fishPoolEntry, weightG int64) int64 {
	return s.rollGradeDB(s.dbCtx(), e.species, weightG)
}

func (s *Server) poolGradeForRoll(e fishPoolEntry, weightG int64, c fishRollContext) int64 {
	ctx, cancel := newDBContext()
	defer cancel()
	return s.rollGradeForRoll(ctx, e.species, weightG, c)
}

// newFishGUID 随机 16B hex，第 13 个 nibble 固定 '9'。
func newFishGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	h := fmt.Sprintf("%x", b[:])
	h = h[:12] + "9" + h[13:]
	return h
}

// ---- 14/14 判鱼推送 ----

// officialSpeciesStatics 保存 f9 到 f20 的鱼种静态参数，重量单位为克。
type fishStatics struct {
	f13 map[int64]float64
	f14 map[int64]float64
	f15 map[int64]float64
	f17 map[int64]float64
	f16 float64 // 激进度/挣脱概率：官方逐鱼种常数（0.13~1.0）
	f18 float64 // 官方逐鱼种常数（既有种落表时未采到差异，显式 1 维持现行为）
	f20 float64
	f9  [2]float64 // A, p
	f10 [2]float64
	f11 [2]float64
	f19 [2]float64
}

var officialSpeciesStatics = map[string]*fishStatics{
	"bream": {
		f13: map[int64]float64{2: 0.35}, f14: map[int64]float64{2: 2.0}, f15: map[int64]float64{2: 50.0},
		f16: 1, f17: map[int64]float64{2: 0.8406126}, f18: 1, f20: 0.9978698,
		f9: [2]float64{0.159245, 0.2656}, f10: [2]float64{0.153964, 0.2191},
		f11: [2]float64{0.0991065, 0.2604}, f19: [2]float64{1.60587e-05, 0.7986},
	},
	"c.carp": {
		f13: map[int64]float64{1: 0.25, 2: 0.35}, f14: map[int64]float64{1: 0.5, 2: 0.5},
		f15: map[int64]float64{1: 4.0, 2: 4.0},
		f16: 1, f17: map[int64]float64{1: 0.8406168, 2: 0.8406168}, f18: 1, f20: 0.9978698,
		f9: [2]float64{0.485972, 0.1722}, f10: [2]float64{0.215219, 0.2493},
		f11: [2]float64{0.227746, 0.1307}, f19: [2]float64{3.18019e-05, 0.7000},
	},
	"c.roach": {
		f13: map[int64]float64{1: 0.30, 2: 0.15}, f14: map[int64]float64{1: 0.6, 2: 0.7},
		f15: map[int64]float64{1: 3.0, 2: 15.0},
		f16: 1, f17: map[int64]float64{1: 0.8406168, 2: 0.8406168}, f18: 1, f20: 0.9978698,
		f9: [2]float64{0.414243, 0.2656}, f10: [2]float64{0.369253, 0.2191},
		f11: [2]float64{0.139494, 0.2604}, f19: [2]float64{1.78540e-05, 0.7986},
	},
	"crucian": {
		f13: map[int64]float64{1: 0.25, 2: 0.35}, f14: map[int64]float64{1: 0.5, 2: 0.5},
		f15: map[int64]float64{1: 4.0, 2: 4.0},
		f16: 1, f17: map[int64]float64{1: 0.8406168, 2: 0.8406168}, f18: 1, f20: 0.9978698,
		f9: [2]float64{0.452706, 0.1941}, f10: [2]float64{0.233332, 0.2355},
		f11: [2]float64{0.206706, 0.1482}, f19: [2]float64{3.18023e-05, 0.7000},
	},
	"e.chub": {
		f13: map[int64]float64{1: 0.35, 2: 0.45}, f14: map[int64]float64{1: 0.6, 2: 0.6},
		f15: map[int64]float64{1: 6.0, 2: 6.0},
		f16: 1, f17: map[int64]float64{1: 0.8406126, 2: 0.7030094}, f18: 1, f20: 0.9978698,
		f9: [2]float64{2.77068, 0.0700}, f10: [2]float64{0.725204, 0.1019},
		f11: [2]float64{0.27588, 0.1533}, f19: [2]float64{1.01401e-04, 0.5211},
	},
	"perch": {
		f13: map[int64]float64{1: 0.15, 2: 0.24}, f14: map[int64]float64{1: 0.4, 2: 0.5},
		f15: map[int64]float64{1: 40.0, 2: 40.0},
		f16: 1, f17: map[int64]float64{1: 0.8995978, 2: 0.8995978}, f18: 1, f20: 0.9979957,
		f9: [2]float64{0.589176, 0.2371}, f10: [2]float64{0.182802, 0.2936},
		f11: [2]float64{0.202101, 0.2187}, f19: [2]float64{3.18016e-05, 0.7000},
	},
	"s.bream": {
		f13: map[int64]float64{2: 0.30}, f14: map[int64]float64{2: 1.2}, f15: map[int64]float64{2: 13.0},
		f16: 1, f17: map[int64]float64{2: 0.8406126}, f18: 1, f20: 0.9978698,
		f9: [2]float64{0.160663, 0.2656}, f10: [2]float64{0.119378, 0.2191},
		f11: [2]float64{0.0792359, 0.2604}, f19: [2]float64{1.77994e-05, 0.7986},
	},
	// 2026-11-13 落表 8 种：19 条官方 14/14 抓包逐种提炼
	// （specs/changes/fight-statics-official-tables/spec.md，tmp_analysis/extract 解码）。
	// f13/f14/f15/f17 按档 gradeMapVal（单档样本存样本档位，缺档回落同值）；
	// f9/f10/f11 多样本 pow 最小二乘拟合（g_carp 5 样本）、单样本存常数（p=0，待补包改 pow）；
	// f16/f18/f20 逐鱼种常数。f19 仅 taran 有浮钓真值（0.00204695@611g），
	// 其余样本均为非浮钓 rig（官方非浮钓 f19 恒 1，buildFish27 按钓法覆盖），
	// 种级 f19 留零走 fallbackFightStatics 体重插值，浮钓族口径不回退。
	"g_carp": {
		f13: map[int64]float64{2: 0.60}, f14: map[int64]float64{2: 1.20}, f15: map[int64]float64{2: 6.0},
		f16: 1, f17: map[int64]float64{2: 0.945041}, f18: 0.950344, f20: 0.999763,
		f9: [2]float64{0.396833, 0.178503}, f10: [2]float64{1.218483, 0.035711},
		f11: [2]float64{0.251756, 0.120613},
	},
	"b_carp": {
		f13: map[int64]float64{2: 0.65}, f14: map[int64]float64{2: 1.20}, f15: map[int64]float64{2: 6.0},
		f16: 1, f17: map[int64]float64{2: 0.945114}, f18: 0.950416, f20: 0.999765,
		f9: [2]float64{1.92761, 0}, f10: [2]float64{1.67074, 0}, f11: [2]float64{0.731901, 0},
	},
	"carp": {
		f13: map[int64]float64{1: 0.20}, f14: map[int64]float64{1: 1.00}, f15: map[int64]float64{1: 6.0},
		f16: 1, f17: map[int64]float64{1: 0.927123}, f18: 0.944333, f20: 0.999774,
		f9: [2]float64{1.46609, 0}, f10: [2]float64{1.06575, 0}, f11: [2]float64{0.633218, 0},
	},
	"n.pike": {
		f13: map[int64]float64{2: 0.50}, f14: map[int64]float64{2: 1.00}, f15: map[int64]float64{2: 20.0},
		f16: 1, f17: map[int64]float64{2: 0.973469}, f18: 0.993922, f20: 0.999839,
		f9: [2]float64{4.46105, 0}, f10: [2]float64{1.41526, 0}, f11: [2]float64{1.09221, 0},
	},
	"merlang": {
		f13: map[int64]float64{1: 0.50}, f14: map[int64]float64{1: 25.0}, f15: map[int64]float64{1: 200.0},
		f16: 0.251768, f17: map[int64]float64{1: 0.947264}, f18: 0.941456, f20: 0.99973,
		f9: [2]float64{4.60922, 0}, f10: [2]float64{1.29599, 0}, f11: [2]float64{1.06092, 0},
	},
	"piksha": {
		f13: map[int64]float64{2: 0.50}, f14: map[int64]float64{2: 20.0}, f15: map[int64]float64{2: 250.0},
		f16: 0.129192, f17: map[int64]float64{2: 0.994663}, f18: 0.99352, f20: 0.999811,
		f9: [2]float64{5.15528, 0}, f10: [2]float64{1.86211, 0}, f11: [2]float64{1.13106, 0},
	},
	"taran": {
		f13: map[int64]float64{2: 0.40}, f14: map[int64]float64{2: 0.80}, f15: map[int64]float64{2: 16.0},
		f16: 1, f17: map[int64]float64{2: 0.692334}, f18: 1, f20: 0.999452,
		f9: [2]float64{2.47531, 0}, f10: [2]float64{1.48324, 0}, f11: [2]float64{0.734414, 0},
		f19: [2]float64{0.00204695, 0},
	},
	"b_gill": {
		f13: map[int64]float64{1: 0.45}, f14: map[int64]float64{1: 0.45}, f15: map[int64]float64{1: 10.0},
		f16: 1, f17: map[int64]float64{1: 0.94152}, f18: 0.929121, f20: 0.999804,
		f9: [2]float64{2.98462, 0}, f10: [2]float64{1.06095, 0}, f11: [2]float64{0.737278, 0},
	},
}

// fishGroupFightStatics 未实测鱼种的习性组兜底静态参数（搏鱼脱钩方案 §五B /
// P3 §五）：海水组 = merlang+piksha 两样本均值（鳕科/鲽科细分待 P3 锚点补抓），
// 鲤科组 f9 沿用 g_carp pow、其余取方案约值与鲤科锚点均值。其余组按常见
// 体型/行为补组值：鲑科会冲、伏击鱼会突然发力、鲶/鲟沉重、鳗鱼持续扭动、
// 小型鱼动作碎。组值是经验标定，不等于官服逐鱼种真值；拿到官方 14/14
// 样本后应由 officialSpeciesStatics 逐种覆盖。
var fishGroupFightStatics = map[string]*fishStatics{
	"marine": {
		f13: map[int64]float64{1: 0.50}, f14: map[int64]float64{1: 22.5}, f15: map[int64]float64{1: 225.0},
		f16: 0.19048, f17: map[int64]float64{1: 0.970964}, f18: 0.967488, f20: 0.9997705,
		f9: [2]float64{4.88225, 0}, f10: [2]float64{1.57905, 0}, f11: [2]float64{1.09599, 0},
	},
	"cyprinid": {
		f13: map[int64]float64{1: 0.35}, f14: map[int64]float64{1: 1.00}, f15: map[int64]float64{1: 6.0},
		f16: 1, f17: map[int64]float64{1: 0.93}, f18: 0.948364, f20: 0.999767,
		f9: [2]float64{0.401, 0.179}, f10: [2]float64{1.6, 0}, f11: [2]float64{0.71, 0},
	},
	// 鲑科：中速持续发力，伴随短促冲刺；低于海鱼的外冲幅度，但明显高于
	// 小鲫鱼兜底。
	"salmonid": {
		f13: map[int64]float64{1: 0.35, 2: 0.35}, f14: map[int64]float64{1: 1.20, 2: 1.20},
		f15: map[int64]float64{1: 60.0, 2: 60.0},
		f16: 0.70, f17: map[int64]float64{1: 0.75, 2: 0.75}, f18: 0.96, f20: 0.9995,
		f9: [2]float64{3.80, 0}, f10: [2]float64{1.20, 0}, f11: [2]float64{0.85, 0},
	},
	// 伏击鱼：平时沉稳，受惊后短距离爆发；动作幅度比鲑科大。
	"ambush": {
		f13: map[int64]float64{1: 0.18, 2: 0.24}, f14: map[int64]float64{1: 0.70, 2: 0.70},
		f15: map[int64]float64{1: 50.0, 2: 50.0},
		f16: 0.90, f17: map[int64]float64{1: 0.80, 2: 0.80}, f18: 0.98, f20: 0.9995,
		f9: [2]float64{3.20, 0}, f10: [2]float64{1.10, 0}, f11: [2]float64{0.80, 0},
	},
	// 鲶科：低速大扭矩，冲刺少但持续拉拽明显。
	"catfish": {
		f13: map[int64]float64{1: 0.35, 2: 0.35}, f14: map[int64]float64{1: 1.50, 2: 1.50},
		f15: map[int64]float64{1: 60.0, 2: 60.0},
		f16: 0.60, f17: map[int64]float64{1: 0.80, 2: 0.80}, f18: 0.95, f20: 0.9995,
		f9: [2]float64{3.50, 0}, f10: [2]float64{1.20, 0}, f11: [2]float64{0.90, 0},
	},
	// 鲟科：重量级、持续强拉，动作不快但很难收线。
	"sturgeon": {
		f13: map[int64]float64{1: 0.40, 2: 0.40}, f14: map[int64]float64{1: 2.00, 2: 2.00},
		f15: map[int64]float64{1: 80.0, 2: 80.0},
		f16: 0.70, f17: map[int64]float64{1: 0.80, 2: 0.80}, f18: 0.95, f20: 0.9995,
		f9: [2]float64{4.00, 0}, f10: [2]float64{1.30, 0}, f11: [2]float64{1.00, 0},
	},
	// 鳗鱼：持续扭动、方向变化多，单次拉力不大。
	"eel": {
		f13: map[int64]float64{1: 0.30, 2: 0.30}, f14: map[int64]float64{1: 0.80, 2: 0.80},
		f15: map[int64]float64{1: 30.0, 2: 30.0},
		f16: 0.80, f17: map[int64]float64{1: 0.80, 2: 0.80}, f18: 0.95, f20: 0.9995,
		f9: [2]float64{3.00, 0}, f10: [2]float64{1.00, 0}, f11: [2]float64{0.70, 0},
	},
	// 小型鱼：动作碎、幅度小，但不应继续掉进大鱼的参数里。
	"small": {
		f13: map[int64]float64{1: 0.25, 2: 0.30}, f14: map[int64]float64{1: 0.40, 2: 0.40},
		f15: map[int64]float64{1: 8.0, 2: 8.0},
		f16: 1.0, f17: map[int64]float64{1: 0.84, 2: 0.84}, f18: 0.95, f20: 0.9995,
		f9: [2]float64{2.80, 0}, f10: [2]float64{1.00, 0}, f11: [2]float64{0.70, 0},
	},
	// 鲨鱼/顶级掠食者：外冲和持续拉力都按海鱼最高档。
	"apex": {
		f13: map[int64]float64{1: 0.50}, f14: map[int64]float64{1: 22.5}, f15: map[int64]float64{1: 225.0},
		f16: 0.19048, f17: map[int64]float64{1: 0.970964}, f18: 0.967488, f20: 0.9997705,
		f9: [2]float64{4.88225, 0}, f10: [2]float64{1.57905, 0}, f11: [2]float64{1.09599, 0},
	},
	// 未归组鱼种：给中性偏强的兜底，不再使用小鲫鱼 f14=0.5/f15=4。
	"default": {
		f13: map[int64]float64{1: 0.30, 2: 0.35}, f14: map[int64]float64{1: 0.80, 2: 0.80},
		f15: map[int64]float64{1: 20.0, 2: 20.0},
		f16: 0.90, f17: map[int64]float64{1: 0.84, 2: 0.84}, f18: 0.95, f20: 0.9995,
		f9: [2]float64{2.50, 0}, f10: [2]float64{0.90, 0}, f11: [2]float64{0.60, 0},
	},
}

// reloadMarineFishKeys 从静态库加载海图鱼种集合。海图经 loc_alias 解析
// （level_012_north_sea → 挪威海，唯一海图），该图鱼种与 17 张淡水图零交叉
// （2026-11-15 实查 static.sqlite3），海图鱼种即纯海水集合。集合为空或查询
// 失败时保留 nil，fishMarineGroupHit 回退词表判定，不阻断启动。
func (s *Server) reloadMarineFishKeys(ctx context.Context) (int, error) {
	if s == nil || s.DB == nil {
		return 0, nil
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
		SELECT DISTINCT f.fish_key
		FROM loc_fish f
		JOIN loc_alias a ON a.loc = f.loc
		WHERE a.alias = 'level_012_north_sea'`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	keys := make(map[string]bool, 64)
	for rows.Next() {
		var key string
		if rows.Scan(&key) == nil && strings.TrimSpace(key) != "" {
			keys[strings.ToLower(strings.TrimSpace(key))] = true
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(keys) == 0 {
		return 0, fmt.Errorf("loc_fish/loc_alias 无海图鱼种，海水组回退词表判定")
	}
	s.marineFishMu.Lock()
	s.marineFishKeys = keys
	s.marineFishMu.Unlock()
	return len(keys), nil
}

// fishMarineGroupHit 海水组兜底判定（搏鱼脱钩方案 §五B 的归组输入）：
// 优先静态库海图归属——词表是手写关键词，北海鱼种 meagre/x_gladius/m_zubatka
// 等不在表内（zubatka 反被归进淡水 small 组），今晚 2026-11-15 四次 f0=2 脱钩
// 全部栽在这里；词表 marine 命中兜底静态库未收录的海鱼。marineFishKeys 为
// nil（静态库不可用）时纯词表，行为与落表前一致。
func (s *Server) fishMarineGroupHit(species string) bool {
	sp := strings.ToLower(strings.TrimSpace(species))
	if s != nil {
		s.marineFishMu.RLock()
		hit := s.marineFishKeys != nil && s.marineFishKeys[sp]
		s.marineFishMu.RUnlock()
		if hit {
			return true
		}
	}
	return fishFightArchetypeFor(species) == fishFightArchetypes["marine"]
}

// fishCurveArchetypeFor 曲线池/耐力层的海图归属兜底：词表把海鱼落进
// default/small 两个通用桶时改归 marine（官方 merlang 曲线池、耐力倍率
// 1.18），与搏鱼脱钩方案 §五B「组键也回退 CurvePool」同口径；
// apex/catfish/sturgeon 等专属词表携带刻意的家族特化，不覆盖。
func fishCurveArchetypeFor(species string, marine bool) fishFightArchetype {
	if !marine {
		// 淡水判定：f8 组表直查优先（与 fishFightGroupKeyFor 同源），
		// 词表兜底未入组鱼种。
		if key, ok := fightGroupKeyFromPullGroup(species); ok {
			return fishFightArchetypes[key]
		}
		return fishFightArchetypeFor(species)
	}
	arch := fishFightArchetypeFor(species)
	if arch == fishFightArchetypes["default"] || arch == fishFightArchetypes["small"] {
		return fishFightArchetypes["marine"]
	}
	return arch
}

// fishFightGroupKeyFor 把鱼种映射到习性组。海图归属优先；其余先查 f8 组表
// 直查（PR #516 复审 P2-1：组表声明习性驱动全层），词表兜底未入组鱼种。
// 未知鱼种落 default 中性组，不再落小鲫鱼 fallback。
func fishFightGroupKeyFor(species string, marine bool) string {
	if marine {
		return "marine"
	}
	if key, ok := fightGroupKeyFromPullGroup(species); ok {
		return key
	}
	switch fishFightArchetypeFor(species) {
	case fishFightArchetypes["marine"]:
		return "marine"
	case fishFightArchetypes["cyprinid"]:
		return "cyprinid"
	case fishFightArchetypes["salmonid"]:
		return "salmonid"
	case fishFightArchetypes["ambush"]:
		return "ambush"
	case fishFightArchetypes["catfish"]:
		return "catfish"
	case fishFightArchetypes["sturgeon"]:
		return "sturgeon"
	case fishFightArchetypes["eel"]:
		return "eel"
	case fishFightArchetypes["small"]:
		return "small"
	case fishFightArchetypes["apex"]:
		return "apex"
	default:
		return "default"
	}
}

// fishGroupStaticsFor 返回鱼种所属习性组的搏鱼静态参数。所有鱼种都至少
// 命中一个组，只有官方逐鱼种表优先于本函数。
func fishGroupStaticsFor(species string, marine bool) *fishStatics {
	return fishGroupFightStatics[fishFightGroupKeyFor(species, marine)]
}

// staticPow 计算 A*w^p，重量单位为克。
func staticPow(ap [2]float64, w float64) float64 {
	return ap[0] * math.Pow(w, ap[1])
}

// 未知鱼种使用的搏鱼静态参数和体重校准表。
var fallbackFightStatic = map[int]float64{
	9: 1.536152, 10: 1.028922, 11: 0.514461, 12: 0.0,
	13: 0.35, 14: 0.5, 15: 4.0, 16: 0.833907,
	17: 0.830302, 18: 1.0, 19: 0.002332, 20: 0.997804,
}

var fallbackCalWeights = []float64{94, 189, 212, 255, 331, 405}
var fallbackCalFields = map[int][]float64{
	9:  {1.3414, 1.6466, 1.7205, 1.8586, 2.0138, 2.0467},
	10: {0.9795, 1.1512, 1.1928, 1.2705, 1.3586, 1.3792},
	11: {0.4442, 0.5396, 0.5627, 0.6058, 0.6552, 0.6675},
	17: {0.6936, 0.8406, 0.8406, 0.8406, 0.8406, 0.8406},
	19: {0.0006, 0.0012, 0.0014, 0.0015, 0.0018, 0.0021},
}

func fallbackFightStatics(weightG float64) map[int]float64 {
	out := make(map[int]float64, len(fallbackFightStatic))
	for k, v := range fallbackFightStatic {
		out[k] = v
	}
	for idx, ys := range fallbackCalFields {
		if weightG <= fallbackCalWeights[0] {
			out[idx] = ys[0]
			continue
		}
		if weightG >= fallbackCalWeights[len(fallbackCalWeights)-1] {
			out[idx] = ys[len(ys)-1]
			continue
		}
		for j := 1; j < len(fallbackCalWeights); j++ {
			if weightG <= fallbackCalWeights[j] {
				x0, x1 := fallbackCalWeights[j-1], fallbackCalWeights[j]
				y0, y1 := ys[j-1], ys[j]
				out[idx] = y0 + (y1-y0)*(weightG-x0)/(x1-x0)
				break
			}
		}
	}
	return out
}

// gradeMapVal 读取指定档位的值，缺失时使用表中已有档位。
func gradeMapVal(m map[int64]float64, grade int64) float64 {
	if v, ok := m[grade]; ok {
		return v
	}
	for _, g := range []int64{1, 2, 3, 4} {
		if v, ok := m[g]; ok {
			return v
		}
	}
	return 0
}

// buildFish27 构造 27 判鱼对象。
func (s *Server) fishStaminaFor(f *RolledFish) float64 {
	return s.fishStaminaForProfile(f, s.fishFightProfileFor(f))
}

func (s *Server) fishStaminaForProfile(f *RolledFish, profile fishFightProfile) float64 {
	if f == nil {
		return 0
	}
	if s.fightLegacyModel() && !s.fightOfficialStrength() {
		stamina := f.Stamina
		if stamina <= 0 {
			stamina = verifiedStaminaPerGram * float64(f.WeightG)
		}
		if scale := s.tunableF("fish_stamina_scale", defaultFishStaminaScale); scale > 0 {
			stamina *= scale
		}
		return stamina * profile.StaminaScale
	}
	stamina := f.Stamina
	if stamina <= 0 {
		// 实测种走官方每克均值（A 级样本，specs/changes/fish-official-data-tables/spec.md），
		// 官方 f8/f5 都没有 archetype 形状，直接 rate×体重，不再乘 StaminaScale；
		// 官方种内散布 ±13%~57%（g_carp 最大），均值表把个体误差压回散布带。
		// 未实测种维持旧口径（2.388/g × archetype 耐力倍率）。
		if rate, ok := fishStaminaRatePerGram[fishPullAliasHost(f.Species)]; ok {
			stamina = rate * float64(f.WeightG)
		} else if s.fishFightGroupFallback() {
			if rate := fishStaminaRateGroupFor(f.Species, s.fishMarineGroupHit(f.Species)); rate > 0 {
				// 组兜底同官方口径：直接 rate×体重，不乘 StaminaScale。
				stamina = rate * float64(f.WeightG)
			} else {
				stamina = verifiedStaminaPerGram * float64(f.WeightG) * profile.StaminaScale
			}
		} else {
			stamina = verifiedStaminaPerGram * float64(f.WeightG) * profile.StaminaScale
		}
	}
	scale := s.tunableF("fish_stamina_scale", defaultFishStaminaScale)
	if scale > 0 {
		stamina *= scale
	}
	return stamina
}

// fishStaminaRatePerGram 是官方 14/14 抓包实测鱼种的 f5 每克均值（2026-11-11
// 31 样本 + 2026-11-16/17 断电抢救包 53 样本 + 2026-11-10 旧路亚包流 3 的鲑科
// 2 样本；见 specs/changes/fish-official-data-tables/spec.md 与 fish-pull-k-table v2）。
// 海钓科目的官方值远高于旧版常数 2.388（merlang 10.5 / 鲭鲱类 11.7~19.3）。
// 每克均值本身随体重下行（crucian 193g 2.79 → 611g 1.78），此处为样本均值口径。
var fishStaminaRatePerGram = map[string]float64{
	"cha_herring":   19.29,
	"makrel":        17.84,
	"atl_herring":   11.71,
	"shemaya_cha":   8.84,
	"coalfish":      8.98,
	"merlang":       10.50,
	"pollachius":    7.52,
	"menek":         7.37,
	"atl_cod":       6.79,
	"piksha":        6.39,
	"a_char":        6.12,
	"s.bream":       5.87,
	"gc_smelt":      5.49,
	"pumps_sunfish": 4.75,
	"b_gill":        4.07,
	"m_scorpius":    3.98,
	"rudd":          3.47,
	"taran":         3.55,
	"tiulka":        2.92,
	"din_l_carp":    2.77,
	"c_bleak":       2.84,
	"n.pike":        2.76,
	"perch":         2.69,
	"c.carp":        2.78,
	"c.roach":       2.51,
	"g_carp":        2.44,
	"crucian":       2.29,
	"m_carp":        2.24,
	"carp_ghost":    2.32,
	"carp":          2.10,
	"b_carp":        2.09,
	"kw_tench":      2.08,
	"n_carp":        1.98,
}

// fishF6Table 是官方实测鱼种的 f6 抗疲劳系数（0.05 步进量化值）。语义：
// 疲劳速率 ∝ (1−f6)，f6=1 永不疲劳。表值是小档侧的基值；官方同种鱼跨档后
// f6 会上一个台阶（fishF6Step），其余实测种各档同值、不设台阶。
var fishF6Table = map[string]float64{
	"n.pike":     0.80,
	"perch":      0.70,
	"g_carp":     0.70,
	"b_carp":     0.70,
	"carp":       0.65,
	"m_carp":     0.65,
	"din_l_carp": 0.65,
	"a_char":     0.50,
	"gc_smelt":   0.50,
	"c.roach":    0.50,
	"taran":      0.50,
	"b_gill":     0.50,
	"merlang":    0.50,
	"piksha":     0.50,
	"crucian":    0.55,
	"c.carp":     0.40,
	"s.bream":    0.30,
}

var fishF6Step = map[string]struct {
	AboveG int64
	F6     float64
}{
	// 官方样本（低档侧 ~ 高档侧）：perch 93~342g→0.70 / 374~1070g→0.80；
	// crucian 193~341g→0.55 / 527~743g→0.60；carp 1063~2434g→0.65 /
	// 4137~5710g→0.75；m_carp 2312~3494g→0.65 / 4756~5370g→0.75。
	// 台阶边界取两侧最近样本中点后按档位取整：perch 358→360g、
	// carp 3285.5→3300g、m_carp 4125→4100g；crucian 沿用既有 450g。
	"perch":   {AboveG: 360, F6: 0.80},
	"crucian": {AboveG: 450, F6: 0.60},
	"carp":    {AboveG: 3300, F6: 0.75},
	"m_carp":  {AboveG: 4100, F6: 0.75},
}

// fishStaminaRateGroupFor 未实测鱼种的 f5 每克组均值：海水组 8.445
// （merlang 10.50 与 piksha 6.39 均值）、鲤科组 2.5（方案约值）；
// 未命中返回 0 走旧口径。marine 由调用方按海图归属/词表判定，鲤科组
// 仍走 fishFightArchetypeFor 词表。
// fishStaminaRateGroup 未实测鱼种的 f5 每克组均值。海鱼 8.445 来自
// merlang/piksha 两样本；其余为经验估计：鲑科/伏击鱼高于静水小鲫鱼，
// 鲶/鲟更耐拉，鳗鱼和小型鱼偏低。
var fishStaminaRateGroup = map[string]float64{
	"marine":   8.445,
	"apex":     8.445,
	"cyprinid": 2.50,
	"salmonid": 3.00,
	"ambush":   2.75,
	"catfish":  3.20,
	"sturgeon": 3.50,
	"eel":      2.80,
	"small":    2.50,
	"default":  2.60,
}

func fishStaminaRateGroupFor(species string, marine bool) float64 {
	return fishStaminaRateGroup[fishFightGroupKeyFor(species, marine)]
}

// fishF6Group 未实测鱼种的 f6 组兜底。值越高越耐疲劳；海鱼/鲶/鲟偏低，
// 伏击鱼和小型鱼偏高。
var fishF6Group = map[string]float64{
	"marine":   0.50,
	"apex":     0.50,
	"cyprinid": 0.55,
	"salmonid": 0.60,
	"ambush":   0.65,
	"catfish":  0.50,
	"sturgeon": 0.50,
	"eel":      0.50,
	"small":    0.50,
	"default":  0.55,
}

// fishF6For 返回本鱼 f6：实测种量化表（含体重台阶）→ 习性组兜底。
func (s *Server) fishF6For(f *RolledFish) float64 {
	v := s.fishF6BaseFor(f)
	if scale := s.tunableF("fish_f6_scale", 1); scale > 0 && scale != 1 {
		v *= scale
		if v > 1 {
			v = 1
		}
		if v < 0.05 {
			v = 0.05
		}
	}
	return v
}

func (s *Server) fishF6BaseFor(f *RolledFish) float64 {
	if f == nil {
		return s.fishInitialStaminaRatio()
	}
	if s.fightLegacyModel() && !s.fightOfficialStrength() {
		return s.fishInitialStaminaRatio()
	}
	if v, ok := fishF6Table[fishPullAliasHost(f.Species)]; ok {
		if step, ok := fishF6Step[fishPullAliasHost(f.Species)]; ok && f.WeightG >= step.AboveG {
			return step.F6
		}
		return v
	}
	if s.fishFightGroupFallback() {
		if v, ok := fishF6Group[fishFightGroupKeyFor(f.Species, s.fishMarineGroupHit(f.Species))]; ok {
			return v
		}
	}
	return s.fishInitialStaminaRatio()
}

func (s *Server) fishInitialStaminaRatio() float64 {
	ratio := s.tunableF("fish_initial_stamina_ratio", defaultFishInitialStaminaRatio)
	if ratio <= 0 {
		return defaultFishInitialStaminaRatio
	}
	return math.Max(0.05, math.Min(1.0, ratio))
}

// fish27Statics 汇聚 27 对象 f9~f20 静态参数（f7/f12 官方恒 0，不在列）。
type fish27Statics struct {
	f9, f10, f11  float64
	f13, f14, f15 float64
	f16, f17, f18 float64
	f19, f20      float64
}

// fight27StaticsFor 三层回退：实测种（officialSpeciesStatics）→ 习性组
// （fishGroupStaticsFor，marine 由调用方按海图归属/词表判定）→ 旧
// fallbackFightStatics（保持现状可回滚）。f19 特例：只有浮钓族生效
// （buildFish27 对其余钓法强制 1）；taran 有浮钓真值，其余落表种样本均为
// 非浮钓 rig，种级 f19 留零时沿用 fallback 的体重插值（与落表前浮钓行为
// 逐字节一致）。
func fight27StaticsFor(species string, w float64, grade int64, marine bool) fish27Statics {
	return fight27StaticsForMode(species, w, grade, marine, true)
}

func fight27StaticsForMode(species string, w float64, grade int64, marine, groupFallback bool) fish27Statics {
	src := officialSpeciesStatics[species]
	if src == nil && groupFallback {
		src = fishGroupStaticsFor(species, marine)
	}
	if src != nil {
		out := fish27Statics{
			f9:  staticPow(src.f9, w),
			f10: staticPow(src.f10, w),
			f11: staticPow(src.f11, w),
			f13: gradeMapVal(src.f13, grade),
			f14: gradeMapVal(src.f14, grade),
			f15: gradeMapVal(src.f15, grade),
			f16: src.f16,
			f17: gradeMapVal(src.f17, grade),
			f18: src.f18,
			f20: src.f20,
		}
		if src.f19[0] > 0 {
			out.f19 = staticPow(src.f19, w)
		} else {
			out.f19 = fallbackFightStatics(w)[19]
		}
		return out
	}
	fb := fallbackFightStatics(w)
	return fish27Statics{
		f9: fb[9], f10: fb[10], f11: fb[11],
		f13: fb[13], f14: fb[14], f15: fb[15],
		f16: fb[16], f17: fb[17], f18: fb[18],
		f19: fb[19], f20: fb[20],
	}
}

// buildFish27 构造 27 判鱼对象。
// rigType 决定 27.f19 口径。f19 是客户端行为 105 自动上钩尝试的强度输入，不是
// 布尔启用位：官方真服抓包（2026-11-10/11，11 个 14/14）里浮钓族下发的是随
// 鱼种/重量上行的小值，其余钓法恒为 1.0（精确值 0x3f800000）。低值会让自动上钩
// 只在兜底时机发生，浮钓玩家因此被要求"非黑漂不上鱼"的看漂手感。浮钓族默认按
// tunable float_f19_force_one（缺省 1）强制 1.0，把自动上钩强度还原成"静置也会
// 中鱼"；置 0 可回滚到按鱼种/重量校准的曲线值。
func (s *Server) buildFish27(f *RolledFish, hookGUID, gearGuid string, rigType int64) *proto.Value {
	w := float64(f.WeightG)
	st := fight27StaticsForMode(f.Species, w, f.Grade, s.fishMarineGroupHit(f.Species), s.fishFightGroupFallback())
	f9, f10, f11 := st.f9, st.f10, st.f11
	f12v, f13v, f14v, f15v := 0.0, st.f13, st.f14, st.f15
	f16v, f17v, f18v := st.f16, st.f17, st.f18
	f19v, f20v := st.f19, st.f20
	if !floatRigTypes[rigType] || s.tunableF("float_f19_force_one", 1) != 0 {
		f19v = 1
	}
	profile := s.fishFightProfileFor(f)
	stamina := s.fishStaminaForProfile(f, profile)
	initialStamina := s.fishF6For(f)
	pull := s.fishFightPullFor(f)

	var named *string
	name := f.Name
	if name != "" {
		named = &name
	}
	if named == nil && f.NamedID != "" {
		if nf, err := s.DB.NamedFishGet(s.dbCtx(), f.NamedID); err == nil && nf != nil {
			named = &nf.Name
		}
	}
	hook := hookGUID
	if hook == "" {
		// 线末端钩缺失时，27.f23 回退到鱼自身 GUID；
		// 客户端用 f23 查找鱼实体所属部件。
		hook = f.FishGUID
	}

	// 27.f22 与鱼物品 25.f11 同名（oajeeklppia）：客户端用它去取 FishFamily 模型族。
	// 有变体族的鱼种一律发族名，保证溜鱼 / 结算弹窗 / 渔护 / 鱼卡是同一个模型；
	// 没有变体族的鱼种才退回命名鱼的玩家名字（旧行为）。
	modelKey := s.fishModelVariantFor(f)
	var f22 *string
	if modelKey != "" {
		f22 = &modelKey
	} else if named != nil {
		f22 = named
	}

	return wiregen.MustMakeObj("fgogccpglhb", map[int]*proto.Value{
		0:  proto.Guid(f.FishGUID),
		1:  proto.StrVal(f.Species),
		2:  proto.U32(uint32(f.Grade)),
		3:  proto.F32(float32(f.LengthM)),
		4:  proto.U32(uint32(f.WeightG)),
		5:  proto.F32(float32(stamina)),
		6:  proto.F32(float32(initialStamina)),
		8:  proto.F32(float32(pull)),
		9:  proto.F32(float32(f9)),
		10: proto.F32(float32(f10)),
		11: proto.F32(float32(f11)),
		12: proto.F32(float32(f12v)),
		13: proto.F32(float32(f13v)),
		14: proto.F32(float32(f14v)),
		15: proto.F32(float32(f15v)),
		16: proto.F32(float32(f16v)),
		17: proto.F32(float32(f17v)),
		18: proto.F32(float32(f18v)),
		19: proto.F32(float32(f19v)),
		20: proto.F32(float32(f20v)),
		21: s.buildFightCurvesForFish(f, pull),
		22: proto.Str(f22),
		23: proto.Guid(hook),
		24: proto.Null(),
	})
}

// ---- 搏鱼曲线（fight_curves_sets.json）----

// tunableFishStaminaEnergyPenalty 玩家精力对鱼体力池的放大系数：
// 精力为 0 时鱼池按 (1+系数) 放大，精力满时不放大。0 关闭该耦合。
const tunableFishStaminaEnergyPenalty = "fish_stamina_energy_penalty"

// defFishStaminaEnergyPenalty 是自设计标定值：精力见底时鱼约为 2 倍体力池。
const defFishStaminaEnergyPenalty = 1.0

// fishStaminaEnergyPenalty 读取耦合系数；状态机总开关关闭时返回 0（不生效）。
func (s *Server) fishStaminaEnergyPenalty() float64 {
	if s == nil {
		return 0
	}
	if !s.conditionParams().Enabled {
		return 0
	}
	return clampFloat(s.tunableF(tunableFishStaminaEnergyPenalty, defFishStaminaEnergyPenalty), 0, 4)
}

// energyRatioForCap 把当前精力换算成“相对有效上限”的比例（0~1）。
// 上限必须用 conditionParamsForUID 的结果（含竿/轮加成），否则装备把上限
// 抬到 1.0 后，0.85 的精力会被算成满值，玩家凭空少 15% 惩罚。
func energyRatioForCap(primary, cap float64) float64 {
	if cap <= 0 {
		return 1
	}
	r := primary / cap
	if r > 1 {
		return 1
	}
	if r < 0 {
		return 0
	}
	return r
}

// scaleFishStaminaForEnergy 按玩家精力放大鱼体力池：
// 精力达到有效上限（>=1）不放大，精力 0 时放大到 (1+penalty) 倍，中间线性。
func scaleFishStaminaForEnergy(base, energyRatio, penalty float64) float64 {
	if penalty <= 0 || energyRatio >= 1 {
		return base
	}
	if energyRatio < 0 {
		energyRatio = 0
	}
	return base * (1 + (1-energyRatio)*penalty)
}

// Push14_14 发判鱼推送：args("524")[guid(钓组), 27]。
// rigType 决定 27.f19 的钓法口径（见 buildFish27 注释）。
func (s *Session) Push14_14(f *RolledFish, hookGUID, gearGuid string, rigType int64) bool {
	if f == nil {
		return false
	}
	// 同一尾鱼短时间内重复推送会让客户端重建鱼实体，出现"溜的是一条、结算是另一条"。
	if !s.claimFishPush(f.FishGUID) {
		s.log.Info("忽略重复的 14/14 推送", "guid", shortGUID(f.FishGUID))
		return false
	}
	if gearGuid == "" {
		gearGuid = "00000000000000000000000000000000"
	}
	profile := s.Srv.fishFightProfileFor(f)
	stamina := s.Srv.fishStaminaForProfile(f, profile)
	// 玩家精力越低，鱼的体力池越大：客户端按 f5 模拟鱼体力消耗，
	// 池子放大等价于“鱼更耐拉、体力掉得更慢”。系数 tunable，0 关闭。
	// 分母用 conditionParamsForUID 的有效上限（含竿/轮加成），
	// 不能用基础 conditionParams().EnergyMax，否则装备抬上限后玩家永远“满精力”。
	if penalty := s.Srv.fishStaminaEnergyPenalty(); penalty > 0 {
		params := s.Srv.conditionParamsForUID(s.pushCtx(), s.Userid)
		ratio := energyRatioForCap(s.Srv.currentPlayerCondition(s.pushCtx(), s.Userid).Primary, params.EnergyMax)
		stamina = scaleFishStaminaForEnergy(stamina, ratio, penalty)
	}
	initialStamina := s.Srv.fishF6For(f)
	force := s.Srv.fishFightPullFor(f)
	// 诊断：小鱼出现大鱼力度条时，靠这几个量区分是 f8 异常、曲线缩放异常，
	// 还是客户端曲线兜底行（模型族/体长）导致的。只读，不参与结算。
	curvePool, curveBase, curveScale, curveMax := s.Srv.fightCurveDebugFor(f.Species, force)
	modelVariant := s.Srv.fishModelVariantFor(f)
	s.log.Info("14/14 发鱼",
		"rod", shortGUID(gearGuid), "fish", shortGUID(f.FishGUID), "hook", shortGUID(hookGUID),
		"鱼种", f.Species, "重量_g", f.WeightG, "体力池", stamina,
		"初始体力", initialStamina, "拉力", force, "体型比例", profile.SizeRatio,
		"拉力K0", s.Srv.fishPullK0For(f.Species), "耐力倍率", profile.StaminaScale,
		"曲线池", curvePool, "池基准F8", curveBase, "曲线缩放", curveScale,
		"曲线最大F8", curveMax, "模型族", modelVariant, "体长_m", f.LengthM, "Force覆盖", f.Force)
	return s.Push(14, 14, proto.Args524(
		proto.Guid(gearGuid),
		s.Srv.buildFish27(f, hookGUID, gearGuid, rigType),
	)) != 0
}

// marineHookConfirm 海钓额外挂钩推送开关，tunables 键 marine_hook_confirm。
// 早期抓包曾记"真服中钩时无 4/22"；2026-11-11 海钓抓包证实 14/11 后有
// 钩 4/22（串钩=嵌套容器、单钩=裸钩，挂竿位），现 14/11 无条件补推。
// ⚠️ 客户端实证（gdpondeemjf.pagenilfpij，见 specs/changes/nibble-veto-fish-leave）：
// 命令 14/15 是"鱼离场"分支——开启本开关推送的 14/15 会把
// 刚上钩的海钓鱼直接放走，而不是"确认挂钩"。保持默认关闭。
func (s *Session) marineHookConfirm() bool {
	return s.Srv.tunableF("marine_hook_confirm", 0) != 0
}

// marineHookItemSync 是否在 14/9 后补发单钩 4/22（14/11 现已无条件补推）。
// 旧注释称真服无挂钩 4/22，2026-11-11 海钓抓包推翻；本开关仅剩
// 14/9 场景官方未见对应推送，保持默认关闭。
func (s *Session) marineHookItemSync() bool {
	return s.Srv.tunableF("marine_hook_item_sync", 0) != 0
}

// Push14_15 鱼离场推送。
// 客户端契约：命令 14/15 进入"鱼离场"分支（gdpondeemjf 分支C），
// args("524")[钓组 GUID, 鱼 GUID] 的 args[1] 被当鱼 GUID，把该鱼实体状态
// 1(咬口)/2(搏鱼) 强制切到 4(离场)——与自然脱钩同一条状态机，随后客户端回
// 14/12 f0=5 并清竿→鱼映射。消费方：嘬饵否决（finishNibbleHook）放鱼游走。
// 注意：这不是"挂钩确认"；14/14 重复推送客户端也只回 f0=6 幂等，不会顶鱼。
func (s *Session) Push14_15(gearGUID, fishGUID string) bool {
	if s == nil || gearGUID == "" || fishGUID == "" {
		return false
	}
	return s.Push(14, 15, proto.Args524(
		proto.Guid(gearGUID),
		proto.Guid(fishGUID),
	)) != 0
}

// fishPushDedupeWindow 同一尾鱼重复推送的抑制窗口。
const fishPushDedupeWindow = 5 * time.Second

// claimFishPush 同一 FishGUID 在窗口内只放行一次推送；空 GUID 不抑制。
func (s *Session) claimFishPush(guid string) bool {
	if guid == "" {
		return true
	}
	s.fishPushMu.Lock()
	defer s.fishPushMu.Unlock()
	if s.fishPushGUID == guid && time.Since(s.fishPushAt) < fishPushDedupeWindow {
		return false
	}
	s.fishPushGUID = guid
	s.fishPushAt = time.Now()
	return true
}

// scheduleBite 排咬钩定时器（重抛作废上一杆）。
func (s *Server) scheduleBite(sess *Session, st *FishState) bool {
	return s.scheduleBiteState(sess, st, false, true)
}

// scheduleBiteWithHook 与 scheduleBite 相同，但在所有失败检查与状态重置之后、
// 鱼种预抽之前调用一次 beforeRoll。抛竿用它先激活欢乐时光，保证首次预抽
// 读到的 BiteBonus 已是激活后的值；beforeRoll 在 st 锁内执行，不得再取 st 锁。
func (s *Server) scheduleBiteWithHook(sess *Session, st *FishState, beforeRoll func()) bool {
	return s.scheduleBiteStateWithHook(sess, st, false, true, beforeRoll)
}

// scheduleBiteForHooked 在 14/14 尚未到达时补排判鱼，保留 Hooked 和原 CastTs，
// 不按新抛竿重置落水保护。
func (s *Server) scheduleBiteForHooked(sess *Session, st *FishState) {
	s.scheduleBiteState(sess, st, true, false)
}

func (s *Server) scheduleBiteState(sess *Session, st *FishState, preserveHooked, resetCast bool) bool {
	return s.scheduleBiteStateWithHook(sess, st, preserveHooked, resetCast, nil)
}

func (s *Server) scheduleBiteStateWithHook(sess *Session, st *FishState, preserveHooked, resetCast bool, beforeRoll func()) bool {
	if sess == nil || st == nil {
		return false
	}
	st.finishMu.Lock()
	defer st.finishMu.Unlock()
	st.mu.Lock()
	gear := st.GearGuid
	st.mu.Unlock()
	if reelGUID := s.rigBrokenReelGUID(sess.pushCtx(), sess.Userid, gear); reelGUID != "" {
		if s.log != nil {
			s.log.Info("排咬钩被拒：渔线轮已损坏", "rod", shortGUID(gear), "reel", shortGUID(reelGUID))
		}
		return false
	}
	now := time.Now()
	bonus := s.fishingBonus(sess.pushCtx(), sess.Userid, st.RigType, st.GearGuid)
	// 饵效控速：新杆（resetCast）按当前饵重算对口分；补排/脱钩重排复用本杆缓存。
	pace := s.computePaceState(sess, st, resetCast)
	st.mu.Lock()
	if completedCatchPending(st) {
		st.mu.Unlock()
		return false
	}
	// 14/7 的“补排咬钩”只用于 14/14 尚未到达的场景。若当前鱼已经
	// Pending、或推送正在途，绝不能再清空状态重排，否则会把第一条鱼
	// 覆盖成新鱼，几秒后客户端收到第二条 14/14。
	//
	// PushSent 不作为独立轴：它只在存在当前鱼（Pending != nil）时才有意义。
	// Pending=nil 而 PushSent=true 是迟到 14/12 f0=6 留下的非法残留，
	// 正是要靠本次重排（下面会把它清成 false）自愈的场景。
	if !resetCast && (st.Pending != nil || st.pushing != nil) {
		st.mu.Unlock()
		return false
	}
	// 路亚"一杆一口"：本杆已经掷空或已经出过鱼，补排与脱钩重排都不能再
	// 给第二口，否则 14/7 每帧入水位都会重新排一次，一杆变回连续抽奖。
	// 只有真实重抛（resetCast）会清掉 LureVoid。
	if !resetCast && st.LureVoid {
		st.mu.Unlock()
		return false
	}
	st.cancelBiteTimerLocked()
	st.cancelPendingTimerLocked()
	st.castGeneration++
	st.pushing = nil
	st.persist.recoverCompleted = false
	st.CastActive = true
	st.Resolved = false
	st.Pending = nil
	// 新一杆/重排都会清掉多钩队列：额外鱼属于上一杆的在途鱼，
	// 留着会在下一杆凭旧钩位凭空出现。Batch 同理——上一杆的渔获若没等到
	// 14/5/14/6 就被新抛投顶掉，说明玩家放弃了入护/放生，不能留到下一杆。
	st.Extra = nil
	st.Batch = nil
	st.HoldMulti = false
	st.hookedChatFishGUID = ""
	st.PendingRepush = 0
	if !preserveHooked {
		st.Hooked = false
	}
	st.PushSent = false
	st.FallSeen = false
	st.RigSettled = false
	st.TickSeen = false
	// 上一竿的磨损账若还没落库（异常退出、断线等），先取走，解锁后补写。
	// 官服口径：磨损只按搏鱼受力时间扣，抛竿/空竿不产生任何新账（specs/changes/
	// wear-fight-time/spec.md），这里只是把上一竿的残余受力账结清。
	pendingWear, hasPendingWear := rollFightWearLedgerLocked(st, st.GearGuid)
	if resetCast || st.CastTs.IsZero() {
		st.CastTs = now
	}
	if resetCast {
		// 新的一杆：还没确认在水中，等 14/7 的 0x400。上一杆是否抛了 PVA 棒
		// 的记录同样作废，由本杆自己的入水扣料重写。
		st.InWater = false
		st.NeedBite = false
		st.PVAReady = false
		// 新的一杆重新掷"这一杆有没有鱼"；补排/脱钩重排沿用本杆结论。
		st.LureVoid = false
		st.LureWorkAt = time.Time{}
		st.LureTickAt = time.Time{}
		resetMarineLayerLocked(st)
	}
	st.Bonus = bonus
	st.storePaceState(pace)
	// 首次动作激活等前置副作用必须排在鱼种预抽之前：预抽上下文会读
	// currentHappyHour().BiteBonus，晚于这里激活会让首杆拿不到鱼口加成。
	if beforeRoll != nil {
		beforeRoll()
	}
	// 路亚"一杆一口"：这一杆掷空就直接结束，不排咬钩 timer，
	// 玩家必须收线重抛（官方"抛一杆等一口"的节奏）。只在真正的新抛投
	// （resetCast）掷骰，补排/脱钩重排沿用本杆已经定下来的结论。
	if resetCast && !s.rollLureCastLocked(st) {
		st.LureVoid = true
		st.Resolved = true
		gear, rigType := st.GearGuid, st.RigType
		st.mu.Unlock()
		s.log.Info("路亚本杆掷空，等玩家收线重抛", "rod", shortGUID(gear), "rig_type", rigType)
		s.applyFightReelWear(s.dbCtx(), sess.Userid, pendingWear, "14/7", true)
		return false
	}
	// 生态发鱼：排 timer 前先按候选表整单轮选定鱼种（好→中→差）；抽空后
	// 好/中/差三档各自按自身上限独立周期重抽，互不干涉，路亚走独立重排间隔。
	if s.baitFirstEnabled() && st.Armed == nil && st.Bait != "" {
		rollCtx := s.baitFirstContext(st, st.Loc, now, sess.weatherAt(st.Loc, now))
		rollCtx.happyBite = sess.currentHappyHour().BiteBonus
		statLoc := s.cachedResolveStatLoc(s.dbCtx(), rollCtx, st.Loc)
		pick := s.selectBaitFirstFish(s.dbCtx(), rollCtx, statLoc, bonus)
		st.BaitFirstSpecies = pick.Species
		st.BaitFirstFactor = pick.Factor
		st.BaitFirstGeneration = st.castGeneration
		st.BaitFirstEmpty = pick.Empty
		st.BaitFirstRerollStage = 0
		st.BaitFirstRerollBase = time.Time{}
		st.BaitFirstTierTries = [3]uint32{}
		st.BaitFirstLureReroll = false
		if !pick.Empty && pick.Species != "" {
			s.applyFishPaceTier(st, pick.Tier)
		}
	} else {
		st.BaitFirstSpecies = ""
		st.BaitFirstFactor = 1
		st.BaitFirstEmpty = false
		st.BaitFirstRerollStage = 0
		st.BaitFirstRerollBase = time.Time{}
		st.BaitFirstTierTries = [3]uint32{}
		st.BaitFirstLureReroll = false
	}
	if s.baitFirstEnabled() && st.BaitFirstGeneration == st.castGeneration && st.BaitFirstEmpty {
		if rigTypeLureFamily[st.RigType] {
			s.armBaitFirstLureRerollLocked(sess, st, now)
		} else {
			s.armBaitFirstCheckpointLocked(sess, st, now, 1, true)
		}
	} else {
		delay := s.biteDelayInWeather(st, sess.weatherAt(st.Loc, now), now, bonus)
		delay *= s.hookBiteDelayFactorForRig(sess.pushCtx(), sess.Userid, st.GearGuid)
		// 路亚"操竿才给口"：玩家还没开始收线时不排 timer，等 14/7 里第一次出现
		// 0x400 收线位，由 hFishingStep 调回来再排（见 lureWorking）。
		if s.lureOneCastMode(st.RigType) && !lureWorking(st) {
			gear, rigType := st.GearGuid, st.RigType
			st.mu.Unlock()
			if s.log != nil {
				s.log.Info("路亚等待玩家收线，暂不排咬钩", "rod", shortGUID(gear), "rig_type", rigType)
			}
			if hasPendingWear {
				s.applyFightReelWear(s.dbCtx(), sess.Userid, pendingWear, "14/7", true)
			}
			return true
		}
		s.armBiteTimerLocked(sess.Userid, st, now.Add(time.Duration(delay*float64(time.Second))))
	}
	st.mu.Unlock()
	if hasPendingWear {
		s.applyFightReelWear(s.dbCtx(), sess.Userid, pendingWear, "14/7", true)
	}
	return true
}

// onBiteTimer 到点：顺延保护检查 → 判鱼 → 推 14/14。
func (s *Server) onBiteTimer(uid int64) {
	st := s.fishingState(uid)
	st.mu.Lock()
	ticket := fishingTimerTicket{st.castGeneration, st.biteTicket}
	st.mu.Unlock()
	s.onBiteTimerTicket(uid, ticket)
}

func (s *Server) onBiteTimerTicket(uid int64, ticket fishingTimerTicket) {
	s.onRodBiteTimerTicket(uid, s.fishingState(uid), ticket)
}

func (s *Server) onRodBiteTimerTicket(uid int64, st *FishState, ticket fishingTimerTicket) {
	sess := s.liveSessionByUID(uid)
	if sess != nil {
		sess.updateHappyHour(time.Now(), false)
	}
	// 饵效控速惰性补算：重启恢复的杆 PaceKnown=false，触发前补一次节奏因子，
	// 防止恢复后的杆按中性因子（无节奏控制）判鱼。
	s.ensurePaceState(sess, st)
	st.mu.Lock()
	if ticket.generation != st.castGeneration || ticket.sequence != st.biteTicket {
		st.mu.Unlock()
		return
	}
	st.cancelBiteTimerLocked()
	if sess == nil {
		// 进程仍活着但玩家断开：保留 CastActive/Pending/BiteAt，下一次
		// stateFor（重连首个业务请求）会按过期时刻立即恢复 timer。
		st.mu.Unlock()
		return
	}
	// 已推过的鱼只在它仍在 Pending 里时才算在途；Pending 空的 PushSent 是非法残留，
	// 不能拿它挡住判鱼（否则那根竿永远等不到下一尾）。
	if !st.CastActive || st.Resolved || st.pushing != nil || (st.Pending != nil && st.PushSent) {
		st.mu.Unlock()
		return
	}
	if st.Pending != nil {
		f, gear, generation := st.Pending, st.GearGuid, st.castGeneration
		st.mu.Unlock()
		s.pushPendingBite(sess, st, f, gear, generation)
		return
	}
	if !st.InWater {
		// 还没等到 14/7 的“在水中”动画位：先挂起，等它出现再派鱼。
		st.NeedBite = true
		st.mu.Unlock()
		return
	}
	base := st.CastTs
	if st.FallSeen && !st.FallTs.IsZero() {
		base = st.FallTs
	}
	lure := rigTypeLureFamily[st.RigType]
	// 路亚"一杆一口"口径按官方节奏从收线那一刻起算（见 LureWorkAt），
	// 静置下沉期不计入等待，玩家一开始收线就该进最短窗。
	if lure && s.lureOneCastMode(st.RigType) && !st.LureWorkAt.IsZero() {
		base = st.LureWorkAt
	}
	floorCfg := s.effectiveBiteDelaySettings(st)
	floor := s.paceFloorShrink(floorCfg, st, lure, biteFloorDelay(floorCfg, lure))
	minWait := time.Second
	if lure {
		minWait = 500 * time.Millisecond
	}
	now := time.Now()
	if !base.IsZero() && now.Sub(base) < floor {
		// 落水保护：顺延
		wait := time.Until(base.Add(floor))
		if wait < minWait {
			wait = minWait
		}
		s.armBiteTimerLocked(uid, st, now.Add(wait))
		st.mu.Unlock()
		return
	}
	// 浮钓允许在饵仍下沉时接口；目标深度尚未到达就是“行程”窗口。
	onTheDrop := floatRigTypes[st.RigType] && !st.FallTs.IsZero() &&
		st.effectiveBaitDepthCMLocked(now) < st.DepthCM
	// 钓组就位守门（Motionless 位族）——**路亚跳过**：收线动画族
	// StreamMoving/Twitch/StopAndGo 永远没有 Motionless 位，守门会把每杆
	// 路亚都顺延到 +12s（14/14 全部错过收线窗口）。
	if !lure && !onTheDrop && now.Sub(st.CastTs) < 12*time.Second && st.TickSeen && !st.RigSettled {
		// 顺延 1s 轮询（12s 兜底）
		s.armBiteTimerLocked(uid, st, now.Add(time.Second))
		st.mu.Unlock()
		return
	}
	// 路亚"操竿才给口"：官方是静置下沉期不派鱼，等 0x400（UniformMotion）
	// 收线位出现后 14/14 才到（报文依据见 docs/analysis-inwater-evidence-packet-
	// verification-2026-11-13.md）。0x400 不在场时每 500ms 轮询等玩家操竿。
	if lure && s.lureOneCastMode(st.RigType) && !lureWorking(st) {
		s.armBiteTimerLocked(uid, st, now.Add(500*time.Millisecond))
		st.mu.Unlock()
		return
	}
	if st.Armed != nil {
		// GM 武装的"下一杆必上"优先，且绕过两道重量上限（arm_next_fish）
		f := st.Armed
		f.HappyHour, f.HappyHourKnown = sess.currentHappyHour().Active, true
		st.Armed = nil
		f.LocLevel = s.currentLevel(uid)
		f.LocChannel = sessChannel(sess).Name
		f.DepthCM = marineCatchDepthCMLocked(st, st.effectiveBaitDepthCMLocked(now))
		// 海钓绝对深度以 14/7 f1 实测为准；17/12 是钓棚设置，只做无实测时的
		// 兜底。旧口径反过来用 st.DepthCM 覆盖实测，195m 渔获会被钓棚小值吃掉。
		f.OnBoat, _ = st.onBoatLocked(now.Unix())
		f.Drift = st.LureMotionMask&lureMotionDriftBit != 0
		f.CastM = st.CastM
		f.IsNight = worldIsNight(now.Unix())
		f.BiteUnix = now.Unix()
		if !f.BaitsKnown {
			f.BaitGUIDs, f.BaitsKnown = s.biteBaitSnapshot(s.dbCtx(), st.GearGuid)
		}
		f.QualBait = s.qualificationMountedBait(s.dbCtx(), f)
		st.Pending = f
		st.PendingRepush = 0
		gear, generation := st.GearGuid, st.castGeneration
		st.mu.Unlock()
		s.pushPendingBite(sess, st, f, gear, generation)
		return
	}
	if !s.canFishWithBait(s.dbCtx(), uid, st.GearGuid) {
		rodGUID := st.GearGuid
		st.Pending = nil
		st.Resolved = true
		st.mu.Unlock()
		s.log.Info("咬钩到点但竿上无饵，按空竿处理", "rod", shortGUID(rodGUID))
		return
	}
	// 海钓接口水层阈值：实时水层低于 marine_layer_bite_min_layer 时本轮不开口。
	// 放在 GM 武装分支之后、判鱼之前，整杆骰子、检查点与逐钩路径都不会绕过。
	if s.marineLayerBelowBiteMinLocked(st) {
		s.log.Info("海钓水层未达接口阈值，本轮不开口", "rod", shortGUID(st.GearGuid),
			"rig_type", st.RigType, "水层", st.MarineLayer, "阈值", s.marineLayerBiteMinLayer())
		s.emptyWeatherBiteLocked(sess, st, now)
		st.mu.Unlock()
		return
	}
	// 路亚空轮到点：按独立间隔重抽整组饵效；仍未抽中则继续重排。
	lureHit, lureStillEmpty := s.rerollBaitFirstLureLocked(sess, st, now)
	if lureStillEmpty {
		st.mu.Unlock()
		return
	}
	// 三档空轮检查点（非路亚）：哪个档的定时器先到点就抽该档鱼，抽中即到点咬钩。
	checkpointHit := lureHit
	if s.baitFirstEnabled() && st.BaitFirstGeneration == st.castGeneration && st.BaitFirstEmpty && !rigTypeLureFamily[st.RigType] {
		stage := st.BaitFirstRerollStage
		if stage < 1 || stage > 3 {
			stage = 1
		}
		baitTier := baitfirst.TierGood
		switch stage {
		case 2:
			baitTier = baitfirst.TierMid
		case 3:
			baitTier = baitfirst.TierBad
		}
		rollCtx := s.baitFirstContext(st, st.Loc, now, sess.weatherAt(st.Loc, now))
		rollCtx.happyBite = sess.currentHappyHour().BiteBonus
		statLoc := s.cachedResolveStatLoc(s.dbCtx(), rollCtx, st.Loc)
		pick := s.selectBaitFirstTierFish(s.dbCtx(), rollCtx, statLoc, st.Bonus, baitTier)
		if pick.Empty || pick.Species == "" {
			st.EmptyStreak++
			s.advanceBaitFirstCheckpointLocked(sess, st, now)
			st.mu.Unlock()
			return
		}
		st.BaitFirstSpecies = pick.Species
		st.BaitFirstFactor = pick.Factor
		st.BaitFirstEmpty = false
		st.BaitFirstRerollStage = 0
		st.BaitFirstRerollBase = time.Time{}
		st.BaitFirstTierTries = [3]uint32{}
		st.BaitFirstLureReroll = false
		s.applyFishPaceTier(st, pick.Tier)
		checkpointHit = true
	}
	groundX, groundZ, hasGroundPos := st.CastPosX, st.CastPosZ, st.HasCastPos
	if !hasGroundPos {
		groundX, groundZ, hasGroundPos = st.PosX, st.PosZ, st.HasPos
	}
	// 检查点抽中的鱼不再掷第二次开口骰子，否则抽中也会被否掉。
	paceByHook := false
	// 路亚一杆一口：抛投那一刻掷中的杆已经承诺"这杆有鱼"，整杆开口率不再
	// 否决它，否则旋钮写的是整杆出鱼率、实际还要再乘这一层，玩家看到的是
	// 两个概率的乘积。掷空的杆在 scheduleBiteState 就已作废，走不到这里。
	lurePromised := lure && s.lureOneCastMode(st.RigType)
	if !checkpointHit {
		probability := s.biteProbabilityGate(st)
		// 海钓水层影响开启时，海钓模式整杆开口率取实时海钓水层，并按钩位/饵数
		// 分摊：刚入水约 0.05、贴底约 0.93，越接近目标水层鱼口越高；关闭开关
		// 或非海钓返回原概率。
		if s.marineLayerEnabled() && marineRigType(st.RigType) {
			groups := s.baitedHookSets(s.dbCtx(), st.GearGuid)
			probability = s.marineLayerBiteProbability(probability, st, s.marineBaitHookCount(s.dbCtx(), st.RigType, groups))
		}
		if s.tunableF("fish_bait_rules_enabled", 0) == 1 || s.tunableF("fish_weather_enabled", 0) == 1 {
			probability = math.Min(.95, probability)
		}
		// 窝料死窝闸门：同一格子堆超过 15 份开始压开口率，22 份以上不排咬钩。
		probability *= s.groundbaitBiteGate(s.dbCtx(), uid, st.Loc, groundX, groundZ, hasGroundPos, st.Spot, st.RigType)
		// 饵效控速：非路亚族按对口分三档乘整杆概率（受当前开关门控，热关闭
		// 立即回 1，审查 P2-1）。路亚族多钩位各自算是否上鱼：整杆概率不乘，
		// 由 rollFishForRig 在逐钩循环里直接用该钩位的饵实时算开口率，第一口
		// 命中即停、其它饵跳过（与关闭 pace 时逐钩判鱼同一条循环）。
		paceByHook = rigTypeLureFamily[st.RigType] && s.paceEnabled() && st.PaceKnown
		if paceByHook {
			// fire 时按当前动作刷新最好一组的档位：动作降档后空轮重排，再恢复
			// 好动作时 paceLureActionRearm 才能按「只升不降」重新进短窗。
			s.refreshLurePaceTierLocked(st)
		} else {
			probability *= s.rodPaceProb(st)
		}
		if !lurePromised && rand.Float64() >= probability {
			s.log.Info("鱼口未命中，继续等待", "rod", shortGUID(st.GearGuid), "rig_type", st.RigType)
			s.emptyWeatherBiteLocked(sess, st, now)
			st.mu.Unlock()
			return
		}
	}
	baitDepthCM := st.effectiveBaitDepthCMLocked(now)
	rigType := st.RigType
	lureLayer, lureAction, lureMask := st.LureLayer, st.LureAction, st.LureMotionMask
	lureSpeed := st.ReelSetting
	boatOn, boatKnown := st.onBoatLocked(now.Unix())
	marineLayer, marineLayerKnown := s.marineContextLayer(st)
	buildRollCtx := func(pity bool) fishRollContext {
		return fishRollContext{
			x: st.CastPosX, z: st.CastPosZ, hasPos: st.HasCastPos, spot: st.Spot, depthCM: baitDepthCM,
			lureLayer: lureLayer, lureAction: lureAction, lureMask: lureMask, lureSpeed: lureSpeed, rigType: rigType,
			marineLayer: marineLayer, marineLayerKnown: marineLayerKnown,
			onBoat: boatOn, boatKnown: boatKnown, pityEnv: pity,
			paceOn: paceByHook, cache: newFishingRollCache(), lurePromised: lurePromised,
			audit: &fishRollAudit{},
			now:   now, weather: sess.weatherAt(st.Loc, now), happyBite: sess.currentHappyHour().BiteBonus,
		}
	}
	rollCtx := buildRollCtx(false)
	if s.baitFirstEnabled() && st.BaitFirstGeneration == st.castGeneration && st.BaitFirstSpecies != "" {
		rollCtx.forcedSpecies = st.BaitFirstSpecies
	}
	f := s.rollFishForRig(s.dbCtx(), uid, st.GearGuid, st.Loc, st.Bait, st.Bonus, rollCtx)
	// 路亚一杆一口掷中的杆必须给口：上面任何一层把候选剔空都只是一时的环境
	// 因素（散布归零、窝料压制、名册区域），用保底口径重判一次，保证旋钮
	// 承诺的整杆出鱼率不被下游筛子偷偷打折。
	if f == nil && lurePromised {
		rollCtx = buildRollCtx(true)
		if f = s.rollFishForRig(s.dbCtx(), uid, st.GearGuid, st.Loc, st.Bait, st.Bonus, rollCtx); f != nil {
			s.log.Info("路亚一杆一口保底出鱼", "rod", shortGUID(st.GearGuid), "鱼种", f.Species)
		}
	}
	if f == nil {
		st.EmptyStreak++
		if rollCtx.forcedSpecies != "" {
			// 预抽鱼可能因当前钩位饵或重量上限无法落地；清掉锁定后按正常链重试一轮。
			st.BaitFirstSpecies = ""
			rollCtx.forcedSpecies = ""
			f = s.rollFishForRig(s.dbCtx(), uid, st.GearGuid, st.Loc, st.Bait, st.Bonus, rollCtx)
		}
		// 保底杂口（bite_gate_pity_rounds，0=关）：连续空杆后放宽环境类因素重掷一次，
		// 食性硬门不动——泥鳅依然不攻亮片，只是「鱼群不在/水层不对」不再死寂。
		if pityN := int(s.tunableF("bite_gate_pity_rounds", 0)); pityN > 0 && st.EmptyStreak >= pityN {
			rollCtx = buildRollCtx(true)
			if f = s.rollFishForRig(s.dbCtx(), uid, st.GearGuid, st.Loc, st.Bait, st.Bonus, rollCtx); f != nil {
				st.EmptyStreak = 0
				s.log.Info("保底杂口", "rod", shortGUID(st.GearGuid), "鱼种", f.Species, "连续空轮", pityN)
			}
		}
	}
	if f == nil {
		// 空轮也带落点、区域命中与空因：后台对账用，不推玩家提示。
		audit := rollCtx.audit
		rollCtx.runtime = audit.runtime
		gridLoc := audit.statLoc
		if gridLoc == "" {
			gridLoc = st.Loc
		}
		zoneNote := zoneHitNote(s.fishZonesFor(s.dbCtx(), audit.statLoc), rollCtx)
		reason := audit.emptyReason
		if reason == "" {
			reason = "概率/权重全零"
		}
		s.log.Info("本轮无符合条件的鱼，继续等待", "rod", shortGUID(st.GearGuid), "rig_type", st.RigType,
			"x", math.Round(rollCtx.x), "z", math.Round(rollCtx.z), "有饵落点", rollCtx.hasPos, "场景", st.Loc, "网格", fishArea(gridLoc, rollCtx),
			"名册区域", zoneNote, "海图区号", audit.runtime.chartZoneLabel(), "攻略标深", audit.runtime.guideSpotLabel(),
			"空因", reason, "连续空轮", st.EmptyStreak)
		s.emptyWeatherBiteLocked(sess, st, now)
		st.mu.Unlock()
		return
	}
	st.EmptyStreak = 0
	// 鱼吃口扣份：窝被吃薄，死窝会自己缓过来（设计稿第 6 节）。
	s.groundbaitConsumeBite(s.dbCtx(), uid, st.Loc, groundX, groundZ, hasGroundPos, st.Spot, s.tunableF("groundbait_consume_bite", 0.20))
	if !f.BaitsKnown {
		f.BaitGUIDs, f.BaitsKnown = s.biteBaitSnapshot(s.dbCtx(), st.GearGuid)
	}
	f.HappyHour, f.HappyHourKnown = sess.currentHappyHour().Active, true
	f.LocLevel = s.currentLevel(uid)
	f.LocChannel = sessChannel(sess).Name
	f.DepthCM = marineCatchDepthCMLocked(st, baitDepthCM)
	// 海钓优先用 14/7 f1 实测绝对深度；17/12 钓棚设置只做无实测时的兜底。
	f.OnBoat = boatOn
	f.Drift = lureMask&lureMotionDriftBit != 0
	f.CastM = st.CastM
	f.IsNight = worldIsNight(now.Unix())
	f.BiteUnix = now.Unix()
	f.QualBait = s.qualificationMountedBait(s.dbCtx(), f)
	// 多钩钓组：主鱼定下来后，其余已挂饵的钩位各自掷骰。
	// 闸门在 rollExtraFishForRig 内部完成，返回的鱼已经绑定各自钩位。
	cfg := s.multiHookConfig()
	extras := s.rollExtraFishForRig(s.dbCtx(), uid, st.GearGuid, st.Loc, st.Bait, st.Bonus, rollCtx, f, cfg)
	if len(extras) > 0 {
		s.applyMultiHookPullBudget(append([]*RolledFish{f}, extras...),
			s.multiHookStrengthKg(s.dbCtx(), uid, st.GearGuid), cfg.PullK)
		s.log.Info("多钩同杆出鱼", "rod", shortGUID(st.GearGuid), "主鱼_g", f.WeightG,
			"额外", len(extras), "额外_g", extraWeights(extras))
	}
	st.Extra = extras
	st.HoldMulti = false
	st.Pending = f
	st.PendingRepush = 0
	// 路亚"一杆一口"：这条鱼是本杆唯一一条，记下后整杆作废，
	// 玩家必须收线重抛才会有下一口（见 lureOneCastMode）。
	if s.lureOneCastMode(st.RigType) {
		st.LureVoid = true
	}
	gear, generation := st.GearGuid, st.castGeneration
	st.mu.Unlock()

	s.pushPendingBite(sess, st, f, gear, generation)
	if !s.extraEntityPushEnabled() || s.extraPushDeferredOnStrike() {
		// 额外鱼实体默认不派（见 extraEntityPushEnabled：客户端只有一条鱼模型，
		// 派了也看不见，还会把主鱼挤出搏鱼态）；需要派时也等刺鱼确认后再补。
		s.deferExtrasUntilStrike(st, gear)
	} else {
		s.pushExtraFish(sess, st, gear, rigType)
	}
}

// extraWeights 汇总额外鱼重量，仅用于日志。
func extraWeights(fish []*RolledFish) []int64 {
	out := make([]int64, 0, len(fish))
	for _, f := range fish {
		if f != nil {
			out = append(out, f.WeightG)
		}
	}
	return out
}

// repushPending14_14 在 14/12 f0=3 时于 6 秒后重推同一尾 pending 鱼，
// 不重新判定，以保持 GUID、重量和曲线不变。
func (s *Server) repushPending14_14(uid int64, expectedFishGUID ...string) {
	st := s.fishingState(uid)
	st.mu.Lock()
	ticket := fishingTimerTicket{st.castGeneration, st.pendingTicket}
	fish := st.Pending
	if len(expectedFishGUID) > 0 && expectedFishGUID[0] != "" && (fish == nil || fish.FishGUID != expectedFishGUID[0]) {
		st.mu.Unlock()
		return
	}
	st.mu.Unlock()
	s.repushPendingTicket(uid, ticket, fish)
}

func (s *Server) repushPendingTicket(uid int64, ticket fishingTimerTicket, fish *RolledFish) {
	s.repushRodPendingTicket(uid, s.fishingState(uid), ticket, fish)
}

func (s *Server) repushRodPendingTicket(uid int64, st *FishState, ticket fishingTimerTicket, fish *RolledFish) {
	sess := s.liveSessionByUID(uid)
	st.mu.Lock()
	if ticket.generation != st.castGeneration || ticket.sequence != st.pendingTicket || st.Pending != fish {
		st.mu.Unlock()
		return
	}
	st.cancelPendingTimerLocked()
	if sess == nil {
		st.mu.Unlock()
		return
	}
	if !st.CastActive || st.Resolved || st.Pending == nil {
		st.mu.Unlock()
		return
	}
	f := st.Pending
	gear, generation := st.GearGuid, st.castGeneration
	st.mu.Unlock()
	s.pushPendingBite(sess, st, f, gear, generation)
}

// pushPendingBite 只在隧道写成功后记为已推送，失败保留原鱼等待重推。
func (s *Server) pushPendingBite(sess *Session, st *FishState, f *RolledFish, gear string, generation uint64) {
	if sess == nil || st == nil || f == nil {
		return
	}
	if reelGUID := s.rigBrokenReelGUID(sess.pushCtx(), sess.Userid, gear); reelGUID != "" {
		if s.log != nil {
			s.log.Info("14/14 被拒：渔线轮已损坏", "rod", shortGUID(gear),
				"reel", shortGUID(reelGUID), "fish", shortGUID(f.FishGUID))
		}
		return
	}
	st.mu.Lock()
	if generation != st.castGeneration || !st.CastActive || st.Resolved || st.Pending != f || st.GearGuid != gear || st.pushing != nil {
		st.mu.Unlock()
		return
	}
	st.pushing = f
	if f.GearGUID == "" {
		f.GearGUID = gear
	}
	rigType := st.RigType
	st.persist.recoverPending = false
	st.mu.Unlock()
	sent := s.pushBaitedFish(sess, f, gear, rigType)
	st.mu.Lock()
	defer st.mu.Unlock()
	if generation != st.castGeneration {
		// 推送期间本竿已重排；只清掉属于这条旧鱼的 pushing。
		if st.pushing == f {
			st.pushing = nil
		}
		return
	}
	st.pushing = nil
	if !st.CastActive || st.Resolved || st.Pending != f || st.GearGuid != gear {
		return // 发送期间已收竿或重抛，不能覆盖新状态。
	}
	st.PushSent = sent
	if sent {
		if st.persist.sessionID == sess.ID {
			st.persist.recoverPending = false
		}
		return
	}
	st.persist.recoverPending = true
	if !sess.Closed() && st.pendingTimer == nil {
		s.armPendingTimerLocked(sess.Userid, st, 6*time.Second)
	}
}

// speciesZhName 返回鱼种中文名（loc_wiki_fish.fish_zh）；缺名回退 key。
func (s *Server) speciesZhName(ctx context.Context, key string) string {
	if s == nil || s.DB == nil || key == "" {
		return key
	}
	var name string
	err := s.DB.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(NULLIF(fish_zh,''),?) FROM loc_wiki_fish WHERE fish_key=? LIMIT 1`,
		key, key).Scan(&name)
	if err != nil || name == "" {
		return key
	}
	return name
}

// formatWeightG 将克重格式化为聊天提示用的显示文本。
func formatWeightG(g int64) string {
	if g >= 1000 {
		return fmt.Sprintf("%.2fkg", float64(g)/1000.0)
	}
	return fmt.Sprintf("%dg", g)
}

// gradeMessageID selects display text without changing the fish grade.
func gradeMessageID(grade int64) i18n.MessageID {
	switch grade {
	case 2:
		return msgGradeQualified
	case 3:
		return msgGradeTrophy
	case 4:
		return msgGradeSuperTrophy
	}
	return msgGradeOrdinary
}

// fishLandedText 钓获结算提示文本（KV 模板未启用时的降级文案）：
// 达标（Grade 2，超绿旗未到黄旗）及以上、以及破纪录必报；未达标鱼由结算卡
// 展示，聊天不播报。空串表示不播报。
func (s *Server) fishLandedText(f *RolledFish, newRecord bool) string {
	if s == nil || f == nil {
		return ""
	}
	name := s.speciesChatName(s.dbCtx(), f.Species)
	weight := formatWeightG(f.WeightG)
	switch {
	case f.Grade >= 2:
		text := fmt.Sprintf(s.chatText(msgFishLanded), s.chatText(gradeMessageID(f.Grade)), name, weight)
		if newRecord {
			text += s.chatText(msgFishNewRecord)
		}
		return text
	}
	return ""
}

// fishReleasedText 放生提示文本；奖杯/蓝冠附档位。
func (s *Server) fishReleasedText(f *RolledFish) string {
	if s == nil || f == nil {
		return ""
	}
	name := s.speciesChatName(s.dbCtx(), f.Species)
	weight := formatWeightG(f.WeightG)
	if f.Grade >= 3 {
		return fmt.Sprintf(s.chatText(msgFishReleasedGrade), s.chatText(gradeMessageID(f.Grade)), name, weight)
	}
	return fmt.Sprintf(s.chatText(msgFishReleased), name, weight)
}

// fishAnnouncementKind 返回落地播报使用的聊天模板类型；0 表示不发模板。
// 25=超级稀有（Grade>=4 蓝冠）、26=稀有（Grade 3 奖杯）、3=达标（Grade 2，
// 重量超过绿旗但未到黄旗）；未达标（Grade 1）一律不播报。
func fishAnnouncementKind(grade int64) int {
	switch {
	case grade >= 4:
		return 25
	case grade == 3:
		return 26
	case grade == 2:
		return 3
	}
	return 0
}

// fishLandedKV 构造上鱼播报的 401.f4 参数：键1 为中文鱼名（客户端查不到
// 鱼种 key 时按原样显示），键2 为重量克（客户端按克/公斤显示）。档位前缀
// 由客户端模板补：k25 蓝冠“超级稀有鱼{0},{1}”（深橘红）、k26 奖杯
// “稀有鱼 {0} ， {1}”（橘黄）、kind3 达标无前缀（蓝色）。
func (s *Server) fishLandedKV(f *RolledFish) *proto.Value {
	name := s.speciesChatName(s.dbCtx(), f.Species)
	if name == "" {
		name = f.Species
	}
	return fishTVKv(name, f.WeightG)
}

// notifyFishLanded 播报达标、奖杯和蓝冠；普通鱼由结算卡展示。
func (s *Server) notifyFishLanded(sess *Session, f *RolledFish, newRecord bool) {
	if sess == nil || f == nil {
		return
	}
	kind := fishAnnouncementKind(f.Grade)
	if kind == 0 {
		return
	}
	level := f.LocLevel
	if level == "" {
		level = s.currentLevel(sess.Userid)
	}
	channel := f.LocChannel
	if channel == "" {
		channel = sessChannel(sess).Name
	}
	peers := s.locationPeers(level, channel)
	if len(peers) == 0 && !sess.Closed() && s.currentLevel(sess.Userid) == level && sessChannel(sess).Name == channel {
		peers = append(peers, sess)
	}
	if len(peers) == 0 {
		return
	}
	text := ""
	kv := s.tunableF("fish_tv_kv", 1) != 0
	messageKind := 0
	params := proto.Null()
	if kv {
		messageKind, text, params = kind, "", s.fishLandedKV(f)
	} else {
		text = s.fishLandedText(f, newRecord)
	}
	message := wiregen.MustMakeObj("lfbdbaffeai", map[int]*proto.Value{
		0: proto.U32(uint32(messageKind)),
		1: proto.StrVal(text),
		2: proto.U32(uint32(sess.Userid)),
		3: proto.U64(uint64(proto.WindowsFiletimeNow())),
		4: params,
	})
	body := proto.Args524(message, proto.StrVal(""), proto.U32(locationPlayerCount(peers)))
	for _, peer := range peers {
		peer.queueLocationPush(level, channel, 27, body)
	}
}

// notifyFishKept 入护播报已永久停用：结算卡已经展示入护结果，
// 聊天里再补一条白色“入护：…”只是重复信息，未达标/达标鱼都不再发。
func (s *Server) notifyFishKept(sess *Session, f *RolledFish) {
	if sess == nil || f == nil {
		return
	}
}

// notifyFishReleased 放生播报。
func (s *Server) notifyFishReleased(sess *Session, f *RolledFish) {
	if sess == nil {
		return
	}
	if text := s.fishReleasedText(f); text != "" {
		sess.pushSystemChat(text)
	}
}

// Escape reasons are domain identifiers shared by official templates and chat messages.
var escapeReasons = map[string]struct {
	kind      int
	messageID i18n.MessageID
}{
	"脱钩离开":   {7, msgEscapeUnhooked},
	"断主线":    {6, msgEscapeMainLine},
	"断子线":    {30, msgEscapeLeader},
	"断竿":     {5, msgEscapeRod},
	"渔线轮超载":  {4, msgEscapeReel},
	"钓组组件断裂": {10, msgEscapeComponent},
	"牙齿咬断钓组": {10, msgEscapeTeeth},
	"泄力失效":   {7, msgEscapeDragFailure},
	"泄力打滑":   {7, msgEscapeDragSlip},
	"剪线跑鱼":   {7, msgEscapeLineCut},
}

// fishEscapeTaunts 跑鱼语气词池：随机抽一条拼进跑鱼提示。
var fishEscapeTaunts = []i18n.MessageID{
	msgTauntBadLuck,
	msgTauntGotAway,
	msgTauntAlmostCaught,
	msgTauntLostGrip,
	msgTauntWeakGear,
	msgTauntCleverFish,
	msgTauntWastedEffort,
	msgTauntSoClose,
	msgTauntAgain,
	msgTauntNoCatch,
	msgTauntNextTime,
}

// notifyFishEscape 跑鱼提示：类型3（蓝色 KV 模板），文案带随机语气词，
// 重量走键2（客户端模板句尾自动显示“X 克/公斤”）。
// fish_escape_taunt=0 或没有在途鱼体时回退官方原因模板。
func (s *Server) notifyFishEscape(sess *Session, f *RolledFish, reason string) {
	if s == nil || sess == nil {
		return
	}
	officialKind := 7
	if info, ok := escapeReasons[reason]; ok {
		officialKind = info.kind
	}
	if f == nil || s.tunableF("fish_escape_taunt", 1) == 0 {
		sess.pushChatProbe(27, officialKind, "", nil)
		return
	}
	weight := int64(0)
	name := ""
	tier := ""
	if f != nil {
		if f.WeightG > 0 {
			weight = f.WeightG
		}
		name = s.speciesChatName(s.dbCtx(), f.Species)
		if name == "" {
			name = f.Species
		}
		if f.Grade >= 4 {
			tier = s.chatText(msgEscapeSuperTrophy)
		} else if f.Grade == 3 {
			tier = s.chatText(msgEscapeTrophy)
		}
	}
	taunt := fishEscapeTaunts[rand.Intn(len(fishEscapeTaunts))]
	// 客户端 KV 模板恒在文案末尾追加“X 克/公斤”（缺键2 显示“0 克”），
	// 服务端无法把重量插到句子中间。想让重量紧跟鱼名，只能把鱼名放到句尾：
	//   "这都能跑！你的 稀有 丁鱵" + 客户端追加 " 1.5 千克"
	text := fmt.Sprintf(s.chatText(msgFishEscapedTaunt), tier, name, s.chatText(taunt), s.chatEscapeReason(reason))
	sess.pushChatProbe(27, 3, "", fishTVKv(text, weight))
}

// notifyLureSpit 路亚叼住吐出（14/12 f0=1，咬饵未咬钩）的可选播报。
//
// 与真脱钩播报刻意分成两条路径：官方模板表（4/5/6/7/10/30）没有「吐饵」载体，
// 复用 notifyFishEscape 会把从未挂牢的鱼播成跑鱼、玩家也分不清「咬饵没咬钩」
// 和「搏鱼期跑鱼」（能力契约 settlement-and-idempotency §3）。这里只发一条
// 蓝色 KV 自由文案，说的是「叼了一口饵又吐了」，重量照旧走键 2 由客户端追加。
// 不计 escapes、不触发大鱼脱钩补偿——那些口径只属于真脱钩。
func (s *Server) notifyLureSpit(sess *Session, f *RolledFish) {
	if s == nil || sess == nil || f == nil {
		return
	}
	weight := int64(0)
	if f.WeightG > 0 {
		weight = f.WeightG
	}
	name := s.speciesChatName(s.dbCtx(), f.Species)
	if name == "" {
		name = f.Species
	}
	tier := ""
	if f.Grade >= 4 {
		tier = s.chatText(msgEscapeSuperTrophy)
	} else if f.Grade == 3 {
		tier = s.chatText(msgEscapeTrophy)
	}
	text := fmt.Sprintf(s.chatText(msgLureSpit), tier, name)
	sess.pushChatProbe(27, 3, "", fishTVKv(text, weight))
}

// catchStreakKey 是「连续上鱼不断档」计数器，与 escapes 等共用 player_counters：
// 成功上鱼 +1，escapes/line_breaks/component_breaks/rod_breaks 任一发生归零。
// 存库而不是放内存，换线重连或进程重启后连续数仍在。
const catchStreakKey = "catch_streak"

// fishingInterruptionCounters 是「这一杆没把鱼拿上来」的中断事件集合：鱼跑了、
// 线断了、竿或钓组组件断了都算一杆落空。新加中断事件时把 key 加进这里即可；
// 清零只写在 bumpFishingCounter 一处，不会漏。
// reel_breaks 不在此列：渔轮被拉坏时鱼仍咬钩、搏鱼继续（KeepFight），不算中断。
var fishingInterruptionCounters = map[string]bool{
	"escapes":          true,
	"line_breaks":      true,
	"component_breaks": true,
	"rod_breaks":       true,
}

// catchStreakCount 读取当前连续上鱼数。读取失败必须上抛，不能当成 0 判定成就。
func (s *Server) catchStreakCount(ctx context.Context, uid int64) (int64, error) {
	var streak int64
	if err := s.DB.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(value,0) FROM player_counters WHERE uid=? AND key=?`,
		uid, catchStreakKey).Scan(&streak); err != nil {
		return 0, err
	}
	return streak, nil
}

// bumpCatchStreak 在成功上鱼时把连续上鱼数 +1，返回累加后的连续条数。
func (s *Server) bumpCatchStreak(uid int64) (int64, error) {
	if s.DB == nil {
		return 0, nil
	}
	ctx := s.dbCtx()
	if err := store.BumpPlayerCounter(ctx, s.DB.SQL, uid, catchStreakKey); err != nil {
		return 0, err
	}
	return s.catchStreakCount(ctx, uid)
}

// resetCatchStreak 把连续上鱼数清零；行不存在时不写，避免凭空造出计数行。
func (s *Server) resetCatchStreak(uid int64) error {
	if s.DB == nil {
		return nil
	}
	return store.ResetPlayerCounter(s.dbCtx(), s.DB.SQL, uid, catchStreakKey)
}

// bumpFishingCounter 增加玩家钓鱼计数器（escapes 等），幂等累加。
func (s *Server) bumpFishingCounter(uid int64, key string) {
	if s.DB == nil {
		return
	}
	// 中断类事件在同一处把连续上鱼数清零：所有中断点在计数时都只调本函数，
	// 不另写清零逻辑——漏清一处就等于断线后连续数还在涨。
	if fishingInterruptionCounters[key] {
		if err := s.resetCatchStreak(uid); err != nil && s.log != nil {
			s.log.Warn("连续上鱼计数清零失败", "uid", uid, "key", key, "err", err)
		}
	}
	_, _ = s.DB.SQL.ExecContext(s.dbCtx(), `
		INSERT INTO player_counters(uid, key, value) VALUES(?,?,1)
		ON CONFLICT(uid,key) DO UPDATE SET value=value+1`, uid, key)
}

// liveSessionByUID 取 uid 的存活会话（重连后新连接）。
func (s *Server) liveSessionByUID(uid int64) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sess := range s.sessions {
		if sess.Userid == uid && !sess.Closed() {
			return sess
		}
	}
	return nil
}

// currentLevel 玩家当前地图。内存只作热缓存；缺失时从 profile 恢复，
// 进程重启后也不会默认回到 1 图。无效地图统一回退出生图。
func (s *Server) currentLevel(uid int64) string {
	if v, ok := s.levelByUID(uid); ok {
		return travelLevelKey(v)
	}
	if s.DB != nil {
		if loc, err := s.DB.GetPlayerLocation(s.dbCtx(), uid); err == nil && loc != nil {
			v := travelLevelKey(loc.LevelKey)
			s.setLevel(uid, v)
			return v
		}
	}
	return spawnLevelKey
}

func (s *Server) levelByUID(uid int64) (string, bool) {
	s.levelMu.Lock()
	defer s.levelMu.Unlock()
	v, ok := s.levelMap[uid]
	return v, ok
}

func (s *Server) setLevel(uid int64, level string) {
	s.levelMu.Lock()
	s.levelMap[uid] = level
	s.levelMu.Unlock()
}

var _ = store.KeepnetEntry{}
var _ = wiregen.MakeObj
