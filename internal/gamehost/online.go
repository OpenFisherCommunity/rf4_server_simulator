package gamehost

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"time"

	"rf4server/internal/gameserver"
	"rf4server/internal/store"
)

// onlineUIDsSnapshot 是 stats:online_uids 的带发布时间快照。时间戳和管理端
// 共同提供过期保护，避免 gameserver 异常退出后陈旧名单长期显示在线。
type onlineUIDsSnapshot struct {
	UpdatedAt int64   `json:"updated_at"`
	UIDs      []int64 `json:"uids"`
}

func publishOnline(ctx context.Context, srv *gameserver.Server, log *slog.Logger) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		count, uids := srv.OnlineSnapshot()
		data, err := json.Marshal(onlineUIDsSnapshot{UpdatedAt: time.Now().Unix(), UIDs: uids})
		if err == nil {
			err = writeOnline(ctx, srv.DB, count, string(data))
		}
		if err != nil && ctx.Err() == nil {
			log.Warn("发布在线统计失败", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// 兼容旧版后台读取的两个键。任一写入失败，保留上一份完整快照。
func writeOnline(ctx context.Context, db *store.DB, count int64, snapshot string) error {
	tx, err := db.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.KVSetTx(ctx, tx, "stats:sessions", strconv.FormatInt(count, 10)); err != nil {
		return err
	}
	if err := store.KVSetTx(ctx, tx, "stats:online_uids", snapshot); err != nil {
		return err
	}
	return tx.Commit()
}
