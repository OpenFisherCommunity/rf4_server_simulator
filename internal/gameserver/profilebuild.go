package gameserver

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

// 档案、技能树与推送树构造。

// 通行证使用的固定时间常量。
const (
	pass745F2                       = uint64(131765184000000000)
	f32Const801F2                   = uint32(1092571843) // 801.f2 位型
	castDepthBits                   = uint32(1091032928) // 158.f2 = f32 8.4900818
	profileFlags                    = uint32(17 | 0x100) // 0x100：跳过绑定邮箱提示
	defaultPlayerConditionPrimary   = store.DefaultPlayerConditionPrimary
	defaultPlayerConditionSecondary = store.DefaultPlayerConditionSecondary
)

// seasonBounds 返回当前赛季的起止 FILETIME。
// 以每月 22 日 00:00 UTC 为起点滚动到下月 22 日 09:00 UTC，保证时段覆盖当前时刻；
// 5013 时段过期会让客户端把资格节点判为锁定。
func seasonBounds() (uint64, uint64) {
	n := time.Now().UTC()
	year, month, day := n.Date()
	start := time.Date(year, month, 22, 0, 0, 0, 0, time.UTC)
	if day < 22 {
		start = start.AddDate(0, -1, 0)
	}
	end := start.AddDate(0, 1, 0).Add(9 * time.Hour)
	return uint64(proto.UnixToFiletime(start.Unix())), uint64(proto.UnixToFiletime(end.Unix()))
}

// BuildPose308 使用协议默认状态构造 308。
func BuildPose308() *proto.Value {
	return buildPlayerCondition308(store.PlayerCondition{
		Primary:     store.DefaultPlayerConditionPrimary,
		Secondary:   store.DefaultPlayerConditionSecondary,
		Comfort:     store.DefaultPlayerConditionComfort,
		LuckPenalty: store.DefaultPlayerConditionLuckPenalty,
	})
}

// buildPose308 只读档案状态，避免以空环境抢走 2/2 保活的舒适度漂移区间。
func (s *Server) buildPose308(ctx context.Context, uid int64) *proto.Value {
	return buildPlayerCondition308(s.peekPlayerCondition(ctx, uid))
}

// buildPlayerCondition308 将玩家状态映射到 308，f7 使用与 1/2 同源的真实 UTC FILETIME。
func buildPlayerCondition308(c store.PlayerCondition) *proto.Value {
	// f8(gnijkfnhcbl) 是天气/世界时钟的分钟偏移量：客户端在它非 0 时会跳过风况
	// 更新（dbcoebadfkn.cbhjcnkojgc），所以必须保持 0，不能塞欢乐时光数据。
	return wiregen.MustMakeObj("pnbphpdmppe", map[int]*proto.Value{
		0: proto.F32(float32(c.Primary)), 1: proto.F32(float32(c.Secondary)), 2: proto.F32(0.0),
		3: proto.F32(float32(c.Comfort)), 4: proto.F32(float32(c.LuckPenalty)),
		5: proto.F32(11.375), 6: proto.F32(0.0),
		7: proto.U64(uint64(proto.WindowsFiletimeNow())),
		8: proto.U32(0),
	})
}

// build315 构造 322.f4 使用的统计子块。
func build315() *proto.Value {
	return wiregen.MustMakeObj("ifoifbocoom", map[int]*proto.Value{
		0: proto.F32(0.0),
		1: proto.U32(4),
		2: proto.StrVal(""),
		3: proto.U32(2),
		4: proto.StrVal(""),
	})
}

// BuildStats322 构造档案内的状态块。
// f0 不是最大渔获重量，而是客户端世界时钟的游戏日内分钟；客户端在
// 接收 307 后以它校准 24 倍速时钟。把鱼重写进这里会导致篝火等所有
// 依赖世界时钟的功能把鱼重误当成时间。
//
// 注意：本函数不带 f5（完成咖啡订购）等统计计数，且当前全仓无调用点。
// 档案下发统一走 buildStats322W；新增调用点若误用本函数，统计页计数卡会
// 静默回到 0。
func BuildStats322(_ context.Context, _ *store.DB, _ int64) *proto.Value {
	return wiregen.MustMakeObj("kkmhfbeldpg", map[int]*proto.Value{
		0: proto.U32(gameMinuteOfDayAt(time.Now())),
		4: build315(),
	})
}

// buildStats322W 同上，但 f0 下发连续游戏分钟（不 mod 1440）：客户端世界
// 时钟基址 = f13.f0，之后 ×24 流逝。钓鱼游锚点（f23.oieepfcgjgn）用同一
// 连续坐标（见 f23 注释），基址回绕会让跨午夜的锚点与 W 错位 1440 分钟。
// 昼夜时刻 = W mod 1440，连续值 mod 回后与原日内分钟一致。
//
// 玩家信息「统计」页顶部的计数卡不在 3/2 的 321 上，而是这张档案统计子块：
// 2026-12-06 实机探针在 321 的 f11/f13(U64)、f22(U32) 与 322 的
// f1~f3/f5~f7(U32) 同时打哨兵后，只有 322 的 f2/f3/f5/f6/f7 点亮对应卡片。
//
//	f2 损坏的钓竿  f3 损坏的渔轮  f5 完成咖啡订购
//	f6 已参加赛事  f7 已赢赛事
func buildStats322W(wNow, cafeOrdersCompleted, brokenRods, brokenReels, competitions, wins int64) *proto.Value {
	return wiregen.MustMakeObj("kkmhfbeldpg", map[int]*proto.Value{
		0: proto.U32(uint32(wNow)),
		2: proto.U32(clampU32(brokenRods)),
		3: proto.U32(clampU32(brokenReels)),
		4: build315(),
		5: proto.U32(uint32(cafeOrdersCompleted)),
		6: proto.U32(clampU32(competitions)),
		7: proto.U32(clampU32(wins)),
	})
}

// clampU32 把计数收敛到 uint32 取值范围，负数按 0 处理，避免超大计数回绕。
func clampU32(v int64) uint32 {
	if v <= 0 {
		return 0
	}
	if v > 0xffffffff {
		return 0xffffffff
	}
	return uint32(v)
}

