package gameserver

import (
	"context"
	"testing"

	"rf4server/internal/logging"
	"rf4server/internal/proto"
	"rf4server/internal/store"
)

const bundleTestPlace = "level_012_north_sea"

// bundleTestEnv 建一个接真实静态库的服务器与小号；附赠物品定义全部来自
// server_data/static.sqlite3，避免用测试自造定义掩盖清单错误。
func bundleTestEnv(t *testing.T, gold int64) (*Server, *store.DB, int64) {
	t.Helper()
	srv, db := preparedRigServer(openSingleConnRigDB(t, testDBRigStatic), "bundle")
	const uid = int64(2201)
	if _, err := db.EnsureProfile(context.Background(), uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE profile SET gold=? WHERE uid=?`, gold, uid); err != nil {
		t.Fatal(err)
	}
	return srv, db, uid
}

func callNorthSeaBuyout(srv *Server, uid, packet, price int64) ([]byte, bool) {
	tree := proto.Args524(proto.StrVal(bundleTestPlace), proto.U32(uint32(packet)), proto.U64(uint64(price)))
	return hPlaceBuyoutTx(economyTestCtx(srv, uid, tree))
}

const copperLakeTestPlace = "level_018_moskitnoe"

func callCopperLakeBuyout(srv *Server, uid, packet, price int64) ([]byte, bool) {
	tree := proto.Args524(proto.StrVal(copperLakeTestPlace), proto.U32(uint32(packet)), proto.U64(uint64(price)))
	return hPlaceBuyoutTx(economyTestCtx(srv, uid, tree))
}

// executePlaceBuyout 走真实 dispatch（ExpectResponse=true + 回包拦截），
// 用来断言客户端实际收到的成功/失败形状，而不是只查数据库状态。
func executePlaceBuyout(srv *Server, uid int64, place string, packet, price int64) requestExecutionResult {
	sess := &Session{ID: 1, Userid: uid, Srv: srv, log: logging.Discard()}
	sess.closed.Store(true)
	tree := proto.Args524(proto.StrVal(place), proto.U32(uint32(packet)), proto.U64(uint64(price)))
	ctx := &Ctx{Sess: sess, Main: 3, Sub: 37, CallID: 1, Tree: tree, DecodeOK: true,
		Log: logging.Discard(), ExpectResponse: true}
	return srv.dispatch.executeRequest(ctx, true)
}

func executeNorthSeaBuyout(srv *Server, uid, packet, price int64) requestExecutionResult {
	return executePlaceBuyout(srv, uid, bundleTestPlace, packet, price)
}

func executeCopperLakeBuyout(srv *Server, uid, packet, price int64) requestExecutionResult {
	return executePlaceBuyout(srv, uid, copperLakeTestPlace, packet, price)
}

func bundleTestGold(t *testing.T, db *store.DB, uid int64) int64 {
	t.Helper()
	var gold int64
	if err := db.SQL.QueryRow(`SELECT gold FROM profile WHERE uid=?`, uid).Scan(&gold); err != nil {
		t.Fatal(err)
	}
	return gold
}

func bundleTestAccess(t *testing.T, db *store.DB, uid int64, place string) int {
	t.Helper()
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM place_access WHERE uid=? AND place=? AND kind='buyout'`,
		uid, place).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func bundleTestItemCount(t *testing.T, db *store.DB, uid int64) int {
	t.Helper()
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item WHERE uid=?`, uid).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func bundleTestItemQty(t *testing.T, db *store.DB, uid int64, itemID string) int64 {
	t.Helper()
	var qty int64
	if err := db.SQL.QueryRow(`SELECT COALESCE(SUM(qty),0) FROM item WHERE uid=? AND item_id=?`,
		uid, itemID).Scan(&qty); err != nil {
		t.Fatal(err)
	}
	return qty
}

func bundleTestTierRows(t *testing.T, db *store.DB, uid int64, itemID string) int {
	t.Helper()
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM item WHERE uid=? AND item_id=?`,
		uid, itemID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func bundleTestMarkedAt(t *testing.T, db *store.DB, uid int64, place string) bool {
	t.Helper()
	var n int
	if err := db.SQL.QueryRow(`SELECT COUNT(*) FROM kv WHERE k=?`,
		bundlePurchaseKey(uid, place)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func bundleTestMarked(t *testing.T, db *store.DB, uid int64) bool {
	t.Helper()
	return bundleTestMarkedAt(t, db, uid, bundleTestPlace)
}

// 首次买断北海 179.90：扣款、授权、附赠物品与购买标记在同一事务里落库。
// 物品清单来自 box_sea_baits（12 种海鱼饵）+ 装备 + 技能书 + 10 张船票。
func TestPlaceBuyoutGrantsNorthSeaBundleAtomically(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	result := executeNorthSeaBuyout(srv, uid, 3, 17990)
	if result.failed || result.nativeFailure || !result.hasResponse || len(result.body) == 0 {
		t.Fatalf("买断应回成功 307: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 22010 {
		t.Fatalf("金币扣款不符: got=%d want=22010", got)
	}
	if got := bundleTestAccess(t, db, uid, bundleTestPlace); got != 1 {
		t.Fatalf("地图未买断: %d", got)
	}
	// 2 件装备 + 技能书 + 12 种海鱼饵 + 10 张船票 = 25 行。
	if got := bundleTestItemCount(t, db, uid); got != 25 {
		t.Fatalf("附赠物品件数不符: got=%d want=25", got)
	}
	for item, want := range map[string]int64{
		"fb_lf_makrel": 30, // 定义单位量 30
		"fb_bf_makrel": 10, // 定义单位量 10
		"fb_lugworm":   30,
		"fb_scallop":   30,
	} {
		if got := bundleTestItemQty(t, db, uid, item); got != want {
			t.Fatalf("%s 数量不符: got=%d want=%d", item, got, want)
		}
	}
	if got := bundleTestTierRows(t, db, uid, "ticket_boat_norw_sea_a_120"); got != 10 {
		t.Fatalf("船票应为 10 张实例: got=%d", got)
	}
	var total, distinct int
	if err := db.SQL.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT slot) FROM item WHERE uid=? AND container='backpack'`,
		uid).Scan(&total, &distinct); err != nil {
		t.Fatal(err)
	}
	if total != distinct {
		t.Fatalf("槽位有重复：物品 %d 件，不同槽位只有 %d 个", total, distinct)
	}
	if !bundleTestMarked(t, db, uid) {
		t.Fatal("购买标记未写入")
	}
}

// 已拥有地图（旧版本买断）再买一档：按档价收款并发道具；之后同一地图的
// 其它档与同档重复请求都不再扣款、不再叠加发放（三档共用同一份清单）。
func TestPlaceBuyoutOwnedMapGrantsBundleOnce(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if err := db.PlaceAccessInsert(context.Background(), uid, bundleTestPlace, "buyout"); err != nil {
		t.Fatal(err)
	}
	if _, ok := callNorthSeaBuyout(srv, uid, 3, 17990); !ok {
		t.Fatal("已拥有地图的捆绑包购买应成功")
	}
	if got := bundleTestGold(t, db, uid); got != 22010 {
		t.Fatalf("已拥有地图购买也应按档价扣款: got=%d want=22010", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 25 {
		t.Fatalf("已拥有地图购买应发附赠物品: got=%d want=25", got)
	}
	// 同一档重试 + 另外两档都不能再叠加发放。
	for _, tier := range []struct {
		packet, price int64
	}{{3, 17990}, {2, 15990}, {1, 3290}} {
		if _, ok := callNorthSeaBuyout(srv, uid, tier.packet, tier.price); !ok {
			t.Fatalf("重复购买应回档案: packet=%d", tier.packet)
		}
	}
	if got := bundleTestGold(t, db, uid); got != 22010 {
		t.Fatalf("同一地图重复/跨档购买不得二次扣款: got=%d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 25 {
		t.Fatalf("同一地图重复/跨档购买不得二次发放: got=%d", got)
	}
}

// 金币不足：明确业务错误，不扣款、不授权、不发奖、不写购买标记。
func TestPlaceBuyoutInsufficientFundsReturnsBusinessError(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 100)
	result := executeNorthSeaBuyout(srv, uid, 3, 17990)
	if !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("余额不足应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 100 {
		t.Fatalf("余额不足不得扣款: got=%d", got)
	}
	if got := bundleTestAccess(t, db, uid, bundleTestPlace); got != 0 {
		t.Fatalf("余额不足不得授权: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("余额不足不得发附赠物品: %d", got)
	}
	if bundleTestMarked(t, db, uid) {
		t.Fatal("余额不足不得写购买标记")
	}
}

// 价格与静态表不符：明确业务错误，什么都不发生。
func TestPlaceBuyoutInvalidPriceReturnsBusinessError(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	result := executeNorthSeaBuyout(srv, uid, 3, 1234)
	if !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("价格不符应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 40000 {
		t.Fatalf("价格不符不得扣款: got=%d", got)
	}
	if got := bundleTestAccess(t, db, uid, bundleTestPlace); got != 0 {
		t.Fatalf("价格不符不得授权: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("价格不符不得发附赠物品: %d", got)
	}
}

// 发放中途插入失败：业务错误 + 金币、授权、道具、购买标记全部回滚。
func TestPlaceBuyoutBundleGrantFailureRollsBack(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if _, err := db.SQL.Exec(`CREATE TRIGGER bundle_ticket_fail BEFORE INSERT ON item
		WHEN NEW.item_id='ticket_boat_norw_sea_a_120' BEGIN SELECT RAISE(ABORT,'boom'); END`); err != nil {
		t.Skipf("无法创建测试触发器: %v", err)
	}
	result := executeNorthSeaBuyout(srv, uid, 3, 17990)
	if !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("发奖失败应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 40000 {
		t.Fatalf("发奖失败必须回滚扣款: got=%d", got)
	}
	if got := bundleTestAccess(t, db, uid, bundleTestPlace); got != 0 {
		t.Fatalf("发奖失败必须回滚授权: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("发奖失败必须回滚道具: %d", got)
	}
	if bundleTestMarked(t, db, uid) {
		t.Fatal("发奖失败不得残留购买标记")
	}
}

// 已有同类饵料堆：附赠数量按定义单位量累加，而不是只加条目数量。
func TestPlaceBuyoutAddsFullBaitUnitsToExistingStack(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if _, err := srv.CreateItem(context.Background(), uid, "fb_lf_makrel", "backpack", 1); err != nil {
		t.Fatal(err)
	}
	if got := bundleTestItemQty(t, db, uid, "fb_lf_makrel"); got != 30 {
		t.Fatalf("预置堆数量不符: got=%d want=30", got)
	}
	if _, ok := callNorthSeaBuyout(srv, uid, 3, 17990); !ok {
		t.Fatal("买断应回档案")
	}
	if got := bundleTestItemQty(t, db, uid, "fb_lf_makrel"); got != 60 {
		t.Fatalf("已有堆应按定义单位量累加: got=%d want=60", got)
	}
}

// 热配置里任一内含物构造失败：业务错误，不扣款、不授权、不发奖、不写标记。
func TestPlaceBuyoutRejectsIncompleteBundlePlan(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	raw := `[{"place":"level_012_north_sea","price":17990,"name":"坏清单",` +
		`"items":[{"item_id":"fb_shrimp","qty":1},{"item_id":"no_such_item","qty":1}]}]`
	if _, err := db.SQL.Exec(`INSERT INTO kv(k,v) VALUES('bundle_defs',?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`, raw); err != nil {
		t.Fatal(err)
	}
	result := executeNorthSeaBuyout(srv, uid, 3, 17990)
	if !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("清单不完整应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 40000 {
		t.Fatalf("清单不完整不得扣款: got=%d", got)
	}
	if got := bundleTestAccess(t, db, uid, bundleTestPlace); got != 0 {
		t.Fatalf("清单不完整不得授权: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("清单不完整不得发道具: %d", got)
	}
	if bundleTestMarked(t, db, uid) {
		t.Fatal("清单不完整不得写购买标记")
	}
}

// 已购买地图在配置漂移后重试：仍幂等返回 307，不因内含物缺失改回业务错误。
func TestPlaceBuyoutAlreadyPurchasedSurvivesBundleDrift(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if _, ok := callNorthSeaBuyout(srv, uid, 3, 17990); !ok {
		t.Fatal("首次买断应回档案")
	}
	if _, err := db.SQL.Exec(`INSERT INTO kv(k,v) VALUES('bundle_defs',?)
		ON CONFLICT(k) DO UPDATE SET v=excluded.v`,
		`[{"place":"level_012_north_sea","price":17990,"name":"坏清单","items":[{"item_id":"no_such_item","qty":1}]}]`); err != nil {
		t.Fatal(err)
	}
	result := executeNorthSeaBuyout(srv, uid, 3, 17990)
	if result.nativeFailure || !result.hasResponse || len(result.body) == 0 {
		t.Fatalf("已购买重试应幂等回 307: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 22010 {
		t.Fatalf("已购买重试不得二次扣款: got=%d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 25 {
		t.Fatalf("已购买重试不得二次发放: got=%d", got)
	}
}

// 没有捆绑包配置的地图（通古斯卡）仍只买权限、不发道具。
func TestPlaceBuyoutWithoutBundleDefOnlyGrantsAccess(t *testing.T) {
	srv, db := preparedRigServer(openSingleConnRigDB(t, testDBRigStatic), "bundle")
	const uid = int64(2202)
	if _, err := db.EnsureProfile(context.Background(), uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE profile SET gold=? WHERE uid=?`, 20000, uid); err != nil {
		t.Fatal(err)
	}
	tree := proto.Args524(proto.StrVal("level_015_tunguska"), proto.U32(1), proto.U64(2490))
	if _, ok := hPlaceBuyoutTx(economyTestCtx(srv, uid, tree)); !ok {
		t.Fatal("通古斯卡买断应回 307")
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("未配置捆绑包的地图不应发道具: %d", got)
	}
	if got := bundleTestAccess(t, db, uid, "level_015_tunguska"); got != 1 {
		t.Fatalf("通古斯卡买断未授权: %d", got)
	}
}

// 铜湖扩展档 69.90：只发竿与轮，不发技能书/鱼饵/雕像；同一地图重试不再发。
func TestPlaceBuyoutGrantsCopperLakeExtendedBundle(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if body, ok := callCopperLakeBuyout(srv, uid, 2, 6990); !ok || len(body) == 0 {
		t.Fatal("铜湖扩展档购买应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 33010 {
		t.Fatalf("金币扣款不符: got=%d want=33010", got)
	}
	if got := bundleTestAccess(t, db, uid, copperLakeTestPlace); got != 1 {
		t.Fatalf("铜湖未买断: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 2 {
		t.Fatalf("扩展档应只发竿与轮: got=%d want=2", got)
	}
	for _, item := range []string{"picker_10250_cm98ml", "spin_6018"} {
		if got := bundleTestTierRows(t, db, uid, item); got != 1 {
			t.Fatalf("%s 应发 1 件: got=%d", item, got)
		}
	}
	for _, item := range []string{"feeder_book", "box_baits_01", "statuette_mednoe"} {
		if got := bundleTestTierRows(t, db, uid, item); got != 0 {
			t.Fatalf("扩展档不应发 %s: got=%d", item, got)
		}
	}
	if !bundleTestMarkedAt(t, db, uid, copperLakeTestPlace) {
		t.Fatal("铜湖购买标记未写入")
	}
	if body, ok := callCopperLakeBuyout(srv, uid, 2, 6990); !ok || len(body) == 0 {
		t.Fatal("重复购买应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 33010 {
		t.Fatalf("重复购买不得二次扣款: got=%d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 2 {
		t.Fatalf("重复购买不得二次发放: got=%d", got)
	}
}

// 铜湖全捆绑包 89.90：竿、轮、水底技能书、鱼饵套装与铜湖雕像都要到账。
func TestPlaceBuyoutGrantsCopperLakeFullBundle(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if body, ok := callCopperLakeBuyout(srv, uid, 3, 8990); !ok || len(body) == 0 {
		t.Fatal("铜湖全捆绑包购买应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 31010 {
		t.Fatalf("金币扣款不符: got=%d want=31010", got)
	}
	if got := bundleTestAccess(t, db, uid, copperLakeTestPlace); got != 1 {
		t.Fatalf("铜湖未买断: %d", got)
	}
	// 竿 + 轮 + 技能书 + 鱼饵套装 + 雕像 = 5 行。
	if got := bundleTestItemCount(t, db, uid); got != 5 {
		t.Fatalf("全捆绑包附赠物品件数不符: got=%d want=5", got)
	}
	for _, item := range []string{
		"picker_10250_cm98ml", "spin_6018", "feeder_book", "box_baits_01", "statuette_mednoe",
	} {
		if got := bundleTestTierRows(t, db, uid, item); got != 1 {
			t.Fatalf("%s 应发 1 件: got=%d", item, got)
		}
	}
	var total, distinct int
	if err := db.SQL.QueryRow(`SELECT COUNT(*), COUNT(DISTINCT slot) FROM item WHERE uid=? AND container='backpack'`,
		uid).Scan(&total, &distinct); err != nil {
		t.Fatal(err)
	}
	if total != distinct {
		t.Fatalf("槽位有重复：物品 %d 件，不同槽位只有 %d 个", total, distinct)
	}
	if !bundleTestMarkedAt(t, db, uid, copperLakeTestPlace) {
		t.Fatal("铜湖购买标记未写入")
	}
	// 同档重试保持幂等成功；改买清单不同的 69.90 档必须回业务错误，
	// 不能返回成功却什么都不发。
	if body, ok := callCopperLakeBuyout(srv, uid, 3, 8990); !ok || len(body) == 0 {
		t.Fatal("同档重复购买应回档案")
	}
	if result := executeCopperLakeBuyout(srv, uid, 2, 6990); !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("已购 89.90 改买 69.90 应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 31010 {
		t.Fatalf("同一地图重复/跨档购买不得二次扣款: got=%d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 5 {
		t.Fatalf("同一地图重复/跨档购买不得二次发放: got=%d", got)
	}
}

// 已购 69.90 再请求 89.90：清单不同，必须回业务错误，不能静默成功。
func TestPlaceBuyoutCopperLakeTierUpgradeRejected(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if body, ok := callCopperLakeBuyout(srv, uid, 2, 6990); !ok || len(body) == 0 {
		t.Fatal("铜湖扩展档购买应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 33010 {
		t.Fatalf("扩展档扣款不符: got=%d want=33010", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 2 {
		t.Fatalf("扩展档应发 2 件: got=%d", got)
	}
	result := executeCopperLakeBuyout(srv, uid, 3, 8990)
	if !result.nativeFailure || len(result.body) == 0 {
		t.Fatalf("已购 69.90 再买 89.90 应回业务错误: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 33010 {
		t.Fatalf("跨档拒绝不得扣款: got=%d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 2 {
		t.Fatalf("跨档拒绝不得补发道具: got=%d", got)
	}
	for _, item := range []string{"feeder_book", "box_baits_01", "statuette_mednoe"} {
		if got := bundleTestTierRows(t, db, uid, item); got != 0 {
			t.Fatalf("跨档拒绝不得发 %s: got=%d", item, got)
		}
	}
}

// 只买 22.90 纯授权档后仍可补买 89.90：首档不写购买标记，不挡含道具档。
// 补买按 89.90 全价收款，已付的 2290 不抵扣（见 spec Out of Scope）。
func TestPlaceBuyoutCopperLakeAccessTierThenFullBundle(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	if body, ok := callCopperLakeBuyout(srv, uid, 1, 2290); !ok || len(body) == 0 {
		t.Fatal("铜湖访问档购买应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 37710 {
		t.Fatalf("访问档扣款不符: got=%d want=37710", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 0 {
		t.Fatalf("访问档不应发道具: %d", got)
	}
	if bundleTestMarkedAt(t, db, uid, copperLakeTestPlace) {
		t.Fatal("访问档不应写捆绑包购买标记")
	}
	if body, ok := callCopperLakeBuyout(srv, uid, 3, 8990); !ok || len(body) == 0 {
		t.Fatal("补买全捆绑包应回档案")
	}
	if got := bundleTestGold(t, db, uid); got != 28720 {
		t.Fatalf("补买全捆绑包扣款不符: got=%d want=28720", got)
	}
	if got := bundleTestAccess(t, db, uid, copperLakeTestPlace); got != 1 {
		t.Fatalf("铜湖授权记录应仍为 1 条: %d", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 5 {
		t.Fatalf("补买全捆绑包应发 5 件: got=%d", got)
	}
	if !bundleTestMarkedAt(t, db, uid, copperLakeTestPlace) {
		t.Fatal("补买全捆绑包后购买标记未写入")
	}
}

// 铜湖全捆绑包走真实 dispatch：成功路径必须回可解码的 307，而不是只有库变化。
func TestPlaceBuyoutCopperLakeFullBundleDispatch(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	result := executeCopperLakeBuyout(srv, uid, 3, 8990)
	if result.failed || result.nativeFailure || !result.hasResponse || len(result.body) == 0 {
		t.Fatalf("铜湖全捆绑包应回成功 307: %+v", result)
	}
	if got := bundleTestGold(t, db, uid); got != 31010 {
		t.Fatalf("金币扣款不符: got=%d want=31010", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 5 {
		t.Fatalf("全捆绑包附赠物品件数不符: got=%d want=5", got)
	}
}

// 存量部署的 kv.bundle_defs 只配过北海时，铜湖内置档不能被整表替换掉。
func TestPlaceBuyoutCopperLakeDefaultsMergeWithOtherKV(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	raw := `[{"place":"level_012_north_sea","price":17990,"name":"北海配置",` +
		`"items":[{"item_id":"fb_shrimp","qty":1}]}]`
	if _, err := db.SQL.Exec(`INSERT INTO kv(k,v) VALUES('bundle_defs',?)`, raw); err != nil {
		t.Fatal(err)
	}
	if body, ok := callCopperLakeBuyout(srv, uid, 3, 8990); !ok || len(body) == 0 {
		t.Fatal("有其它地图 kv 配置时铜湖全捆绑包仍应可购买")
	}
	if got := bundleTestGold(t, db, uid); got != 31010 {
		t.Fatalf("金币扣款不符: got=%d want=31010", got)
	}
	if got := bundleTestItemCount(t, db, uid); got != 5 {
		t.Fatalf("北海 kv 不应遮蔽铜湖内置清单: got=%d want=5", got)
	}
	for _, item := range []string{
		"picker_10250_cm98ml", "spin_6018", "feeder_book", "box_baits_01", "statuette_mednoe",
	} {
		if got := bundleTestTierRows(t, db, uid, item); got != 1 {
			t.Fatalf("%s 应发 1 件: got=%d", item, got)
		}
	}
}

// kv 同（地点+价位）配置优先于内置清单：覆盖项生效，其它内置档保留。
func TestPlaceBuyoutCopperLakeKVOverridesSameTier(t *testing.T) {
	srv, db, uid := bundleTestEnv(t, 40000)
	raw := `[{"place":"level_018_moskitnoe","price":8990,"name":"覆盖铜湖",` +
		`"items":[{"item_id":"fb_shrimp","qty":1}]}]`
	if _, err := db.SQL.Exec(`INSERT INTO kv(k,v) VALUES('bundle_defs',?)`, raw); err != nil {
		t.Fatal(err)
	}
	if body, ok := callCopperLakeBuyout(srv, uid, 3, 8990); !ok || len(body) == 0 {
		t.Fatal("覆盖档购买应回档案")
	}
	if got := bundleTestItemCount(t, db, uid); got != 1 {
		t.Fatalf("同键 kv 应覆盖内置清单: got=%d want=1", got)
	}
	if got := bundleTestItemQty(t, db, uid, "fb_shrimp"); got != 30 {
		t.Fatalf("覆盖条目应按定义单位量发放: got=%d want=30", got)
	}
	if got := bundleTestTierRows(t, db, uid, "picker_10250_cm98ml"); got != 0 {
		t.Fatalf("覆盖后不应再发内置竿: %d", got)
	}
}
