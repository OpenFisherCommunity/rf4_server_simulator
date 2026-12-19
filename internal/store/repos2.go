package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"time"
)

// ---- 技能 ----

// maxSkillPoints 是单个技能大类的熟练度上限。
const maxSkillPoints = 100.0

// QuantizeSkillPoints 把熟练度对齐到 0.1 显示格。官服增量只有 0.1/0.2，
// 客户端 UI 也按 0.1 渲染；浮点累加（SQLite REAL / Go float64）会攒出
// 99.99999999999996 这类尾差——显示为 100% 却仍小于上限，钳位后产生
// 3.6e-14 的正残渣增量，客户端渲染出「+0 = 100%」技能行（2026-11-11 实测）。
//
// 档位熟练度倍数 skill_grade_mult_* 会让增量离开 0.1 网格：例如 1.5×0.1=0.15
// 会被这里进位成 0.2，管理端文案已建议改用 1/2/4/8 这类整数倍。
// profCap 减去量化后的旧值仍是 0.1 的整数倍，钳位路径不会越界；
// 若以后改成截断（math.Floor），需要重新评估显示语义和现有倍数配置。
func QuantizeSkillPoints(v float64) float64 {
	return math.Round(v*10) / 10
}

// ListSkills 取玩家技能熟练度。
func (d *DB) ListSkills(ctx context.Context, uid int64) (map[int64]float64, error) {
	rows, err := d.SQL.QueryContext(ctx, `SELECT skill_id, points FROM skill WHERE uid=?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]float64{}
	for rows.Next() {
		var id int64
		var pts float64
		if err := rows.Scan(&id, &pts); err != nil {
			return nil, err
		}
		if pts > maxSkillPoints {
			pts = maxSkillPoints
		}
		out[id] = pts
	}
	return out, rows.Err()
}

// AddSkillPoints 增加熟练度（UPSERT 累加，0.1 显示格量化防浮点尾差）。
func (d *DB) AddSkillPoints(ctx context.Context, uid, skillID int64, delta float64) error {
	return addSkillPoints(ctx, d.SQL, uid, skillID, delta)
}

// GetSkillPointsTx 在事务内读取技能大类熟练度；无记录时返回 0。
func (d *DB) GetSkillPointsTx(ctx context.Context, tx *sql.Tx, uid, skillID int64) (float64, error) {
	pts, err := readSkillPoints(ctx, tx, uid, skillID)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	return pts, err
}

// AddSkillPointsTx 在事务内增加熟练度，供“扣物 + 加熟练度”原子提交使用。
func (d *DB) AddSkillPointsTx(ctx context.Context, tx *sql.Tx, uid, skillID int64, delta float64) error {
	return addSkillPoints(ctx, tx, uid, skillID, delta)
}

func addSkillPoints(ctx context.Context, q dbtx, uid, skillID int64, delta float64) error {
	_, err := q.ExecContext(ctx, `
		INSERT INTO skill(uid, skill_id, points) VALUES(?,?,MIN(ROUND(?*10)/10,?))
		ON CONFLICT (uid, skill_id) DO UPDATE
		SET points = MIN(ROUND((points + excluded.points)*10)/10, ?)`,
		uid, skillID, delta, maxSkillPoints, maxSkillPoints)
	return err
}

// ListSkillNodes 取玩家技能节点等级，并把共享身份投影到组内全部节点。
func (d *DB) ListSkillNodes(ctx context.Context, uid int64) (map[int64]int64, error) {
	out, err := d.listRawSkillNodes(ctx, uid)
	if err != nil {
		return nil, err
	}
	ident, err := d.LoadSkillIdentity(ctx)
	if err != nil {
		return nil, err
	}
	return ident.Project(out), nil
}

func (d *DB) listRawSkillNodes(ctx context.Context, uid int64) (map[int64]int64, error) {
	rows, err := d.SQL.QueryContext(ctx, `SELECT node_id, level FROM skill_node WHERE uid=?`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]int64{}
	for rows.Next() {
		var n, lv int64
		if err := rows.Scan(&n, &lv); err != nil {
			return nil, err
		}
		out[n] = lv
	}
	return out, rows.Err()
}

// ---- 快捷栏 container_slot ----

// Shortcut 快捷栏绑定。
type Shortcut struct {
	Slot int64
	GUID string
}

// ListShortcuts 取绑定（container=0）。
func (d *DB) ListShortcuts(ctx context.Context, uid int64) ([]Shortcut, error) {
	tx, err := d.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	bindings, err := loadShortcutBindings(ctx, tx, uid)
	if err != nil {
		return nil, err
	}
	return sortedShortcuts(bindings), nil
}

// BindShortcut 绑定/解绑（guid 空串=解绑）。
func (d *DB) BindShortcut(ctx context.Context, uid, slot int64, guid string) error {
	return d.withTx(ctx, func(tx *sql.Tx) error {
		bindings, err := loadShortcutBindings(ctx, tx, uid)
		if err != nil {
			return err
		}
		if guid == "" {
			delete(bindings, slot)
		} else {
			bindings[slot] = guid
		}
		return SaveShortcutsTx(ctx, tx, uid, bindings)
	})
}

// ---- 鱼护 keepnet ----

// KeepnetEntry 鱼护条目。
type KeepnetEntry struct {
	EchoGUID  string  `json:"echo_guid"`
	UID       int64   `json:"uid"`
	Species   string  `json:"species"`
	NameZh    string  `json:"name_zh"`
	WeightG   int64   `json:"weight_g"`
	LengthM   float64 `json:"length_m"`
	Cat       int64   `json:"cat"`
	KeepLoc   string  `json:"keep_loc"`
	KeepSpot  int64   `json:"keep_spot"`
	KeepBait  string  `json:"keep_bait"`
	KeepLevel string  `json:"keep_level"`
	TS        float64 `json:"ts"`
	// ModelVariant 这尾鱼在客户端用的 FishFamily 族名（a_salmon_f2 等）；
	// 空=用鱼种默认族。不入库：每次序列化按（鱼种、体重、体长、GUID）重算，
	// 同一尾鱼在任何界面都得到同一个族名。
	ModelVariant string `json:"-"`
	// TackleCat 是钓法大类快照（1=浮钓 2=路亚 3=底钓 11=海钓，0=未知），
	// 入护时随 catch_log 落库，供 321 统计按钓法分族。
	TackleCat int64 `json:"tackle_cat"`
}

// KeepnetList 全量条目（按时间升序）。
func (d *DB) KeepnetList(ctx context.Context, uid int64) ([]*KeepnetEntry, error) {
	return keepnetList(ctx, d.SQL, uid)
}

// KeepnetInsert 入护。
func (d *DB) KeepnetInsert(ctx context.Context, e *KeepnetEntry) error {
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO keepnet_items(echo_guid, uid, species, name_zh, weight_g, length_m, cat,
		                          keep_loc, keep_spot, keep_bait, keep_level, ts)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (echo_guid) DO NOTHING`,
		e.EchoGUID, e.UID, e.Species, e.NameZh, e.WeightG, e.LengthM, e.Cat,
		e.KeepLoc, e.KeepSpot, e.KeepBait, e.KeepLevel, e.TS)
	return err
}