// careerStatCounts 是统计页四张生涯计数卡的数据。
type careerStatCounts struct {
	brokenRods, brokenReels, competitions, wins int64
}

// 生涯计数用的 player_counters 键。四张卡全部走计数器，不数业务表行：
// 业务行会被删除（退出竞赛删 competition_member、竞赛清理删 competition_result），
// 数行得到的是「当前还剩多少」，生涯卡必须单调不减。
const (
	careerCounterCompetitions = "competitions_joined"
	careerCounterWins         = "competitions_won"
	// careerCounterJoinDonePrefix + uid + ":" + comp_id：玩家已为该场竞赛计过参赛。
	careerCounterJoinDonePrefix = "competition_join_counted:"
	// careerCounterResultsDonePrefix + comp_id：该场竞赛的结果已落库并计过冠军。
	careerCounterResultsDonePrefix = "competition_results_saved:"
)

// careerStatCards 汇总统计页「损坏的钓竿 / 损坏的渔轮 / 已参加赛事 /
// 已赢赛事」四张卡。
//
// 四项都只读 player_counters，不受业务行生命周期影响：
//   - 断竿断轮读 rod_breaks / reel_breaks。这两项由真正把耐久打到 0 的事件
//     累加；item_damage_log 里的 reel_overload 还会记录摩擦片磨穿（每次钓鱼
//     都可能产生），按日志计数会把磨损当成坏轮。
//   - 参赛/获胜读 competitions_joined / competitions_won，在 6/7 报名成功与
//     6/3 首次结算时累加。不能数 competition_member / competition_result：
//     退出或被踢会删成员行、整场清理会删成绩行，数字会往回掉。
//
// 任何一项查不到都按 0 返回，不能让一张计数卡拖垮整个档案下发。
func (s *Server) careerStatCards(ctx context.Context, uid int64) careerStatCounts {
	var c careerStatCounts
	if s == nil || s.DB == nil || s.DB.SQL == nil {
		return c
	}
	c.brokenRods = s.playerCounter(ctx, uid, "rod_breaks")
	c.brokenReels = s.playerCounter(ctx, uid, "reel_breaks")
	c.competitions = s.playerCounter(ctx, uid, careerCounterCompetitions)
	c.wins = s.playerCounter(ctx, uid, careerCounterWins)
	return c
}

// bumpCareerCounter 累加一项生涯计数器。写失败只记日志：计数卡少一分不影响
// 当前请求的成功语义（报名/结算本身已经完成，不能因为计数写失败而回滚）。
func (s *Server) bumpCareerCounter(uid int64, key string) {
	if s == nil || s.DB == nil || s.DB.SQL == nil || uid <= 0 {
		return
	}
	dbCtx, cancelDB := newDBContext()
	defer cancelDB()
	if _, err := s.DB.SQL.ExecContext(dbCtx, `
		INSERT INTO player_counters(uid, key, value) VALUES(?,?,1)
		ON CONFLICT(uid,key) DO UPDATE SET value=value+1`, uid, key); err != nil && s.log != nil {
		s.log.Warn("生涯计数写入失败", "uid", uid, "key", key, "err", err)
	}
}

func careerCompetitionJoinMarker(uid int64, compID string) string {
	return fmt.Sprintf("%s%d:%s", careerCounterJoinDonePrefix, uid, compID)
}

