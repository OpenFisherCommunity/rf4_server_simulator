package gameserver

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"rf4server/internal/i18n"
)

const gearAssistantUID int64 = 2147483646

func overloadProtectionKey(uid int64) string {
	return fmt.Sprintf("gear-assistant:overload-protection:%d", uid)
}

type overloadProtectionReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readOverloadProtection(ctx context.Context, db overloadProtectionReader, uid int64) (bool, error) {
	return readKVFlag(ctx, db, overloadProtectionKey(uid))
}

// 钓具助手采用两级菜单交互：
//
//	一级：1 【满红不爆】 / 2 【耐力播报】 / 3 【酒兴播报】
//	二级（发功能序号后进入）：只响应 开(y) 关(n) 说明(h) 返回(b)；
//	                        未知输入重复二级菜单；b 退回一级。
type gearFeature struct {
	label  i18n.MessageID // Feature label displayed in replies.
	onNew  i18n.MessageID // Reply when the feature is enabled.
	offNew i18n.MessageID // Reply when the feature is disabled.
	desc   i18n.MessageID // Description returned by the help command.
}

// gearSep 是菜单行之间的分隔线。长度按客户端聊天气泡宽度实测调过：22 个会折行，21 个刚好一行。
const gearSep = "─────────────────────"

var gearFeatures = map[string]gearFeature{
	"overload": {msgGearOverloadLabel, msgGearOverloadOn, msgGearOverloadOff, msgGearOverloadDescription},
	"stamina":  {msgGearStaminaLabel, msgGearStaminaOn, msgGearFeatureOff, msgGearStaminaDescription},
	"drink":    {msgGearDrinkLabel, msgGearDrinkOn, msgGearFeatureOff, msgGearDrinkDescription},
}

// gearCommand 是一级解析结果：mode 为 help/unknown/cmd。
type gearCommand struct {
	mode    string // "help" | "unknown" | "cmd"
	feature string // "overload" | "stamina" | "drink"
	action  string // ""=进入二级看状态 | "on" | "off" | "desc" | "back"
}

func parseGearCommand(text string) gearCommand {
	fields := strings.Fields(normalizeGearInput(text))
	if len(fields) == 0 {
		return gearCommand{mode: "help"}
	}
	head := fields[0]
	switch head {
	case "帮助", "菜单", "menu", "help", "?", "h", "0", "说明":
		return gearCommand{mode: "help"}
	case "1", "过载", "满红", "满红不爆", "overload":
		head = "overload"
	case "2", "耐力", "stamina":
		head = "stamina"
	case "3", "酒兴", "喝酒", "饮酒", "drink":
		head = "drink"
	case "4", "数值", "数值表", "面板", "属性", "readout", "stats":
		// 数值表不是开关，直接回一张表就走。
		return gearCommand{mode: "readout"}
	case "开", "开启", "关", "关闭", "状态", "on", "enable", "y", "k", "off", "disable", "n", "g", "status", "query", "info", "describe", "back", "b", "返回":
		// 两级菜单之前的单字指令，语义是满红不爆。保留成一级快捷别名：
		// 老玩家不必先记序号，也不会因为菜单化而失去「开关」这个动作。
		if len(fields) > 1 {
			return gearCommand{mode: "unknown"}
		}
		return gearCommand{mode: "cmd", feature: "overload", action: legacyGearAction(head)}
	default:
		return gearCommand{mode: "unknown"}
	}
	action := ""
	if len(fields) > 1 {
		switch fields[1] {
		case "开", "开启", "on", "enable", "k", "y":
			action = "on"
		case "关", "关闭", "off", "disable", "g", "n":
			action = "off"
		case "状态", "status", "query":
			action = ""
		case "说明", "help", "describe", "info", "?", "h":
			action = "desc"
		case "返回", "back", "b":
			action = "back"
		default:
			return gearCommand{mode: "unknown"}
		}
	}
	return gearCommand{mode: "cmd", feature: head, action: action}
}

// legacyGearAction 把旧单字指令还原成二级动作；「状态」对应空动作（只显示菜单）。
func legacyGearAction(text string) string {
	switch text {
	case "开", "开启", "on", "enable", "y", "k":
		return "on"
	case "关", "关闭", "off", "disable", "n", "g":
		return "off"
	case "info", "describe":
		return "desc"
	case "back", "b", "返回":
		return "back"
	}
	return ""
}

