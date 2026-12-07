package gameserver

import (
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/wiregen"
)

func registerSocialHandlers(d *Dispatch) {
	d.Register(24, 4, hSocialMembers)
	d.RegisterResponseContract(24, 4, ResponseContractRule{Kind: proto.KindU32Arr})
	d.Register(24, 18, hSocialUserProfile)
	d.Register(24, 19, hSocialUserCard)
	d.Register(24, 20, hSocialMostExp)
	d.Register(24, 21, hSocialAbsoluteRecords)
	d.Register(24, 22, hSocialRecordFish)
	d.Register(24, 24, hSocialNamedFish)
}

func firstRequestUID(ctx *Ctx) int64 {
	if v, ok := ctx.ArgInt(0); ok {
		return int64(v)
	}
	if ints := deepInts(ctx.Tree); len(ints) > 0 {
		return ints[0]
	}
	return 0
}

func encodeSocialTree(ctx *Ctx, v *proto.Value) ([]byte, bool) {
	body, err := proto.EncodeValue(v, ctx.Sess.Table())
	if err != nil {
		ctx.Log.Error("24/x 响应编码失败", "cmd", ctx.Key(), "err", err)
		return nil, false
	}
	return body, true
}

// bytesWrappedObject 把对象编码后套 bytes（0x08）外壳：客户端 dispatcher
// kdnajnloahj.moochffnnbf 会把响应体当字节序列取出再交给消息 reader，直接发
// 对象/args 列表都会抛 InvalidCastException。
func bytesWrappedObject(inner *proto.Value, table *proto.OpsTable) (*proto.Value, error) {
	raw, err := proto.EncodeValue(inner, table)
	if err != nil {
		return nil, err
	}
	return proto.BytesOf(raw), nil
}

// emptyStats321 是 24/18.f2 的兜底骨架：客户端把 f2 直接当 321（ilhlknehckb）
// 使用，鱼列表/分类统计的容器若为 null，统计页会空引用。
func emptyStats321() *proto.Value {
	return wiregen.MustMakeObj("jahbacemfof", map[int]*proto.Value{
		6:  proto.Args(proto.S("129")),
		17: proto.Args(proto.S("125")),
		18: proto.Args(proto.S("126")),
		19: proto.Args(proto.S("127")),
		21: proto.Args(proto.S("128")),
	})
}

