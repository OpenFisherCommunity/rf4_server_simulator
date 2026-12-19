// Package gamehost 管理主服进程内的资源，供原版和扩展版入口共用。
package gamehost

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"time"

	"rf4server/internal/config"
	"rf4server/internal/gameserver"
	"rf4server/internal/metrics"
	"rf4server/internal/store"
)

// Hooks 只参与启动装配。零值使用原版主服。
type Hooks struct {
	// AfterMigrate 在主库迁移后、主服加载缓存前安装扩展内容。
	AfterMigrate func(context.Context, *store.DB) error
	// Configure 在 SetDB 后、存档修复和监听前绑定运行时。即使同时返回错误，
	// 非空清理函数也会在取消扩展上下文后、关闭数据库前执行一次。
	Configure func(context.Context, *gameserver.Server) (cleanup func(), err error)
}

// Run 持有观测服务、数据库和隧道监听器，返回前完成清理。调用方只负责进程信号。
func Run(ctx context.Context, cfg *config.Config, log *slog.Logger, hooks Hooks) error {
	if ctx.Err() != nil {
		return nil
	}
	obs := metrics.NewServer(cfg.Game.ObsAddr, "gameserver")
	obsErr := obs.Start()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := obs.Shutdown(shutdown); err != nil {
			log.Warn("关闭观测服务失败", "err", err)
		}
	}()

	srv := gameserver.NewServer(cfg.Game, log, obs)
	db, err := store.OpenWithStatic(cfg.SQLite.Path, cfg.SQLite.StaticPath)
	if err != nil {
		return fmt.Errorf("SQLite 打开失败: %w", err)
	}
	defer db.Close()
	if err := db.Migrate(); err != nil {
		return fmt.Errorf("迁移失败: %w", err)
	}
	if ctx.Err() != nil {
		return nil
	}
	if hooks.AfterMigrate != nil {
		if err := hooks.AfterMigrate(ctx, db); err != nil {
			return fmt.Errorf("安装主服扩展: %w", err)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	srv.SetDB(db)
	log.Info("SQLite 已连接", "path", cfg.SQLite.Path, "static", cfg.SQLite.StaticPath)
	if ctx.Err() != nil {
		return nil
	}
	if hooks.Configure != nil {
		runtimeCtx, cancel := context.WithCancel(ctx)
		cleanup, err := hooks.Configure(runtimeCtx, srv)
		defer func() {
			cancel()
			if cleanup != nil {
				cleanup()
			}
		}()
		if err != nil {
			return fmt.Errorf("装配主服扩展: %w", err)
		}
	}
	if err := prepare(ctx, srv, log); err != nil {
		if errors.Is(err, context.Canceled) && ctx.Err() != nil {
			return nil
		}
		return err
	}
	select {
	case err := <-obsErr:
		return err
	default:
	}
	ln, err := net.Listen("tcp", cfg.Game.Tunnel.Addr)
	if err != nil {
		return fmt.Errorf("隧道监听 %s: %w", cfg.Game.Tunnel.Addr, err)
	}
	return serve(ctx, srv, ln, obs, obsErr, log)
}

func serve(ctx context.Context, srv *gameserver.Server, ln net.Listener, obs *metrics.Server, obsErr <-chan error, log *slog.Logger) error {
	workerCtx, stop := context.WithCancel(ctx)
	defer stop()
	adminDone := srv.StartAdminSubscriber(srv.DB, workerCtx.Done())
	statsDone := make(chan struct{})
	go func() {
		defer close(statsDone)
		publishOnline(workerCtx, srv, log)
	}()
	served := make(chan error, 1)
	go func() {
		defer close(served)
		served <- srv.Serve(ln)
	}()

	log.Info("gameserver 就绪，等待网关接入", "addr", ln.Addr())
	obs.SetReady(true)
	var cause error
	select {
	case <-ctx.Done():
	case err := <-obsErr:
		cause = fmt.Errorf("观测端口异常退出: %w", err)
	case err := <-served:
		cause = fmt.Errorf("隧道服务异常退出: %w", err)
	}
	obs.SetReady(false)
	stop()
	_ = ln.Close()
	// Serve 返回时已回收所有隧道。若上面的 select 已取走错误，这里读到关闭。
	<-served
	<-adminDone
	<-statsDone
	srv.CloseAll()
	// 等最后一次发布退出再清空，防止停服时旧快照反写。
	clearCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := writeOnline(clearCtx, srv.DB, 0, ""); err != nil {
		log.Warn("清空在线统计失败", "err", err)
	}
	return cause
}
