package gameserver

import (
	"database/sql"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"rf4server/internal/proto"
	"rf4server/internal/store"
)

const aidUID = 2201

func tackleAidSession(t *testing.T, srv *Server) *mailTestSession {
	t.Helper()
	if _, err := srv.DB.EnsureProfile(t.Context(), aidUID); err != nil {
		t.Fatal(err)
	}
	h := newMailTestSession(t, srv, 1, aidUID)
	h.sess.Token = "1|2|2201|tackle-aid"
	return h
}

// 走真实回执入口。原协议先逐件推 4/22，再回本次调用的响应。
func sendTackleAid(h *mailTestSession, sub uint8, call uint32) {
	h.sess.Srv.handleEnvelopePayload(h.sess, proto.BuildRequestEnvelope(call, 3, sub, append(emptyArgsBody(), 0)))
}

func readTackleAid(t *testing.T, h *mailTestSession, call uint32) (byte, []string) {
	t.Helper()
	var pushed []string
	for {
		env := nextPush(t, h.envelopes)
		if env.Marker == -2 && env.CallID == call && len(env.Body) == 1 {
			return env.Body[0], pushed
		}
		if env.Marker != -1 || env.Main != 4 || env.Sub != 22 {
			t.Fatalf("call=%d 收到意外信封 %+v", call, env)
		}
		body, n, err := proto.DecodeValue(env.Body, 0, h.sess.Table())
		if err != nil || n != len(env.Body) || body.ArgCodeStr() != "61" || body.ArgCount() != 1 || checkPushArgsStrict(4, 22, body) != "" {
			t.Fatalf("4/22 物品推送不符: %v", err)
		}
		pushed = append(pushed, treeRootGUID(body.ArgItem(0)))
	}
}

func callTackleAid(t *testing.T, h *mailTestSession, sub uint8, call uint32, want byte) []string {
	t.Helper()
	sendTackleAid(h, sub, call)
	body, pushed := readTackleAid(t, h, call)
	if body != want || (want == 0x0f && len(pushed) != 0) {
		t.Errorf("3/%d call=%d 响应=%02x 期望=%02x 推送=%d", sub, call, body, want, len(pushed))
	}
	return pushed
}

func tackleAidStamp(t *testing.T, db *store.DB, kind string) int64 {
	t.Helper()
	stamp, err := db.KVGetInt64(t.Context(), "tackle_aid_last:2201:"+kind)
	if err == sql.ErrNoRows {
		return 0
	}
	if err != nil || stamp <= 0 {
		t.Fatalf("%s 冷却无效: %d %v", kind, stamp, err)
	}
	return stamp
}

var floatAid = []tackleAidItem{{"surv_rod", 1}, {"surv_f_line", 1}, {"surv_bob", 1}, {"surv_hook", 1}, {"surv_sinkers", 50}}
var spinAid = []tackleAidItem{{"old_spinrod", 1}, {"old_spinreel", 1}, {"surv_f_line", 1}, {"old_spinnerlure", 1}}

func checkTackleAidBag(t *testing.T, db *store.DB, pushed []string, want []tackleAidItem) {
	t.Helper()
	rows, err := db.ListItemsByContainer(t.Context(), aidUID, "backpack")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != len(want) || len(pushed) != len(want) {
		t.Errorf("背包=%d 行 推送=%d 期望=%d", len(rows), len(pushed), len(want))
		return
	}
	for i, row := range rows {
		if row.Slot != int64(i) || row.ItemID != want[i].ItemID || row.Qty != want[i].Qty || row.GUID == "" || row.GUID != pushed[i] {
			t.Errorf("第 %d 件 slot=%d %s×%d guid=%s 推送=%s 期望=%v", i, row.Slot, row.ItemID, row.Qty, row.GUID, pushed[i], want[i])
		}
	}
}

func TestTackleAidRollsBack(t *testing.T) {
	for _, tc := range []struct {
		name, block, action string
	}{
		{"item", "BEFORE INSERT ON item WHEN NEW.item_id='surv_hook'", "ABORT,'item'"},
		{"slot", "BEFORE INSERT ON item WHEN NEW.container='backpack' AND NEW.slot=2", "ABORT,'slot'"},
		{"cooldown", "BEFORE INSERT ON kv WHEN NEW.k='tackle_aid_last:2201:float'", "ABORT,'cooldown'"},
		{"ignored", "BEFORE INSERT ON kv WHEN NEW.k='tackle_aid_last:2201:float'", "IGNORE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, db := newEconomyTxTestServer(t)
			h := tackleAidSession(t, srv)
			splitExec(t, db, "CREATE TEMP TRIGGER reject "+tc.block+" BEGIN SELECT RAISE("+tc.action+"); END")
			pushed := callTackleAid(t, h, 14, 101, 0x0f)
			checkTackleAidBag(t, db, pushed, nil)
			if stamp := tackleAidStamp(t, db, "float"); stamp != 0 {
				t.Errorf("失败仍消耗冷却 %d", stamp)
			}
			splitExec(t, db, "DROP TRIGGER reject")
			// 同一失败回执不能在故障解除后变成成功领取。
			callTackleAid(t, h, 14, 101, 0x0f)
			before := time.Now().Unix()
			pushed = callTackleAid(t, h, 14, 102, 0x00)
			checkTackleAidBag(t, db, pushed, floatAid)
			if stamp := tackleAidStamp(t, db, "float"); stamp < before || stamp > time.Now().Unix() {
				t.Errorf("重试后冷却时间=%d", stamp)
			}
		})
	}
}

