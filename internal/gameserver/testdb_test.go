package gameserver

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"rf4server/internal/store"
)

var gameserverTestDBRoot string

func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "rf4-gameserver-test-*")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	gameserverTestDBRoot = root
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}

type testDBTemplateKind int

const (
	testDBMigrated testDBTemplateKind = iota
	testDBItems
	testDBSkills
	testDBRecipes
	testDBRigItems
	testDBRigStatic
)

// testDBTemplateSlot 每个 kind 只构建一次。单连接装配库另存可反序列化的主库镜像。
type testDBTemplateSlot struct {
	once  sync.Once
	path  string
	image []byte
	err   error
}

// testDBTemplates 按 testDBTemplateKind 下标取槽位。必须显式按枚举长度分配：
// 写成 [...]struct{...}{} 会得到长度为 0 的数组，任何 kind 都越界，
// 依赖静态目录的用例会全部静默 SKIP 而不是失败（2026-11-06 实测）。
var testDBTemplates = make([]testDBTemplateSlot, int(testDBRigStatic)+1)

func testDBTemplatePath(kind testDBTemplateKind) (string, error) {
	if kind < 0 || int(kind) >= len(testDBTemplates) {
		return "", fmt.Errorf("未知测试数据库模板: %d", kind)
	}
	slot := &testDBTemplates[kind]
	slot.once.Do(func() {
		names := map[testDBTemplateKind]string{
			testDBMigrated:  "migrated.db",
			testDBItems:     "item-def.db",
			testDBSkills:    "skills.db",
			testDBRecipes:   "recipes.db",
			testDBRigItems:  "rig-items.db",
			testDBRigStatic: "rig-static.db",
		}
		slot.path = filepath.Join(gameserverTestDBRoot, names[kind])
		if kind == testDBRigItems || kind == testDBRigStatic {
			slot.err = buildRigTemplate(slot.path, kind)
			if slot.err == nil {
				slot.image, slot.err = os.ReadFile(slot.path)
			}
			return
		}
		slot.err = buildTestDBTemplate(slot.path, testDBTemplateTables(kind))
	})
	return slot.path, slot.err
}

func testDBTemplateTables(kind testDBTemplateKind) []string {
	switch kind {
	case testDBItems:
		return []string{"item_def"}
	case testDBSkills:
		return []string{"item_def", "skill_def", "skill_cat_def"}
	case testDBRecipes:
		// shop_item：贩卖机配方（*_vend）按货架价收费，ShelfPriceLowest 需要它。
		return []string{"item_def", "recipe", "shop_item"}
	default:
		return nil
	}
}

func buildTestDBTemplate(path string, staticTables []string) error {
	// 带静态数据的模板从已关闭的基础库派生，避免重复运行整套迁移。
	if len(staticTables) > 0 {
		base, err := testDBTemplatePath(testDBMigrated)
		if err != nil {
			return err
		}
		if err := copyTestDBFile(base, path); err != nil {
			return err
		}
	}
	db, err := store.Open(path)
	if err != nil {
		return err
	}
	defer db.Close()
	if len(staticTables) == 0 {
		return db.Migrate()
	}
	staticPath := staticTestDBPath()
	if _, err := db.SQL.Exec(`ATTACH DATABASE ? AS src`, staticPath); err != nil {
		return fmt.Errorf("附加静态库: %w", err)
	}
	for _, table := range staticTables {
		if _, err := db.SQL.Exec(`INSERT OR IGNORE INTO main.` + table + ` SELECT * FROM src.` + table); err != nil {
			_, _ = db.SQL.Exec(`DETACH DATABASE src`)
			return fmt.Errorf("导入静态表 %s: %w", table, err)
		}
	}
	// INSERT ... SELECT 只复制数据，补回静态库按物品 ID 查询的索引。
	if _, err := db.SQL.Exec(`CREATE INDEX idx_item_def_itemid ON item_def(item_id)`); err != nil {
		return err
	}
	if _, err := db.SQL.Exec(`DETACH DATABASE src`); err != nil {
		return err
	}
	_, err = db.SQL.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	return err
}