// KeepnetListTx KeepnetList 的事务版：制作扣料需要在同一事务内
// "列出-匹配-消费"鱼护条目时使用（鱼护渔获当制作材料）。
func (d *DB) KeepnetListTx(ctx context.Context, tx *sql.Tx, uid int64) ([]*KeepnetEntry, error) {
	return keepnetList(ctx, tx, uid)
}

func keepnetList(ctx context.Context, q dbtx, uid int64) ([]*KeepnetEntry, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT echo_guid, uid, COALESCE(species,''), COALESCE(name_zh,''), weight_g, length_m,
		       cat, COALESCE(keep_loc,''), COALESCE(keep_spot,0), COALESCE(keep_bait,''),
		       COALESCE(keep_level,''), COALESCE(ts,0)
		FROM keepnet_items WHERE uid=? ORDER BY ts`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*KeepnetEntry
	for rows.Next() {
		e := &KeepnetEntry{}
		if err := rows.Scan(&e.EchoGUID, &e.UID, &e.Species, &e.NameZh, &e.WeightG, &e.LengthM,
			&e.Cat, &e.KeepLoc, &e.KeepSpot, &e.KeepBait, &e.KeepLevel, &e.TS); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// KeepnetGet 按 echo_guid 取。
func (d *DB) KeepnetGet(ctx context.Context, uid int64, echoGUID string) (*KeepnetEntry, error) {
	return keepnetGet(ctx, d.SQL, uid, echoGUID)
}

// KeepnetGetTx KeepnetGet 的事务版：标本制作等需要在同一事务内
// "读取-校验-消费"鱼护条目时使用。
func (d *DB) KeepnetGetTx(ctx context.Context, tx *sql.Tx, uid int64, echoGUID string) (*KeepnetEntry, error) {
	return keepnetGet(ctx, tx, uid, echoGUID)
}

func keepnetGet(ctx context.Context, q dbtx, uid int64, echoGUID string) (*KeepnetEntry, error) {
	row := q.QueryRowContext(ctx, `
		SELECT echo_guid, uid, COALESCE(species,''), COALESCE(name_zh,''), weight_g, length_m,
		       cat, COALESCE(keep_loc,''), COALESCE(keep_spot,0), COALESCE(keep_bait,''),
		       COALESCE(keep_level,''), COALESCE(ts,0)
		FROM keepnet_items WHERE uid=? AND echo_guid=?`, uid, echoGUID)
	e := &KeepnetEntry{}
	err := row.Scan(&e.EchoGUID, &e.UID, &e.Species, &e.NameZh, &e.WeightG, &e.LengthM,
		&e.Cat, &e.KeepLoc, &e.KeepSpot, &e.KeepBait, &e.KeepLevel, &e.TS)
	if err != nil {
		return nil, err
	}
	return e, nil
}

// KeepnetDelete 卖鱼出护。
func (d *DB) KeepnetDelete(ctx context.Context, uid int64, echoGUIDs []string) error {
	if len(echoGUIDs) == 0 {
		return nil
	}
	return d.withTx(ctx, func(tx *sql.Tx) error {
		for _, guid := range echoGUIDs {
			if _, err := d.DeleteKeepnetTx(ctx, tx, uid, guid); err != nil {
				return err
			}
		}
		return nil
	})
}

// ---- 钓获日志 ----

// RareSpeciesCount 统计玩家钓到过 grade≥minGrade（重量稀有/超级稀有）的
// 鱼种数，按 fish_key 去重。面板等级旁星号与 24/19 玩家卡共用该口径
// （客户端两路同落 ifbfdldbana.gebeadddmlp）；统计页 3/2 的逐鱼种条数
// 是另一口径，不经此函数。
//
// catch_log 在 14/4 结算就落库（source='catch'），入护只抬成 'keep'，
// 放生保持 'catch' —— 所以「钓到过」包含放生的鱼，与稀有鱼奖座同步。
func (d *DB) RareSpeciesCount(ctx context.Context, uid, minGrade int64) (int64, error) {
	var n int64
	err := d.SQL.QueryRowContext(ctx,
		`SELECT COUNT(DISTINCT fish_key) FROM catch_log WHERE uid=? AND COALESCE(grade,0)>=?`, uid, minGrade).Scan(&n)
	return n, err
}

// CatchLogMaxWeight 玩家某鱼种历史最大重量。
func (d *DB) CatchLogMaxWeight(ctx context.Context, uid int64, fishKey string) (int64, error) {
	var mw int64
	err := d.SQL.QueryRowContext(ctx, `SELECT COALESCE(MAX(weight_g),0) FROM catch_log WHERE uid=? AND fish_key=?`,
		uid, fishKey).Scan(&mw)
	return mw, err
}

// CatchLogTotals 统计（3/2 用）：总钓获/奖杯/超稀有。
func (d *DB) CatchLogTotals(ctx context.Context, uid int64) (total, trophy, superN int64, err error) {
	err = d.SQL.QueryRowContext(ctx, `
		SELECT COUNT(*),
		       SUM(CASE WHEN grade>=3 THEN 1 ELSE 0 END),
		       SUM(CASE WHEN grade>=4 THEN 1 ELSE 0 END)
		FROM catch_log WHERE uid=? AND source='catch'`, uid).Scan(&total, &trophy, &superN)
	return
}

// ---- 地点买断 ----

// PlaceAccessList 玩家已买断地点（档案 307 f22 与 placeOwned 买断判断同源）。
// 只含 kind='buyout'：房屋走 HouseAccessList 进 f20（客户端据 f20 把已购
// 房屋显示为"进入"），f22 一律渲染成"永久买断"——混入房屋会让仅有房契的
// 玩家在地图上呈现买断态，也污染买断判断与地图免费准入（审查 P2）。
func (d *DB) PlaceAccessList(ctx context.Context, uid int64) ([]string, error) {
	rows, err := d.SQL.QueryContext(ctx, `SELECT place FROM place_access WHERE uid=? AND kind='buyout'`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// HouseAccessList 玩家已拥有房屋（place 存房屋 item_id，档案 307 f20）。
func (d *DB) HouseAccessList(ctx context.Context, uid int64) ([]string, error) {
	rows, err := d.SQL.QueryContext(ctx, `SELECT place FROM place_access WHERE uid=? AND kind='house'`, uid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// PlaceAccessInsert 记录买断。
func (d *DB) PlaceAccessInsert(ctx context.Context, uid int64, place, kind string) error {
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO place_access(uid, place, kind, ts) VALUES(?,?,?,?)
		ON CONFLICT (uid, place, kind) DO NOTHING`,
		uid, place, kind, float64(time.Now().Unix()))
	return err
}

// ---- 物品 CRUD ----

// InsertItem 新增物品行。
func (d *DB) InsertItem(ctx context.Context, it *Item) error {
	if it.Origin == nil {
		return insertItemRow(ctx, d.SQL, it)
	}
	return d.withTx(ctx, func(tx *sql.Tx) error { return InsertItemTx(ctx, tx, it) })
}

// InsertItemTx 先确认物品确实落库，再在同一事务中记录来源。
func InsertItemTx(ctx context.Context, tx *sql.Tx, it *Item) error {
	if err := insertItemRow(ctx, tx, it); err != nil {
		return err
	}
	if it.Origin != nil {
		return it.Origin.Record(ctx, tx, it.GUID, it.ItemID)
	}
	return nil
}

