// Command board 是独立的任务白板服务。
//
// 为什么需要独立进程：账本是 append-only + hash 链，seq 必须连续、hash 必须
// 接得上。两个 server 同时往一份账本写，seq 会撞、prev 会断，verify 直接判
// 整本作废。所以「多 server 共用白板」只有一条路 —— 指定唯一写者，其余通过
// HTTP 访问它。
//
// 典型部署（WireGuard 内）：
//
//	Oracle 10.8.0.1:18080   board（本进程，唯一账本写者）
//	   ▲            ▲
//	   │            │
//	手机 server    Oracle server
//	 (BoardURL=http://10.8.0.1:18080)
//
// 白板自己不调度、不执行、不接频道，只做三件事：追加事件、原子裁决认领、
// 扫描过期租约。
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	reefserver "github.com/zhazhaku/reef/pkg/reef/server"
)

func main() {
	var (
		addr       = flag.String("addr", ":18080", "HTTP listen address")
		dir        = flag.String("dir", "", "ledger directory (required)")
		token      = flag.String("token", "", "optional bearer token for all endpoints")
		leaseTTL   = flag.Duration("lease-ttl", 15*time.Minute, "claim lease duration")
		renewWin   = flag.Duration("renew-window", 3*time.Minute, "client must renew within this window")
		progressGap = flag.Duration("progress-gap", 30*time.Second, "min interval between persisted progress events per task")
		leaseLogGap = flag.Duration("lease-log-gap", 0, "min interval between persisted task_lease_renewed per task (0 = lease-ttl/3, <0 = log every renewal)")
	)
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	if *dir == "" {
		fmt.Fprintln(os.Stderr, "FATAL: -dir is required (ledger directory)")
		os.Exit(2)
	}
	absDir, err := filepath.Abs(*dir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: resolve dir: %v\n", err)
		os.Exit(2)
	}
	if err := os.MkdirAll(absDir, 0o750); err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: create ledger dir: %v\n", err)
		os.Exit(2)
	}

	board, err := reefserver.NewBoard(reefserver.BoardOptions{
		Dir:         absDir,
		LeaseTTL:    *leaseTTL,
		RenewWindow: *renewWin,
		ProgressGap: *progressGap,
		LeaseLogGap: *leaseLogGap,
		Logger:      logger,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "FATAL: open board: %v\n", err)
		os.Exit(2)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 白板自己扫描过期租约。远端 client 只负责上报，不做本地回收 ——
	// 否则两个 server 各自回收同一份账本上的租约，会重复写 lease_expired。
	board.StartSweeper(ctx)

	mux := reefserver.NewBoardMux(board, *token, logger)
	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	tipSeq, tipHash := board.Ledger().Tip()
	logger.Info("board service starting",
		slog.String("addr", *addr),
		slog.String("dir", absDir),
		slog.Duration("lease_ttl", *leaseTTL),
		slog.Duration("renew_window", *renewWin),
		slog.Int64("tip_seq", tipSeq),
		slog.String("tip_hash", tipHash),
		slog.Bool("auth", *token != ""))

	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	select {
	case err := <-errCh:
		logger.Error("listen failed", slog.String("error", err.Error()))
		_ = board.Close()
		os.Exit(1)
	case sig := <-sigCh:
		logger.Info("shutting down", slog.String("signal", sig.String()))
	}

	cancel()
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Warn("http shutdown", slog.String("error", err.Error()))
	}
	if err := board.Close(); err != nil {
		logger.Warn("board close", slog.String("error", err.Error()))
	}
	logger.Info("board service stopped")
}
