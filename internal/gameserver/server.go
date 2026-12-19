// Package gameserver 实现隧道服务端、会话管理、请求分发和兜底处理。
// 网关负责 RC4、分帧和 ACK；本进程处理明文 RPC 信封并维护严格递增的推送 call_id。
package gameserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"rf4server/internal/config"
	"rf4server/internal/metrics"
	"rf4server/internal/proto"
	"rf4server/internal/store"
	"rf4server/internal/tunnel"
	"rf4server/internal/wiregen"
)

// Server 主服务器。
type Server struct {
	cfg      config.Game
	log      *slog.Logger
	table    *proto.OpsTable
	dispatch *Dispatch
	metrics  serverMetrics
	DB       *store.DB // 可空：模板兜底降级（生产由 cmd 装配）
	workshop workshopPriceCache

	// ItemCatalog 由宿主在启动前装配，运行中只读。nil 保持原版静态目录。
	ItemCatalog store.ItemCatalog

	locationMu sync.Mutex // Serializes membership transitions; never held during socket or DB teardown.
	mu         sync.Mutex
	sessions   map[uint64]*Session // 网关 sid -> 会话
	byToken    map[string]*Session // 活跃会话（重连接管）

	revokedMu     sync.Mutex
	revokedTokens map[string]revokedGatewayToken

	callMu  sync.Mutex
	callSeq map[string]uint64 // token -> 已分配的最大推送 call_id

	// 钓鱼/业务状态
	fishStates             map[int64]map[string]*FishState
	heldFishingRods        map[int64]string
	fishMu                 sync.Mutex
	huntLocks              [256]sync.Mutex  // 同一玩家的多竿共享鱼猎状态，不能仅靠单竿锁。
	overloadProtectionMu   sync.RWMutex     // 在线开关与断件/负载判定同步
	gearMenuMu             sync.Mutex       // 钓具助手二级菜单状态同步
	gearMenuState          map[int64]string // 钓具助手二级菜单：""=一级，"overload"/"stamina"=二级
	levelMap               map[int64]string
	levelMu                sync.Mutex
	fishEcologyMu          sync.RWMutex
	fishEcologyCache       map[string]fishEcologyProfile
	fishEcologyCacheLoaded bool

	// 海图鱼种集合：唯一海图（loc_alias 把 level_012_north_sea 解析到
	// 「挪威海」）在 loc_fish 里的全部鱼种。启动时一次加载、之后只读；
	// nil 表示静态库不可用/无海图数据，海水组回退词表判定。
	marineFishMu   sync.RWMutex
	marineFishKeys map[string]bool

	// 海钓下沉时长学习：loc12_N + 钓组类别 -> 触底事件反推的满程时长。
	// 仅内存、重启丢失；样本不足时回退默认时长。
	marineDescentMu    sync.Mutex
	marineDescentCache map[string]marineDescentSample

	// rf4records 饵占比缓存（食性分级提案 bait-evidence-threshold 的占比判据）。
	// 键 fish_key -> bait_id -> 占比百分比（0~100）；异步预热，TTL 30 分钟。
	rf4ShareMu    sync.RWMutex
	rf4ShareCache map[string]map[string]float64
	// 每条鱼对拟饵（item_def.category = 17）的官方占比，0~100。
	// 拟饵门只用它来分档：低于阈值直接不给这条鱼派拟饵，
	// 避免「拟饵」通配把草鱼、欧鳊这类偶然吃软饵的鱼当成路亚目标。
	rf4LureShare    map[string]float64
	rf4ShareAt      time.Time
	rf4ShareLoaded  bool
	rf4ShareLoading atomic.Bool
	// rf4FishTotal 保存每条鱼在 rf4records_catch 里的有效纪录总数，
	// 与 rf4ShareCache 同锁同 TTL，用于判断证据量是否足够做判鱼筛选。
	rf4FishTotal map[string]float64
	// rf4LureTypeShare 保存每条鱼对每类拟饵（LureType）的官方渔获占比，
	// 0~100。单品饵证据不足时用它回答「这类饵这条鱼吃不吃」，
	// 与 rf4ShareCache 同锁同 TTL。
	rf4LureTypeShare map[string]map[int64]float64

	// 区域固定鱼种名册缓存（后台可写，TTL 30 秒对齐 tunables 热更节奏）
	fishZoneMu    sync.RWMutex
	fishZoneCache map[string][]store.FishZone
	fishZoneAt    time.Time

	// 生态编辑器缓存：手涂权重、饵证据表与倍率真源。
	fishPaintMu    sync.RWMutex
	fishPaintCache map[string]map[string]store.FishPaint
	fishPaintAt    time.Time
	// 水域格与热点活动区缓存（与 fishPaint 缓存同生命周期）：避免逐鱼/逐候选点重复扫整图。
	fishWaterMu       sync.RWMutex
	fishWaterCache    map[string][]store.WaterCell
	fishWaterAt       time.Time
	fishHotspotMu     sync.RWMutex
	fishHotspotAct    map[string]map[string]hotspotActivity
	fishHotspotAt     time.Time
	fishBoostMu       sync.RWMutex
	fishBoostCache    map[string]map[string]store.FishActiveBoost
	fishBoostAt       time.Time
	baitFirstMu       sync.RWMutex
	baitFirstEvidence map[string][]baitFirstEvidenceRow
	baitFirstLoaded   bool

	// 饵效控速：名册级食性聚合缓存（statLoc -> 拟饵/天然饵食性最大权重），
	// 每条目独立 30 秒 TTL（对齐 tunables 热更节奏）；reload/invalidate 时
	// 整体清空。零值可用，首用时建表。
	paceDietMu    sync.Mutex
	paceDietByLoc map[string]paceDietCacheEntry

	// 运行参数缓存
	tunMu    sync.Mutex
	tunCache map[string]float64
	tunText  map[string]string
	tunAt    time.Time

	// 鱼饵规则覆盖缓存（后台可编辑，TTL 兜底 + 写操作主动失效）
	baitOvMu    sync.RWMutex
	baitOvCache map[string]baitOverrideEntry
	baitOvAt    time.Time

	// 搏鱼曲线池
	curves  map[string][][19]float64
	curveMu sync.Mutex

	// 技能定义缓存
	skillDefs     map[int64][]skillNodeDef
	skillDefsOnce sync.Once
	drinkRunOnce  sync.Once
	drinkKey      string
	drinkMu       sync.Mutex

	// 引线制作：普通主线 -> 前导线定义的静态映射缓存。
	leaderWireMu     sync.Mutex
	leaderWireLoaded bool
	leaderWireDefs   []*store.ItemDef
	leaderWireErr    error

	// 具体鱼钩型号的咬口档案缓存；item_id 命中优先于尺寸默认。
	hookProfileMu sync.RWMutex
	hookProfiles  map[string]store.HookBiteProfile

	// 渔轮定义缺少内嵌零件时，按同子类/同系列选取完整轮型作为只读物化模板。
	// 只缓存静态 item_def，不写入任何玩家物品。
	reelPartFallbackOnce sync.Once
	reelPartFallbackDefs []reelDonor
	reelPartFallbackErr  error

	// 测试注入的随机源；nil 时使用全局 rand。
	randFloat func() float64
}