func hSocialUserProfile(ctx *Ctx) ([]byte, bool) {
	uid := firstRequestUID(ctx)
	decks := tradingDeckList()
	// 24/18 feaidppnpch 的字段语义（客户端 DTO lnhgjpfnhhi 实证）：
	//   f0 uid、f1 档案状态块 322（hmdkpndnibj，统计页「游戏中的天」读 f0/1440）、
	//   f2 鱼统计 321（ilhlknehckb，统计页主体）、f9 卡牌册。
	// f1/f2 发 null 时客户端解析「玩家简介 → 统计」会抛 NullReferenceException
	// （显示「发生内部错误」），所以两档都必须给出完整对象。
	clock322 := buildStats322W(0, 0, 0, 0, 0, 0)
	stats321 := emptyStats321()
	// f5 奖赏（2015 物品，容器 185）与 f6 稀有鱼分组（323，容器 132）都按被查看
	// 玩家查询；查询失败时保持空容器（非 null），否则整窗建模失败。
	rewards := proto.Args(proto.S("185"))
	trophies := proto.Args(proto.S("132"))
	// f7 = nilojekmnip[]（5010），元素 {BYTE 分支 id, U32 等级, U64}。
	// 实机判别（2026-12-07）：点「资格」页签发请求为 0，页签整页由这个数组驱动；
	// 元素 f0 是资格分支号（客户端按 qlfctn_* 显示分支名：1=传统纺车竿、
	// 2=汉钩钩(jigging)…），f1 是界面上的「等级 N」。
	// 分支号 = 规则 id / 1000（1001→1、14401→14、20604→20，与文案资源
	// qualification_texts_zh.json 的 branch_task_counts 1..20 一致）。
	progress := proto.Args(proto.S("207"))
	// f4 是 aheeaojecjf[]（枚举：101–111、151–162、200–305…），客户端 reader
	// lpdfanjcalm<aheeaojecjf> 走通用取值列表，不查容器码表（该枚举不在
	// argcode_table 的 512 条注册表里），所以编码成裸 u32 数组（0x05）。
	achievements := proto.U32Arr(nil)
	// f8 是档案里唯一的字符串槽，实测被客户端当**场景键**用：填非法值时
	// 「玩家简介 → 房子」页签会让 GameLevelLoader 加载场景失败并崩
	// （NullReferenceException → 弹「连接服务器失败」）。房屋场景命名见客户端
	// 字面量：`<地图>_house`（level_001_lake_house 等）。
	houseKey := ""
	if s := ctx.Sess.Srv; s != nil && s.DB != nil {
		var err error
		cctx := ctx.Sess.pushCtx()
		decks, err = s.playerTradingDecks(cctx, uid)
		if err != nil {
			ctx.ReplyFailure("System.IO.IOException", s.chatText(msgCardAlbumReadFailed))
			return nil, true
		}
		cafeOrders := int64(0)
		if n, err := s.DB.CafeOrdersCompleted(cctx, uid); err != nil {
			ctx.Log.Warn("24/18 咖啡订单统计读取失败，按 0 下发", "uid", uid, "err", err)
		} else {
			cafeOrders = n
		}
		career := s.careerStatCards(cctx, uid)
		clock322 = buildStats322W(s.profileClockBase(cctx, uid), cafeOrders,
			career.brokenRods, career.brokenReels, career.competitions, career.wins)
		if st, err := s.buildStats321(ctx.Sess.pushCtx(), uid); err != nil {
			ctx.Log.Warn("24/18 鱼统计构造失败，按空统计下发", "uid", uid, "err", err)
		} else {
			stats321 = st
		}
		if items, err := s.playerRewardItems(cctx, uid); err != nil {
			ctx.Log.Warn("24/18 奖赏查询失败，按空列表下发", "uid", uid, "err", err)
		} else {
			for _, it := range items {
				obj, merr := makeRewardEntry(it)
				if merr != nil {
					ctx.Log.Warn("24/18 奖赏条目编码失败", "guid", it.GUID, "err", merr)
					continue
				}
				rewards.Items = append(rewards.Items, obj)
			}
		}
		if t, err := s.buildFishTrophies323(cctx, uid); err != nil {
			ctx.Log.Warn("24/18 稀有鱼分组失败，按空列表下发", "uid", uid, "err", err)
		} else if t != nil {
			trophies = t
		}
		if states, err := s.DB.PlayerAchievementStates(cctx, uid); err != nil {
			ctx.Log.Warn("24/18 成就状态查询失败，按空列表下发", "uid", uid, "err", err)
		} else {
			ids := make([]uint32, 0, len(states))
			for id, st := range states {
				if st.Unlocked {
					ids = append(ids, uint32(id))
				}
			}
			sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
			achievements = proto.U32Arr(ids)
		}
		// place_access 里 kind='house' 的 place 存的是房屋 item_id，本身就带
		// `_house` 后缀（3/33 购买时写入 level_012_north_sea_house），可直接当
		// 场景键；没有房屋时退回当前所在地图的房屋场景（地图键 + "_house"）。
		if houses, err := s.DB.HouseAccessList(cctx, uid); err == nil && len(houses) > 0 {
			houseKey = houses[0]
		} else if lv := s.currentLevel(uid); lv != "" {
			if strings.HasSuffix(lv, "_house") {
				houseKey = lv
			} else {
				houseKey = lv + "_house"
			}
		}
		// 资格：界面上的「当前等级」是**完整通关的阶段数**（玩家信息页显示
		// 「当前等级 0/7、已完成任务 1/21」，3 条任务完成但阶段未满仍是 0 级）。
		// 阶段 = 规则 id / 100，分支 = 规则 id / 1000；永久资格分支是 1..8
		// （9..20 是限时活动分支，不在玩家简介这一页展示）。
		// f2 是卡片上的日期标签（`m_date`，FILETIME）：0 会显示成 1601/1/1，
		// 因此下发该分支最近一次阶段通关时间。
		if states, err := s.DB.QualificationStates(cctx, uid); err != nil {
			ctx.Log.Warn("24/18 资格进度查询失败，按空列表下发", "uid", uid, "err", err)
		} else {
			type stageKey struct{ branch, stage int64 }
			need := map[stageKey]int{}
			for _, id := range qualificationRuleIDs() {
				need[stageKey{int64(id) / 1000, int64(id) / 100}]++
			}
			done := map[stageKey]int{}
			lastTS := map[stageKey]float64{}
			for ruleID, st := range states {
				if st.CompletedTS > 0 && ruleID > 0 {
					k := stageKey{ruleID / 1000, ruleID / 100}
					done[k]++
					if st.CompletedTS > lastTS[k] {
						lastTS[k] = st.CompletedTS
					}
				}
			}
			level := map[int64]int64{}
			levelTS := map[int64]float64{}
			for k, n := range need {
				if n > 0 && done[k] == n {
					level[k.branch]++
					if lastTS[k] > levelTS[k.branch] {
						levelTS[k.branch] = lastTS[k]
					}
				}
			}
			for branch := int64(1); branch <= 8; branch++ {
				var stamp uint64
				if ts := levelTS[branch]; ts > 0 {
					stamp = unixToFiletime100ns(ts)
				}
				progress.Items = append(progress.Items, wiregen.MustMakeObj("iahhndknkbe", map[int]*proto.Value{
					0: proto.U32(uint32(branch)),
					1: proto.U32(uint32(level[branch])),
					2: proto.U64(stamp),
				}))
			}
		}
	}
	inner := wiregen.MustMakeObj("feaidppnpch", map[int]*proto.Value{
		0: proto.U32(uint32(uid)),
		1: clock322,
		2: stats321,
		// f3/f7 暂无数据源，给空容器；容器码 = argcode_table by_type_id[元素类型]：
		//   f3 外观装备 2016=186、f7 排行进度 5010=207。
		// 客户端模型 ddkpcmhdfdb 建表时直接解引用这些数组，null 会让整窗报
		// 「发生内部错误」（八页签全挂）。
		3: proto.Args(proto.S("186")),
		// f4 成就：枚举数组编码成裸 u32 数组（见上方 achievements 的说明）。
		4: achievements,
		5: rewards,
		6: trophies,
		7: progress,
		// f8 = 房屋/场景键（见上方 houseKey 说明）。
		8: proto.StrVal(houseKey),
		9: decks,
	})
	outer, err := bytesWrappedObject(inner, ctx.Sess.Table())
	if err != nil {
		ctx.Log.Error("24/18 档案编码失败", "uid", uid, "err", err)
		return []byte{0x00}, true
	}
	return encodeSocialTree(ctx, outer)
}

