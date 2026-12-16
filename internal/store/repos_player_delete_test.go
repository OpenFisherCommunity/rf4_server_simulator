package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func openPlayerDeleteTestDB(t *testing.T) *DB {
	t.Helper()
	return openMigratedTestDB(t)
}

func mustExec(t *testing.T, db *DB, query string, args ...any) {
	t.Helper()
	if _, err := db.SQL.Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

func countRows(t *testing.T, db *DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := db.SQL.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// TestDeletePlayerProfileClearsPlayerTables 用真实 SQLite 覆盖直接表、间接表、
// 共享表的删除/保留语义。目标玩家与另一个玩家同时存在，用来证明没有误删。
func TestDeletePlayerProfileClearsPlayerTables(t *testing.T) {
	db := openPlayerDeleteTestDB(t)
	ctx := context.Background()
	const (
		uid  = int64(1001)
		peer = int64(1002)
	)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureProfile(ctx, peer); err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `UPDATE profile SET name='Alice' WHERE uid=?`, uid)
	mustExec(t, db, `UPDATE profile SET name='Bob' WHERE uid=?`, peer)

	const (
		aliceItem = "alice-item-1"
		bobItem   = "bob-item-1"
		aliceRig  = "alice-rig-1"
		bobRig    = "bob-rig-1"
		alicePod  = "alice-pod-1"
		bobPod    = "bob-pod-1"
		aliceFish = "alice-fish-1"
		bobFish   = "bob-fish-1"
	)
	rows := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO item(guid,uid,item_id,container) VALUES(?,?,?,'backpack')`, []any{aliceItem, uid, "rod_1"}},
		{`INSERT INTO item(guid,uid,item_id,container) VALUES(?,?,?,'backpack')`, []any{bobItem, peer, "rod_1"}},
		{`INSERT INTO lure_state(guid,uid,active_ordinal) VALUES(?,?,?)`, []any{"lure-alice", uid, 0}},
		{`INSERT INTO lure_state(guid,uid,active_ordinal) VALUES(?,?,?)`, []any{"lure-bob", peer, 0}},
		{`INSERT INTO container_slot(uid,container,slot,guid) VALUES(?,0,0,?)`, []any{uid, aliceItem}},
		{`INSERT INTO container_slot(uid,container,slot,guid) VALUES(?,0,0,?)`, []any{peer, bobItem}},
		{`INSERT INTO owned_items(guid,uid,item_id,price,ts) VALUES(?,?,?,?,?)`, []any{"owned-alice", uid, "rod_1", 100, 1.0}},
		{`INSERT INTO owned_items(guid,uid,item_id,price,ts) VALUES(?,?,?,?,?)`, []any{"owned-bob", peer, "rod_1", 100, 1.0}},
		{`INSERT INTO rig(guid,uid,rig_type,name,created_ts) VALUES(?,?,?,?,?)`, []any{aliceRig, uid, 1, "alice", 1.0}},
		{`INSERT INTO rig(guid,uid,rig_type,name,created_ts) VALUES(?,?,?,?,?)`, []any{bobRig, peer, 1, "bob", 1.0}},
		{`INSERT INTO rig_component(rig_guid,slot,ordinal,guid) VALUES(?,?,?,?)`, []any{aliceRig, 0, 0, aliceItem}},
		{`INSERT INTO rig_component(rig_guid,slot,ordinal,guid) VALUES(?,?,?,?)`, []any{bobRig, 0, 0, bobItem}},
		{`INSERT INTO rod_pod_setting(guid,uid,position,updated_ts) VALUES(?,?,?,?)`, []any{alicePod, uid, 0, 1.0}},
		{`INSERT INTO rod_pod_setting(guid,uid,position,updated_ts) VALUES(?,?,?,?)`, []any{bobPod, peer, 0, 1.0}},
		{`INSERT INTO rod_pod_alarm(guid,slot,updated_ts) VALUES(?,?,?)`, []any{alicePod, 0, 1.0}},
		{`INSERT INTO rod_pod_alarm(guid,slot,updated_ts) VALUES(?,?,?)`, []any{bobPod, 0, 1.0}},
		{`INSERT INTO rod_setting(guid,key,value,updated_ts) VALUES(?,?,?,?)`, []any{aliceItem, "reel_drag_setting", "3", 1.0}},
		{`INSERT INTO rod_setting(guid,key,value,updated_ts) VALUES(?,?,?,?)`, []any{bobItem, "reel_drag_setting", "3", 1.0}},
		{`INSERT INTO txn(uid,ts,kind,silver_delta) VALUES(?,?,?,?)`, []any{uid, 1.0, "buy", -10}},
		{`INSERT INTO txn(uid,ts,kind,silver_delta) VALUES(?,?,?,?)`, []any{peer, 1.0, "buy", -10}},
		{`INSERT INTO mail(uid,sender,kind,text,created_ts) VALUES(?,0,0,?,?)`, []any{uid, "alice", 1.0}},
		{`INSERT INTO mail(uid,sender,kind,text,created_ts) VALUES(?,0,0,?,?)`, []any{peer, "bob", 1.0}},
		{`INSERT INTO keepnet_items(echo_guid,uid,species,name_zh,weight_g,ts) VALUES(?,?,?,?,?,?)`, []any{aliceFish, uid, "perch", "河鲈", 300, 1.0}},
		{`INSERT INTO keepnet_items(echo_guid,uid,species,name_zh,weight_g,ts) VALUES(?,?,?,?,?,?)`, []any{bobFish, peer, "perch", "河鲈", 300, 1.0}},
		{`INSERT INTO skill(uid,skill_id,points) VALUES(?,?,?)`, []any{uid, 1, 10.0}},
		{`INSERT INTO skill(uid,skill_id,points) VALUES(?,?,?)`, []any{peer, 1, 10.0}},
		{`INSERT INTO skill_node(uid,node_id,level) VALUES(?,?,?)`, []any{uid, 1, 1}},
		{`INSERT INTO skill_node(uid,node_id,level) VALUES(?,?,?)`, []any{peer, 1, 1}},
		{`INSERT INTO player_counters(uid,key,value) VALUES(?,?,?)`, []any{uid, "casts", 5}},
		{`INSERT INTO player_counters(uid,key,value) VALUES(?,?,?)`, []any{peer, "casts", 5}},
		{`INSERT INTO player_achievements(uid,ach_id) VALUES(?,?)`, []any{uid, 1}},
		{`INSERT INTO player_achievements(uid,ach_id) VALUES(?,?)`, []any{peer, 1}},
		{`INSERT INTO player_qualifications(uid,rule_id) VALUES(?,?)`, []any{uid, 1}},
		{`INSERT INTO player_qualifications(uid,rule_id) VALUES(?,?)`, []any{peer, 1}},
		{`INSERT INTO device(uid,fp_id) VALUES(?,?)`, []any{uid, "alice-fp"}},
		{`INSERT INTO device(uid,fp_id) VALUES(?,?)`, []any{peer, "bob-fp"}},
		{`INSERT INTO catch_log(ts,loc,spot,fish_key,source,weight_g,uid) VALUES(?,?,?,?,?,?,?)`, []any{1.0, "loc", 1, "perch", "alice", 300, uid}},
		{`INSERT INTO catch_log(ts,loc,spot,fish_key,source,weight_g,uid) VALUES(?,?,?,?,?,?,?)`, []any{1.0, "loc", 1, "perch", "bob", 300, peer}},
		{`INSERT INTO catch_seen(uid,loc_level,fish_key,best_grade,first_ts) VALUES(?,?,?,?,?)`, []any{uid, "loc", "perch", 2, 1.0}},
		{`INSERT INTO catch_seen(uid,loc_level,fish_key,best_grade,first_ts) VALUES(?,?,?,?,?)`, []any{peer, "loc", "perch", 2, 1.0}},
		{`INSERT INTO place_access(uid,place,kind,ts) VALUES(?,?,?,?)`, []any{uid, "lake", "buyout", 1.0}},
		{`INSERT INTO place_access(uid,place,kind,ts) VALUES(?,?,?,?)`, []any{peer, "lake", "buyout", 1.0}},
		{`INSERT INTO fishing_state(uid,rod_guid) VALUES(?,?)`, []any{uid, aliceItem}},
		{`INSERT INTO fishing_state(uid,rod_guid) VALUES(?,?)`, []any{peer, bobItem}},
		{`INSERT INTO item_damage_log(uid,item_guid,event,created_ts) VALUES(?,?,?,?)`, []any{uid, aliceItem, "wear", 1.0}},
		{`INSERT INTO item_damage_log(uid,item_guid,event,created_ts) VALUES(?,?,?,?)`, []any{peer, bobItem, "wear", 1.0}},
		{`INSERT INTO membership_order(uid,request_id,plan_id,charged_gold,expires_at,created_ts) VALUES(?,?,?,?,?,?)`, []any{uid, "req-a", "plan", 10, 2.0, 1.0}},
		{`INSERT INTO membership_order(uid,request_id,plan_id,charged_gold,expires_at,created_ts) VALUES(?,?,?,?,?,?)`, []any{peer, "req-b", "plan", 10, 2.0, 1.0}},
		{`INSERT INTO reel_performance(reel_guid,uid,updated_ts) VALUES(?,?,?)`, []any{"reel-a", uid, 1.0}},
		{`INSERT INTO reel_performance(reel_guid,uid,updated_ts) VALUES(?,?,?)`, []any{"reel-b", peer, 1.0}},
		{`INSERT INTO cafe_order_completion(uid,order_id,reward_cents,fish_guids_json,completed_at) VALUES(?,?,?,?,?)`, []any{uid, "order-a", 10, "[]", 1.0}},
		{`INSERT INTO cafe_order_completion(uid,order_id,reward_cents,fish_guids_json,completed_at) VALUES(?,?,?,?,?)`, []any{peer, "order-b", 10, "[]", 1.0}},
		{`INSERT INTO player_condition(uid) VALUES(?)`, []any{uid}},
		{`INSERT INTO player_condition(uid) VALUES(?)`, []any{peer}},
		{`INSERT INTO campfire_state(uid,duration_min,expires_ft,updated_ts) VALUES(?,?,?,?)`, []any{uid, 10, 20, 1.0}},
		{`INSERT INTO campfire_state(uid,duration_min,expires_ft,updated_ts) VALUES(?,?,?,?)`, []any{peer, 10, 20, 1.0}},
		{`INSERT INTO happy_hour_state(uid,local_day,last_tick) VALUES(?,?,?)`, []any{uid, "2026-12-02", 1}},
		{`INSERT INTO happy_hour_state(uid,local_day,last_tick) VALUES(?,?,?)`, []any{peer, "2026-12-02", 1}},
		{`INSERT INTO drink_bonus_clock(uid,owner,last_tick) VALUES(?,?,?)`, []any{uid, "alice", 1}},
		{`INSERT INTO drink_bonus_clock(uid,owner,last_tick) VALUES(?,?,?)`, []any{peer, "bob", 1}},
		{`INSERT INTO drink_bonus_effect(uid,category,remaining_millis,duration_millis) VALUES(?,?,?,?)`, []any{uid, "wine", 100, 200}},
		{`INSERT INTO drink_bonus_effect(uid,category,remaining_millis,duration_millis) VALUES(?,?,?,?)`, []any{peer, "wine", 100, 200}},
		{`INSERT INTO trip_state(uid,place,remaining_sec,last_consume_ts,updated_ts) VALUES(?,?,?,?,?)`, []any{uid, "lake", 10, 1.0, 1.0}},
		{`INSERT INTO trip_state(uid,place,remaining_sec,last_consume_ts,updated_ts) VALUES(?,?,?,?,?)`, []any{peer, "lake", 10, 1.0, 1.0}},
		{`INSERT INTO trip_grant(uid,place,guid,item_id,recalled,granted_ts) VALUES(?,?,?,?,0,?)`, []any{uid, "lake", "grant-a", "rod_1", 1.0}},
		{`INSERT INTO trip_grant(uid,place,guid,item_id,recalled,granted_ts) VALUES(?,?,?,?,0,?)`, []any{peer, "lake", "grant-b", "rod_1", 1.0}},
		{`INSERT INTO groundbait_deposit(uid,loc,bx,bz,channel,item_id,portions,units_left,hours0,deposit_hour,txn_guid) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, []any{uid, "loc", 0, 0, "ch", "bait", 1, 1, 0, 0, "txn-a"}},
		{`INSERT INTO groundbait_deposit(uid,loc,bx,bz,channel,item_id,portions,units_left,hours0,deposit_hour,txn_guid) VALUES(?,?,?,?,?,?,?,?,?,?,?)`, []any{peer, "loc", 0, 0, "ch", "bait", 1, 1, 0, 0, "txn-b"}},
		{`INSERT INTO groundbait_clock(uid,real_ts,game_hours,updated_ts) VALUES(?,?,?,?)`, []any{uid, 1.0, 1.0, 1.0}},
		{`INSERT INTO groundbait_clock(uid,real_ts,game_hours,updated_ts) VALUES(?,?,?,?)`, []any{peer, 1.0, 1.0, 1.0}},
		{`INSERT INTO groundbait_recipe(instance_guid,mats_json,created_ts) VALUES(?,?,?)`, []any{aliceItem, `["corn"]`, 1.0}},
		{`INSERT INTO fish_hunt_state(uid,loc,spot) VALUES(?,?,?)`, []any{uid, "loc", 1}},
		{`INSERT INTO fish_hunt_state(uid,loc,spot) VALUES(?,?,?)`, []any{peer, "loc", 1}},
		{`INSERT INTO craft_template(uid,guid,recipe_id,name,created_ts,updated_ts) VALUES(?,?,?,?,?,?)`, []any{uid, "tpl-a", 1, "alice", 1.0, 1.0}},
		{`INSERT INTO craft_template(uid,guid,recipe_id,name,created_ts,updated_ts) VALUES(?,?,?,?,?,?)`, []any{peer, "tpl-b", 1, "bob", 1.0, 1.0}},
	}
	for _, row := range rows {
		mustExec(t, db, row.query, row.args...)
	}

	// 竞赛：Alice 创建一场，Bob 创建一场并把 Alice 拉进去。
	mustExec(t, db, `INSERT INTO competition(id,name,state,owner,created_ts) VALUES(?,?,?,?,?)`, "comp-a", "Alice Cup", 1, uid, 1.0)
	mustExec(t, db, `INSERT INTO competition(id,name,state,owner,created_ts) VALUES(?,?,?,?,?)`, "comp-b", "Bob Cup", 1, peer, 1.0)
	mustExec(t, db, `INSERT INTO competition_member(comp_id,uid,team) VALUES(?,?,?)`, "comp-a", uid, 0)
	mustExec(t, db, `INSERT INTO competition_member(comp_id,uid,team) VALUES(?,?,?)`, "comp-a", peer, 0)
	mustExec(t, db, `INSERT INTO competition_member(comp_id,uid,team) VALUES(?,?,?)`, "comp-b", uid, 0)
	mustExec(t, db, `INSERT INTO competition_member(comp_id,uid,team) VALUES(?,?,?)`, "comp-b", peer, 0)
	mustExec(t, db, `INSERT INTO competition_result(comp_id,uid,rank,updated_ts) VALUES(?,?,?,?)`, "comp-a", uid, 1, 1.0)
	mustExec(t, db, `INSERT INTO competition_result(comp_id,uid,rank,updated_ts) VALUES(?,?,?,?)`, "comp-a", peer, 2, 1.0)
	mustExec(t, db, `INSERT INTO competition_result(comp_id,uid,rank,updated_ts) VALUES(?,?,?,?)`, "comp-b", uid, 1, 1.0)

	mustExec(t, db, `INSERT INTO named_fish(fish_id,species,name,owner,catches) VALUES(?,?,?,?,?)`, "fish-a", "perch", "Old One", "Alice", 1)
	mustExec(t, db, `INSERT INTO named_fish(fish_id,species,name,owner,catches) VALUES(?,?,?,?,?)`, "fish-b", "perch", "Bob Fish", "Bob", 1)

	// 挂单：Alice 的 open 挂单必须先删，否则 keepnet_items 删除触发器会拦截；
	// Bob 的 filled 挂单只把 Alice 的 buyer_uid 清空。
	mustExec(t, db, `INSERT INTO market_offer(offer_id,fish_guid,seller_uid,price_cents,status,buyer_uid,created_ts,updated_ts)
		VALUES(?,?,?,?,?,?,?,?)`, "offer-a", aliceFish, uid, 100, "open", nil, 1.0, 1.0)
	mustExec(t, db, `INSERT INTO market_offer(offer_id,fish_guid,seller_uid,price_cents,status,buyer_uid,created_ts,updated_ts)
		VALUES(?,?,?,?,?,?,?,?)`, "offer-b", bobFish, peer, 100, "filled", uid, 1.0, 1.0)

	// 网关凭据与重连快照。
	mustExec(t, db, `INSERT INTO gw_token(token,info_json,expires) VALUES(?,?,?)`, "token-a", `{"userid":1001}`, 9999999999.0)
	mustExec(t, db, `INSERT INTO gw_token(token,info_json,expires) VALUES(?,?,?)`, "token-b", `{"userid":1002}`, 9999999999.0)
	mustExec(t, db, `INSERT INTO gw_handoff(token,state_json,saved_at) VALUES(?,?,?)`, "token-a", `{}`, 1.0)
	mustExec(t, db, `INSERT INTO gw_handoff(token,state_json,saved_at) VALUES(?,?,?)`, "token-b", `{}`, 1.0)

	// 玩家级 KV 与全局键。
	mustExec(t, db, `INSERT INTO kv(k,v) VALUES(?,?)`, "skill_bonus:1001", "5")
	mustExec(t, db, `INSERT INTO kv(k,v) VALUES(?,?)`, "catch-settlement:1001:fish-a", "{}")
	mustExec(t, db, `INSERT INTO kv(k,v) VALUES(?,?)`, "shortcut-aliases:1001", "{}")
	mustExec(t, db, `INSERT INTO kv(k,v) VALUES(?,?)`, "skill_bonus:1002", "5")
	mustExec(t, db, `INSERT INTO kv(k,v) VALUES(?,?)`, "userid_seq", "1002")

	// 待执行的玩家指令也要随档案清理，避免删除后又被队列写回。
	mustExec(t, db, `INSERT INTO admin_queue(payload,created_ts) VALUES(?,?)`, `{"op":"grant_item","uid":1001}`, 1.0)
	mustExec(t, db, `INSERT INTO admin_queue(payload,created_ts) VALUES(?,?)`, `{"op":"grant_item","uid":1002}`, 1.0)

	// 旧 token 的回执行按 token_hash 关联玩家，删除档案时要一并清掉。
	mustExec(t, db, `INSERT INTO request_receipts(token_hash,main,sub,call_id,body_sha256,expect_response,status,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, sha256Hex("token-a"), 1, 2, 9, sha256Hex("body-a"), 0, "completed", 1.0, 1.0)
	mustExec(t, db, `INSERT INTO request_receipts(token_hash,main,sub,call_id,body_sha256,expect_response,status,created_at,updated_at)
		VALUES(?,?,?,?,?,?,?,?,?)`, sha256Hex("token-b"), 1, 2, 9, sha256Hex("body-b"), 0, "completed", 1.0, 1.0)

	// 全服共享的咖啡馆订单菜单必须保留。
	mustExec(t, db, `INSERT INTO cafe_order(order_id,scene,level_key,batch_start,period_seconds,ordinal,species,min_weight_g,quantity,reward_cents,offer_size,expires_at,pricing_version)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, "cafe-shared", "lake", "loc", 1.0, 60, 1, "perch", 100, 1, 10, 1, 2.0, 1)
	mustExec(t, db, `INSERT INTO audit_log(admin,action,target,detail,ts) VALUES(?,?,?,?,?)`, "admin", "login", "", "", 1.0)

	deleted, err := db.DeletePlayerProfile(ctx, uid)
	if err != nil {
		t.Fatal(err)
	}
	if deleted == 0 {
		t.Fatal("删除行数为 0")
	}

	// 直接表：目标玩家归零，对照玩家保留。
	for _, table := range playerDeleteDirectTables {
		if n := countRows(t, db, `SELECT COUNT(*) FROM `+table+` WHERE uid=?`, uid); n != 0 {
			t.Errorf("%s 仍有 %d 行目标玩家数据", table, n)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM `+table+` WHERE uid=?`, peer); n == 0 {
			t.Errorf("%s 误删了对照玩家数据", table)
		}
	}

	// 旧 token 的回执行随档案清理，对照玩家保留。
	if n := countRows(t, db, `SELECT COUNT(*) FROM request_receipts WHERE token_hash=?`, sha256Hex("token-a")); n != 0 {
		t.Errorf("request_receipts 仍残留目标玩家回执 %d 行", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM request_receipts WHERE token_hash=?`, sha256Hex("token-b")); n != 1 {
		t.Errorf("request_receipts 误删对照玩家回执")
	}

	// 间接表。
	for _, spec := range []struct {
		table string
		query string
	}{
		{"rig_component", `SELECT COUNT(*) FROM rig_component WHERE rig_guid=?`},
		{"rod_setting", `SELECT COUNT(*) FROM rod_setting WHERE guid=?`},
	} {
		if n := countRows(t, db, spec.query, map[string]string{"rig_component": aliceRig, "rod_setting": aliceItem}[spec.table]); n != 0 {
			t.Errorf("%s 仍有目标玩家数据", spec.table)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM rod_pod_alarm WHERE guid=?`, alicePod); n != 0 {
		t.Errorf("rod_pod_alarm 仍有目标玩家数据")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM groundbait_recipe WHERE instance_guid=?`, aliceItem); n != 0 {
		t.Errorf("groundbait_recipe 仍有目标玩家数据")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM rig_component WHERE rig_guid=?`, bobRig); n != 1 {
		t.Errorf("误删对照玩家 rig_component")
	}

	// 共享数据语义。
	if n := countRows(t, db, `SELECT COUNT(*) FROM market_offer WHERE offer_id='offer-a'`); n != 0 {
		t.Errorf("目标玩家的挂单未删除")
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM market_offer WHERE offer_id='offer-b' AND buyer_uid IS NULL`); got != 1 {
		t.Errorf("买家身份未清空")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM competition WHERE id='comp-a'`); n != 0 {
		t.Errorf("目标玩家创建的竞赛未删除")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM competition_member WHERE comp_id='comp-b' AND uid=?`, uid); n != 0 {
		t.Errorf("目标玩家在他人竞赛中的成员行未删除")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM competition_member WHERE comp_id='comp-b' AND uid=?`, peer); n != 1 {
		t.Errorf("误删对照玩家的竞赛成员行")
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM named_fish WHERE fish_id='fish-a' AND owner=''`); got != 1 {
		t.Errorf("命名鱼 owner 未清空")
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM named_fish WHERE fish_id='fish-b' AND owner='Bob'`); got != 1 {
		t.Errorf("误改对照玩家的命名鱼")
	}

	// 网关凭据与 KV。
	if n := countRows(t, db, `SELECT COUNT(*) FROM gw_token WHERE token='token-a'`); n != 0 {
		t.Errorf("目标玩家的 gw_token 未删除")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM gw_handoff WHERE token='token-a'`); n != 0 {
		t.Errorf("目标玩家的 gw_handoff 未删除")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM gw_token WHERE token='token-b'`); n != 1 {
		t.Errorf("误删对照玩家的 gw_token")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM kv WHERE k LIKE '%:1001' OR k LIKE '%:1001:%'`); n != 0 {
		t.Errorf("目标玩家的 KV 未清空")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM kv WHERE k='skill_bonus:1002'`); n != 1 {
		t.Errorf("误删对照玩家的 KV")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM kv WHERE k='userid_seq'`); n != 1 {
		t.Errorf("误删全局 userid_seq")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM admin_queue WHERE payload LIKE '%"uid":1001%'`); n != 0 {
		t.Errorf("目标玩家的待执行指令未清理")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM admin_queue WHERE payload LIKE '%"uid":1002%'`); n != 1 {
		t.Errorf("误删对照玩家的待执行指令")
	}

	// 档案与保留表。
	if n := countRows(t, db, `SELECT COUNT(*) FROM profile WHERE uid=?`, uid); n != 0 {
		t.Errorf("profile 未删除")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM profile WHERE uid=?`, peer); n != 1 {
		t.Errorf("误删对照玩家 profile")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM cafe_order WHERE order_id='cafe-shared'`); n != 1 {
		t.Errorf("全服咖啡馆订单被误删")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM audit_log`); n != 1 {
		t.Errorf("审计日志被误删")
	}

	if _, err := db.DeletePlayerProfile(ctx, uid); err != ErrPlayerNotFound {
		t.Fatalf("重复删除应返回 ErrPlayerNotFound，实得 %v", err)
	}
}

// TestDeletePlayerProfileKeepsNamedFishWhenNameDuplicated 同名角色无法判定世界纪录归属，
// 删除其中一人时不能按名字清空 owner，否则会误伤另一人的记录。
func TestDeletePlayerProfileKeepsNamedFishWhenNameDuplicated(t *testing.T) {
	db := openPlayerDeleteTestDB(t)
	ctx := context.Background()
	for _, uid := range []int64{2001, 2002} {
		if _, err := db.EnsureProfile(ctx, uid); err != nil {
			t.Fatal(err)
		}
		mustExec(t, db, `UPDATE profile SET name='Same' WHERE uid=?`, uid)
	}
	mustExec(t, db, `INSERT INTO named_fish(fish_id,species,name,owner,catches) VALUES(?,?,?,?,?)`, "fish-same", "perch", "Same Fish", "Same", 1)
	if _, err := db.DeletePlayerProfile(ctx, 2001); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, db, `SELECT COUNT(*) FROM named_fish WHERE fish_id='fish-same' AND owner='Same'`); got != 1 {
		t.Fatalf("同名角色的世界纪录 owner 被误清空")
	}
}

// TestPlayerDeleteCoversPlayerTables 确保 PlayerTables 新增表时不会漏进删除清单。
func TestPlayerDeleteCoversPlayerTables(t *testing.T) {
	covered := map[string]bool{"profile": true}
	for _, table := range playerDeleteDirectTables {
		covered[table] = true
	}
	for _, spec := range playerDeleteIndirectTables {
		covered[spec.table] = true
	}
	for _, table := range playerDeleteRetainedTables {
		covered[table] = true
	}
	for _, table := range []string{"keepnet_items", "competition_member", "competition_result", "competition", "named_fish"} {
		covered[table] = true
	}
	for _, table := range PlayerTables {
		if !covered[table] {
			t.Errorf("PlayerTables 中的 %s 没有登记到玩家档案删除逻辑", table)
		}
	}
}

// TestDeletePlayerProfileTombstoneBlocksInFlightRecreate 锁住删除墓碑：
// 删除后墓碑存在，在途请求的 ensureProfileTx / 位置回写路径必须被拒绝；
// 只有重新登录走 EnsureProfile 才能清墓碑并建全新档案。
func TestDeletePlayerProfileTombstoneBlocksInFlightRecreate(t *testing.T) {
	db := openPlayerDeleteTestDB(t)
	ctx := context.Background()
	const uid = int64(3001)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DeletePlayerProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM kv WHERE k=?`, PlayerDeletedKey(uid)); n != 1 {
		t.Fatalf("删除后应留下 1 条墓碑，实得 %d", n)
	}
	if err := db.SetPlayerLocation(ctx, uid, "level_deleted", "", 0); !errors.Is(err, ErrPlayerDeleted) {
		t.Fatalf("墓碑存在时位置回写应被拒绝，实得 %v", err)
	}
	if _, err := db.EnsureProfile(ctx, uid); !errors.Is(err, ErrPlayerDeleted) {
		t.Fatalf("墓碑存在时普通 EnsureProfile 应拒绝重建，实得 %v", err)
	}

	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ensureMarketOfferProfileTx(ctx, tx, uid); !errors.Is(err, ErrPlayerDeleted) {
		_ = tx.Rollback()
		t.Fatalf("墓碑存在时在途市场请求应被拒绝，实得 %v", err)
	}
	_ = tx.Rollback()

	if _, err := db.EnsureLoginProfile(ctx, uid); err != nil {
		t.Fatalf("重新登录建号失败: %v", err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM kv WHERE k=?`, PlayerDeletedKey(uid)); n != 0 {
		t.Fatalf("重新登录后墓碑未清除，实得 %d", n)
	}
	if _, err := db.GetProfile(ctx, uid); err != nil {
		t.Fatalf("重新登录后档案不存在: %v", err)
	}
}

// TestWritePlayerDeleteDoneAuditPerAcceptedRequest 锁住完成态审计的去重维度：
// 每个受理的 delete_player 最多一条 delete_player_done；同一 UID 再次受理
// （删除后重登再删）必须能留下第二条，不能按 target 永久去重。
func TestWritePlayerDeleteDoneAuditPerAcceptedRequest(t *testing.T) {
	db := openPlayerDeleteTestDB(t)
	ctx := context.Background()
	const target = "3002"
	for i := 0; i < 2; i++ {
		if err := db.AuditLogWrite(ctx, "admin", "delete_player", target, "player"); err != nil {
			t.Fatal(err)
		}
		if err := db.WritePlayerDeleteDoneAudit(ctx, "admin", target, "player"); err != nil {
			t.Fatal(err)
		}
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM audit_log WHERE action='delete_player_done' AND target=?`, target); n != 2 {
		t.Fatalf("两次受理应留下两条完成审计，实得 %d", n)
	}
	if err := db.WritePlayerDeleteDoneAudit(ctx, "admin", target, "player"); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM audit_log WHERE action='delete_player_done' AND target=?`, target); n != 2 {
		t.Fatalf("完成审计不得多于受理数，实得 %d", n)
	}
}

// TestWritePlayerDeleteDoneAuditWaitsForConcurrentWriter 锁住完成审计的「先取写锁」：
// 另一个连接持有写事务时，审计写入必须先等锁再读计数，而不是读快照后升级（517）。
func TestWritePlayerDeleteDoneAuditWaitsForConcurrentWriter(t *testing.T) {
	db := openMigratedTestDB(t)
	other, err := Open(db.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	const target = "3004"
	if err := db.AuditLogWrite(ctx, "admin", "delete_player", target, "player"); err != nil {
		t.Fatal(err)
	}

	tx, err := other.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE audit_log SET ts=ts`); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- db.WritePlayerDeleteDoneAudit(ctx, "admin", target, "player")
	}()
	// 给审计写入足够时间先撞上 other 的写锁。
	time.Sleep(100 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case derr := <-done:
		if derr != nil {
			t.Fatalf("并发写锁释放后审计写入应成功，实得 %v", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("审计写入未在并发写锁释放后完成")
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM audit_log WHERE action='delete_player_done' AND target=?`, target); n != 1 {
		t.Fatalf("完成审计应有 1 条，实得 %d", n)
	}
}

// TestDeletePlayerProfileWaitsForConcurrentWriter 锁住「先取写锁」：
// 另一个连接持有写事务时，删除必须先等锁而不是读快照后升级（后者会 517）。
func TestDeletePlayerProfileWaitsForConcurrentWriter(t *testing.T) {
	db := openMigratedTestDB(t)
	other, err := Open(db.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	ctx := context.Background()
	const uid = int64(3003)
	if _, err := db.EnsureProfile(ctx, uid); err != nil {
		t.Fatal(err)
	}

	tx, err := other.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE profile SET name='peer' WHERE uid=?`, uid); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, derr := db.DeletePlayerProfile(ctx, uid)
		done <- derr
	}()
	// 给删除事务足够时间先撞上 other 的写锁。
	time.Sleep(100 * time.Millisecond)
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case derr := <-done:
		if derr != nil {
			t.Fatalf("并发写锁释放后删除应成功，实得 %v", derr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("删除事务未在并发写锁释放后完成")
	}
	if _, err := db.GetProfile(ctx, uid); err == nil {
		t.Fatal("档案应已删除")
	}
}
