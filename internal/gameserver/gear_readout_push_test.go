package gameserver

import (
	"context"
	"encoding/json"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"rf4server/internal/store"
)

// 数值推到聊天区是"玩家在游戏里看得见改动"的唯一通道（详情页读客户端自己的数据）。
// 这里钉三件事：行宽不超聊天区折行、只有真改过的项才标原值、没有在线会话时不炸。

func readoutSampleRod(t *testing.T, db *store.DB) string {
	t.Helper()
	var itemID string
	err := db.SQL.QueryRow(`
		SELECT item_id FROM item_def
		WHERE category=3
		  AND COALESCE(json_extract(attrs_json,'$.kngaaefkpka'),0) > 0
		  AND COALESCE(json_extract(attrs_json,'$.dakogfmkclb'),0) > 0
		ORDER BY numeric_id LIMIT 1`).Scan(&itemID)
	if err != nil {
		t.Skipf("静态目录里没有带强度与 Test 下限的鱼竿: %v", err)
	}
	return itemID
}

func TestGearReadoutShortLinesFitAndMarkChanges(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID := readoutSampleRod(t, db)

	before := strings.Join(srv.gearReadoutShortLines(ctx, itemID), "\n")
	if before == "" {
		t.Fatalf("没生成任何短行：%s", itemID)
	}
	if strings.Contains(before, "（原") {
		t.Fatalf("没改过却标了原值：\n%s", before)
	}
	if !strings.Contains(before, "Test 下限") {
		t.Fatalf("短行里缺 Test 下限：\n%s", before)
	}

	// 只改强度：必须出现新值 + 唯一一个「（原X）」。
	var origBits float64
	if err := db.SQL.QueryRow(`
		SELECT json_extract(attrs_json,'$.kngaaefkpka') FROM item_def WHERE item_id=?`, itemID).Scan(&origBits); err != nil {
		t.Fatalf("读原值: %v", err)
	}
	orig := float64(math.Float32frombits(uint32(origBits)))
	patch, err := json.Marshal(map[string]any{"kngaaefkpka": float64(math.Float32bits(555))})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetItemAttrOverride(ctx, itemID, string(patch), "", "tester"); err != nil {
		t.Fatalf("写覆盖: %v", err)
	}

	after := strings.Join(srv.gearReadoutShortLines(ctx, itemID), "\n")
	if !strings.Contains(after, "555") {
		t.Fatalf("改后短行里没有新值：\n%s", after)
	}
	if n := strings.Count(after, "（原"); n != 1 {
		t.Fatalf("「（原）」出现 %d 次，只改了一项应出现 1 次：\n%s", n, after)
	}
	if !strings.Contains(after, "已改1项") {
		t.Fatalf("标题没说明改了几项：\n%s", after)
	}

	// 聊天区约 45 字符折行，超宽就难读。
	for _, l := range strings.Split(after, "\n") {
		if utf8.RuneCountInString(l) > 46 {
			t.Fatalf("这一行 %d 字符会被聊天区折行：%q", utf8.RuneCountInString(l), l)
		}
	}

	if err := db.DeleteItemAttrOverride(ctx, itemID); err != nil {
		t.Fatalf("清覆盖: %v", err)
	}
	back := strings.Join(srv.gearReadoutShortLines(ctx, itemID), "\n")
	if strings.Contains(back, "555") || strings.Contains(back, "（原") {
		t.Fatalf("恢复默认后仍显示改动：\n%s", back)
	}
	want := gearReadoutPlain(gearReadoutField{key: "kngaaefkpka", f32: true, unit: "kg"}, orig)
	if !strings.Contains(back, want) {
		t.Fatalf("恢复后没回到出厂强度 %q：\n%s", want, back)
	}
}

func TestGearReadoutPushWithoutSessionsIsNoop(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	ctx := context.Background()
	itemID := readoutSampleRod(t, db)
	// 没有在线会话时不能 panic，也不能谎报推送成功。
	if n := srv.pushGearReadout(ctx, 0, itemID); n != 0 {
		t.Fatalf("无人在线却推送了 %d 个会话", n)
	}
	if n := srv.pushGearReadout(ctx, 0, "__no_such_item__"); n != 0 {
		t.Fatalf("不存在的型号不该推送，实得 %d", n)
	}
}