// #827：独立校验每次领取的物品，避免把普通新手装备当作备用渔具。
func TestTackleAidGrantsSpareSets(t *testing.T) {
	srv, db := newEconomyTxTestServer(t)
	h := tackleAidSession(t, srv)
	first := callTackleAid(t, h, 14, 101, 0x00)
	checkTackleAidBag(t, db, first, floatAid)
	floatStamp := tackleAidStamp(t, db, "float")
	if floatStamp == 0 || tackleAidStamp(t, db, "spin") != 0 {
		t.Fatal("首次只应消耗浮子渔具冷却")
	}
	second := callTackleAid(t, h, 15, 102, 0x00)
	spinStamp := tackleAidStamp(t, db, "spin")
	callTackleAid(t, h, 14, 103, 0x0f)
	callTackleAid(t, h, 15, 104, 0x0f)
	if spinStamp == 0 || tackleAidStamp(t, db, "float") != floatStamp || tackleAidStamp(t, db, "spin") != spinStamp {
		t.Fatal("重复领取改变冷却")
	}
	checkTackleAidBag(t, db, slices.Concat(first, second), slices.Concat(floatAid, spinAid))
	if len(first) != 5 || len(second) != 4 {
		t.Fatal("两套渔具推送数量错误")
	}
	if first[1] == second[2] || lineLengthOfTestItem(t, srv, first[1]) != 100 || lineLengthOfTestItem(t, srv, second[2]) != 100 {
		t.Error("两套渔具各有一卷独立的 100 米线")
	}
	hooks := lureTestHookSlots(t, srv, second[3])
	if len(hooks) != 1 || lureHookItemGUID(hooks, 0) == "" {
		t.Fatal("旧旋转亮片应自带一枚钩")
	}
	def, err := db.GetItemDefByItemID(t.Context(), "old_triplehook")
	if err != nil {
		t.Fatal(err)
	}
	id := hooks[0].Field(fieldIdxByCS(hooks[0].Class, csNumericID))
	if got := int64(u64Of(id.Num)); got != def.NumericID {
		t.Errorf("出厂钩 numeric_id=%d，期望 old_triplehook (%d)", got, def.NumericID)
	}
}

func TestTackleAidMapAndUnits(t *testing.T) {
	srv, db := newEconomyTxTestServer(t)
	h := tackleAidSession(t, srv)
	srv.setLevel(aidUID, "level_001_lake")
	splitExec(t, db, `INSERT INTO kv(k,v) VALUES('tackle_aid_defs', ?)`, `[
		{"kind":"float","items":[{"item_id":"surv_rod"}]},
		{"kind":"float","place":"level_001_lake","items":[{"item_id":"surv_sinkers","qty":2},{"item_id":"surv_sinkers","qty":-1}]},
		{"kind":"spin","items":[{"item_id":"old_spinrod"}]}
	]`)
	first := callTackleAid(t, h, 14, 101, 0x00)
	second := callTackleAid(t, h, 15, 102, 0x00)
	checkTackleAidBag(t, db, slices.Concat(first, second), []tackleAidItem{
		{"surv_sinkers", 100}, {"surv_sinkers", 50}, {"old_spinrod", 1},
	})
}

func TestTackleAidSpinFailure(t *testing.T) {
	srv, db := newEconomyTxTestServer(t)
	h := tackleAidSession(t, srv)
	first := callTackleAid(t, h, 14, 100, 0x00)
	floatStamp := tackleAidStamp(t, db, "float")
	splitExec(t, db, `INSERT INTO kv(k,v) VALUES('tackle_aid_last:2201:spin','invalid')`)
	callTackleAid(t, h, 15, 101, 0x0f)
	if raw, _, err := db.KVGet(t.Context(), "tackle_aid_last:2201:spin"); err != nil || raw != "invalid" {
		t.Fatalf("损坏的冷却记录被覆盖: %q %v", raw, err)
	}
	splitExec(t, db, `UPDATE kv SET v='1' WHERE k='tackle_aid_last:2201:spin'`)
	splitExec(t, db, `INSERT INTO kv(k,v) VALUES('tackle_aid_defs', ?)`,
		`[{"kind":"spin","items":[{"item_id":"old_spinrod"},{"item_id":"missing_aid_item"}]}]`)
	callTackleAid(t, h, 15, 102, 0x0f)
	splitExec(t, db, `DELETE FROM kv WHERE k='tackle_aid_defs'`)
	splitExec(t, db, `CREATE TEMP TRIGGER reject BEFORE UPDATE ON kv
		WHEN NEW.k='tackle_aid_last:2201:spin' AND NEW.v<>OLD.v BEGIN SELECT RAISE(IGNORE); END`)
	callTackleAid(t, h, 15, 103, 0x0f)
	checkTackleAidBag(t, db, first, floatAid)
	if tackleAidStamp(t, db, "spin") != 1 || tackleAidStamp(t, db, "float") != floatStamp {
		t.Fatal("失败改变旧冷却")
	}
	splitExec(t, db, "DROP TRIGGER reject")
	pushed := callTackleAid(t, h, 15, 104, 0x00)
	checkTackleAidBag(t, db, slices.Concat(first, pushed), slices.Concat(floatAid, spinAid))
	if stamp := tackleAidStamp(t, db, "spin"); stamp <= 1 {
		t.Fatalf("成功后未更新冷却: %d", stamp)
	}
}