func hSocialUserCard(ctx *Ctx) ([]byte, bool) {
	uid := firstRequestUID(ctx)
	if isVirtualContact(uid) {
		name := fishQueryContactName
		if uid == gearAssistantUID {
			name = ctx.Sess.Srv.chatText(msgGearAssistantName)
		}
		outer, err := bytesWrappedObject(virtualContactCard(uid, name), ctx.Sess.Table())
		if err != nil {
			return nil, false
		}
		return encodeSocialTree(ctx, outer)
	}
	var p *store.Profile
	names := ""
	level := int64(1)
	role := int64(0)
	region := int64(0)
	trophies := int64(0)
	if ctx.Sess.Srv != nil && ctx.Sess.Srv.DB != nil {
		var err error
		p, err = ctx.Sess.Srv.DB.GetProfile(ctx.Sess.Srv.dbCtx(), uid)
		if err != nil && err != sql.ErrNoRows {
			ctx.Log.Error("24/19 档案查询失败", "uid", uid, "err", err)
		}
		if p != nil {
			names = p.Name
			level = p.Level
			role = p.Role
			region = socialRegionCode(p.Region)
			// f5 与 profile f16 同落客户端 ifbfdldbana.gebeadddmlp（等级旁
			// 星号同一字段），官服按鱼种去重计，不按稀有渔获条数。
			if n, err := ctx.Sess.Srv.DB.RareSpeciesCount(ctx.Sess.Srv.dbCtx(), uid, 3); err == nil {
				trophies = n
			}
		}
	}
	inner := wiregen.MustMakeObj("dgbmlekfpbg", map[int]*proto.Value{
		0: proto.U32(uint32(uid)),
		1: proto.StrVal(names),
		2: proto.Str(nil, 0x15),
		3: proto.U32(uint32(role)),
		4: proto.U32(uint32(level)),
		5: proto.U32(uint32(trophies)),
		6: proto.U32(0),
		7: proto.U32(uint32(region)),
		8: proto.U32(0),
	})
	outer, err := bytesWrappedObject(inner, ctx.Sess.Table())
	if err != nil {
		ctx.Log.Error("24/19 资料卡编码失败", "uid", uid, "err", err)
		return []byte{0x00}, true
	}
	return encodeSocialTree(ctx, outer)
}

