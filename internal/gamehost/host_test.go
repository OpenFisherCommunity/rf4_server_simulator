package gamehost

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"rf4server/internal/config"
	"rf4server/internal/gameserver"
	"rf4server/internal/logging"
	"rf4server/internal/metrics"
	"rf4server/internal/store"
	"rf4server/internal/testdb"
	"rf4server/internal/tunnel"
)

var openTestDB = testdb.New(store.Open)

func listenTest(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

func TestRunCleansUpExtensionsBeforeStorage(t *testing.T) {
	for _, failure := range []string{"install", "configure", "listen"} {
		t.Run(failure, func(t *testing.T) {
			cfg := &config.Config{
				SQLite: config.SQLite{Path: filepath.Join(t.TempDir(), "players.db"),
					StaticPath: filepath.Join("..", "..", "server_data", "static.sqlite3")},
				Game: config.Game{ObsAddr: "127.0.0.1:0", Tunnel: config.Tunnel{Addr: listenTest(t).Addr().String()}},
			}
			injected := errors.New("extension failed")
			var db *store.DB
			var configured, cleaned int
			err := Run(t.Context(), cfg, logging.Discard(), Hooks{
				AfterMigrate: func(ctx context.Context, opened *store.DB) error {
					db = opened
					if err := db.KVSet(ctx, "test:installed", "yes"); err != nil {
						t.Fatalf("migration not complete: %v", err)
					}
					if failure == "install" {
						return injected
					}
					return nil
				},
				Configure: func(ctx context.Context, srv *gameserver.Server) (func(), error) {
					configured++
					if db == nil || srv.DB != db {
						t.Fatal("Configure must run after the migrated store is attached")
					}
					cleanup := func() {
						cleaned++
						if ctx.Err() == nil || db.SQL.PingContext(t.Context()) != nil {
							t.Error("expected extension cancellation before cleanup and live DB until cleanup returns")
						}
					}
					if failure == "configure" {
						return cleanup, injected
					}
					return cleanup, nil
				},
			})
			if failure == "listen" {
				if err == nil || !strings.Contains(err.Error(), "隧道监听") {
					t.Fatalf("expected occupied tunnel address, got %v", err)
				}
			} else if !errors.Is(err, injected) {
				t.Fatalf("lost extension failure: %v", err)
			}
			want := 1
			if failure == "install" {
				want = 0
			}
			if configured != want || cleaned != want || db == nil || db.SQL.PingContext(t.Context()) == nil {
				t.Fatalf("configured %d, cleaned %d, want %d and closed DB", configured, cleaned, want)
			}
		})
	}
}

func TestServeStopsOnEveryExitPath(t *testing.T) {
	for _, reason := range []string{"cancel", "metrics", "listener"} {
		t.Run(reason, func(t *testing.T) {
			db := openTestDB(t)
			log := logging.Discard()
			srv := gameserver.NewServer(config.Game{}, log, nil)
			srv.SetDB(db)
			ln := listenTest(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			obsErr := make(chan error, 1)
			done := make(chan error, 1)
			go func() { done <- serve(ctx, srv, ln, metrics.NewServer("", "test"), obsErr, log) }()

			peer, err := tunnel.Dial(ln.Addr().String(), "")
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			// 启动即发布，不必等到第一个五秒周期。
			deadline := time.Now().Add(3 * time.Second)
			for {
				raw, ok, err := db.KVGet(ctx, "stats:online_uids")
				if err == nil && ok {
					var snapshot onlineUIDsSnapshot
					if json.Unmarshal([]byte(raw), &snapshot) != nil || snapshot.UpdatedAt <= 0 || snapshot.UIDs == nil {
						t.Fatalf("invalid initial snapshot %q", raw)
					}
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("missing initial snapshot: %v", err)
				}
				time.Sleep(time.Millisecond)
			}
			if err := writeOnline(ctx, db, 7, "old"); err != nil {
				t.Fatal(err)
			}
			var want error
			switch reason {
			case "cancel":
				cancel()
			case "metrics":
				want = errors.New("metrics stopped")
				obsErr <- want
			case "listener":
				want = net.ErrClosed
				_ = ln.Close()
			}
			select {
			case err := <-done:
				if !errors.Is(err, want) {
					t.Fatalf("serve returned %v, want %v", err, want)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("serve did not return")
			}
			assertOnline(t, db, "0", "")
			if c, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
				_ = c.Close()
				t.Fatal("tunnel listener still open")
			}
		})
	}
}

func assertOnline(t *testing.T, db *store.DB, count, snapshot string) {
	t.Helper()
	for k, want := range map[string]string{"stats:sessions": count, "stats:online_uids": snapshot} {
		if got, ok, err := db.KVGet(t.Context(), k); err != nil || !ok || got != want {
			t.Errorf("%s = %q (%v), want %q", k, got, err, want)
		}
	}
}

func TestOnlineSnapshotRollsBackBothKeys(t *testing.T) {
	db := openTestDB(t)
	if err := writeOnline(t.Context(), db, 2, "previous"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.SQL.Exec(`CREATE TEMP TRIGGER reject_snapshot BEFORE UPDATE ON kv
		WHEN NEW.k='stats:online_uids' BEGIN SELECT RAISE(ABORT, 'injected'); END`); err != nil {
		t.Fatal(err)
	}
	if err := writeOnline(t.Context(), db, 3, "next"); err == nil {
		t.Fatal("second write unexpectedly succeeded")
	}
	assertOnline(t, db, "2", "previous")
}