// 装配用例共享初始化后的起点。静态库包含完整鱼种表，必须单独构建。
func buildRigTemplate(path string, kind testDBTemplateKind) (err error) {
	base := testDBItems
	if kind == testDBRigStatic {
		base = testDBMigrated
	}
	src, err := testDBTemplatePath(base)
	if err != nil {
		return err
	}
	if err := copyTestDBFile(src, path); err != nil {
		return err
	}
	ctx := context.Background()
	var db *store.DB
	if kind == testDBRigStatic {
		db, err = store.OpenWithStatic(path, staticTestDBPath())
	} else {
		db, err = store.Open(path)
	}
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := db.Close(); err == nil {
			err = closeErr
		}
	}()
	if kind == testDBRigStatic {
		if err := db.EnableStaticReadOnly(ctx); err != nil {
			return err
		}
	}
	srv := &Server{DB: db}
	if _, err := srv.ensureFishEcology(ctx); err != nil {
		return err
	}
	if err := db.RecomputeAutoFishActiveBoosts(ctx); err != nil {
		return err
	}
	// SQLite Deserialize 不支持 WAL 镜像。只切换主库，磁盘副本打开时恢复 WAL。
	_, err = db.SQL.Exec(`PRAGMA main.journal_mode=DELETE`)
	return err
}

func seedTestDBFile(t *testing.T, path string, kind testDBTemplateKind) {
	t.Helper()
	template, err := testDBTemplatePath(kind)
	if err != nil {
		t.Fatalf("准备测试数据库模板: %v", err)
	}
	if err := copyTestDBFile(template, path); err != nil {
		t.Fatalf("复制测试数据库: %v", err)
	}
}

func openMigratedTestDB(t *testing.T) *store.DB {
	t.Helper()
	return openTestDBFromTemplate(t, testDBMigrated)
}

// 两类装配库共用上限，多实例用例不能阻塞等待自己释放名额。
var memoryRigSlots = make(chan struct{}, 4)

func openRigTestDB(t *testing.T) *store.DB {
	t.Helper()
	return openSingleConnRigDB(t, testDBRigItems)
}

