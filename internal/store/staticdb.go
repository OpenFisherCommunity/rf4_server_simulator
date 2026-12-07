package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	sqlite "modernc.org/sqlite"
)

// staticState is shared by every physical connection in one *sql.DB. The
// connector checks it before opening a replacement connection, so a pool
// recycle cannot silently drop the read-only ATTACH or its write guard.
type staticState struct {
	path    string
	enabled atomic.Bool
}

// staticConnector wraps the modernc connector and prepares each physical
// SQLite connection before database/sql can return it to callers.
type staticConnector struct {
	base  driver.Connector
	state *staticState
}

func (c *staticConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Connect(ctx)
	if err != nil {
		return nil, err
	}
	if err := prepareStaticConnection(ctx, conn, c.state); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *staticConnector) Driver() driver.Driver { return c.base.Driver() }

// OpenWithStatic opens the writable main database and attaches staticPath as
// read-only schema "static" on every physical connection. The 21 declared
// static tables are shadowed by TEMP views, so unqualified SQL such as
// SELECT ... FROM item_def reads static.item_def instead of the main-table
// fallback. Open() remains the seed/test path and does not attach.
func OpenWithStatic(path, staticPath string) (*DB, error) {
	if strings.TrimSpace(staticPath) == "" {
		return nil, fmt.Errorf("静态配置库路径为空")
	}
	return openDatabase(path, staticPath)
}

// dsnPathEscaper 转义会改变 SQLite `file:` URI 语义的字符：`#` 是片段分隔符、
// `?` 是查询参数起点，`%` 必须先转义。不转义时 `file:<path>` 会打开截断后的
// 另一个库文件（测试临时目录名里就可能出现 `#`，导致迁移重放或数据写错位置）。
var dsnPathEscaper = strings.NewReplacer("%", "%25", "#", "%23", "?", "%3F")

func openDatabase(path, staticPath string) (*DB, error) {
	if err := ensureDatabaseDir(path); err != nil {
		return nil, err
	}
	// temp_store(MEMORY)：语句日志、排序溢出、TEMP 视图都留在内存，不依赖系统 %TEMP%。
	// 实机事故：%TEMP% 不可写（或被安全软件拦截 etilqs_* 临时文件）时，seed 的
	// INSERT ... SELECT 复制 item_catalog 报 "unable to open database file (14)"。
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=synchronous(NORMAL)&_pragma=foreign_keys(OFF)&_pragma=temp_store(MEMORY)",
		dsnPathEscaper.Replace(path))
	base, err := sqlite.NewConnector(dsn)
	if err != nil {
		return nil, fmt.Errorf("创建 SQLite 连接器 %s: %w", path, err)
	}

	var connector driver.Connector = base
	var state *staticState
	if staticPath != "" {
		abs, err := filepath.Abs(staticPath)
		if err != nil {
			return nil, fmt.Errorf("解析静态配置库路径 %s: %w", staticPath, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return nil, fmt.Errorf("静态配置库不可用 %s: %w", abs, err)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("静态配置库是目录 %s", abs)
		}
		state = &staticState{path: abs}
		connector = &staticConnector{base: base, state: state}
	}

	sqlDB := sql.OpenDB(connector)
	// 本地单写者负载足够；写并发靠 busy_timeout 兜底。固定一个物理连接也让
	// ATTACH、TEMP 视图和 authorizer 的生命周期与当前进程完全一致。
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	sqlDB.SetConnMaxLifetime(0)
	dbStaticPath := ""
	if state != nil {
		dbStaticPath = state.path
	}
	db := &DB{SQL: sqlDB, Path: path, StaticPath: dbStaticPath, static: state}
	pingCtx, cancel := contextWithTimeout(5 * time.Second)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		_ = sqlDB.Close()
		return nil, fmt.Errorf("SQLite ping: %w", err)
	}
	return db, nil
}

// ensureDatabaseDir creates the parent directory for a file-backed database.
// SQLite creates the database file, but not missing directories in its path.
func ensureDatabaseDir(path string) error {
	if path == "" || path == ":memory:" || strings.HasPrefix(path, "file:") {
		return nil
	}
	dir := filepath.Dir(path)
	if dir == "." || dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建主库目录 %s: %w", dir, err)
	}
	return nil
}