// bumpCareerCounterOnce 在同一事务中写入一次性标记与计数器。已标记时返回
// false；标记或计数写失败时全部回滚，不能把只完成一半的状态当成已计数。
func (s *Server) bumpCareerCounterOnce(ctx context.Context, uid int64, key, markerKey string) (bool, error) {
	if s == nil || s.DB == nil || s.DB.SQL == nil || uid <= 0 || key == "" || markerKey == "" {
		return false, nil
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := store.KVInsertMarkerTx(ctx, tx, markerKey)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 {
		return false, nil
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO player_counters(uid,key,value) VALUES(?,?,1)
		ON CONFLICT(uid,key) DO UPDATE SET value=value+1`, uid, key); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	return true, nil
}

// profileClockBase 返回 307 档案状态块 f13.f0、工坊和欢乐时光共用的游戏分钟基准。
//
// 只放「累计在线小时 × 1440」，**不能**再叠加当前游戏日内分钟：
// 客户端统计页把 f0 / 1440 **四舍五入**取整显示天数（2026-12-06 实机判定：
// f0=724 → 0.503 → 显示 1 天；分支实测 f0≈700 → 0.486 → 显示 0 天，
// 两点合起来排除 floor 与 ceil，只剩四舍五入）。叠加日内分钟后，
// 日内分钟 ≥720 的整整半程都会被进位成下一天，数字每小时在 N/N+1 之间跳。
//
// 昼夜相位与世界钟都由 2/2 的真实 UTC FILETIME 维护（篝火/船票/钓鱼游同理），
// 不读 f13.f0，所以这里丢掉日内分钟不会影响任何玩法。
func (s *Server) profileClockBase(ctx context.Context, uid int64) int64 {
	if s != nil && s.DB != nil {
		return profileMinutes(s.DB.PlaySeconds(ctx, uid))
	}
	return 0
}

func profileMinutes(played int64) int64 {
	return played / 3600 * gameMinutesPerDay
}

// build745 构造通行证/欢乐时光状态块。
// f0=状态枚举、f1=欢乐时光结束的档案时钟坐标（与 f13.f0 同基准）、f2=结束墙钟（FILETIME）。
// 客户端主页倒计时（RUIHappyHourWidget.kanomlofomo）按
//
//	f1 − (f13.f0 + 档案到达后的真实分钟)
//
// 计算，f13.f0 是 BuildStats322W 下发的档案时钟（profileClockBase，见该函数）。
// 只要 f1 与 f13.f0 用同一基准就不会错，因此 f1 写成「档案时钟 + 期望剩余真实分钟」。
func build745(hhState int, hhMinutes int64, hhEnd uint64) *proto.Value {
	return wiregen.MustMakeObj("dnijhkbdfan", map[int]*proto.Value{
		0: proto.U32(uint32(hhState)),
		1: proto.U32(uint32(hhMinutes)),
		2: proto.U64(hhEnd),
	})
}

// build5013 构造一条赛季起止时段。
// Idx0 是赛季阶段（0=无/哨兵，5=新年活动，6=生日/周年活动）；客户端
// kkaadaemdkb.bbhdipfopfk 按 Idx0 索引 5013 条目，所以 5012.f0 可同时下发多阶段。
// 阶段 0 的哨兵条目恒发，供永久资格节点使用；发 6 会点亮主菜单「周年纪念任务」入口。
//
// Idx4 是周年面板倒计时的结束时间（iibalkfkhml.nehplcfdejp 从 dto+0x28 读
// FILETIME 后减当前时间），由后台 event_anniversary_end_unix 配置；
// 填 0 会让客户端回退到内置 2022-08-06，显示 -1555 天。
// Idx3 是 OPT（1 字节 flag，PackU8），放不下 FILETIME，交由 wiregen 按 ClassOps 填零。
func build5013(stage uint32, end uint64) *proto.Value {
	start, seasonEnd := seasonBounds()
	return wiregen.MustMakeObj("nkakjeigjla", map[int]*proto.Value{
		0: proto.U32(stage),
		1: proto.U64(start),
		2: proto.U64(seasonEnd),
		4: proto.U64(end),
		5: proto.Null(),
	})
}

// build5012 构造包含各阶段 5013 条目的赛季容器。
func build5012(stages []uint32, end uint64) *proto.Value {
	items := make([]*proto.Value, 0, len(stages))
	for _, stage := range stages {
		items = append(items, build5013(stage, end))
	}
	return wiregen.MustMakeObj("fkcmcjlagdh", map[int]*proto.Value{
		0: proto.Args(proto.S("210"), items...),
	})
}

// BuildProfile307 全量本人档案（801.f7、807 等会话内嵌 profile 也共用）。
// 登录时刻的调用传 0；会话内下发走 BuildProfile307W。 See BuildProfile307W。
func (s *Server) BuildProfile307(ctx context.Context, uid int64) (*proto.Value, error) {
	return s.BuildProfile307W(ctx, uid, 0)
}

// BuildProfile307W 同上，wNow 为构档案时刻的档案时钟（profileClockBase：
// 在线小时×1440），只喂 f13.f0 与欢乐时光 f1，不参与世界坐标。
// 会话内下发（1/14 响应、2/1 推送、3/38 响应等）必须带当前值，否则客户端
// 会把已启表钓鱼游的剩余算成负数（立刻显示"已过期"）——钓鱼游锚点本身
// 已改成世界时钟（见下方 f23 注释），不受 wNow 影响。
func (s *Server) BuildProfile307W(ctx context.Context, uid int64, wNow int64) (*proto.Value, error) {
	p, err := s.DB.EnsureProfile(ctx, uid)
	if err != nil {
		return nil, err
	}
	places, _ := s.DB.PlaceAccessList(ctx, uid)
	placeItems := make([]*proto.Value, 0, len(places))
	for _, pl := range places {
		placeItems = append(placeItems, proto.BytesOf([]byte(pl)))
	}
	// f20 携带已拥有房屋（实测 2026-11-05：客户端据此把已购房屋显示为
	// "进入"；f22 房屋条目无效）。编码与 f22 一致，为地点/物品键的 hex。
	houses, _ := s.DB.HouseAccessList(ctx, uid)
	houseItems := make([]*proto.Value, 0, len(houses))
	for _, h := range houses {
		houseItems = append(houseItems, proto.BytesOf([]byte(h)))
	}

	membership := store.MembershipAt(p.Membership, p.MembershipExp, time.Now().Unix())
	var membershipKind uint32
	var membershipExp uint64
	if membership.Active {
		membershipKind = 1
		if membership.Permanent {
			membershipKind = 2
		} else {
			membershipExp = uint64(proto.UnixToFiletime(membership.ExpiresAt))
		}
	}
	availablePts := s.skillAvailablePointsForLevel(ctx, uid, p.Level)

	// 322 里的等级经验拆分
	base := baseXp(p.Level)
	var inLevel uint64
	if p.XP > base {
		inLevel = uint64(p.XP - base)
	}
	// 5012 赛季块：阶段与结束时间都取自运行参数。
	season := s.buildSeason5012()

	// f23 钓鱼游（wire 类 hajlpdpmnfe/1506）：客户端世界地图按 dhaenhabecc
	// 匹配地图键（hncnmlgnhjm.hlcjincbjma），据此渲染"✈还剩下N天"徽章、
	// 免入场费划线价、等级锁绕过（反编译 Assembly-CSharp 证实）。
	//
	// 剩余公式（il2csharp gcepbaokfie.pioghgjeelp 实码 + 2026-11-05 rf4_hook
	// decode=4 注入实测，客户端解析的 knp/start/dur/bought 与服务端逐字段吻合）：
	//   剩余 = ecdgbohiooi(f2) + min(oieepfcgjgn(f4), W+3) − W − 3
	// knpoijanngk(f3)=false 时直接返回全额 f2；W 是客户端世界时钟（2/2
	// keepalive FILETIME 每 5 秒校准，世界纪元总分钟坐标，与 worldTotalGameMin
	// 同源）。f4 若发"到期锚点 W+剩余"则 min 恒饱和于 W+3，剩余恒=f2/0 值错位
	// ——首轮实测徽章"48分钟"恒定不变即此（hook dump start=142192696=W购+48）。
	// 因此下发编码取：**f2=剩余游戏分钟、f4=W+3**，代回公式恰输出真实剩余，
	// 推送间隔内随 W 自然递减；叠加购票（剩余>单次时长）同样精确。
	// 到期条目不再下发：客户端徽章按条目存在性渲染，保留会让图标在到期
	// 后残留（2026-11-05 实测）；限购由服务端 3/38 拒绝并回业务失败文案。
	tripStates, _ := s.DB.TripStates(ctx, uid)
	vouchers := make([]*proto.Value, 0, len(tripStates))
	for _, st := range tripStates {
		if st.Purchases <= 0 || st.RemainingSec <= 0 {
			continue
		}
		remainGameMin := int64(st.RemainingSec * 24 / 60)
		if remainGameMin < 0 {
			remainGameMin = 0
		}
		var started uint32
		var start int64
		if st.LastConsumeTS > 0 {
			started = 1
			// 锚点必须站世界时钟：客户端 W 由 2/2 真实 UTC 校准（2026-12-06 实机：
			// f13.f0≈700 时 802.f0 用 1.43 亿仍能正常点火，证明世界钟不吃 f13.f0），
			// 而 wNow 是档案时钟（统计页天数、工坊与欢乐时光）。
			// 用 wNow 做锚点会让客户端算出差 1.4 亿的负剩余、立即判过期。
			start = worldTotalGameMin(time.Now()) + 3
		}
		vouchers = append(vouchers, wiregen.MustMakeObj("hajlpdpmnfe", map[int]*proto.Value{
			0: proto.StrVal(st.Place),
			1: proto.U32(uint32(st.Purchases)),
			2: proto.U32(uint32(remainGameMin)),
			3: proto.U32(started),
			4: proto.U32(uint32(start)),
		}))
	}

	// f16=kgpgemhhiik 是资料页奖杯鱼种数（trophy/trph），不是布尔值。客户端
	// 把 f16 拷进 ifbfdldbana.gebeadddmlp；RUIUserInfoWidget（等级旁星号）
	// 和 ddkpcmhdfdb.fgnijlofipp 都显示该值，24/19 的 f5 是同一字段。官服
	// 语义按鱼种去重：钓到过 grade>=3（重量稀有/超稀有）的鱼种各计一次，
	// 不等于统计页 3/2 按条数的稀有渔获计数。「钓到过」= catch_log 里有一行，
	// 放生的鱼也算（结算 14/4 就落库，入护只把 source 抬成 'keep'）。
	rareCatches, rareErr := s.DB.RareSpeciesCount(ctx, uid, 3)
	if rareErr != nil {
		s.log.Warn("奖杯鱼种数读取失败，按 0 下发", "uid", uid, "err", rareErr)
	}

	// 统计页「完成咖啡订购」= cafe_order_completion 的行数。该表按
	// (uid, order_id) 唯一，回执重放与同单重交不会重复计；查询失败按 0
	// 下发，不能让整个档案响应失败。
	cafeOrdersCompleted, cafeErr := s.DB.CafeOrdersCompleted(ctx, uid)
	if cafeErr != nil {
		s.log.Warn("咖啡厅完成订单数读取失败，按 0 下发", "uid", uid, "err", cafeErr)
	}

	// 同页另外四张生涯计数卡：损坏的钓竿/渔轮、已参加/已赢赛事。
	// 断竿断轮读 player_counters 的权威计数器（rod_breaks/reel_breaks），
	// 不数 item_damage_log：那边 reel_overload 同时记录摩擦片磨穿，按日志数
	// 会把每次磨损都算成坏轮。查询失败按 0，不影响档案下发。
	career := s.careerStatCards(ctx, uid)

	// f24(pdomjfdnghk/dlgnjgfjcaj).emegkdcimkp 是欢乐时光状态枚举（客户端
	// RUIHappyHourWidget 的 0~4 分支）：0=未开放（显示"需要高级会员"）、
	// 1=已就绪（无倒计时）、2=下一场时间、3=进行中（按剩余分钟倒计时）、
	// 4=今日已结束。客户端显示的真实剩余分钟 = (f1 − W) / 24：f1 与世界时钟
	// 同为游戏分钟坐标，游戏内 24 分钟才走 1 真实分钟，所以这里按 24 倍写入。
	// 状态 3 的文案只有"{n} 分钟剩余"与"剩余不到一分钟"（本地化
	// kDlg_CP_HappyHour_Status_Activated/Activated2），所以倒计时直接写当天
	// 剩余额度；当天还没抛竿/挖饵/制作时下发状态 1（就绪），额度用完或
	// 总开关关闭时用 4。
	hhState := 0
	hhMinutes := int64(0)
	hhEnd := pass745F2
	if hh, hhErr := s.DB.GetHappyHourStatus(ctx, uid, time.Now()); hhErr == nil && hh.Qualified {
		switch {
		case !hh.Enabled:
			hhState = 4
		case hh.RemainingSeconds <= 0:
			hhState = 4
		case !hh.Started:
			hhState = 1
		default:
			hhMinutes = wNow + (hh.RemainingSeconds+59)/60*24
			if hhMinutes > math.MaxUint32 {
				hhMinutes = math.MaxUint32
			}
			hhState = 3
			if hh.ExpiresAt > 0 {
				hhEnd = uint64(proto.UnixToFiletime(hh.ExpiresAt))
			}
		}
	}
	return wiregen.MakeObj("ghfbofgdflm", map[int]*proto.Value{
		0:  proto.U32(uint32(p.UID)),
		1:  proto.StrVal(p.Name),
		2:  proto.U32(uint32(p.Level)),
		3:  proto.U64(uint64(p.XP)),
		4:  proto.U64(inLevel),
		5:  proto.U64(uint64(nextLevelReq(p.Level))),
		6:  proto.U32(uint32(availablePts)),
		7:  proto.U64(uint64(p.Silver)),
		8:  proto.U64(uint64(p.Gold)),
		9:  proto.StrVal(""),
		10: proto.U32(membershipKind),
		11: proto.U64(membershipExp),
		12: s.buildPose308(ctx, uid),
		13: buildStats322W(wNow, cafeOrdersCompleted,
			career.brokenRods, career.brokenReels, career.competitions, career.wins),
		14: proto.U32(0),
		15: proto.U32(profileFlags),
		16: proto.U32(uint32(rareCatches)),
		17: proto.StrVal(p.Email),
		18: proto.U32(uint32(p.Role)),
		19: proto.U64(uint64(p.Bank)),
		20: proto.ArrayOf(hexOf(houseItems)),
		21: proto.Str(nil),
		22: proto.ArrayOf(hexOf(placeItems)), // 已买断地点（f22 只承载买断，钓鱼游不进 f22）
		// 容器 code=181（by_type_id 实抓推导值，实机验证可用）：服务端始终
		// 发 181，购票→进图→抛竿→到期回收全链路回归通过——抛竿受
		// FishingSceneVoucherWathDog 门控，f23 解析作废会直接禁抛竿/黑屏，
		// 因此 181 可用是活体证据；rf4_hook decode=4 注入实测客户端解析的
		// knp/start/dur/bought 与服务端逐字段吻合。f4c375b 曾按反编译
		// "读取器注册表 1506 注册于 124"在注释里断言应改 124，但代码从未
		// 改过、实机也未复现解析失败，且其"125=bncmdhbgahe"邻位说法与
		// 在库表矛盾（bncmdhbgahe=600）——判定为当时误读，2026-11-06
		// 审查复核后定案保留 181（改动前需官方 307 实抓佐证）。
		23: proto.Args(proto.S("181"), vouchers...),
		24: build745(hhState, hhMinutes, hhEnd),
		25: season,
	})
}

// hexOf 把 bytes 树转 hex 列表（ArrayOf 用）。
func hexOf(vals []*proto.Value) []string {
	out := make([]string, 0, len(vals))
	for _, v := range vals {
		out = append(out, v.Hex)
	}
	return out
}

// ---- 技能树 ----

// skillCatOrder 是技能树大类的显示顺序。
var skillCatOrder = []int64{1, 2, 3, 10, 11, 4, 5, 6, 7, 8, 9}

// profCap 永久熟练度上限。
const profCap = 100.0

// nodeUnlocked 计算技能节点在 313.f6 中的解锁状态。
// 客户端直接显示该值，因此服务端必须按当前熟练度判断；显式 enabled 的节点始终可用。
func nodeUnlocked(nd skillNodeDef, prof, gear float64) bool {
	if nd.Enabled {
		return true
	}
	total := gear + prof
	if total > effectiveSkillCap {
		total = effectiveSkillCap
	}
	return total+1e-6 >= float64(nd.UnlockPct)
}

// BuildSkillTree311 技能树（5/1 响应；2/6 推送复用，f0 由调用方覆写）。
func (s *Server) BuildSkillTree311(ctx context.Context, uid int64, availablePointsOverride uint64) (*proto.Value, error) {
	p, err := s.DB.EnsureProfile(ctx, uid)
	if err != nil {
		return nil, err
	}
	effects, err := s.effectiveFishingSkills(ctx, uid)
	if err != nil {
		return nil, err
	}
	avail := uint64(s.skillAvailablePointsForLevel(ctx, uid, p.Level))
	if availablePointsOverride != ^uint64(0) {
		avail = availablePointsOverride
	}

	cats := proto.Args(proto.S("121"))
	for _, catID := range skillCatOrder {
		cats.Items = append(cats.Items, s.skillCategory312(catID, effects))
	}
	return wiregen.MakeObj("djndmghegld", map[int]*proto.Value{
		0: proto.U32(uint32(avail)),
		1: cats,
		2: proto.U64(500),
		3: proto.Null(),
	})
}

// skillNodeDef 技能节点定义（PG skill_def）。
type skillNodeDef struct {
	NodeID    int64
	CatID     int64
	UnlockPct float32
	MaxLevel  int64
	EffectPct float32
	GroupID   int64
	Enabled   bool
}

// skillDefsOfCat 从 skill_def 读取大类节点并缓存。
func (s *Server) skillDefsOfCat(catID int64) []skillNodeDef {
	s.skillDefsOnce.Do(func() {
		rows, err := s.DB.SQL.QueryContext(context.Background(), `
			SELECT cat_id, node_id, unlock_pct, max_level, effect_pct, group_id, enabled
		FROM skill_def ORDER BY cat_id, ordinal, node_id`)
		if err != nil {
			return
		}
		defer rows.Close()
		m := map[int64][]skillNodeDef{}
		for rows.Next() {
			var d skillNodeDef
			var enabled int64
			if err := rows.Scan(&d.CatID, &d.NodeID, &d.UnlockPct, &d.MaxLevel, &d.EffectPct, &d.GroupID, &enabled); err != nil {
				continue
			}
			d.Enabled = enabled != 0
			m[d.CatID] = append(m[d.CatID], d)
		}
		s.skillDefs = m
	})
	return s.skillDefs[catID]
}

func f32bitsOf(v float32) uint32 { return proto.F32Bits(v) }

func boolU32(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// ---- 快捷栏 136 ----

func build136(slot int64, guid string) *proto.Value {
	return wiregen.MustMakeObj("iiemhjlblcc", map[int]*proto.Value{
		0: proto.U32(uint32(slot)),
		1: proto.Guid(guid),
	})
}

// BuildShortcutList 11/1 快照：args("65")[136...]。
func (s *Server) BuildShortcutList(ctx context.Context, uid int64) *proto.Value {
	out := proto.Args(proto.S("65"))
	if slots, err := s.DB.ListShortcuts(ctx, uid); err == nil {
		for _, sc := range slots {
			out.Items = append(out.Items, build136(sc.Slot, sc.GUID))
		}
	}
	return out
}

// ---- 推送 ----

// Push2_1 推送当前档案，用于刷新货币与等级。
func (s *Session) Push2_1() {
	s.pushProfileWithWorkshopItem("")
}

func (s *Session) pushProfileWithWorkshopItem(guid string) {
	ctx, cancel := s.newPushContext()
	defer cancel()
	base := s.Srv.profileClockBase(ctx, s.Userid)
	p, err := s.Srv.BuildProfile307W(ctx, s.Userid, base)
	if err != nil {
		s.log.Warn("2/1 构造失败", "err", err)
		return
	}
	if s.Push(2, 1, proto.Args524(p)) != 0 {
		s.resetWorkshopClock(base)
		s.refreshWorkshopTimers(ctx, guid)
	}
}

// Push2_6 推送升级后的技能树，外层必须是 args(524)[311]。
// f0 表示当前可用技能点；客户端用前后差值显示新增点数。
// 多级连升只发送一次，fromLevel 仅用于日志。
func (s *Session) Push2_6(fromLevel int64) {
	pushCtx, cancelPush := s.newPushContext()
	tree, err := s.Srv.BuildSkillTree311(pushCtx, s.Userid, ^uint64(0)) // f0=自然可用点
	cancelPush()
	if err != nil {
		s.log.Warn("2/6 构造失败", "err", err)
		return
	}
	s.Push(2, 6, proto.Args524(tree))
}

// Push2_9 通知推送（306；type=100 放生额外经验）。
func (s *Session) Push2_9(notifyType byte, extraXP uint64) {
	obj := wiregen.MustMakeObj("nkoicoaemen", map[int]*proto.Value{
		0: proto.U32(uint32(notifyType)),
		1: proto.U32(0),
		2: proto.U64(extraXP),
		3: proto.U32(0),
		4: proto.Str(nil),
	})
	s.Push(2, 9, proto.Args524(obj))
}

// Push4_21 物品移除推送：args("524")[guidarr]。
func (s *Session) Push4_21(guids []string) {
	s.Push(4, 21, proto.Args524(proto.GuidArr(guids)))
}

// Push4_22Items 搏鱼全量同步并附上指定物品的树。
// 断竿会把配件摘回背包，而 11028 的移除清单会让客户端删掉这些本地物品，
// 必须靠这条推送把它们按背包状态重新装回来。
func (s *Session) Push4_22Items(extraGUIDs []string) {
	pctx, cancel := s.newPushContext()
	defer cancel()
	items, err := s.Srv.buildFightItems(pctx, s.Userid, true)
	if err != nil {
		return
	}
	items = s.appendFightItemTrees(pctx, items, extraGUIDs)
	if len(items) == 0 {
		return
	}
	s.Push(4, 22, proto.Args(proto.S("61"), items...))
}

// Push4_22FightSync 搏鱼期运行位对齐推送：竿+槽11线全量 + 路亚拟饵树 + extras，
// 全树按官方搏鱼帧口径注入挂载运行位后推送。形状依据 2026-11-12 官方 lure2
// 抓包：搏鱼期每 2s 帧中所有挂装组件 flags = 定义基值|运行位，拟饵树每帧都在；
// 路亚缺位时客户端钩组实例构造/玩法判定翻车 → 保持力×0.05 → 秒脱。
// 只改树内容（flags 值、新增拟饵树元素），4/22 的 args 结构不变。
// 调用点：14/11 中鱼确认（客户端 ctor 一次性锁定挂载态，运行位必须当刻可达）
// 与 14/12/14/4 磨损结算（gear = 本次结算竿 w.rodGUID，非手持竿）。
func (s *Session) Push4_22FightSync(gear string, extraGUIDs []string) {
	if gear == "" {
		return
	}
	pctx, cancel := s.newPushContext()
	defer cancel()
	// 多竿语义：gear 由调用方给定为本次结算/中鱼的那根竿，
	// 不读"手持竿"状态，buildFightItemsForGear 也不触碰钓鱼状态。
	items, err := s.Srv.buildFightItemsForGear(pctx, s.Userid, gear, true)
	if err != nil {
		return
	}
	hookLure, herr := s.appendFightHookLureTrees(pctx, items, gear)
	if herr != nil {
		// 组件/品类查询失败：整帧放弃——客户端保留上一帧，由下一拍结算/中鱼
		// 重推；绝不发缺钩/拟饵树的帧，那正是 f0=1 秒脱形状。
		s.log.Warn("搏鱼帧钩/拟饵挂载树查询失败，放弃本帧", "rod", shortGUID(gear), "err", herr)
		return
	}
	items = s.appendFightItemTrees(pctx, hookLure, extraGUIDs)
	if len(items) == 0 {
		return
	}
	// 树重建一次批量 IN 查询拿全量品类，再统一注入运行位。
	ids := map[int64]struct{}{}
	for _, item := range items {
		collectFightNumericIDs(item, ids)
	}
	if len(ids) == 0 {
		return
	}
	idList := make([]int64, 0, len(ids))
	for id := range ids {
		idList = append(idList, id)
	}
	var cats map[int64]int64
	var cerr error
	for attempt := 0; attempt < 2; attempt++ {
		if cats, cerr = s.Srv.DB.ItemDefCategories(pctx, idList); cerr == nil {
			break
		}
	}
	if cerr != nil {
		// 查询失败时绝不能静默回退成"裸基值树"——那正是秒脱形状。
		// 重试一次仍失败就整帧放弃：客户端保留上一帧，由下一拍结算/中鱼重推。
		s.log.Warn("4/22 搏鱼运行位品类批量查询失败，放弃本帧", "err", cerr)
		return
	}
	catOf := func(numericID int64) (int64, bool) {
		c, ok := cats[numericID]
		return c, ok
	}
	for _, item := range items {
		markFightMounted(item, catOf)
	}
	s.Push(4, 22, proto.Args(proto.S("61"), items...))
}

// appendFightHookLureTrees 把竿装配的拟饵行（catLure）与钩行（catHook）整树追加
// 到搏鱼帧。组件读取走 **f5 真源**（storedRigComponents），仅 f5 为空时回退
// rig_component 投影（与 rigSetTarget 同口径）——投影是单向派生，"f5 完整、
// 投影为空"的历史档案按投影读会漏发全部钩/拟饵树；海钓判定优先
// rigTypeForWrite（f5/竿型推导），rig 表兜底；遍历按 slot/ordinal 确定性排序。
// 形状依据 2026-11-15 官方海钓抓包（logs/captures/official_trace/marine_422_*，
// HANDOFF 〇节）：铁板/拟饵竿周期帧含 ioombppcnlh 容器+内置钩（官方 def 10228=
// pilkerlures_21176 + 15699=triple_21057，容器 0x2004600/钩 22016），裸钩竿周期帧含
// agedjipcnpe 单钩（def 9062=mhook_20894，22016）；浮钓/底钓官方周期帧无钩树
// （float_422 619B 帧 0 命中）——钩行只对海钓钓组（marineRigType）追加。
// 拟饵树对全部钓法追加：旧口径按 17 号槽取首件，海钓多拟饵/槽内混装（2026-11-15
// 北海 5 拟饵 + 4 独立钩行）时漏发，客户端搏鱼 ctor 读挂载态判定翻车 →
// 保持力×0.05 → f0=1 秒脱（docs/搏鱼脱钩根因与修复整体方案-2026-11-13.md §七.1）。
// 查询/构树失败向上返回错误、由调用方整帧放弃（绝不发缺钩/拟饵树的帧——
// 那正是秒脱形状）；组件数量为个位数（每 2s 热路径），实例行按 GUID 批量读取，
// 品类继续走批量 IN 查询。
func (s *Session) appendFightHookLureTrees(ctx context.Context, items []*proto.Value, gear string) ([]*proto.Value, error) {
	comps := s.Srv.storedRigComponents(ctx, gear)
	if len(comps) == 0 {
		// f5 缺失/非竿：回退 rig_component 投影（与 rigSetTarget 同口径）。
		projRows, perr := s.Srv.DB.ListRigComponents(ctx, gear)
		if perr != nil {
			return nil, perr
		}
		if len(projRows) == 0 {
			return items, nil
		}
		for _, rc := range projRows {
			comps[rigCompKey(rc.Slot, rc.Ordinal)] = rigComp{
				Category: rc.Slot, Ordinal: rc.Ordinal, GUID: rc.GUID, Extra: rc.Extra,
			}
		}
	}
	marine := false
	if rt := s.Srv.rigTypeForWrite(ctx, gear); rt > 0 {
		marine = marineRigType(rt)
	} else if rt, ok, rerr := s.Srv.DB.GetRigType(ctx, gear); rerr == nil && ok {
		marine = marineRigType(rt)
	}
	// 确定性顺序：按 slot/ordinal 升序遍历。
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
	seen := map[string]bool{}
	for _, item := range items {
		if idx := fieldIdxByCS(item.Class, csGUID); idx >= 0 && idx < len(item.Fields) {
			seen[item.Fields[idx].GuidHex()] = true
		}
	}
	candidateGUIDs := make([]string, 0, len(keys))
	seenCandidates := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		comp := comps[key]
		if comp.GUID == "" || seen[comp.GUID] {
			continue
		}
		if _, ok := seenCandidates[comp.GUID]; ok {
			continue
		}
		seenCandidates[comp.GUID] = struct{}{}
		candidateGUIDs = append(candidateGUIDs, comp.GUID)
	}
	byGUID, rerr := s.Srv.DB.ItemsByGUIDs(ctx, s.Userid, candidateGUIDs)
	if rerr != nil {
		return nil, rerr
	}
	rows := make([]*store.Item, 0, len(candidateGUIDs))
	numIDs := make([]int64, 0, len(keys))
	for _, guid := range candidateGUIDs {
		row := byGUID[guid]
		if row == nil || row.UID != s.Userid {
			continue
		}
		rows = append(rows, row)
		numIDs = append(numIDs, row.NumericID)
	}
	if len(rows) == 0 {
		return items, nil
	}
	var cats map[int64]int64
	var cerr error
	for attempt := 0; attempt < 2; attempt++ {
		if cats, cerr = s.Srv.DB.ItemDefCategories(ctx, numIDs); cerr == nil {
			break
		}
	}
	if cerr != nil {
		return nil, cerr
	}
	for _, row := range rows {
		cat, ok := cats[row.NumericID]
		if !ok {
			continue
		}
		if cat != catLure && !(marine && cat == catHook) {
			continue
		}
		tree, terr := s.Srv.ItemToTree(ctx, row)
		if terr != nil {
			return nil, terr
		}
		if tree == nil {
			continue
		}
		if idx := fieldIdxByCS(tree.Class, csGUID); idx >= 0 && idx < len(tree.Fields) {
			seen[tree.Fields[idx].GuidHex()] = true
		}
		items = append(items, tree)
	}
	return items, nil
}

// appendFightItemTrees 把 extraGUIDs 中尚未出现的物品整树追加到 items
// （按顶层 csGUID 去重，校验归属后 ItemToTree）；轮/竿/前导附加共用。
func (s *Session) appendFightItemTrees(ctx context.Context, items []*proto.Value, extraGUIDs []string) []*proto.Value {
	seen := map[string]bool{}
	for _, item := range items {
		if idx := fieldIdxByCS(item.Class, csGUID); idx >= 0 && idx < len(item.Fields) {
			seen[item.Fields[idx].GuidHex()] = true
		}
	}
	candidates := make([]string, 0, len(extraGUIDs))
	for _, g := range extraGUIDs {
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		candidates = append(candidates, g)
	}
	byGUID, batchErr := s.Srv.DB.ItemsByGUIDs(ctx, s.Userid, candidates)
	if batchErr != nil {
		// This helper historically skipped an individual read failure and kept
		// appending the other trees. Preserve that tolerant behavior if the
		// batched query itself fails.
		byGUID = make(map[string]*store.Item, len(candidates))
		for _, g := range candidates {
			row, gerr := s.Srv.DB.GetItemByGUID(ctx, g)
			if gerr == nil && row != nil && row.UID == s.Userid {
				byGUID[g] = row
			}
		}
	}
	for _, g := range candidates {
		row := byGUID[g]
		if row == nil || row.UID != s.Userid {
			continue
		}
		tree, terr := s.Srv.ItemToTree(ctx, row)
		if terr != nil || tree == nil {
			continue
		}
		items = append(items, tree)
	}
	return items
}

// Push4_22Trees 以官服搏鱼帧形状推送裸物品/部件子树（4/22 args("61")）。
// 只发受力磨损涉及的零件子树，绝不重建竿/线全量树——全量重建会重建鱼实体、
// 打断冲刺与体力阶段（见 hFishingLoad 注释）。形状依据官服搏鱼 4/22 抓包
// （lure2 46 帧 + 底钓2 274 帧，部件作为独立对象并列，按 GUID 原位更新）。
func (s *Session) Push4_22Trees(trees []*proto.Value) {
	if len(trees) == 0 {
		return
	}
	s.Push(4, 22, proto.Args(proto.S("61"), trees...))
}

// Push4_22ItemGUIDs 只推指定背包物品的最新树。
// 吃饵、剪线等背包数量变化走这条通道；不要把竿/线混进背包更新。
func (s *Session) Push4_22ItemGUIDs(guids []string) {
	pctx, cancel := s.newPushContext()
	defer cancel()
	var trees []*proto.Value
	seen := map[string]bool{}
	for _, g := range guids {
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		row, err := s.Srv.DB.GetItemByGUID(pctx, g)
		if err != nil || row == nil || row.UID != s.Userid {
			continue
		}
		tree, err := s.Srv.ItemToTree(pctx, row)
		if err == nil && tree != nil {
			trees = append(trees, tree)
		}
	}
	if len(trees) > 0 {
		s.Push(4, 22, proto.Args(proto.S("61"), trees...))
	}
}

// Push4_22Full 搏鱼全量同步：args("61")[157竿, 140线]。
func (s *Session) Push4_22Full() {
	pushCtx, cancelPush := s.newPushContext()
	items, err := s.Srv.buildFightItems(pushCtx, s.Userid, true)
	cancelPush()
	if err != nil || len(items) == 0 {
		return
	}
	s.Push(4, 22, proto.Args(proto.S("61"), items...))
}

// hookMountedFlag 中鱼挂竿运行位：官方真服抓包（2026-11-10/11）四钓法 9 次中鱼
// 钩逐帧验证，hgaijieklek 一律 = 定义基值（钩 20992）| 1024。缺位时客户端钩
// 实体不进搏鱼态，表现为浮漂无咬钩演出、左下角无搏鱼指示。
// 钩推送形状随钓组而变：单钩/单钩组=裸钩 args(61)[131]（沉底/浮钓/海钓单钩），
// 串钩组/拟饵 rig=ioombppcnlh 嵌套容器（海钓串钩、路亚）；flags 语义同构。
const hookMountedFlag = uint64(1024)

// markHookMounted 递归把树中所有钩对象（agedjipcnpe）的 flags 补挂竿位，
// 兼容裸钩（沉底/浮钓/海钓单钩）与容器嵌套钩（海钓串钩/路亚 ioombppcnlh）两种形状。
// 拟饵容器本体同钩规则 |=1024：官方中鱼帧拟饵本体 22016，缺位时客户端
// 路亚钩组实例不进搏鱼态。
func markHookMounted(v *proto.Value) {
	if v == nil {
		return
	}
	if v.Class == "agedjipcnpe" || v.Class == lureWireClass {
		if idx := fieldIdxByCS(v.Class, csStateEnum); idx >= 0 && idx < len(v.Fields) &&
			v.Fields[idx].Num != nil {
			*v.Fields[idx].Num |= hookMountedFlag
		}
	}
	for _, f := range v.Fields {
		if f.Val != nil {
			markHookMounted(f.Val)
		}
	}
	for _, it := range v.Items {
		markHookMounted(it)
	}
}

// Push4_22Hook 刺中后单钩同步：args("61")[131钩]。
// mounted=true 时钩 flags 附挂竿位（官方口径：四钓法中鱼钩均带挂竿位）。
func (s *Session) Push4_22Hook(mounted bool, gears ...string) {
	pushCtx, cancelPush := s.newPushContext()
	items, err := s.Srv.buildFightItems(pushCtx, s.Userid, false, gears...)
	cancelPush()
	if err != nil || len(items) == 0 {
		return
	}
	if mounted {
		for _, it := range items {
			markHookMounted(it)
		}
	}
	s.Push(4, 22, proto.Args(proto.S("61"), items...))
}

// Push4_22HookGUID 按钩 GUID 推单钩 4/22，只影响这一枚钩。
//
// 多钩钓组里每一枚挂了鱼的钩都需要自己的挂竿位：官方口径下缺这个标志时
// 客户端钩实体不进搏鱼态（浮漂无咬钩演出、左下角无搏鱼指示），鱼模型也不会
// 挂到那枚钩上。Push4_22Hook 只取线末端那枚（rigSpec 槽位 12），没法覆盖
// 倒钓臂上的其余钩位。
func (s *Session) Push4_22HookGUID(hookGUID string, mounted bool) bool {
	if s == nil || s.Srv == nil || hookGUID == "" {
		return false
	}
	pushCtx, cancelPush := s.newPushContext()
	tree := s.Srv.buildHookTreeByGUID(pushCtx, hookGUID)
	cancelPush()
	if tree == nil {
		return false
	}
	if mounted {
		markHookMounted(tree)
	}
	return s.Push(4, 22, proto.Args(proto.S("61"), tree)) != 0
}

// pushFightHookMounted 按本杆实际中鱼的钩补挂竿运行位（4/22 mounted）。
//
// 多钩钓组（rig 50–60 的倒钓臂 250/1001/1005/1009）中鱼的不一定是线末端钩。
// Push4_22Hook 走 mountedHookGuid，只取槽位 12 的第一枚（250）；若 14/11 只给
// 它补运行位，客户端搏鱼 ctor 会把鱼挂到线末端钩上：收线后线末端钩随线出水，
// 真正中鱼的倒钓臂钩与鱼模型仍留在发鱼水层。实机 2026-11-26 23:49
// （thynnus_t 咬 1005）现象正是“250/1001 已出水，1005 被拉在水下”。
//
// 优先按 fish.HookGUID 推裸钩树；路亚内置钩等没有独立物品行时回退旧形状。
func (s *Session) pushFightHookMounted(gear string, fish *RolledFish) {
	if s == nil || s.Srv == nil {
		return
	}
	// 线末端钩保持原推送形状：路亚内置钩要走拟饵容器树，改成裸钩会让客户端
	// 钩组实例缺失（保持力 ×0.05 → 秒脱）。只有“咬钩的钩不是线末端钩”时才
	// 按 GUID 单独推倒钓臂钩。
	if fish != nil && fish.HookGUID != "" {
		ctx, cancel := s.newPushContext()
		mounted := s.Srv.mountedHookGuid(ctx, gear)
		cancel()
		if !strings.EqualFold(fish.HookGUID, mounted) && s.Push4_22HookGUID(fish.HookGUID, true) {
			return
		}
	}
	s.Push4_22Hook(true, gear)
}

// newPushContext 在独立的数据库操作上绑定当前玩家目录，由使用方在操作结束时取消。
func (s *Session) newPushContext() (context.Context, context.CancelFunc) {
	ctx, cancel := newDBContext()
	return s.Srv.itemContext(ctx, s.Userid), cancel
}