// 只用于无需重开文件的单连接用例。每个连接独立复制主库，静态表仍只读挂载。
func openSingleConnRigDB(t *testing.T, kind testDBTemplateKind) *store.DB {
	t.Helper()
	select {
	case memoryRigSlots <- struct{}{}:
		t.Cleanup(func() { <-memoryRigSlots })
	default:
		return openTestDBFromTemplate(t, kind)
	}
	if _, err := testDBTemplatePath(kind); err != nil {
		t.Fatal(err)
	}
	data := testDBTemplates[kind].image
	var db *store.DB
	var err error
	if kind == testDBRigStatic {
		db, err = store.OpenWithStatic(":memory:", staticTestDBPath())
	} else {
		db, err = store.Open(":memory:")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	loadTestDBImage(t, db, data)
	if kind == testDBRigStatic {
		if err := db.EnableStaticReadOnly(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func loadTestDBImage(t *testing.T, db *store.DB, data []byte) {
	t.Helper()
	conn, err := db.SQL.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Raw(func(raw any) error {
		return raw.(interface{ Deserialize([]byte) error }).Deserialize(data)
	}); err != nil {
		t.Fatalf("载入独立 SQLite 主库: %v", err)
	}
}

func TestMemoryItemDBIsolation(t *testing.T) {
	// 当前用例串行运行，同时持有超过上限的副本，覆盖磁盘回退路径。
	for i := 0; i <= cap(memoryRigSlots); i++ {
		db := openRigTestDB(t)
		if (db.Path == ":memory:") != (i < cap(memoryRigSlots)) {
			t.Fatalf("副本 %d 路径异常: %s", i, db.Path)
		}
		var populated bool
		if err := db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM item_def)").Scan(&populated); err != nil || !populated {
			t.Fatalf("副本 %d 未保留原始物品: %v", i, err)
		}
		if _, err := db.SQL.Exec("DELETE FROM item_def"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestMemoryStaticRigDBIsolation(t *testing.T) {
	for i := 0; i <= cap(memoryRigSlots); i++ {
		db := openSingleConnRigDB(t, testDBRigStatic)
		if (db.Path == ":memory:") != (i < cap(memoryRigSlots)) {
			t.Fatalf("副本 %d 路径异常: %s", i, db.Path)
		}
		if _, err := db.SQL.Exec("CREATE TABLE local_marker(id INTEGER)"); err != nil {
			t.Fatal(err)
		}
		var populated bool
		if err := db.SQL.QueryRow("SELECT EXISTS(SELECT 1 FROM item_def)").Scan(&populated); err != nil || !populated {
			t.Fatalf("副本 %d 未挂载静态物品表: %v", i, err)
		}
		if _, err := db.SQL.Exec("DELETE FROM main.item_def WHERE 0"); err == nil {
			t.Fatal("主库静态表未启用写保护")
		}
	}
}

func openItemTestDB(t *testing.T) *store.DB {
	t.Helper()
	return openTestDBFromTemplate(t, testDBItems)
}

func openSkillCraftTestDB(t *testing.T) *store.DB {
	t.Helper()
	return openTestDBFromTemplate(t, testDBSkills)
}

func openRecipeTestDB(t *testing.T) *store.DB {
	t.Helper()
	return openTestDBFromTemplate(t, testDBRecipes)
}

func staticTestDBPath() string {
	return filepath.Join("..", "..", "server_data", "static.sqlite3")
}

// sampleForShort 在 -short 下截取稳定前缀，正常测试仍覆盖完整集合。
func sampleForShort[T any](t *testing.T, values []T, n int) []T {
	t.Helper()
	if !testing.Short() || len(values) <= n {
		return values
	}
	t.Logf("-short: 抽样 %d/%d", n, len(values))
	return values[:n]
}

// openStaticDBAtPath 打开已有主库并只读挂载静态资料库。
func openStaticDBAtPath(t *testing.T, path string) *store.DB {
	t.Helper()
	db, err := store.OpenWithStatic(path, staticTestDBPath())
	if err != nil {
		t.Fatalf("打开测试 SQLite（只读静态库）: %v", err)
	}
	if err := db.EnableStaticReadOnly(t.Context()); err != nil {
		_ = db.Close()
		t.Fatalf("启用测试静态库只读保护: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// openStaticTestDB 只复制小型迁移库，静态资料表通过只读 ATTACH 复用
// server_data/static.sqlite3。适用于只读 item_def/recipe 等静态表、
// 但会写入玩家表的用例，避免每次测试复制整份静态资料。
func openStaticTestDB(t *testing.T) *store.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	seedTestDBFile(t, path, testDBMigrated)
	return openStaticDBAtPath(t, path)
}

func openTestDBFromTemplate(t *testing.T, kind testDBTemplateKind) *store.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "test.db")
	seedTestDBFile(t, path, kind)
	if kind == testDBRigStatic {
		return openStaticDBAtPath(t, path)
	}
	db, err := store.Open(path)
	if err != nil {
		t.Fatalf("打开测试 SQLite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func copyTestDBFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

const fastBiteDelaySeconds = 0.5

func enableFastBites(t *testing.T, db *store.DB, srv *Server) {
	t.Helper()
	if err := db.TunableSet(t.Context(), "bite_delay_fixed", "0.5", "test"); err != nil {
		t.Fatalf("设置快速咬钩: %v", err)
	}
	srv.tunMu.Lock()
	srv.tunCache = map[string]float64{"bite_delay_fixed": fastBiteDelaySeconds}
	srv.tunAt = time.Now()
	srv.tunMu.Unlock()
}

func backdateCastForFastBite(t *testing.T, srv *Server, uid int64) {
	t.Helper()
	st := srv.stateFor(uid)
	st.mu.Lock()
	defer st.mu.Unlock()
	st.CastTs = time.Now().Add(-13 * time.Second)
	if st.FallSeen && !st.FallTs.IsZero() {
		st.FallTs = st.CastTs
	}
	st.RigSettled = true
}
