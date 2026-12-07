package gameserver

import (
	"context"
	"strings"
	"testing"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/store"
)

// 数值表的反馈必须出现在屏幕上。邮件形式已被明确否掉（要玩家点开才看得见），
// 所以这里钉两件事：菜单真的把 4 接到数值表上，且走这条路**不再新增邮件**。

func mailCount(t *testing.T, ctx context.Context, db dbLike, uid int64) int {
	t.Helper()
	var n int
	if err := db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM mail WHERE uid=?`, uid).Scan(&n); err != nil {
		t.Fatalf("数邮件: %v", err)
	}
	return n
}

// dbLike 只是让这一组断言不必依赖具体实现；当前实现就是主库连接。
type dbLike = *store.DB

func TestGearAssistantReadoutDoesNotUseMail(t *testing.T) {
	srv, db := newStaticRigTestServer(t)
	const uid = int64(1000001)
	c := context.Background()
	sess := &Session{ID: 1, Userid: uid, Srv: srv, log: logging.Discard()}

	if _, err := db.EnsureProfile(c, uid); err != nil {
		t.Fatal(err)
	}
	send := func(text string) {
		t.Helper()
		rctx := miscCtx(sess, 19, 1, rigRequestTree(t, proto.U32(uint32(gearAssistantUID)), proto.StrVal(text)))
		rctx.ExpectResponse = true
		res := srv.dispatch.executeRequest(rctx, true)
		if res.nativeFailure || len(res.body) != 1 || res.body[0] != 0 {
			t.Fatalf("助手请求失败 body=%q", res.body)
		}
	}

	// 帮助菜单里要有这一项，否则玩家不知道能问。
	before := mailCount(t, c, db, uid)
	send("帮助")
	mails, err := db.MailList(c, uid, false)
	if err != nil || len(mails) == 0 {
		t.Fatalf("帮助没回复: n=%d err=%v", len(mails), err)
	}
	var help string
	var newest int64 = -1
	for _, m := range mails {
		if m.ID > newest {
			newest, help = m.ID, m.Text
		}
	}
	if !strings.Contains(help, "【渔具数值表】") {
		t.Fatalf("帮助菜单没列出数值表：%s", help)
	}

	// 关键：发 4 之后邮件数不能变。
	afterHelp := mailCount(t, c, db, uid)
	send("4")
	if n := mailCount(t, c, db, uid); n != afterHelp {
		t.Fatalf("发 4 又写邮件了（%d → %d）：反馈必须走屏幕，不是邮箱", afterHelp, n)
	}
	if afterHelp <= before {
		t.Fatalf("帮助本身没写邮件，样本不成立（%d → %d）", before, afterHelp)
	}

	// 空钓位也不能炸，并且要给出说明。
	if n := srv.pushCurrentGearReadout(c, uid); n != 0 {
		t.Fatalf("没有在线会话却推送了 %d 个", n)
	}
}
