package gamehost

import (
	"context"
	"fmt"
	"log/slog"

	"rf4server/internal/gameserver"
)

// prepare 在允许接入前按依赖顺序完成存档修复。物品物理状态出错时中止启动。
func prepare(ctx context.Context, srv *gameserver.Server, log *slog.Logger) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if n, err := srv.SyncHookBiteProfiles(ctx); err != nil {
		log.Warn("鱼钩型号咬口档案初始化失败", "profiles", n, "err", err)
	} else {
		log.Info("鱼钩型号咬口档案已同步", "profiles", n)
	}
	if err := srv.RepairItemPhysics(ctx); err != nil {
		return fmt.Errorf("物品物理状态修复失败: %w", err)
	}
	if n, err := srv.BackfillRigProjections(ctx); err != nil {
		log.Warn("装配投影回填失败", "rods", n, "err", err)
	} else {
		log.Info("装配投影回填完成", "rods", n)
	}
	if n, err := srv.RecoverStorePurchases(ctx); err != nil {
		log.Warn("旧商店购买凭据恢复失败", "restored", n, "err", err)
	} else {
		log.Info("旧商店购买凭据恢复完成", "restored", n)
	}
	if n, err := srv.ConsolidateNonReturnableItemStacks(ctx); err != nil {
		log.Warn("旧计件物品堆整理失败，已回滚", "removed", n, "err", err)
	} else if n > 0 {
		log.Info("旧计件物品堆整理完成", "duplicates_removed", n)
	}
	if n, path, err := srv.LoadCompatTable(); err != nil {
		log.Info("工坊兼容表未加载", "err", err)
	} else {
		log.Info("工坊兼容表已加载", "alternatives", n, "path", path)
	}
	if n, err := srv.RepairReelComponents(ctx); err != nil {
		log.Warn("渔线轮零件重建失败", "reels", n, "err", err)
	} else {
		log.Info("渔线轮零件重建完成", "reels", n)
	}
	if n, err := srv.RepairReelEnginePower(ctx); err != nil {
		log.Warn("渔线轮电机参数补写失败", "reels", n, "err", err)
	} else if n > 0 {
		log.Info("渔线轮电机参数已补写", "reels", n)
	}
	if n, err := srv.RebuildReelPerformance(ctx); err != nil {
		log.Warn("渔线轮物理参数重建失败", "reels", n, "err", err)
	} else {
		log.Info("渔线轮物理参数已同步", "reels", n)
	}
	return ctx.Err()
}