func socialRegionCode(region string) int64 {
	switch region {
	case "GL":
		return 0
	case "RU":
		return 1
	case "DE":
		return 2
	case "EN":
		return 3
	case "CN":
		return 4
	case "FR":
		return 5
	case "PL":
		return 6
	case "US":
		return 7
	case "JP":
		return 8
	case "KR":
		return 9
	default:
		return 0
	}
}

// 24/21「记录与排行榜」的响应形状全部由实机报文反推并逐字段验证（见
// specs/changes/records-board/spec.md）：
//
//	records[]            = 一个鱼种一组（客户端 RUIRecordTableCell 有 m_labelFishName
//	                       + List<RUIRecordWidget>，即一行鱼种、行内多尾）
//	  fish.id            = fish_key（客户端按它解析名称/鱼图）
//	  records[]          = 该鱼种的渔获条目
//	    location.id      = loc_level（客户端解析水域名）
//	    bait_lure.id     = item_id（客户端解析饵名/图标）
//	    user{id,name,avatar,skin}
//	    date             = unix 秒（**数字**，不是字符串）
//	    exp              = 数字
//	    weight           = 克（**裸数字**，字符串会触发 JObject 解析分支报错）
const recordsBoardAvatarURL = "https://rf4game.com/img/avatar.png"

type recordsBoardRef struct {
	ID string `json:"id"`
}

type recordsBoardUser struct {
	ID     int64  `json:"id"`
	Name   string `json:"name"`
	Avatar string `json:"avatar"`
	Skin   string `json:"skin"`
}

type recordsBoardCatch struct {
	Location recordsBoardRef  `json:"location"`
	BaitLure recordsBoardRef  `json:"bait_lure"`
	User     recordsBoardUser `json:"user"`
	Date     int64            `json:"date"`
	Exp      int64            `json:"exp"`
	Weight   int64            `json:"weight"`
}

type recordsBoardFish struct {
	ID      string              `json:"id"`
	Records []recordsBoardCatch `json:"records"`
}

type recordsBoardGroup struct {
	Fish    recordsBoardFish    `json:"fish"`
	Records []recordsBoardCatch `json:"records"`
}

// recordsBoardFilter 把客户端页签映射成查询条件。
// 页签名与请求里的 type 一一对应（实机抓包 + 窗口页签文字）：
//
//	DEF=记录（不限） UL=超轻型 L="轻"记录 TL=手竿记录 BL=底轻记录 SEA=海钓记录
//
// UL/L 是**竿的功率等级**，catch_log 只落了钓法大类（tackle_cat），无法区分
// 超轻与轻，因此这两档按「不限」处理并把全部渔获列出（不隐藏数据）。
func recordsBoardFilter(id, kind string, now float64) store.LeaderboardFilter {
	f := store.LeaderboardFilter{TackleCat: -1, PerFishLimit: 3, MaxFish: 60}
	if id != "absolute" {
		// 除「绝对的」以外的视图（每周的/周领先者/周获奖者）都按最近 7 天。
		f.SinceTS = now - 7*24*3600
	}
	switch kind {
	case "TL":
		f.TackleCat = tackleCatFloat
	case "BL":
		f.TackleCat = tackleCatBottom
	case "SEA":
		f.TackleCat = tackleCatMarine
	}
	return f
}

// buildRecordsBoardGroups 把扁平渔获按鱼种聚成协议要求的嵌套结构。
func buildRecordsBoardGroups(rows []store.LeaderboardCatch, maxFish int64) []recordsBoardGroup {
	groups := make([]recordsBoardGroup, 0, 8)
	index := make(map[string]int, 8)
	for _, r := range rows {
		i, ok := index[r.FishKey]
		if !ok {
			if maxFish > 0 && int64(len(groups)) >= maxFish {
				continue
			}
			i = len(groups)
			index[r.FishKey] = i
			groups = append(groups, recordsBoardGroup{
				Fish:    recordsBoardFish{ID: r.FishKey, Records: []recordsBoardCatch{}},
				Records: make([]recordsBoardCatch, 0, 3),
			})
		}
		groups[i].Records = append(groups[i].Records, recordsBoardCatch{
			Location: recordsBoardRef{ID: r.LocLevel},
			BaitLure: recordsBoardRef{ID: r.Bait},
			User: recordsBoardUser{
				ID: r.UID, Name: r.UserName,
				Avatar: recordsBoardAvatarURL, Skin: recordsBoardAvatarURL,
			},
			Date:   int64(r.TS),
			Exp:    r.XP,
			Weight: r.WeightG,
		})
	}
	return groups
}

