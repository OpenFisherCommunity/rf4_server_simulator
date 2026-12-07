package gameserver

import (
	"context"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

// 把装备的真实数值直接打到游戏聊天区。
//
// 详情页的数字要等客户端重新拉配置表才更新（见 gear_config_patch.go），想立刻看到
// 生效值就得靠屏幕文字。而聊天区是服务端能直接写的地方
// （pushSystemChat 走 tunable fish_tv_channel，实机确认 24–27 可见），所以改完数值
// 就把生效值推到屏幕上，玩家不必去翻后台、也不用点开邮件。
//
// 聊天区大约 45 个字符就折行，所以按片段装箱成多行，而不是一整段发出去。

const gearReadoutLineRunes = 42

// gearReadoutShortLines 生成某型号当前生效值的短行；只有改过的项才带「原X」。
func (s *Server) gearReadoutShortLines(ctx context.Context, itemID string) []string {
	def, err := s.DB.GetItemDefByItemID(ctx, itemID)
	if err != nil || def == nil {
		return nil
	}
	cur, err := s.DB.ItemAttrs(ctx, itemID)
	if err != nil {
		return nil
	}
	stat, err := s.DB.StaticItemAttrs(ctx, itemID)
	if err != nil {
		stat = map[string]any{}
	}
	fields, ok := gearReadoutFields[int64(def.Category)]
	if !ok {
		fields = gearReadoutFallback
	}

	var parts []string
	changed := 0
	for _, f := range fields {
		v, ok := gearReadoutValue(cur, f)
		if !ok {
			continue
		}
		text := f.label + gearReadoutPlain(f, v)
		if sv, ok2 := gearReadoutValue(stat, f); ok2 && math.Abs(sv-v) > 1e-4 {
			text += "（原" + gearReadoutPlain(f, sv) + "）"
			changed++
		}
		parts = append(parts, text)
	}
	if len(parts) == 0 {
		return nil
	}

	head := gearCatalogName(ctx, s.DB, itemID)
	if changed > 0 {
		head += " 已改" + strconv.Itoa(changed) + "项"
	}
	return packRunes(head, parts, gearReadoutLineRunes)
}

// packRunes 把片段按显示宽度装箱成多行，第一行带头部标题。
func packRunes(head string, parts []string, limit int) []string {
	var lines []string
	cur := head
	flush := func() {
		if strings.TrimSpace(cur) != "" {
			lines = append(lines, cur)
		}
		cur = ""
	}
	for _, p := range parts {
		switch {
		case cur == "":
			cur = p
		case utf8.RuneCountInString(cur)+1+utf8.RuneCountInString(p) <= limit:
			cur += " " + p
		default:
			flush()
			cur = p
		}
	}
	flush()
	return lines
}

// pushCurrentGearReadout 把玩家当前钓位这套渔具的生效值推到屏幕上。
// 空手时也要给一句说明，否则他发完指令什么也不会发生。
func (s *Server) pushCurrentGearReadout(ctx context.Context, uid int64) int {
	gear := s.currentSkillGear(ctx, uid)
	if gear == "" || gear == zeroGUID {
		for _, sess := range s.sessionsForUID(uid) {
			sess.pushSystemChat("【数值表】这个钓位上没挂着渔具，先装好竿再发 4")
		}
		return 0
	}
	rod, err := s.DB.GetItemByGUID(ctx, gear)
	if err != nil || rod == nil {
		return 0
	}
	pushed := s.pushGearReadout(ctx, uid, rod.ItemID)
	// 同钓组的轮、线、钩一起报，只报竿等于报了一半。
	var extra []string
	if rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT DISTINCT item_id FROM item WHERE rig_guid=? AND item_id<>?`, gear, rod.ItemID); err == nil {
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil && id != "" {
				extra = append(extra, id)
			}
		}
		rows.Close()
	}
	for _, id := range extra {
		s.pushGearReadout(ctx, uid, id)
	}
	return pushed
}

// pushGearReadout 把某型号的生效值推给在线玩家；uid=0 表示全体在线。返回推送的会话数。
func (s *Server) pushGearReadout(ctx context.Context, uid int64, itemID string) int {
	lines := s.gearReadoutShortLines(ctx, itemID)
	if len(lines) == 0 {
		return 0
	}
	var targets []*Session
	if uid == 0 {
		s.mu.Lock()
		for _, sess := range s.sessions {
			if sess != nil && !sess.Closed() {
				targets = append(targets, sess)
			}
		}
		s.mu.Unlock()
	} else {
		targets = s.sessionsForUID(uid)
	}
	for _, sess := range targets {
		for _, line := range lines {
			sess.pushSystemChat(line)
		}
	}
	return len(targets)
}