func insertItemRow(ctx context.Context, q SQLExecer, it *Item) error {
	return requireItemWrite(q.ExecContext(ctx, `
		INSERT INTO item(guid, uid, item_id, numeric_id, wire_class, type_id, container, slot,
		                 rig_guid, qty, buy_price, fields_json, created_ts, durability, workmanship)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		it.GUID, it.UID, nullIfEmpty(it.ItemID), it.NumericID, it.WireClass, it.TypeID, it.Container, it.Slot,
		nullIfEmpty(it.RigGUID), it.Qty, it.BuyPrice, it.FieldsJSON, it.CreatedTS, it.Durability, it.Workmanship))
}

// UpdateItemWire 改写实例的 wire 类、类型号、字段快照和数量。
func (d *DB) UpdateItemWire(ctx context.Context, guid, wireClass string, typeID int64, fieldsJSON string, qty int64) error {
	_, err := d.SQL.ExecContext(ctx, `
		UPDATE item SET wire_class=?, type_id=?, fields_json=?, qty=?
		WHERE guid=?`, wireClass, typeID, fieldsJSON, qty, guid)
	return err
}

// UpdateItemFields 更新字段快照/数量/耐久/工艺/装配。
func (d *DB) UpdateItemFields(ctx context.Context, guid string, fieldsJSON string, qty int64, durability, workmanship float64, rigGUID string) error {
	_, err := updateItemFields(ctx, d.SQL, guid, fieldsJSON, qty, durability, workmanship, rigGUID)
	return err
}

// UpdateItemFieldsTx 在事务内更新字段快照、数量、耐久、工艺和装配。
func (d *DB) UpdateItemFieldsTx(ctx context.Context, tx *sql.Tx, guid string, fieldsJSON string, qty int64, durability, workmanship float64, rigGUID string) error {
	return requireItemWrite(updateItemFields(ctx, tx, guid, fieldsJSON, qty, durability, workmanship, rigGUID))
}

func updateItemFields(ctx context.Context, q dbtx, guid string, fieldsJSON string, qty int64, durability, workmanship float64, rigGUID string) (sql.Result, error) {
	return q.ExecContext(ctx, `
		UPDATE item SET fields_json=?, qty=?, durability=?, workmanship=?, rig_guid=?
		WHERE guid=?`, fieldsJSON, qty, durability, workmanship, nullIfEmpty(rigGUID), guid)
}

func requireItemWrite(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("物品写入行数异常: %d", n)
	}
	return nil
}

// DeleteItems 删除物品。
func (d *DB) DeleteItems(ctx context.Context, guid []string) error {
	if len(guid) == 0 {
		return nil
	}
	q, args := placeholders(`DELETE FROM item WHERE guid IN (`, guid, ")")
	_, err := d.SQL.ExecContext(ctx, q, args...)
	return err
}

// CountItemsByContainers 统计某 uid 在指定容器集合的物品数。
func (d *DB) CountItemsByContainers(ctx context.Context, uid int64, containers []string) (int64, error) {
	var n int64
	q, args := placeholders(`SELECT COUNT(*) FROM item WHERE uid=? AND container IN (`, containers, ")")
	err := d.SQL.QueryRowContext(ctx, q, append([]interface{}{uid}, args...)...).Scan(&n)
	return n, err
}

// 列表与快照共用顺序。跨容器整体排序，按原列排序以保留 created_ts 为 NULL 的位置。
func containerSnapshotSQL(columns string, uid int64, containers []string) (string, []any) {
	q, args := placeholders("SELECT "+columns+" FROM item WHERE uid=? AND container IN (", containers, ") ORDER BY slot, created_ts, guid")
	return q, append([]any{uid}, args...)
}

// ItemGUIDsByContainers 指定容器集合的 guid 列表（按 slot/created/guid 排序）。
func (d *DB) ItemGUIDsByContainers(ctx context.Context, uid int64, containers []string) ([]string, error) {
	q, args := containerSnapshotSQL("guid", uid, containers)
	return d.itemGUIDs(ctx, q, args...)
}

// ItemGUIDsByContainerType 只取指定容器和类型的候选，顺序与完整背包一致。
// 调用方可能在逐项处理期间写库，取完 GUID 后释放游标，再按需读取当前实例。
func (d *DB) ItemGUIDsByContainerType(ctx context.Context, uid int64, container string, typeID int64) ([]string, error) {
	return d.itemGUIDs(ctx, `SELECT guid FROM item WHERE uid=? AND container=? AND type_id=?
		ORDER BY slot, created_ts, guid`, uid, container, typeID)
}

func (d *DB) itemGUIDs(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := d.SQL.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var g string
		if err := rows.Scan(&g); err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func scanItemsTolerant(rows *sql.Rows) ([]*Item, error) {
	var out []*Item
	for rows.Next() {
		it := &Item{}
		var guid sql.NullString
		if err := it.scan(rows, &guid); err != nil || !guid.Valid {
			continue
		}
		it.GUID = guid.String
		out = append(out, it)
	}
	return out, rows.Err()
}

// ListSnapshotItems 按 ItemGUIDsByContainers 的顺序返回可读实例和全部 GUID。
// 即使个别实例损坏，调用方仍可使用部分结果，3/31 需要保留损坏行的 GUID。
func (d *DB) ListSnapshotItems(ctx context.Context, uid int64, containers []string) ([]*Item, []string, error) {
	query, args := containerSnapshotSQL(ItemCols, uid, containers)
	return readSnapshotItems(ctx, d.SQL, query, args)
}

// ItemsByGUIDs 按玩家分批获取指定实例，缺失或损坏的行不入表。调用方按请求顺序取用。
func (d *DB) ItemsByGUIDs(ctx context.Context, uid int64, guids []string) (map[string]*Item, error) {
	items := make(map[string]*Item)
	var firstErr error
	// 4/4 每页最多 500 项，另留一个 uid 参数，兼容 999 参数的 SQLite。
	// 一元 + 使 SQLite 不用 uid 索引扫描整份库存，改按 GUID 主键查找。uid 列和参数均为整数。
	for batch := range slices.Chunk(guids, 500) {
		query, args := placeholders("SELECT "+ItemCols+" FROM item WHERE +uid=? AND guid IN (", batch, ")")
		rows, _, err := readSnapshotItems(ctx, d.SQL, query, append([]any{uid}, args...))
		if err != nil && firstErr == nil {
			firstErr = err
		}
		for _, it := range rows {
			items[it.GUID] = it
		}
		if ctx.Err() != nil {
			break
		}
	}
	return items, firstErr
}

// 只在允许部分成功的快照路径跳过坏行。返回前释放单连接，构树还要查定义和装配。
func readSnapshotItems(ctx context.Context, q dbtx, query string, args []any) ([]*Item, []string, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var items []*Item
	var guids []string
	var firstErr error
	for rows.Next() {
		it := &Item{}
		var guid sql.NullString
		err := it.scan(rows, &guid)
		if !guid.Valid {
			if err != nil {
				return items, guids, err
			}
			// 与 GUID 列表查询一致，NULL 主键不能作为客户端标识。
			return nil, nil, errors.New("物品 GUID 为 NULL")
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
		} else {
			it.GUID = guid.String
			items = append(items, it)
		}
		guids = append(guids, guid.String)
	}
	return items, guids, errors.Join(firstErr, rows.Err())
}

// placeholders 生成 "?,?,?" 占位串（SQLite 顺序参数）。
func placeholders(prefix string, vals []string, suffix string) (string, []interface{}) {
	marks := make([]string, len(vals))
	args := make([]interface{}, len(vals))
	for i, v := range vals {
		marks[i] = "?"
		args[i] = v
	}
	return prefix + strings.Join(marks, ",") + suffix, args
}

// ---- 静态定义 ----

// ItemDef 物品定义行。
type ItemDef struct {
	Origin    ItemOrigin `json:"-"`
	NumericID int64
	ItemID    string
	Category  int64
	Kind      string
	Brand     string
	AttrsJSON string
}

// GetItemDef 按 numeric_id 取定义。
func (d *DB) GetItemDef(ctx context.Context, numericID int64) (*ItemDef, error) {
	return LookupItemDef(ctx, d.SQL, numericID)
}

// ItemDefsByNumericIDs 批量读取物品定义。静态库缺失的编号沿用 GetItemDef
// 的当前玩家目录回退，返回 map 中只包含实际命中的定义。
func (d *DB) ItemDefsByNumericIDs(ctx context.Context, numericIDs []int64) (map[int64]*ItemDef, error) {
	out := make(map[int64]*ItemDef, len(numericIDs))
	if len(numericIDs) == 0 {
		return out, nil
	}
	seen := make(map[int64]struct{}, len(numericIDs))
	ids := make([]int64, 0, len(numericIDs))
	for _, id := range numericIDs {
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	scope := catalogScope(ctx)
	for batch := range slices.Chunk(ids, 500) {
		marks := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			marks[i] = "?"
			args[i] = id
		}
		rows, err := d.SQL.QueryContext(ctx, itemDefSelect+"WHERE numeric_id IN ("+strings.Join(marks, ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			def, scanErr := scanItemDef(rows)
			if scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			out[def.NumericID] = def
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if scope.catalog == nil {
			continue
		}
		for _, id := range batch {
			if _, ok := out[id]; ok {
				continue
			}
			def, lookupErr := scope.catalog.ByNumericID(ctx, d.SQL, scope.owner, id)
			if lookupErr == sql.ErrNoRows {
				continue
			}
			if lookupErr != nil {
				return nil, lookupErr
			}
			if def != nil {
				out[id] = def
			}
		}
	}
	return out, nil
}

// ItemDefsByItemIDs 批量按 systemID 读取物品定义，并在当前玩家目录中补齐缺项。
func (d *DB) ItemDefsByItemIDs(ctx context.Context, itemIDs []string) (map[string]*ItemDef, error) {
	out := make(map[string]*ItemDef, len(itemIDs))
	if len(itemIDs) == 0 {
		return out, nil
	}
	seen := make(map[string]struct{}, len(itemIDs))
	ids := make([]string, 0, len(itemIDs))
	for _, id := range itemIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	scope := catalogScope(ctx)
	for batch := range slices.Chunk(ids, 500) {
		marks := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			marks[i] = "?"
			args[i] = id
		}
		rows, err := d.SQL.QueryContext(ctx, itemDefSelect+"WHERE item_id IN ("+strings.Join(marks, ",")+")", args...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			def, scanErr := scanItemDef(rows)
			if scanErr != nil {
				rows.Close()
				return nil, scanErr
			}
			out[def.ItemID] = def
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		if scope.catalog == nil {
			continue
		}
		for _, id := range batch {
			if _, ok := out[id]; ok {
				continue
			}
			def, lookupErr := scope.catalog.ByItemID(ctx, d.SQL, scope.owner, id)
			if lookupErr == sql.ErrNoRows {
				continue
			}
			if lookupErr != nil {
				return nil, lookupErr
			}
			if def != nil {
				out[id] = def
			}
		}
	}
	return out, nil
}

// ItemDefCategories 批量按 numeric_id 取品类（4/22 搏鱼推送热路径专用）。
// 树重建一次查询拿全量，调用方禁止逐对象单查；查询不到的 id 不在返回 map 里。
func (d *DB) ItemDefCategories(ctx context.Context, numericIDs []int64) (map[int64]int64, error) {
	out := make(map[int64]int64, len(numericIDs))
	if len(numericIDs) == 0 {
		return out, nil
	}
	scope := catalogScope(ctx)
	const chunk = 500 // SQLite 变量上限余量
	for start := 0; start < len(numericIDs); start += chunk {
		end := start + chunk
		if end > len(numericIDs) {
			end = len(numericIDs)
		}
		part := numericIDs[start:end]
		marks := make([]string, len(part))
		qargs := make([]interface{}, len(part))
		for i, id := range part {
			marks[i] = "?"
			qargs[i] = id
		}
		rows, err := d.SQL.QueryContext(ctx,
			`SELECT numeric_id, COALESCE(category,0) FROM item_def WHERE numeric_id IN (`+
				strings.Join(marks, ",")+`)`, qargs...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id, cat int64
			if err := rows.Scan(&id, &cat); err != nil {
				if scope.catalog == nil {
					continue // 原版容忍损坏的品类行，扩展不能将读取失败误认成缺项。
				}
				rows.Close()
				return nil, err
			}
			out[id] = cat
		}
		rows.Close()
		if scope.catalog == nil {
			continue
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		var missing []int64
		for _, id := range part {
			if _, ok := out[id]; !ok {
				missing = append(missing, id)
			}
		}
		if len(missing) == 0 {
			continue
		}
		extra, err := scope.catalog.Categories(ctx, d.SQL, scope.owner, missing)
		if err != nil {
			return nil, err
		}
		for _, id := range missing {
			if cat, ok := extra[id]; ok {
				out[id] = cat
			}
		}
	}
	return out, nil
}

// GetItemDefByItemID 按 systemID 取定义。
func (d *DB) GetItemDefByItemID(ctx context.Context, itemID string) (*ItemDef, error) {
	return LookupItemDefByItemID(ctx, d.SQL, itemID)
}

// ListItemDefsByCategory 按品类读取全部物品定义。
// 引线制作需要用普通主线的物理参数匹配对应的前导线定义。
func (d *DB) ListItemDefsByCategory(ctx context.Context, category int64) ([]*ItemDef, error) {
	rows, err := d.SQL.QueryContext(ctx, itemDefSelect+"WHERE category=? ORDER BY numeric_id", category)
	if err != nil {
		return nil, err
	}
	var out []*ItemDef
	for rows.Next() {
		def, err := scanItemDef(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, def)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	scope := catalogScope(ctx)
	if scope.catalog == nil {
		return out, nil
	}
	extra, err := scope.catalog.ListByCategory(ctx, d.SQL, scope.owner, category)
	if err != nil {
		return nil, err
	}
	return append(out, extra...), nil
}

// GetItemByGUID 取单个物品行。
func (d *DB) GetItemByGUID(ctx context.Context, guid string) (*Item, error) {
	return getItemByGUID(ctx, d.SQL, guid)
}

// GetItemByGUIDTx 在事务内读取单个物品行。
func (d *DB) GetItemByGUIDTx(ctx context.Context, tx *sql.Tx, guid string) (*Item, error) {
	return getItemByGUID(ctx, tx, guid)
}

func getItemByGUID(ctx context.Context, q dbtx, guid string) (*Item, error) {
	row := q.QueryRowContext(ctx, `SELECT `+ItemCols+` FROM item WHERE guid=?`, guid)
	return ScanItem(row)
}

// GetItemGUIDByRigSlot 查钓组槽位装的物品 guid（rig_component）。
func (d *DB) GetItemGUIDByRigSlot(ctx context.Context, rigGUID string, slot int64) (string, error) {
	var g string
	err := d.SQL.QueryRowContext(ctx, `
		SELECT COALESCE(guid,'') FROM rig_component
		WHERE rig_guid=? AND slot=? ORDER BY ordinal LIMIT 1`, rigGUID, slot).Scan(&g)
	if err != nil {
		return "", err
	}
	return g, nil
}

// UpsertRig 幂等建档钓组。
func (d *DB) UpsertRig(ctx context.Context, guid string, uid, rigType int64, name, fieldsJSON string) error {
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO rig(guid, uid, rig_type, name, fields_json, created_ts)
		VALUES(?,?,?,?,?,?)
		ON CONFLICT (guid) DO NOTHING`,
		guid, uid, rigType, name, fieldsJSON, float64(time.Now().Unix()))
	return err
}

// UpsertRigComponent 幂等登记组件。
func (d *DB) UpsertRigComponent(ctx context.Context, rigGUID string, slot int64, guid string, extra int64) error {
	return d.UpsertRigComponentAuto(ctx, rigGUID, slot, guid, extra)
}

// ListRigComponents 取钓组组件（按 extra 升序）。
type RigComponent struct {
	Slot    int64
	Ordinal int64
	GUID    string
	Extra   int64
}

func (d *DB) ListRigComponents(ctx context.Context, rigGUID string) ([]*RigComponent, error) {
	return listRigComponents(ctx, d.SQL, rigGUID)
}

// ListRigComponentsTx 用于没有 f5 的容器在换装事务中读取原槽位。
func (d *DB) ListRigComponentsTx(ctx context.Context, tx *sql.Tx, rigGUID string) ([]*RigComponent, error) {
	return listRigComponents(ctx, tx, rigGUID)
}

func listRigComponents(ctx context.Context, q dbtx, rigGUID string) ([]*RigComponent, error) {
	rows, err := q.QueryContext(ctx, `
  SELECT slot, ordinal, COALESCE(guid,''), extra FROM rig_component
		WHERE rig_guid=? ORDER BY extra, slot, ordinal, guid`,
		rigGUID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*RigComponent
	for rows.Next() {
		rc := &RigComponent{}
		if err := rows.Scan(&rc.Slot, &rc.Ordinal, &rc.GUID, &rc.Extra); err != nil {
			return nil, err
		}
		out = append(out, rc)
	}
	return out, rows.Err()
}

// UpsertRodSetting 竿设置持久记录（quivertip/baitmount；17/5 双写之一）。
func (d *DB) UpsertRodSetting(ctx context.Context, rodGUID, key, value string) error {
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO rod_setting(guid, key, value, updated_ts) VALUES(?,?,?,?)
		ON CONFLICT (guid, key) DO UPDATE SET value=?, updated_ts=?`,
		rodGUID, key, value, float64(time.Now().Unix()), value, float64(time.Now().Unix()))
	return err
}

// ---- 商店/价目 ----

// ShopPrice 货架价（分）。
type ShopPrice struct {
	ItemID string
	Silver int64
	Gold   int64
	Stock  int64
}

// ShopItems 返回某店最终生效货架：优先精确门店数据，其次同 kind/品牌，
// 再使用同类代表货架，最后按 store_id 应用后台覆盖。未知店或缺少货架定义时
// 返回空货架，不使用全局价目伪造商品集合。
func (d *DB) ShopItems(ctx context.Context, storeID string) ([]*ShopPrice, error) {
	shelf, err := d.effectiveShopShelf(ctx, storeID)
	if err != nil {
		return nil, err
	}
	return shelf.Effective, nil
}

// ShopItemGet 单 SKU 的最终价格/库存；商品不在该店生效货架时返回 sql.ErrNoRows。
func (d *DB) ShopItemGet(ctx context.Context, storeID, itemID string) (*ShopPrice, error) {
	items, err := d.ShopItems(ctx, storeID)
	if err != nil {
		return nil, err
	}
	itemID = strings.TrimSpace(itemID)
	for _, p := range items {
		if p.ItemID == itemID {
			v := *p
			return &v, nil
		}
	}
	return nil, sql.ErrNoRows
}

// ItemPriceGet 全局价目兜底。
func (d *DB) ItemPriceGet(ctx context.Context, itemID string) (*ShopPrice, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT item_id, silver, gold, stock FROM item_price WHERE item_id=?`, itemID)
	p := &ShopPrice{}
	if err := row.Scan(&p.ItemID, &p.Silver, &p.Gold, &p.Stock); err != nil {
		return nil, err
	}
	return p, nil
}

// CraftIngredientSilverPrice 贩卖机配料的银币单价。
// 先取全部基础货架（shop_item）与后台覆盖价（shop_item_override）的最低
// 非零银价——贩卖机配方（9/1/9/4）没有门店上下文，用全货架最低价保证
// "机器做不会比去店里买贵"；仍无价时（自制窝料的添加槽可选到未上架的
// 成品饵，如 fplt_op_ccp7 只有金币价目）按商店货架补齐同款口径估价：
// 同类同级最贵 → 同类型中位价 → 同品类中位价 → 1000，再按 item_id 稳定
// 上浮 0~10%（与 augmentShopShelf 同公式，同一商品估价恒定）。全链路
// 无价才返回 sql.ErrNoRows，由调用方决定整体失败。
func (d *DB) CraftIngredientSilverPrice(ctx context.Context, itemID string) (int64, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT COALESCE(MIN(s), 0) FROM (
			SELECT silver AS s FROM shop_item WHERE item_id=? AND silver>0
			UNION ALL
			SELECT silver AS s FROM shop_item_override WHERE item_id=? AND silver IS NOT NULL AND silver>0
		)`, itemID, itemID)
	var price int64
	if err := row.Scan(&price); err != nil {
		return 0, err
	}
	if price > 0 {
		return price, nil
	}
	if err := d.loadShopSupplement(ctx); err != nil {
		return 0, err
	}
	m, ok := d.shopSupplement.metas[itemID]
	if !ok {
		return 0, sql.ErrNoRows
	}
	est := d.shopSupplement.seriesMax[shopSeriesKey(m.Kind, m.Name)]
	if est <= 0 {
		est = d.shopSupplement.medianByKind[m.Kind]
	}
	if est <= 0 {
		est = d.shopSupplement.medianByCat[m.Category]
	}
	if est <= 0 {
		est = 1000
	}
	return est + est*int64(stableHash(itemID)%11)/100, nil
}

// ItemPriceFallbackList 价目兜底货架（非空价前 N 件）。
func (d *DB) ItemPriceFallbackList(ctx context.Context, limit int64) ([]*ShopPrice, error) {
	rows, err := d.SQL.QueryContext(ctx, `
		SELECT item_id, silver, gold, stock FROM item_price
		WHERE silver>0 OR gold>0 LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ShopPrice
	for rows.Next() {
		p := &ShopPrice{}
		if err := rows.Scan(&p.ItemID, &p.Silver, &p.Gold, &p.Stock); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---- 被命名鱼 ----

// NamedFish 命名鱼行。
type NamedFish struct {
	FishID  string
	Species string
	Name    string
	Owner   string
	Place   string
	WeightG int64
	LengthM float64
	Grade   int64
	TS      float64
	Catches int64
}

func (d *DB) NamedFishGet(ctx context.Context, fishID string) (*NamedFish, error) {
	row := d.SQL.QueryRowContext(ctx, `
		SELECT fish_id, species, name, COALESCE(owner,''), COALESCE(place,''),
		       COALESCE(weight_g,0), COALESCE(length_m,0), COALESCE(grade,0), COALESCE(ts,0), catches
		FROM named_fish WHERE fish_id=?`, fishID)
	nf := &NamedFish{}
	if err := row.Scan(&nf.FishID, &nf.Species, &nf.Name, &nf.Owner, &nf.Place,
		&nf.WeightG, &nf.LengthM, &nf.Grade, &nf.TS, &nf.Catches); err != nil {
		return nil, err
	}
	return nf, nil
}

// NamedFishInsert 首次命名。并发下只有第一个 INSERT 成功；冲突必须返回错误，
// 不能把 ON CONFLICT DO NOTHING 的 0 行影响误报成命名成功。
func (d *DB) NamedFishInsert(ctx context.Context, nf *NamedFish) error {
	res, err := d.SQL.ExecContext(ctx, `
		INSERT INTO named_fish(fish_id, species, name, owner, place, weight_g, length_m, grade, ts, catches)
		VALUES(?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT (fish_id) DO NOTHING`,
		nf.FishID, nf.Species, nf.Name, nf.Owner, nf.Place, nf.WeightG, nf.LengthM, nf.Grade, nf.TS, nf.Catches)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return fmt.Errorf("named fish %s already exists", nf.FishID)
	}
	return nil
}

// ---- 运行参数 / KV / 队列（跨进程共享）----

// TunableGet / TunableSet 运行参数（管理后台热更）。
func (d *DB) TunableGet(ctx context.Context, key string) (string, bool, error) {
	var v string
	err := d.SQL.QueryRowContext(ctx, `SELECT value FROM tunables WHERE key=?`, key).Scan(&v)
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

const FishDistributionPeriodKey = "fish_distribution_period_real_hours"

// ParseFishDistributionHours 让后台写入和主服读取采用同一套现实小时范围。
func ParseFishDistributionHours(raw string) (float64, bool) {
	h, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	return h, err == nil && h >= 0.5 && h <= 168
}

// FishDistributionPeriodSeconds 把现实小时配置换算成整秒（四舍五入）。
// 走十进制精确运算：0.53375 小时在 float64 里乘 3600 得到 1921.4999999999998，
// 直接 math.Round 会少算一秒，与「折算到最近一秒」的约定不符。
func FishDistributionPeriodSeconds(raw string) (int64, bool) {
	if _, ok := ParseFishDistributionHours(raw); !ok {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(strings.TrimSpace(raw))
	if !ok {
		h, _ := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		return int64(math.Round(h * 3600)), true
	}
	secs := new(big.Rat).Mul(r, big.NewRat(3600, 1))
	whole, rem := new(big.Int).QuoRem(secs.Num(), secs.Denom(), new(big.Int))
	if new(big.Int).Mul(rem, big.NewInt(2)).Cmp(secs.Denom()) >= 0 {
		whole.Add(whole, big.NewInt(1))
	}
	return whole.Int64(), true
}

// 保留各写入路径的 SQL 缩进。技能模式标记的键是字面量，只有六个占位符。
const (
	tunableInsert   = "INSERT INTO tunables(key, value, updated_by, updated_ts) "
	tunableValues   = tunableInsert + "VALUES(?,?,?,?)"
	tunableConflict = "ON CONFLICT (key) DO UPDATE SET value=?, updated_by=?, updated_ts=?"

	tunableSingleSQL    = "\n\t\t" + tunableValues + "\n\t\t" + tunableConflict
	tunableModeSQL      = "\n\t\t\t" + tunableValues + "\n\t\t\t" + tunableConflict
	tunableSkillPctSQL  = "\n\t\t\t\t" + tunableValues + "\n\t\t\t\t" + tunableConflict
	tunableSkillModeSQL = "\n\t\t" + tunableInsert + "VALUES('skill_gain_mode',?,?,?)\n\t\t" + tunableConflict
)

// tunableUpsert 的 key 为 nil 时，键已写在 SQL 中。空字符串仍是合法的绑定值。
func tunableUpsert(ctx context.Context, q dbtx, query string, key *string, value, updatedBy string, insertTS, updateTS float64) error {
	args := []any{nil, value, updatedBy, insertTS, value, updatedBy, updateTS}
	if key == nil {
		args = args[1:]
	} else {
		args[0] = *key
	}
	_, err := q.ExecContext(ctx, query, args...)
	return err
}

// TunableSetTx 将开关与它触发的业务变更一起提交。
func (d *DB) TunableSetTx(ctx context.Context, tx *sql.Tx, key, value, updatedBy string) error {
	return tunableUpsert(ctx, tx, tunableSingleSQL, &key, value, updatedBy,
		float64(time.Now().Unix()), float64(time.Now().Unix()))
}

// TunableSet 写参数。插入和冲突更新分别取时。
func (d *DB) TunableSet(ctx context.Context, key, value, updatedBy string) error {
	return tunableUpsert(ctx, d.SQL, tunableSingleSQL, &key, value, updatedBy,
		float64(time.Now().Unix()), float64(time.Now().Unix()))
}

// SpawnModeSet 原子写入发鱼模式三开关：grade_ratio_enabled、fish_hunt_enabled、
// two_stage_hunt_enabled。三种模式互斥，事务保证不会出现中间态。
func (d *DB) SpawnModeSet(ctx context.Context, mode, updatedBy string) error {
	values := map[string]string{
		"grade_ratio_enabled":    "0",
		"fish_hunt_enabled":      "0",
		"two_stage_hunt_enabled": "0",
	}
	switch mode {
	case "grade_ratio":
		values["grade_ratio_enabled"] = "1"
	case "fish_hunt":
		values["fish_hunt_enabled"] = "1"
	case "two_stage":
		values["two_stage_hunt_enabled"] = "1"
	default:
		return fmt.Errorf("未知发鱼模式: %s", mode)
	}
	now := float64(time.Now().Unix())
	return d.withTx(ctx, func(tx *sql.Tx) error {
		for _, key := range []string{"grade_ratio_enabled", "fish_hunt_enabled", "two_stage_hunt_enabled"} {
			if err := tunableUpsert(ctx, tx, tunableModeSQL, &key, values[key], updatedBy, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// biteModeLegacyKeys 是旧版鱼汛模式的五个开关。
var biteModeLegacyKeys = []string{
	"bite_gate_enabled", "fish_ecology_enabled", "fish_weather_enabled",
	"fish_bait_rules_enabled", "fish_distribution_enabled",
}

// biteModeKeys 是预设统管的全部开关：旧五开关 + 后加的海钓水层影响。
// 与发鱼模式不同，这些开关也可以在鱼群规则条里逐个手调（那是合法的 mixed 状态）。
var biteModeKeys = append(append([]string(nil), biteModeLegacyKeys...), "marine_layer_enabled")

// BiteModeFor 由当前 tunables 推断鱼汛模式：
//   - 六开 = realistic；
//   - 旧五开关全关、且海钓水层未开启 = legacy；
//   - 其余 = mixed（管理员手动改过单个开关）。
//
// 旧库没有 marine_layer_enabled 这一行，读出来是空串。缺失要按“关”处理：
// 五个旧开关全关时仍应显示 legacy，否则升级后整页会错报成「自定义组合」。
func BiteModeFor(t map[string]string) string {
	allOn := true
	for _, key := range biteModeKeys {
		if t[key] != "1" {
			allOn = false
			break
		}
	}
	if allOn {
		return "realistic"
	}
	legacy := true
	for _, key := range biteModeLegacyKeys {
		if t[key] == "1" {
			legacy = false
			break
		}
	}
	if legacy && t["marine_layer_enabled"] != "1" {
		return "legacy"
	}
	return "mixed"
}

var skillGainPctKeys = []string{
	"skill_gain_pct_1", "skill_gain_pct_2", "skill_gain_pct_3", "skill_gain_pct_11",
	"skill_gain_pct_4", "skill_gain_pct_6", "skill_gain_pct_5", "skill_gain_pct_8",
}

// SkillGainModeSet 原子切换技能升级概率模式。
// native=全部 0（原版），fixed100=全部 100，custom 只更新 UI 标记，保留现有逐项值。
func (d *DB) SkillGainModeSet(ctx context.Context, mode, updatedBy string) error {
	pct := ""
	switch mode {
	case "native":
		pct = "0"
	case "fixed100":
		pct = "100"
	case "custom":
	default:
		return fmt.Errorf("未知技能升级概率模式: %s", mode)
	}
	now := float64(time.Now().Unix())
	return d.withTx(ctx, func(tx *sql.Tx) error {
		if pct != "" {
			for _, key := range skillGainPctKeys {
				if err := tunableUpsert(ctx, tx, tunableSkillPctSQL, &key, pct, updatedBy, now, now); err != nil {
					return err
				}
			}
		}
		return tunableUpsert(ctx, tx, tunableSkillModeSQL, nil, mode, updatedBy, now, now)
	})
}

// BiteModeSet 原子切换鱼汛模式：realistic=六开，legacy=六关。
func (d *DB) BiteModeSet(ctx context.Context, mode, updatedBy string) error {
	value := "0"
	switch mode {
	case "realistic":
		value = "1"
	case "legacy":
	default:
		return fmt.Errorf("未知鱼汛模式: %s", mode)
	}
	now := float64(time.Now().Unix())
	return d.withTx(ctx, func(tx *sql.Tx) error {
		for _, key := range biteModeKeys {
			if err := tunableUpsert(ctx, tx, tunableModeSQL, &key, value, updatedBy, now, now); err != nil {
				return err
			}
		}
		return nil
	})
}

// TunableList 全量参数。
func (d *DB) TunableList(ctx context.Context) (map[string]string, error) {
	rows, err := d.SQL.QueryContext(ctx, `SELECT key, value FROM tunables ORDER BY key`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// playSecondsKeyPrefix 是玩家累计在线秒数在 kv 表里的键前缀。
// 用 kv 而不是给 profile 加列：不动表结构、不需要迁移。
const playSecondsKeyPrefix = "play_seconds:"

func playSecondsKey(uid int64) string {
	return playSecondsKeyPrefix + strconv.FormatInt(uid, 10)
}

// AddPlaySecondsKV 原子累加玩家在线秒数（单条 UPSERT，冲突时按整数相加）。
// 会话每约 30 秒与关闭时各调一次，写的是「上次落库到现在」的增量。
func (d *DB) AddPlaySecondsKV(ctx context.Context, uid, secs int64) error {
	if uid == 0 || secs <= 0 {
		return nil
	}
	_, err := d.SQL.ExecContext(ctx, `
		INSERT INTO kv(k, v) VALUES(?, ?)
		ON CONFLICT (k) DO UPDATE SET v = CAST(CAST(v AS INTEGER) + ? AS TEXT)`,
		playSecondsKey(uid), strconv.FormatInt(secs, 10), secs)
	return err
}

// PlaySeconds 读取玩家累计在线秒数；没有记录或解析失败都按 0。
func (d *DB) PlaySeconds(ctx context.Context, uid int64) int64 {
	if d == nil || uid == 0 {
		return 0
	}
	n, _ := d.PlaySecondsChecked(ctx, uid)
	return n
}

// PlaySecondsChecked 用于工坊计时，不能把读库失败当作从零开始。
func (d *DB) PlaySecondsChecked(ctx context.Context, uid int64) (int64, error) {
	v, ok, err := d.KVGet(ctx, playSecondsKey(uid))
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil || !ok {
		return 0, err
	}
	n, perr := strconv.ParseInt(v, 10, 64)
	if perr != nil || n < 0 {
		return 0, fmt.Errorf("无效的累计在线时长: uid=%d", uid)
	}
	return n, nil
}

// AdminCommand 是后台队列与游戏服共用的完整消息格式。
type AdminCommand struct {
	Op                 string        `json:"op"`
	UID                int64         `json:"uid,omitempty"`
	Reason             string        `json:"reason,omitempty"` // kick：断开原因（默认 admin_kick，封禁时为 banned）
	RevokedTokenHashes []string      `json:"revoked_token_hashes,omitempty"`
	Admin              string        `json:"admin,omitempty"`        // delete_profile：受理该请求的管理员，用于完成态审计
	DeleteClaim        string        `json:"delete_claim,omitempty"` // delete_profile：本次领取凭据
	DeleteUntil        int64         `json:"delete_until,omitempty"` // delete_profile：领取租期截止时间（Unix 秒）
	ProfileInstance    string        `json:"profile_instance,omitempty"`
	Attempt            int           `json:"attempt,omitempty"` // delete_profile：执行失败后的重试次数
	ItemID             string        `json:"item_id,omitempty"`
	Qty                int64         `json:"qty,omitempty"`
	Text               string        `json:"text,omitempty"`
	Loc                string        `json:"loc,omitempty"` // 水域定位（缓存失效/管理指令复用）
	Items              []MailItem    `json:"items,omitempty"`
	GUIDs              []string      `json:"guids,omitempty"`
	Keepnet            *KeepnetEntry `json:"keepnet,omitempty"`
	KeepnetGUIDs       []string      `json:"keepnet_guids,omitempty"`
	MailIDs            []string      `json:"mail_ids,omitempty"`    // delete_mail：要删除的邮件 id（十进制字符串或 GUID）
	Species            string        `json:"species,omitempty"`     // arm_fish：鱼种（空=默认池随机）
	WeightG            int64         `json:"weight_g,omitempty"`    // arm_fish：克重（空=默认池范围内）
	Grade              int64         `json:"grade,omitempty"`       // 兼容旧指令；实际档位按结算尺和重量计算。
	Channel            int64         `json:"channel,omitempty"`     // fish_tv_test：聊天推送通道 24..31
	Kind               int64         `json:"kind,omitempty"`        // fish_tv_test：401.f0 消息类型；负值为参数位探测
	KVShape            int64         `json:"kv_shape,omitempty"`    // fish_tv_test：401.f4 模板 KV 形状或外层参数探测编号
	AchID              int64         `json:"ach_id,omitempty"`      // achievement_push_test：成就 id
	NotifyType         int64         `json:"notify_type,omitempty"` // achievement_push_test：2/9 的 306.f0 取值
}

// decodeProfileDelete 要求完整消息可被游戏服解码，且目标与 SQLite 索引一致。
// 即使删档用不到 qty、items 等字段，类型不符仍会导致整条指令解析失败。
func decodeProfileDelete(payload string, uid int64) (AdminCommand, bool) {
	var cmd AdminCommand
	if uid <= 0 || json.Unmarshal([]byte(payload), &cmd) != nil || cmd.Op != "delete_profile" || cmd.UID != uid {
		return AdminCommand{}, false
	}
	return cmd, true
}

// 按读取时的原文核销，避免误删其他进程刚更新的队列行。事务回滚时清理也会回滚。
func discardMalformedDelete(ctx context.Context, db SQLExecer, id int64, payload string) error {
	slog.Warn("发现字段异常的删档指令，尝试核销", "queue_id", id)
	_, err := db.ExecContext(ctx, `DELETE FROM admin_queue WHERE id=? AND payload=?`, id, payload)
	return err
}

// QueuePush 管理指令入队（admin 进程投递）。
func (d *DB) QueuePush(ctx context.Context, payload string) error {
	return queuePush(ctx, d.SQL, payload)
}

// QueuePushTx 在调用方事务里投递管理指令。管理后台把审计行与指令放进同一事务
// 提交：任一写入失败都整笔回滚，避免接口已回成功而指令未入队。
func (d *DB) QueuePushTx(ctx context.Context, tx *sql.Tx, payload string) error {
	return queuePush(ctx, tx, payload)
}

func queuePush(ctx context.Context, q dbtx, payload string) error {
	_, err := q.ExecContext(ctx,
		`INSERT INTO admin_queue(payload, created_ts) VALUES(?,?)`,
		payload, float64(time.Now().Unix()))
	return err
}

// QueuePop 普通指令取出即删除。删档指令保留至删除事务提交或重试耗尽，
// 让其他进程在整段执行期都能识别删除中。进程中断后可重新领取，旧领取凭据失效。
func (d *DB) QueuePop(ctx context.Context) (string, bool, error) {
	var afterID int64
	for {
		// 先只读查找，避免每次空轮询都抢写锁。实际领取时按原值比较并更新。
		var id, target int64
		var payload, op string
		err := d.SQL.QueryRowContext(ctx, `SELECT id, payload,
            CASE WHEN json_valid(payload) THEN COALESCE(json_extract(payload,'$.op'),'') ELSE '' END,
            `+profileDeleteUID+` FROM admin_queue WHERE id>? ORDER BY id LIMIT 1`, afterID).Scan(&id, &payload, &op, &target)
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		afterID = id
		if op == "delete_profile" {
			cmd, valid := decodeProfileDelete(payload, target)
			if !valid {
				if err := discardMalformedDelete(ctx, d.SQL, id, payload); err != nil {
					return "", false, err
				}
				continue
			}
			now := time.Now().Unix()
			if cmd.DeleteClaim != "" && cmd.DeleteUntil > now {
				continue
			}
			// 租期覆盖 gameserver 的 10 秒执行窗口。兼容旧版后台投递的无实例标识指令。
			err = d.SQL.QueryRowContext(ctx, `UPDATE admin_queue SET payload=json_set(payload,
            '$.delete_claim',lower(hex(randomblob(16))), '$.delete_until',?,
            '$.profile_instance',COALESCE(json_extract(payload,'$.profile_instance'),
                (SELECT v FROM kv WHERE k='profile-instance:' || json_extract(payload,'$.uid')),''))
            WHERE id=? AND payload=? RETURNING payload`, now+30, id, payload).Scan(&payload)
		} else {
			err = d.SQL.QueryRowContext(ctx, `DELETE FROM admin_queue WHERE id=? AND payload=? RETURNING payload`, id, payload).Scan(&payload)
		}
		if err == sql.ErrNoRows {
			return "", false, nil
		}
		if err != nil {
			return "", false, err
		}
		return payload, true, nil
	}
}

// DiscardMalformedClaim 在领取后的消息仍无法解码时，按含随机领取凭据的完整原文
// 核销，避免影响已被其他消费者重新领取的指令。普通指令在弹出时已经移除。
func (d *DB) DiscardMalformedClaim(ctx context.Context, raw string) error {
	_, err := d.SQL.ExecContext(ctx, `DELETE FROM admin_queue WHERE payload=? AND `+profileDeleteFields+` AND json_extract(payload,'$.delete_claim')<>''`, raw)
	return err
}

// RemoveRigComponent 移除钓组某槽位组件行。
func (d *DB) RemoveRigComponent(ctx context.Context, rigGUID string, slot int64) error {
	return d.DeleteRigComponentsBySlot(ctx, rigGUID, slot)
}

// UpdateItemContainer 改物品容器归属（backpack/rig/keepnet）。
func (d *DB) UpdateItemContainer(ctx context.Context, guid, container string) error {
	_, err := d.SQL.ExecContext(ctx,
		`UPDATE item SET container=? WHERE guid=?`, container, guid)
	return err
}

// NextFreeSlot 取某容器内下一个可用槽位（空容器从 0 开始）。
// 新建物品默认 slot=0，多件同槽时客户端只会显示一件，批量发放必须逐件分配。
func (d *DB) NextFreeSlot(ctx context.Context, uid int64, container string) (int64, error) {
	var next int64
	err := d.SQL.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(slot),-1)+1 FROM item WHERE uid=? AND container=?`,
		uid, container).Scan(&next)
	if err != nil {
		return 0, err
	}
	return next, nil
}

// SetItemSlot 更新物品在容器内的槽位。
func (d *DB) SetItemSlot(ctx context.Context, guid string, slot int64) error {
	_, err := d.SQL.ExecContext(ctx, `UPDATE item SET slot=? WHERE guid=?`, slot, guid)
	return err
}

// ---- 钓组装配 ----

// GetRigType 读 rig 表行的 rig_type（行不存在返回 (0,false)）。
func (d *DB) GetRigType(ctx context.Context, guid string) (int64, bool, error) {
	var rt int64
	err := d.SQL.QueryRowContext(ctx,
		`SELECT rig_type FROM rig WHERE guid=?`, guid).Scan(&rt)
	if err != nil {
		return 0, false, err
	}
	return rt, true, nil
}

// UpdateRigType 更新 rig 表的钓组类型；行不存在时无操作，由 UpsertRig 建档。
func (d *DB) UpdateRigType(ctx context.Context, guid string, rigType int64) error {
	_, err := d.SQL.ExecContext(ctx,
		`UPDATE rig SET rig_type=? WHERE guid=?`, rigType, guid)
	return err
}

// SetItemRigLink 将物品挂到钓组，一次写入 rig_guid、slot 和 container。
// rig_component 行由 UpsertRigComponent 单独维护。
func (d *DB) SetItemRigLink(ctx context.Context, guid, rigGUID string, slot int64) error {
	_, err := d.SQL.ExecContext(ctx,
		`UPDATE item SET rig_guid=?, slot=?, container='rig' WHERE guid=?`, rigGUID, slot, guid)
	return err
}

// SetItemBackpack 将物品退回背包：清空 rig_guid，并将 container 设为 backpack。
// 物品字段中的父引用由调用方另行清理。
func (d *DB) SetItemBackpack(ctx context.Context, guid string) error {
	_, err := d.SQL.ExecContext(ctx,
		`UPDATE item SET rig_guid=NULL, container='backpack' WHERE guid=?`, guid)
	return err
}