// gearReply 拼出二级菜单内任意操作的回复，统一带快捷键尾行。
func gearReply(f gearFeature, action string, enabled bool, language string) (next bool, reply string) {
	tr := func(id i18n.MessageID) string { return chatText(language, id) }
	label := tr(f.label)
	footer := "\n" + gearSep + "\n" + tr(msgGearFooter)
	next = enabled
	switch action {
	case "on":
		next = true
		if enabled {
			reply = label + tr(msgGearAlreadyOn)
		} else {
			reply = label + tr(f.onNew)
		}
	case "off":
		next = false
		if !enabled {
			reply = label + tr(msgGearAlreadyOff)
		} else {
			reply = label + tr(f.offNew)
		}
	case "desc":
		reply = tr(f.desc)
	default:
		status := tr(msgGearStatusOff)
		if enabled {
			status = tr(msgGearStatusOn)
		}
		reply = tr(msgGearStatusLabel) + status
	}
	reply += footer
	return next, reply
}

func gearAssistantHelp(language string) string {
	ids := []i18n.MessageID{msgGearOverloadMenu, msgGearStaminaMenu, msgGearDrinkMenu, msgGearReadoutMenu}
	items := make([]string, len(ids))
	// 每行下面都跟一条分隔线（含最后一行），形成下划线效果。
	for i := range items {
		items[i] = chatText(language, ids[i])
	}
	return strings.Join(items, "\n"+gearSep+"\n") + "\n" + gearSep
}

// ---- 二级菜单状态（per uid）----

func (s *Server) gearMenuGet(uid int64) string {
	s.gearMenuMu.Lock()
	defer s.gearMenuMu.Unlock()
	if s.gearMenuState == nil {
		return ""
	}
	return s.gearMenuState[uid]
}

func (s *Server) gearMenuSet(uid int64, feature string) {
	s.gearMenuMu.Lock()
	defer s.gearMenuMu.Unlock()
	if s.gearMenuState == nil {
		s.gearMenuState = make(map[int64]string)
	}
	s.gearMenuState[uid] = feature
}

func (s *Server) gearMenuClear(uid int64) {
	s.gearMenuMu.Lock()
	defer s.gearMenuMu.Unlock()
	if s.gearMenuState != nil {
		delete(s.gearMenuState, uid)
	}
}

// gearAssistantReplyText 只回一条消息、不改任何设置，用于帮助、未知与二级菜单显示。
func (s *Server) gearAssistantReplyText(ctx *Ctx, uid int64, reply string) ([]byte, bool) {
	c := ctx.Sess.pushCtx()
	tx, err := beginEconomyTx(c, s.DB)
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearSaveFailed))
		return nil, true
	}
	defer func() { _ = tx.Rollback() }()
	var mailID int64
	mailID, err = insertContactReply(c, tx, uid, gearAssistantUID, reply)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearSaveFailed))
		return nil, true
	}
	ctx.AfterResponse(func() { s.notifyMail(ctx.Sess.pushCtx(), uid, mailID) })
	return []byte{0}, true
}

// receiveGearAssistant 路由两级菜单：先判断是否在二级，否则处理一级。
func (s *Server) receiveGearAssistant(ctx *Ctx, text string) ([]byte, bool) {
	if !ctx.ExpectResponse {
		return nil, true
	}
	uid := ctx.Sess.Userid
	if uid <= 0 {
		ctx.ReplyFailure("System.InvalidOperationException", s.chatText(msgLoginRequired))
		return nil, true
	}

	// 二级菜单：只响应 y/n/h/b，未知重显，b 返回一级。
	if state := s.gearMenuGet(uid); state != "" {
		return s.gearSubMenu(ctx, uid, state, text)
	}

	// 一级
	cmd := parseGearCommand(text)
	switch cmd.mode {
	case "help":
		return s.gearAssistantReplyText(ctx, uid, gearAssistantHelp(s.chatLanguage()))
	case "unknown":
		return s.gearAssistantReplyText(ctx, uid, gearAssistantHelp(s.chatLanguage()))
	case "readout":
		// 不发邮件：邮件要玩家点开才看得见。这条直接把生效值推到屏幕上。
		s.pushCurrentGearReadout(ctx.Sess.pushCtx(), uid)
		return []byte{0x00}, true
	}
	// cmd.mode == "cmd"：进入对应二级
	s.gearMenuSet(uid, cmd.feature)
	if cmd.action == "back" {
		s.gearMenuClear(uid)
		return s.gearAssistantReplyText(ctx, uid, gearAssistantHelp(s.chatLanguage()))
	}
	if cmd.action == "" {
		return s.gearSubShow(ctx, uid, cmd.feature)
	}
	return s.gearSubAction(ctx, uid, cmd.feature, cmd.action)
}

// gearSubMenu 处理二级内的输入：只认 y/n/h/b，未知重显，b 返回一级。
func (s *Server) gearSubMenu(ctx *Ctx, uid int64, feature, text string) ([]byte, bool) {
	switch normalizeGearInput(text) {
	case "y", "k", "开", "开启", "on", "enable":
		return s.gearSubAction(ctx, uid, feature, "on")
	case "n", "g", "关", "关闭", "off", "disable":
		return s.gearSubAction(ctx, uid, feature, "off")
	case "h", "说明", "help", "describe", "info", "?":
		return s.gearSubShow(ctx, uid, feature, "desc")
	case "b", "返回", "back":
		s.gearMenuClear(uid)
		return s.gearAssistantReplyText(ctx, uid, gearAssistantHelp(s.chatLanguage()))
	default:
		// 输入未知，重复二级命令
		return s.gearSubShow(ctx, uid, feature)
	}
}