// NewServer 构建主服务器。
func NewServer(cfg config.Game, log *slog.Logger, obs *metrics.Server) *Server {
	if cfg.Weather.Randomize {
		seed, err := InitWeatherSchedule(WeatherScheduleOptions{
			Randomize: true,
			CycleDays: cfg.Weather.CycleDays,
		})
		if err != nil {
			log.Warn("天气序列初始化失败，沿用地图模板", "err", err)
		} else {
			log.Info("天气序列已随机生成",
				"seed", seed, "cycle_days", normalizeWeatherCycleDays(cfg.Weather.CycleDays))
		}
	} else {
		clearRandomWeatherSchedule()
	}
	s := &Server{
		cfg:             cfg,
		log:             log,
		table:           wiregen.Table(),
		sessions:        map[uint64]*Session{},
		byToken:         map[string]*Session{},
		callSeq:         map[string]uint64{},
		fishStates:      map[int64]map[string]*FishState{},
		heldFishingRods: map[int64]string{},
		levelMap:        map[int64]string{},
		hookProfiles:    map[string]store.HookBiteProfile{},
	}
	s.metrics = newServerMetrics(obsRegistry(obs), s)
	s.dispatch = NewDispatch(s)
	registerHandlers(s.dispatch)
	return s
}

// SetDB 接入 PG 并加载缓存（测试/装配用）。
func (s *Server) SetDB(db *store.DB) { s.attachDB(db, s.log) }