func execStaticSQL(ctx context.Context, execer sqlite.ExecQuerierContext, query string, args ...any) error {
	values := make([]driver.NamedValue, len(args))
	for i, arg := range args {
		values[i] = driver.NamedValue{Ordinal: i + 1, Value: arg}
	}
	_, err := execer.ExecContext(ctx, query, values)
	return err
}

// ensureOverrideTables 在注册 item_def / skill_def 视图之前先把覆盖表建好。
// SQLite 在查询时才解析视图引用的表，而迁移按文件名顺序执行，远早于覆盖表迁移
// 的那批静态表查询已经在读 item_def 了。迁移文件本身幂等，这里重放一次不会冲突，
// 且表的形状仍然只在迁移文件里写一份。
func ensureOverrideTables(ctx context.Context, execer sqlite.ExecQuerierContext) error {
	for _, name := range overrideMigrations {
		ddl, err := migrationsFS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("读取覆盖表迁移 %s: %w", name, err)
		}
		if err := execStaticSQL(ctx, execer, string(ddl)); err != nil {
			return fmt.Errorf("创建覆盖表 %s: %w", name, err)
		}
	}
	return nil
}

// Item_def 是唯一带运行时覆盖层的静态表。视图把 main.item_attr_override 按行
// 合并进来，于是全仓所有不带 schema 的 item_def 查询（物品装配、钓具物理、后台
// 列表）都从同一处拿到覆盖值，不必每个读取点各写一遍查表逻辑。
// json_valid 是手改补丁的兜底：解不出来的值退回静态 attrs，而不是让整个进程
// 每个 item_def 查询都报错。
// overrideMigrations 是视图会 JOIN 的覆盖表定义。它们必须在第一条静态表查询之前
// 就存在：迁移按文件名顺序执行，而远早于覆盖表迁移的那批迁移已经在读 item_def 了。
var overrideMigrations = []string{
	"migrations/00103_item_attr_override.sql",
	"migrations/00105_skill_effect_override.sql",
}

const (
	itemDefTable         = "item_def"
	itemDefOverrideTable = "item_attr_override"
	itemDefViewSQL       = `CREATE TEMP VIEW %s AS
		SELECT d.numeric_id, d.item_id, d.category, d.kind, d.brand,
		       CASE
		           WHEN o.item_id IS NULL OR json_valid(o.attrs_patch)=0 THEN d.attrs_json
		           ELSE json_patch(d.attrs_json, o.attrs_patch)
		       END AS attrs_json
		FROM static.item_def d
		LEFT JOIN main.%s o ON o.item_id = d.item_id`

	skillDefTable = "skill_def"
	// skillDefViewSQL 把技能节点的覆盖合并进 skill_def。技能树下发、学习判定、身份表、
	// 加成汇总四处读取都走这张表，所以在视图里合并一次即可，不在各读取点重复判断。
	skillDefViewSQL = `CREATE TEMP VIEW %s AS
		SELECT d.cat_id, d.node_id,
		       COALESCE(o.unlock_pct, d.unlock_pct) AS unlock_pct,
		       COALESCE(o.max_level,  d.max_level)  AS max_level,
		       d.effect_pct, d.group_id,
		       COALESCE(o.enabled,  d.enabled)     AS enabled,
		       d.ordinal
		FROM static.skill_def d
		LEFT JOIN main.%s o ON o.node_id = d.node_id`
)

func prepareStaticConnection(ctx context.Context, conn driver.Conn, state *staticState) error {
	if state == nil {
		return nil
	}
	execer, ok := conn.(sqlite.ExecQuerierContext)
	if !ok {
		return fmt.Errorf("SQLite 驱动连接不支持连接初始化 SQL")
	}
	if err := execStaticSQL(ctx, execer, `ATTACH DATABASE ? AS static`, sqliteReadOnlyURI(state.path)); err != nil {
		return fmt.Errorf("ATTACH 静态配置库（只读）: %w", err)
	}
	if err := ensureOverrideTables(ctx, execer); err != nil {
		return err
	}
	for _, table := range StaticTables {
		stmt := fmt.Sprintf(`CREATE TEMP VIEW %s AS SELECT * FROM static.%s`,
			quoteIdentifier(table), quoteIdentifier(table))
		if table == itemDefTable {
			stmt = fmt.Sprintf(itemDefViewSQL,
				quoteIdentifier(itemDefTable),
				quoteIdentifier(itemDefOverrideTable))
		}
		if table == skillDefTable {
			stmt = fmt.Sprintf(skillDefViewSQL,
				quoteIdentifier(skillDefTable),
				"skill_effect_override")
		}
		if err := execStaticSQL(ctx, execer, stmt); err != nil {
			return fmt.Errorf("创建静态表只读视图 %s: %w", table, err)
		}
	}
	if state.enabled.Load() {
		return registerStaticAuthorizer(conn)
	}
	return nil
}

