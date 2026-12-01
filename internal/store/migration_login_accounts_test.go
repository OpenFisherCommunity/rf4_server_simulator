package store

import (
	"path/filepath"
	"testing"
)

func TestLoginAccountMigrationEmptyAndIdempotent(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "empty.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for range 2 {
		if err := db.Migrate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := ValidateTableOwnership(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE version=75 AND name='migrations/00075_login_accounts.sql'`, 1)

	if _, err := db.SQL.Exec(`INSERT INTO login_account(login_key, login_raw, userid, created_ts, updated_ts) VALUES('playera', 'PlayerA', 1000001, 1, 1)`); err != nil {
		t.Fatalf("合法登录账号插入失败: %v", err)
	}
	if _, err := db.SQL.Exec(`INSERT INTO login_account(login_key, login_raw, userid, created_ts, updated_ts) VALUES('playera', 'PlayerA2', 1000002, 1, 1)`); err == nil {
		t.Fatal("重复 login_key 不得插入成功")
	}
	if _, err := db.SQL.Exec(`INSERT INTO login_account(login_key, login_raw, userid, created_ts, updated_ts) VALUES('playerb', 'PlayerB', 1000001, 1, 1)`); err == nil {
		t.Fatal("重复 userid 不得绑定给不同 login_key")
	}
	for _, badUID := range []int64{0, -1} {
		if _, err := db.SQL.Exec(`INSERT INTO login_account(login_key, login_raw, userid, created_ts, updated_ts) VALUES('bad', 'Bad', ?, 1, 1)`, badUID); err == nil {
			t.Fatalf("userid=%d 不得通过 CHECK 约束", badUID)
		}
	}
}

func TestLoginAccountMigrationUpgradeAndRollback(t *testing.T) {
	db := openCatchHistoryDBAtVersion(t, 74)
	ctx := t.Context()

	if _, err := db.EnsureProfile(ctx, 1000001); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`UPDATE profile SET silver=54321, gold=123 WHERE uid=1000001`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`
		CREATE TRIGGER reject_login_account_migration BEFORE INSERT ON schema_migrations
		WHEN NEW.name='migrations/00075_login_accounts.sql'
		BEGIN SELECT RAISE(ABORT,'forced login_account failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(); err == nil {
		t.Fatal("触发器拒绝迁移时 Migrate 必须返回错误")
	}
	assertCount(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='login_account'`, 0)
	assertCount(t, db, `SELECT COUNT(*) FROM profile WHERE uid=1000001 AND silver=54321 AND gold=123`, 1)

	if _, err := db.SQL.Exec(`DROP TRIGGER reject_login_account_migration`); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := db.Migrate(); err != nil {
			t.Fatal(err)
		}
	}
	if err := ValidateTableOwnership(ctx, db); err != nil {
		t.Fatal(err)
	}
	assertCount(t, db, `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='login_account'`, 1)
	assertCount(t, db, `SELECT COUNT(*) FROM schema_migrations WHERE version=75 AND name='migrations/00075_login_accounts.sql'`, 1)
	assertCount(t, db, `SELECT COUNT(*) FROM profile WHERE uid=1000001 AND silver=54321 AND gold=123`, 1)
}