// Table 运行时 ops 表。
func (s *Server) Table() *proto.OpsTable { return s.table }

// Serve 在监听器关闭后中断本轮接入的握手和读写，等会话与后台任务收尾后返回。
func (s *Server) Serve(ln net.Listener) error {
	ctx, cancel := context.WithCancel(context.Background())
	var handlers sync.WaitGroup
	cleanupDone := make(chan struct{})
	biteWatchdogDone := make(chan struct{})
	go s.runDrinkUseReceiptCleanup(ctx.Done(), cleanupDone)
	go s.runBiteWatchdog(ctx.Done(), biteWatchdogDone)
	defer func() {
		cancel()
		handlers.Wait()
		<-cleanupDone
		<-biteWatchdogDone
	}()
	for {
		nc, err := ln.Accept()
		if err != nil {
			return err
		}
		handlers.Go(func() {
			// 握手和已建立的隧道共用原始连接。关闭它也会唤醒阻塞中的读写。
			stop := context.AfterFunc(ctx, func() { _ = nc.Close() })
			defer stop()
			c, err := tunnel.HandshakeServer(nc, s.cfg.Tunnel.PSK)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Warn("隧道握手失败", "remote", nc.RemoteAddr(), "err", err)
				}
				_ = nc.Close()
				return
			}
			if ctx.Err() != nil {
				_ = c.Close()
				return
			}
			s.log.Info("隧道连接建立", "remote", c.RemoteAddr())
			s.handleTunnel(c)
		})
	}
}

// handleTunnel 处理一条隧道连接（读循环）。
func (s *Server) handleTunnel(c *tunnel.Conn) {
	defer func() {
		_ = c.Close()
		s.closeTunnelSessions(c)
	}()
	for {
		rt, sid, payload, err := c.ReadRecord()
		if err != nil {
			s.log.Info("隧道断开", "remote", c.RemoteAddr(), "err", err)
			return
		}
		switch rt {
		case tunnel.TypeOpen:
			s.openSession(c, sid, payload)
		case tunnel.TypeData:
			if sess := s.byID(sid); sess != nil {
				s.handleEnvelopePayload(sess, payload)
			} else {
				s.log.Warn("未知会话的数据", "sid", sid)
			}
		case tunnel.TypeClose:
			if sess := s.byID(sid); sess != nil {
				sess.Close("gateway_close")
			}
		case tunnel.TypePing:
			_ = c.WriteRecord(tunnel.TypePong, 0, nil)
		}
	}
}

// closeTunnelSessions 停止断开隧道所属会话的保活，保留其他隧道会话。
func (s *Server) closeTunnelSessions(c *tunnel.Conn) {
	s.mu.Lock()
	var owned []*Session
	for _, sess := range s.sessions {
		if sess.tunnel == c {
			owned = append(owned, sess)
		}
	}
	s.mu.Unlock()
	for _, sess := range owned {
		sess.Close("tunnel_closed")
	}
}