func hSocialAbsoluteRecords(ctx *Ctx) ([]byte, bool) {
	strs := argStringsTop(ctx.Tree)
	pick := func(i int, def string) string {
		if i < len(strs) && strs[i] != "" {
			return strs[i]
		}
		return def
	}
	id := pick(0, "absolute")
	kind := pick(1, "DEF")
	locale := pick(2, "zh-CN")

	groups := []recordsBoardGroup{}
	if s := ctx.Sess.Srv; s != nil && s.DB != nil {
		now := float64(time.Now().Unix())
		rows, err := s.DB.LeaderboardCatches(s.dbCtx(), recordsBoardFilter(id, kind, now))
		if err != nil {
			ctx.Log.Error("24/21 排行榜查询失败", "id", id, "type", kind, "err", err)
		} else {
			groups = buildRecordsBoardGroups(rows, 60)
		}
	}

	payload := struct {
		Success  bool                `json:"success"`
		ID       string              `json:"id"`
		Type     string              `json:"type"`
		Locale   string              `json:"locale"`
		Region   string              `json:"region"`
		Modified int64               `json:"modified"`
		Records  []recordsBoardGroup `json:"records"`
	}{
		Success: true, ID: id, Type: kind,
		Locale: locale, Region: "GL", Modified: 0, Records: groups,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		ctx.Log.Error("24/21 JSON 编码失败", "err", err)
		return []byte{0x00}, true
	}
	return encodeSocialTree(ctx, proto.BytesOf(raw))
}

// recordsBoardUserEntry 是 24/20「排行榜（最有经验的）」里的一行玩家。
// 形状由实机反推：响应必须有 users 数组（缺失时客户端抛
// "Value cannot be null."，lastKey=users），每项取 name/avatar/level 等。
// 列：位置（客户端按数组下标自己编）/ 玩家 / 级别 / 游戏中的天。
type recordsBoardUserEntry struct {
	ID     int64  `json:"id"`
	UID    int64  `json:"uid"`
	Name   string `json:"name"`
	Avatar string `json:"avatar"`
	Skin   string `json:"skin"`
	Level  int64  `json:"level"`
	Exp    int64  `json:"exp"`
	XP     int64  `json:"xp"`
	Points int64  `json:"points"`
	// GameTime 对应界面上的「游戏中的天」列。
	// 实机判别（2026-12-06）：客户端把 users[].game_time **原样**显示，
	// 不除以 3600；给 (101..114)*3600 时界面显示的就是 406800（=113*3600）。
	// 所以这里直接填「玩了多久（天）」，界面就显示天数。
	GameTime int64 `json:"game_time"`
	// 其余键是历史探测留下的同值候选，客户端只读它认识的那个。
	Days      int64 `json:"days"`
	GameDays  int64 `json:"gameDays"`
	PlayedDay int64 `json:"playedDays"`
	TotalDays int64 `json:"totalDays"`
	PlayDays  int64 `json:"playDays"`
	GameDays2 int64 `json:"game_days"`
}

// recordsBoardGameDays 返回该玩家的「游戏中的天」：累计在线时长折成天数。
//
// 口径与「玩家信息 → 统计」面板一致：1 游戏日 = 1 真实小时（世界 24 倍速），
// 面板那张卡读的是 307.f13.f0 / 1440，服务端把 f0 写成「在线小时×1440」
// （见 profileClockBase），所以两边同值。
//
// 不要再用「自 2015-08-01 世界纪元起的真实小时数」——那是世界日历天数
// （2026-12-06 实测 99,484），与玩家实际在线时长无关。
func recordsBoardGameDays(playSeconds int64) int64 {
	if playSeconds <= 0 {
		return 0
	}
	return playSeconds / 3600
}