func TestTackleAidRechecksCooldownAfterLock(t *testing.T) {
	srv, db := newEconomyTxTestServer(t)
	h := tackleAidSession(t, srv)
	// 预检查时已过期，在 KVLockTx 的空更新时变成冷却中。无需依赖并发调度时机。
	splitExec(t, db, `INSERT INTO kv(k,v) VALUES('tackle_aid_last:2201:float','1')`)
	splitExec(t, db, `CREATE TEMP TRIGGER refresh AFTER UPDATE OF v ON kv
		WHEN OLD.k='tackle_aid_last:2201:float' AND OLD.v=NEW.v
		BEGIN UPDATE kv SET v=unixepoch() WHERE k=OLD.k; END`)
	callTackleAid(t, h, 14, 101, 0x0f)
	checkTackleAidBag(t, db, nil, nil)
	if tackleAidStamp(t, db, "float") != 1 {
		t.Fatal("冷却拒绝应回滚整个事务，包括取锁触发器的更新")
	}
}

func TestTackleAidReplayAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aid.db")
	seedTestDBFile(t, path, testDBRigItems)
	srv, db := newReceiptTestServer(t, path)
	t.Cleanup(func() { _ = db.Close() })
	h := tackleAidSession(t, srv)
	first := callTackleAid(t, h, 14, 101, 0x00)
	stamp := tackleAidStamp(t, db, "float")
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	fresh, reopened := newReceiptTestServer(t, path)
	defer reopened.Close()
	h = tackleAidSession(t, fresh)
	// 同一调用重放成功响应，换调用才走冷却拒绝。
	if replay := callTackleAid(t, h, 14, 101, 0x00); len(replay) != 0 {
		t.Fatalf("回执重放重复推送 %d 件", len(replay))
	}
	callTackleAid(t, h, 14, 102, 0x0f)
	checkTackleAidBag(t, reopened, first, floatAid)
	if stamp == 0 || tackleAidStamp(t, reopened, "float") != stamp {
		t.Fatal("重启或重放改变冷却")
	}
	splitExec(t, reopened, `UPDATE kv SET v=? WHERE k='tackle_aid_last:2201:float'`, time.Now().Add(-59*time.Minute).Unix())
	callTackleAid(t, h, 14, 103, 0x0f)
	splitExec(t, reopened, `UPDATE kv SET v=? WHERE k='tackle_aid_last:2201:float'`, time.Now().Add(-60*time.Minute).Unix())
	next := callTackleAid(t, h, 14, 104, 0x00)
	checkTackleAidBag(t, reopened, slices.Concat(first, next), slices.Concat(floatAid, floatAid))
	callTackleAid(t, h, 14, 105, 0x0f)
}

func TestTackleAidConcurrentCalls(t *testing.T) {
	// 两个独立连接共享玩家库，避免靠单连接或进程内回执锁串行化。
	path := filepath.Join(t.TempDir(), "aid.db")
	seedTestDBFile(t, path, testDBRigItems)
	a, dbA := newReceiptTestServer(t, path)
	defer dbA.Close()
	b, dbB := newReceiptTestServer(t, path)
	defer dbB.Close()
	ha, hb := tackleAidSession(t, a), tackleAidSession(t, b)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() { <-start; sendTackleAid(ha, 15, 101) })
	wg.Go(func() { <-start; sendTackleAid(hb, 15, 102) })
	close(start)
	wg.Wait()
	ra, pa := readTackleAid(t, ha, 101)
	rb, pb := readTackleAid(t, hb, 102)
	if !((ra == 0x00 && rb == 0x0f && len(pb) == 0) || (rb == 0x00 && ra == 0x0f && len(pa) == 0)) {
		t.Fatalf("并发领取响应=%02x/%02x 推送=%d/%d", ra, rb, len(pa), len(pb))
	}
	checkTackleAidBag(t, dbA, slices.Concat(pa, pb), spinAid)
	if tackleAidStamp(t, dbB, "spin") == 0 || tackleAidStamp(t, dbB, "float") != 0 {
		t.Fatal("并发领取后只应消耗纺车竿冷却")
	}
}