// openSession 开新会话；同 token 活跃会话被接管（重连）。
func (s *Server) openSession(c *tunnel.Conn, sid uint64, payload []byte) {
	var op tunnel.OpenPayload
	if err := json.Unmarshal(payload, &op); err != nil {
		s.log.Warn("OPEN payload 解析失败", "err", err)
		return
	}
	userid := op.Userid
	if userid <= 0 {
		userid = useridFromToken(op.Token)
	}
	if reason, revoked := s.revokedGatewayTokenReason(op.Token); revoked {
		if err := c.WriteRecord(tunnel.TypeClose, sid, []byte(reason)); err != nil {
			s.log.Warn("拒绝迟到会话失败", "sid", sid, "reason", reason, "err", err)
		} else {
			s.log.Info("拒绝迟到会话：凭据已吊销", "sid", sid, "uid", userid, "reason", reason)
		}
		return
	}
	sess := newSession(s, sid, op.Token, userid, c)

	// 同 token 重连时替换原会话。原会话不能在持有 s.mu 时关闭，
	// 因为 Close 会经 removeSession 再次获取该锁；先更新映射，再在锁外关闭。
	s.locationMu.Lock()
	s.mu.Lock()
	if old := s.byToken[op.Token]; old != nil && locationKnown(old) {
		ch := sessChannel(old)
		sess.SetState("channel", map[string]any{"name": ch.Name, "region": ch.Region, "users": ch.Users, "private": ch.Private})
	}
	var superseded *Session
	if old, ok := s.byToken[op.Token]; ok && old != nil {
		s.log.Info("同 token 旧会话被接管", "old_sid", old.ID, "new_sid", sid)
		superseded = old
		delete(s.sessions, old.ID)
	}
	s.sessions[sid] = sess
	s.byToken[op.Token] = sess
	s.mu.Unlock()
	s.locationMu.Unlock()
	if superseded != nil {
		superseded.Close("superseded")
	}

	sess.log.Info("会话开启", "reconnect", op.Reconnect, "client_ip", op.ClientIP)
	// 同步校验封禁：必须在发 0/1 引导包和启保活之前拦截，否则客户端收到 0/1 后
	// 会停留在「载入个人资料」且无法被主服本地 Close 踢出。
	if sess.Closed() || s.CheckBanned(sess) {
		return
	}

	// 仅新连接发送 boot 0/1；重连沿用既有流程。
	// 世界时钟保活必须对新连接和重连都启动：否则重连会话在约 10 秒
	// 无下行数据后会被客户端判定断线，形成"重连-断开"循环。
	admitted := op.Reconnect
	if !op.Reconnect {
		// 新玩家初始化（档案/starter 物品/快捷栏）。删除后重新登录拿到的是新 token，
		// 走的是新连接分支，旧 uid 的进程内状态同样要清掉。
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		if s.DB != nil {
			if _, perr := s.DB.GetProfile(ctx, userid); errors.Is(perr, sql.ErrNoRows) {
				s.clearPlayerRuntimeState(userid)
			}
		}
		if err := s.EnsurePlayer(ctx, userid); err != nil {
			sess.log.Warn("玩家初始化失败", "err", err)
		}
		cancel()
		s.recoverCompletedCatchOnLogin(sess)
		admitted = sess.Push(0, 1, proto.Args524()) != 0
	} else {
		// 兜底：后台删除档案后，若仍有旧 token 以「重连」接入，按新玩家初始化，
		// 保证重新登录一定生成新档案；旧 uid 的进程内状态一并清掉。
		if s.DB != nil {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if _, perr := s.DB.GetProfile(ctx, userid); errors.Is(perr, sql.ErrNoRows) {
				s.clearPlayerRuntimeState(userid)
				if err := s.EnsurePlayer(ctx, userid); err != nil {
					sess.log.Warn("重连玩家初始化失败", "err", err)
				}
			}
			cancel()
		}
		s.recoverCompletedCatchOnLogin(sess)
	}
	sess.admitted.Store(admitted)
	sess.startKeepalive()
}