func hSocialMostExp(ctx *Ctx) ([]byte, bool) {
	users := make([]recordsBoardUserEntry, 0, 32)
	if s := ctx.Sess.Srv; s != nil && s.DB != nil {
		rows, err := s.DB.TopPlayersByXP(s.dbCtx(), 50)
		if err != nil {
			ctx.Log.Error("24/20 排行榜查询失败", "err", err)
		} else {
			for _, p := range rows {
				days := recordsBoardGameDays(p.PlaySeconds)
				users = append(users, recordsBoardUserEntry{
					ID: p.UID, UID: p.UID, Name: p.Name,
					Avatar: recordsBoardAvatarURL, Skin: recordsBoardAvatarURL,
					Level: p.Level, Exp: p.XP, XP: p.XP, Points: p.XP,
					GameTime: days,
					Days:     days, GameDays: days, PlayedDay: days,
					TotalDays: days, PlayDays: days, GameDays2: days,
				})
			}
		}
	}
	payload := struct {
		Success  bool                    `json:"success"`
		ID       string                  `json:"id"`
		Type     string                  `json:"type"`
		Locale   string                  `json:"locale"`
		Region   string                  `json:"region"`
		Modified int64                   `json:"modified"`
		Users    []recordsBoardUserEntry `json:"users"`
	}{
		Success: true, ID: "most_exp", Type: "DEF",
		Locale: "zh-CN", Region: "GL", Modified: 0, Users: users,
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		ctx.Log.Error("24/20 JSON 编码失败", "err", err)
		return []byte{0x00}, true
	}
	return encodeSocialTree(ctx, proto.BytesOf(raw))
}

func hSocialRecordFish(ctx *Ctx) ([]byte, bool) {
	water := argFirstStr(ctx.Tree)
	if ctx.Sess.Srv == nil || ctx.Sess.Srv.DB == nil {
		return encodeSocialTree(ctx, proto.Null())
	}
	row, err := ctx.Sess.Srv.DB.BestCatchByWater(ctx.Sess.Srv.dbCtx(), ctx.Sess.Userid, water)
	if err != nil {
		ctx.Log.Error("24/22 纪录鱼查询失败", "water", water, "err", err)
		return encodeSocialTree(ctx, proto.Null())
	}
	if row == nil {
		return encodeSocialTree(ctx, proto.Null())
	}
	angler := ""
	if p, err := ctx.Sess.Srv.DB.GetProfile(ctx.Sess.Srv.dbCtx(), ctx.Sess.Userid); err == nil {
		angler = p.Name
	}
	loc := row.LocLevel
	if loc == "" {
		loc = row.Loc
	}
	// f11（oajeeklppia）同样是模型族参数：留空就退回鱼种默认族（老模型），
	// 纪录页的预览会跟渔护/溜鱼对不上。这里用 catch_guid 推导同一个族名。
	modelKey := ctx.Sess.Srv.fishModelVariantForFish(row.FishKey, row.WeightG, row.LengthM,
		row.Grade, row.GUID)
	v := wiregen.MustMakeObj("kijhfkcpngc", map[int]*proto.Value{
		0:  proto.StrVal(row.FishKey),
		1:  proto.U32(uint32(row.WeightG)),
		2:  proto.F32(float32(row.LengthM)),
		3:  proto.U32(uint32(maxInt64(row.Grade, 1))),
		4:  proto.U32(uint32(row.XP)),
		5:  proto.U64(unixToFiletime100ns(row.TS)),
		6:  proto.U32(0),
		7:  proto.StrVal(angler),
		8:  proto.StrVal(""),
		9:  proto.StrVal(loc),
		10: proto.ArrayOf(nil),
		11: proto.StrVal(modelKey),
	})
	return encodeSocialTree(ctx, v)
}

func hSocialNamedFish(ctx *Ctx) ([]byte, bool) {
	key := argFirstStr(ctx.Tree)
	payload := struct {
		Success   bool              `json:"success"`
		Modified  int64             `json:"modified"`
		PlaceID   string            `json:"placeid"`
		NamedFish []json.RawMessage `json:"namedfish"`
	}{Success: true, PlaceID: key, NamedFish: []json.RawMessage{}}
	raw, err := json.Marshal(payload)
	if err != nil {
		ctx.Log.Error("24/24 JSON 编码失败", "err", err)
		return []byte{0x00}, true
	}
	return encodeSocialTree(ctx, proto.BytesOf(raw))
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