// EnableStaticReadOnly installs a fail-closed SQLite authorizer on every
// physical connection. Migrations run before the guard is enabled; afterward,
// no runtime business statement can mutate either main.<static-table> or
// static.<table>.
func (d *DB) EnableStaticReadOnly(ctx context.Context) error {
	if d == nil || d.static == nil {
		return fmt.Errorf("数据库未挂载静态配置库")
	}
	d.static.enabled.Store(true)
	conn, err := d.SQL.Conn(ctx)
	if err != nil {
		return fmt.Errorf("获取静态只读防护连接: %w", err)
	}
	defer conn.Close()
	if err := conn.Raw(func(driverConn any) error {
		return registerStaticAuthorizer(driverConn)
	}); err != nil {
		return fmt.Errorf("安装静态表写保护: %w", err)
	}
	return nil
}

func registerStaticAuthorizer(driverConn any) error {
	registerer, ok := driverConn.(sqlite.AuthorizerRegisterer)
	if !ok {
		return fmt.Errorf("SQLite 驱动连接不支持 authorizer")
	}
	return registerer.RegisterAuthorizer(staticWriteAuthorizer)
}

func staticWriteAuthorizer(action sqlite.AuthorizerActionCode, arg1, arg2, databaseName, _ string) sqlite.AuthorizerReturnCode {
	switch action {
	case sqlite.AuthInsert, sqlite.AuthUpdate, sqlite.AuthDelete:
		// DML against either the attached schema or the main-table fallback is
		// denied. Unqualified names resolve to TEMP views, which SQLite also
		// rejects as non-modifiable views.
		if isStaticTable(arg1) {
			return sqlite.AuthorizerDeny
		}
	case sqlite.AuthCreateTable, sqlite.AuthDropTable, sqlite.AuthAlterTable,
		sqlite.AuthCreateTempTable, sqlite.AuthDropTempTable,
		sqlite.AuthCreateView, sqlite.AuthDropView,
		sqlite.AuthCreateTempView, sqlite.AuthDropTempView,
		sqlite.AuthCreateTrigger, sqlite.AuthDropTrigger,
		sqlite.AuthCreateTempTrigger, sqlite.AuthDropTempTrigger,
		sqlite.AuthCreateIndex, sqlite.AuthDropIndex,
		sqlite.AuthCreateTempIndex, sqlite.AuthDropTempIndex,
		sqlite.AuthCreateVTable, sqlite.AuthDropVTable:
		if isStaticTable(arg1) || isStaticTable(arg2) {
			return sqlite.AuthorizerDeny
		}
	case sqlite.AuthAttach, sqlite.AuthDetach:
		// Runtime isolation is fixed at startup; a later ATTACH must not be
		// able to introduce a second writable schema under the same name.
		return sqlite.AuthorizerDeny
	case sqlite.AuthPragma:
		if strings.EqualFold(arg1, "writable_schema") {
			return sqlite.AuthorizerDeny
		}
	}
	return sqlite.AuthorizerOK
}

func isStaticTable(name string) bool {
	_, ok := staticTableSet[name]
	return ok
}

var staticTableSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(StaticTables))
	for _, table := range StaticTables {
		m[table] = struct{}{}
	}
	return m
}()

func quoteIdentifier(v string) string {
	return `"` + strings.ReplaceAll(v, `"`, `""`) + `"`
}

func sqliteReadOnlyURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	slash := filepath.ToSlash(abs)
	if !strings.HasPrefix(slash, "/") {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	q := u.Query()
	q.Set("mode", "ro")
	u.RawQuery = q.Encode()
	return u.String()
}