// gearReadFlag 在独立短事务中读取开关，事务在返回前结束，避免与后续回信事务重叠。
func (s *Server) gearReadFlag(c context.Context, uid int64, feature string) (bool, error) {
	key := overloadProtectionKey(uid)
	if feature == "stamina" {
		key = staminaReportKey(uid)
	} else if feature == "drink" {
		key = drinkReportKey(uid)
	}
	tx, err := beginEconomyTx(c, s.DB)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	return readKVFlag(c, tx, key)
}

// gearSubShow 显示二级菜单（可选先显示说明），不改设置。
func (s *Server) gearSubShow(ctx *Ctx, uid int64, feature string, prefix ...string) ([]byte, bool) {
	enabled, err := s.gearReadFlag(ctx.Sess.pushCtx(), uid, feature)
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearReadFailed))
		return nil, true
	}
	var reply string
	if len(prefix) > 0 && prefix[0] == "desc" {
		reply = s.chatText(gearFeatures[feature].desc) + "\n\n"
	}
	_, body := gearReply(gearFeatures[feature], "", enabled, s.chatLanguage())
	reply += body
	return s.gearAssistantReplyText(ctx, uid, reply)
}

// gearSubAction 在二级内执行开/关，写设置后停留二级（重显二级菜单）。
func (s *Server) gearSubAction(ctx *Ctx, uid int64, feature, action string) ([]byte, bool) {
	// 只有满红不爆要和断件/负载判定串行（同一把锁也在磨损结算里用）。
	// 耐力播报只读写自己那一行 kv，没必要占用它，避免菜单的 DB+邮件写入阻塞搏鱼结算。
	if feature == "overload" {
		s.overloadProtectionMu.Lock()
		defer s.overloadProtectionMu.Unlock()
	}
	c := ctx.Sess.pushCtx()
	tx, err := beginEconomyTx(c, s.DB)
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearSaveFailed))
		return nil, true
	}
	defer func() { _ = tx.Rollback() }()
	key := overloadProtectionKey(uid)
	if feature == "stamina" {
		key = staminaReportKey(uid)
	} else if feature == "drink" {
		key = drinkReportKey(uid)
	}
	enabled, err := readKVFlag(c, tx, key)
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearReadUnchanged))
		return nil, true
	}
	next, reply := gearReply(gearFeatures[feature], action, enabled, s.chatLanguage())
	var mailID int64
	if next != enabled {
		value := "0"
		if next {
			value = "1"
		}
		_, err = tx.ExecContext(c, `INSERT INTO kv(k,v) VALUES(?,?) ON CONFLICT(k) DO UPDATE SET v=excluded.v`, key, value)
	}
	if err == nil {
		mailID, err = insertContactReply(c, tx, uid, gearAssistantUID, reply)
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		ctx.ReplyFailure("System.IO.IOException", s.chatText(msgGearSaveUnchanged))
		return nil, true
	}
	if next != enabled {
		switch feature {
		case "overload":
			now := time.Now()
			for _, st := range s.fishingStatesFor(uid) {
				st.mu.Lock()
				// Keep incurred wear; the timestamp only bounds later tick billing.
				st.reelWear.lastLoadAt = now
				st.reelWear.protectionChangedAt = now
				st.mu.Unlock()
			}
		case "stamina":
			// 设置已落库，清掉进程内缓存，下一条 14/8 重新读。
			s.invalidateStaminaFlag(uid)
		case "drink":
			// 开启时立刻补一条当前酒兴（若正有 buff），不必等到下一次心跳。
			if next {
				ctx.AfterResponse(func() { s.maybePushDrinkReport(ctx.Sess, time.Now()) })
			}
		}
	}
	ctx.AfterResponse(func() { s.notifyMail(ctx.Sess.pushCtx(), uid, mailID) })
	return []byte{0}, true
}

func normalizeGearInput(text string) string {
	aliases := map[string]string{"помощь": "help", "меню": "help", "справка": "help", "защита": "overload", "перегрузка": "overload", "выносливость": "stamina", "алкоголь": "drink", "вкл": "on", "включить": "on", "да": "y", "выкл": "off", "выключить": "off", "нет": "n", "статус": "status", "описание": "info", "назад": "back"}
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(text)))
	for i, field := range fields {
		if alias, ok := aliases[field]; ok {
			fields[i] = alias
		}
	}
	return strings.Join(fields, " ")
}