// byID 取会话。
func (s *Server) byID(sid uint64) *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessions[sid]
}

// removeSession 移除会话注册。
func (s *Server) removeSession(sess *Session) {
	s.gearMenuClear(sess.Userid) // 二级菜单状态只在会话内有效，断线即回一级
	s.locationMu.Lock()
	defer s.locationMu.Unlock()
	level := s.currentLevel(sess.Userid)
	s.mu.Lock()
	if s.sessions[sess.ID] == sess {
		delete(s.sessions, sess.ID)
	}
	if s.byToken[sess.Token] == sess {
		delete(s.byToken, sess.Token)
	}
	s.mu.Unlock()
	if locationKnown(sess) {
		s.notifyLocationMember(sess.Userid, level, sessChannel(sess).Name, false)
	}
}

// clearPlayerRuntimeState 清理只存在于进程内的 per-uid 状态。
// 删除档案后必须调用：本机固定 UID / IP 映射玩家重登会复用 uid，
// 旧的钓竿状态和地图缓存不能留给新档案；重连建号兜底前也调用一次。
func (s *Server) clearPlayerRuntimeState(uid int64) {
	s.gearMenuClear(uid)
	s.fishMu.Lock()
	delete(s.fishStates, uid)
	delete(s.heldFishingRods, uid)
	s.fishMu.Unlock()
	s.levelMu.Lock()
	delete(s.levelMap, uid)
	s.levelMu.Unlock()
}

// CloseAll 关闭全部会话。
// 先快照并清空映射，再在锁外关闭，避免 Close 回调 removeSession 造成死锁。
func (s *Server) CloseAll() {
	s.mu.Lock()
	all := make([]*Session, 0, len(s.sessions))
	for _, sess := range s.sessions {
		all = append(all, sess)
	}
	s.sessions = map[uint64]*Session{}
	s.byToken = map[string]*Session{}
	s.mu.Unlock()
	for _, sess := range all {
		sess.Close("server_shutdown")
	}
}

// useridFromToken 从四段 token 的第三段读取 userid；解析失败返回 0。
func useridFromToken(token string) int64 {
	parts := splitToken(token)
	if len(parts) >= 3 {
		var uid int64
		for _, ch := range parts[2] {
			if ch < '0' || ch > '9' {
				return 0
			}
			uid = uid*10 + int64(ch-'0')
		}
		return uid
	}
	return 0
}

func splitToken(token string) []string {
	var out []string
	cur := []byte{}
	for i := 0; i < len(token); i++ {
		if token[i] == '|' {
			out = append(out, string(cur))
			cur = cur[:0]
			continue
		}
		cur = append(cur, token[i])
	}
	out = append(out, string(cur))
	return out
}

// SessionCount 在线会话数（观测/管理后台用）。
func (s *Server) SessionCount() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return int64(len(s.sessions))
}

// OnlineUIDs 在线玩家 UID（去重升序，同一玩家的重连会话只算一个；管理后台在线灯用）。
func (s *Server) OnlineUIDs() []int64 {
	_, uids := s.OnlineSnapshot()
	return uids
}

// OnlineSnapshot 在同一次锁定中读取会话数和去重名单。一个玩家可以有多个会话。
func (s *Server) OnlineSnapshot() (int64, []int64) {
	s.mu.Lock()
	count := int64(len(s.sessions))
	out := make([]int64, 0, len(s.sessions))
	seen := make(map[int64]bool, len(s.sessions))
	for _, sess := range s.sessions {
		if sess == nil || sess.Closed() || sess.Userid <= 0 || seen[sess.Userid] {
			continue
		}
		seen[sess.Userid] = true
		out = append(out, sess.Userid)
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return count, out
}
