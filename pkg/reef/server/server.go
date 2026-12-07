package server

import (
	"context"
	"crypto/tls"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/zhazhaku/reef/pkg/memory"
	"github.com/zhazhaku/reef/pkg/reef"
	evolutionsrv "github.com/zhazhaku/reef/pkg/reef/evolution/server"
	"github.com/zhazhaku/reef/pkg/reef/server/notify"
	"github.com/zhazhaku/reef/pkg/reef/server/store"
	"github.com/zhazhaku/reef/pkg/reef/server/ui"
	"github.com/zhazhaku/reef/pkg/seahorse"
)

// Config holds all server configuration.
type Config struct {
	WebSocketAddr          string
	AdminAddr              string
	Token                  string
	HeartbeatTimeout       time.Duration
	HeartbeatScan          time.Duration
	QueueMaxLen            int
	QueueMaxAge            time.Duration
	MaxEscalations         int
	WebhookURLs            []string
	StoreType              string // "memory" (default) or "sqlite"
	StorePath              string // SQLite database file path
	TLS                    *TLSConfig
	Notifications          []NotificationConfig
	Strategy               string // "least_load" | "round_robin" | "affinity"
	DefaultTimeoutMs       int64  // default task timeout in ms (0 = 5min)
	TimeoutScanIntervalSec int    // timeout scanner interval in seconds (0 = 10s)
	StarvationThresholdMs  int64  // starvation boost threshold in ms (0 = disabled)
	// SessionDir is the JSONL session metadata directory used by the UI
	// /api/v2/sessions endpoints (empty = sessions API uses in-memory state).
	// It normally points at {workspace}/sessions so meta.json survives restarts.
	SessionDir string
	// SessionDBPath is the seahorse SQLite DB path used for chatroom
	// persistence and session status (empty = MemoryChatStore + no status).
	// It normally points at {workspace}/sessions/seahorse.db.
	SessionDBPath string
	// BoardDir is the task whiteboard ledger directory (append-only JSONL).
	// It normally points at {workspace}/board. Empty disables the board,
	// which keeps existing deployments byte-identical in behaviour.
	BoardDir string
	// BoardURL 指向独立白板服务的基地址（例如 http://10.8.0.1:18080）。
	//
	// 多 server 共用一份账本时必须设置它，并且**不要**同时设置 BoardDir：
	// 账本是 append-only + hash 链，只能有一个写者。两者同时设置时以
	// BoardURL 为准（远端优先），BoardDir 被忽略。
	BoardURL string
}

// NotificationConfig configures a notification channel.
type NotificationConfig struct {
	Type       string   `json:"type"`                  // "webhook" | "slack" | "smtp" | "feishu" | "wecom"
	URL        string   `json:"url,omitempty"`         // Webhook URL
	WebhookURL string   `json:"webhook_url,omitempty"` // Slack webhook URL
	HookURL    string   `json:"hook_url,omitempty"`    // Feishu/WeCom webhook URL
	SMTPHost   string   `json:"smtp_host,omitempty"`   // SMTP host
	SMTPPort   int      `json:"smtp_port,omitempty"`   // SMTP port
	From       string   `json:"from,omitempty"`        // SMTP from address
	To         []string `json:"to,omitempty"`          // SMTP recipients
	Username   string   `json:"username,omitempty"`    // SMTP username
	Password   string   `json:"password,omitempty"`    // SMTP password
}

// DefaultConfig returns a configuration with sensible defaults.
func DefaultConfig() Config {
	return Config{
		WebSocketAddr:    ":8080",
		AdminAddr:        ":8081",
		Token:            "",
		HeartbeatTimeout: 30 * time.Second,
		HeartbeatScan:    5 * time.Second,
		QueueMaxLen:      1000,
		QueueMaxAge:      10 * time.Minute,
		MaxEscalations:   2,
	}
}

// Server is the top-level Reef Server orchestrator.
type Server struct {
	config    Config
	registry  *Registry
	queue     Queue
	scheduler *Scheduler
	wsServer  *WebSocketServer
	admin     *AdminServer
	ui        *ui.Handler
	logger    *slog.Logger

	httpServer     *http.Server
	wsHTTPServer   *http.Server
	cancelCtx      context.CancelFunc
	bridge         *ServerBridge
	timeoutScanner *TimeoutScanner
	evolutionHub   *evolutionsrv.EvolutionHub
	// board is the task whiteboard; nil when BoardDir is unset.
	board BoardClient

	// ledgerWriter 是 P3 的异步账本写入器。只在远端白板模式装配；
	// nil 表示记账走同步路径（本地模式，微秒级，不需要异步）。
	ledgerWriter *AsyncLedgerWriter

	// baseCtx/baseCancel 给后台 goroutine（ledger writer 等）提供生命周期。
	// 与 httpServer 的 context 分开：那些是请求级的，这些要活到进程退出。
	baseCtx    context.Context
	baseCancel context.CancelFunc

	// extraRoutes — additional HTTP routes registered by the gateway
	// (e.g. LHT REST/SSE). Executed after admin+ui routes in Start().
	extraRoutes []func(*http.ServeMux)

	// adminMux — the live admin mux once Start() has run. Registered routes
	// added after Start() via RegisterRoutes are attached directly to this mux
	// so late-bound handlers (e.g. LHT API) take effect without a restart.
	adminMux *http.ServeMux
}

// RegisterRoutes registers an additional HTTP route handler on the admin mux.
// Used by the gateway to mount LHT Engine routes (/api/v2/lht/*).
// If the server is already running, the route is attached to the live admin
// mux immediately; otherwise it is queued for Start().
func (s *Server) RegisterRoutes(fn func(*http.ServeMux)) {
	if s.adminMux != nil {
		fn(s.adminMux)
		return
	}
	s.extraRoutes = append(s.extraRoutes, fn)
}

// Bridge returns the ReefBridge for in-process access to the scheduler.
// Used by the AgentLoop's coordination tools.
func (s *Server) Bridge() *ServerBridge {
	return s.bridge
}

// NewServer creates and wires all server components.
func NewServer(cfg Config, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	}

	s := &Server{config: cfg, logger: logger}
	// 后台 goroutine 的生命周期。Start() 之前就可能要用（装配 ledger writer），
	// 所以在这里而不是 Start() 里创建。
	s.baseCtx, s.baseCancel = context.WithCancel(context.Background())

	// Registry with stale callback
	s.registry = NewRegistry(func(clientID string) {
		logger.Warn("client marked stale", slog.String("client_id", clientID))
	})

	// Task queue — use priority queue with optional persistence
	var taskQueue Queue
	if cfg.StoreType == "sqlite" && cfg.StorePath != "" {
		sqliteStore, err := store.NewSQLiteStore(cfg.StorePath)
		if err != nil {
			logger.Error("failed to open SQLite store, falling back to memory",
				slog.String("error", err.Error()))
			taskQueue = NewPriorityQueue(cfg.QueueMaxLen, cfg.QueueMaxAge)
		} else {
			logger.Info("using SQLite persistent store", slog.String("path", cfg.StorePath))
			// Use persistent wrapper around priority queue
			taskQueue = NewPersistentPriorityQueue(sqliteStore, cfg.QueueMaxLen, cfg.QueueMaxAge, logger)
		}
	} else {
		taskQueue = NewPriorityQueue(cfg.QueueMaxLen, cfg.QueueMaxAge)
	}
	s.queue = taskQueue

	// Notification manager
	notifyMgr := notify.NewManager(logger)
	for _, nc := range cfg.Notifications {
		switch nc.Type {
		case "webhook":
			urls := []string{}
			if nc.URL != "" {
				urls = append(urls, nc.URL)
			}
			notifyMgr.Add(notify.NewWebhookNotifier(urls))
		case "slack":
			notifyMgr.Add(notify.NewSlackNotifier(nc.WebhookURL))
		case "smtp":
			notifyMgr.Add(notify.NewSMTPNotifier(nc.SMTPHost, nc.SMTPPort, nc.Username, nc.Password, nc.From, nc.To))
		case "feishu":
			notifyMgr.Add(notify.NewFeishuNotifier(nc.HookURL))
		case "wecom":
			notifyMgr.Add(notify.NewWeComNotifier(nc.HookURL))
		}
	}
	// Fallback: if no notifications configured but legacy webhook_urls is set,
	// auto-create a WebhookNotifier for backward compatibility.
	if notifyMgr.Count() == 0 && len(cfg.WebhookURLs) > 0 {
		notifyMgr.Add(notify.NewWebhookNotifier(cfg.WebhookURLs))
	}

	// Match strategy
	var strategy MatchStrategy
	switch cfg.Strategy {
	case "round_robin":
		strategy = &RoundRobinStrategy{}
	case "affinity":
		// Created below after scheduler is available
	default:
		// "least_load" or empty → nil (default = LeastLoad)
	}

	// Scheduler
	s.scheduler = NewScheduler(s.registry, s.queue, SchedulerOptions{
		MaxEscalations: cfg.MaxEscalations,
		WebhookURLs:    cfg.WebhookURLs,
		Logger:         logger,
		NotifyManager:  notifyMgr,
		MatchStrategy:  strategy,
		OnDispatch: func(task *reef.Task, clientID string) error {
			if s.wsServer == nil {
				return fmt.Errorf("websocket server not ready")
			}
			if err := s.wsServer.SendMessage(clientID, msgTaskDispatch(task)); err != nil {
				return err
			}
			// Board: every assignment becomes a lease. This is what makes a
			// silent worker reclaimable — without it, a task dispatched to a
			// client that then dies would sit in Running forever.
			//
			// A board failure must never block dispatch: the task has already
			// been handed out, and refusing to dispatch because the ledger is
			// unavailable would be worse than running without a lease.
			if s.board != nil {
				ok, holder, err := s.board.Claim(task.ID, clientID, 0)
				if err != nil {
					logger.Warn("board: claim on dispatch failed",
						slog.String("task_id", task.ID),
						slog.String("client_id", clientID),
						slog.String("error", err.Error()))
				} else if !ok {
					logger.Warn("board: task already held by another client at dispatch",
						slog.String("task_id", task.ID),
						slog.String("client_id", clientID),
						slog.String("holder", holder))
				}
			}
			return nil
		},
		OnRequeue: func(task *reef.Task) {
			logger.Info("task requeued", slog.String("task_id", task.ID))
		},
		// Pull mode: announce tasks that matchClient cannot place (role/skill
		// mismatch, or every capable client is busy) plus tasks reclaimed after
		// a lease expiry. A client that is warm and knows the context can claim
		// one immediately instead of waiting for a matching client to appear.
		OnTaskAvailable: func(task *reef.Task) {
			if s.wsServer == nil {
				return
			}
			// s.wsServer is created after the scheduler; read it at call time.
			s.wsServer.BroadcastTaskAvailable(task)
		},
		OnTaskStateChanged: func(task *reef.Task) {
			// Persist state changes to the SQLite store.
			if sa, ok := s.queue.(storeAccess); ok {
				if err := sa.Store().UpdateTask(task); err != nil {
					logger.Warn("failed to persist task state change",
						slog.String("task_id", task.ID),
						slog.String("error", err.Error()))
				}
			}
		},
	})

	// Register restored tasks from persistent queue into the scheduler's index.
	// PersistentQueue.restore() loads non-terminal tasks into the queue cache,
	// but the scheduler's internal task map needs to be synced for GetTask() etc.
	//
	// IMPORTANT: Register the SAME pointers from the queue's snapshot first.
	// The queue cache and the store may return different task objects; only the
	// queue's copies are modified during dispatch/completion.
	for _, task := range s.queue.Snapshot() {
		s.scheduler.RegisterTask(task)
	}

	// Also register terminal tasks (completed/failed/etc.) from the store
	// so they're queryable via GetTask() and admin endpoints.
	if sa, ok := s.queue.(storeAccess); ok {
		terminalTasks, err := sa.Store().ListTasks(store.TaskFilter{
			Statuses: []reef.TaskStatus{
				reef.TaskCompleted, reef.TaskFailed, reef.TaskCancelled, reef.TaskEscalated,
			},
		})
		if err == nil {
			for _, task := range terminalTasks {
				s.scheduler.RegisterTask(task)
			}
		}
	}

	// WebSocket server
	//
	// Task whiteboard: 两种接法，二选一。
	//   BoardURL 非空 -> 连独立白板服务（多 server 共用一份账本）
	//   BoardDir 非空 -> 本地账本（单机部署，行为与引入白板前一致）
	// 都不设 -> 白板完全不启用（无文件、无路由、无行为变化）。
	//
	// 账本是 append-only + hash 链，只能有一个写者，所以两者同时设置时
	// 以 BoardURL 为准，并明确告警 —— 静默选一个会让运维以为本地账本在生效。
	switch {
	case cfg.BoardURL != "":
		if cfg.BoardDir != "" {
			logger.Warn("both BoardURL and BoardDir set; using remote board and ignoring local dir",
				slog.String("board_url", cfg.BoardURL),
				slog.String("ignored_dir", cfg.BoardDir))
		}
		s.board = NewRemoteBoard(RemoteBoardOptions{
			BaseURL: cfg.BoardURL,
			Token:   cfg.Token,
			Logger:  logger,
		})
		logger.Info("task board enabled (remote)", slog.String("url", cfg.BoardURL))

	case cfg.BoardDir != "":
		board, err := NewBoard(BoardOptions{
			Dir:    cfg.BoardDir,
			Logger: logger,
		})
		if err != nil {
			logger.Error("failed to open task board, board disabled",
				slog.String("dir", cfg.BoardDir),
				slog.String("error", err.Error()))
		} else {
			s.board = board
			logger.Info("task board enabled (local)",
				slog.String("dir", cfg.BoardDir),
				slog.Duration("lease_ttl", board.LeaseTTL()),
				slog.Duration("renew_window", board.RenewWindow()))
		}
	}

	s.wsServer = NewWebSocketServer(s.registry, s.scheduler, cfg.Token, logger)

	// Admin server
	s.admin = NewAdminServer(s.registry, s.scheduler, cfg.Token, logger)
	if s.board != nil {
		// 本地持有账本 -> 直接把 Board 交给 admin（可复用其查询方法）；
		// 远端持有账本 -> 给 admin 一个代理，UI 仍能读到同一份账本。
		switch b := s.board.(type) {
		case *Board:
			s.admin.SetBoard(b)
			// 任务级 gate：把本地白板接到调度器，派发前查准入。
			s.scheduler.SetGateBoard(b)
		case *RemoteBoard:
			s.admin.SetBoardProxy(b)
			// 补丁 C：远端白板同样要接任务级 gate —— 否则 Oracle 那种
			// 多 server 共用一本账的部署下，门完全不生效。
			s.scheduler.SetGateBoard(b)
			// P3：远端模式下把「记账」类写入（task_created / task_completed）
			// 挪到异步队列。那是一到两次 HTTP，白板抖动时单次可达 12 秒，
			// 卡在提交和完成处理路径上没有任何收益。
			//
			// 2026-11-29 实测：白板不可达 20 分钟，期间跑完的任务在账本里
			// 一条 task_completed 都没有 —— 同步写等于「白板一挂结果全丢」。
			lw := NewAsyncLedgerWriter(b, ledgerSpoolDir(cfg), logger)
			s.ledgerWriter = lw
			s.scheduler.SetLedgerWriter(lw)
			go lw.Run(s.baseCtx)
			logger.Info("ledger: async writer enabled (P3)",
				slog.String("spool", ledgerSpoolDir(cfg)))
		}
		s.wsServer.SetBoard(s.board)
		// P1-A：会话归档。未配置 REEF_TRACE_SESSION_DIRS 时返回 nil，零行为变化。
		s.wsServer.SetTraceArchiver(NewTraceArchiverFromEnv(traceArchiveBoardFrom(s.board), logger))
	}
	s.admin.SetWebSocketServer(s.wsServer)

	// Web UI dashboard
	s.ui = ui.NewHandler(s.registry, s.scheduler, time.Now(), logger)

	// Wire session persistence for the UI dashboard (P1-2/P1-3). When a JSONL
	// session directory is configured, meta.json writes survive restarts; when
	// a seahorse DB is configured, chatroom messages are persisted there and
	// session status endpoints become populated.
	if cfg.SessionDir != "" {
		if sessionStore, err := memory.NewJSONLStore(cfg.SessionDir); err == nil {
			s.ui.SetSessionStore(sessionStore)
		} else {
			logger.Error("failed to open JSONL session store for UI",
				slog.String("dir", cfg.SessionDir), slog.String("error", err.Error()))
		}
	}
	if cfg.SessionDBPath != "" {
		engine, err := seahorse.NewEngine(seahorse.Config{DBPath: cfg.SessionDBPath}, nil)
		if err != nil {
			logger.Error("failed to open seahorse engine for UI",
				slog.String("path", cfg.SessionDBPath), slog.String("error", err.Error()))
		} else {
			s.ui.SetSeahorseEngine(engine)
			s.ui.SetChatStore(ui.NewSeahorseChatStore(engine))
			// Import/export helper operates on the same JSONL directory.
			s.ui.SetReefSessionIO(ui.NewReefSessionIO(cfg.SessionDir, nil))
		}
	}

	// Bridge for in-process coordination tools
	s.bridge = NewServerBridge(s.scheduler, s.registry)

	// Post-init: affinity strategy needs the scheduler for task history
	if cfg.Strategy == "affinity" {
		s.scheduler.matchStrategy = NewAffinityStrategy(s.scheduler.TasksSnapshot)
	}

	// Timeout scanner
	timeoutInterval := time.Duration(cfg.TimeoutScanIntervalSec) * time.Second
	if timeoutInterval <= 0 {
		timeoutInterval = 10 * time.Second
	}
	s.timeoutScanner = NewTimeoutScanner(
		timeoutInterval,
		logger,
		s.scheduler,
		nil, // store is handled separately via OnTaskStateChanged
	)
	// Wire up store if available
	if sa, ok := s.queue.(storeAccess); ok {
		s.timeoutScanner.store = sa.Store()
	}

	return s
}

// Start begins listening on WebSocket and Admin ports.
func (s *Server) Start() error {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancelCtx = cancel

	// Load TLS config if enabled
	var tlsCfg *tls.Config
	if s.config.TLS != nil && s.config.TLS.Enabled {
		var err error
		tlsCfg, err = s.config.TLS.LoadTLSConfig()
		if err != nil {
			return fmt.Errorf("load TLS: %w", err)
		}
		s.logger.Info("TLS enabled")
	}

	// WebSocket HTTP server
	wsMux := http.NewServeMux()
	wsMux.Handle("/ws", s.wsServer)
	s.wsHTTPServer = &http.Server{
		Addr:    s.config.WebSocketAddr,
		Handler: wsMux,
	}

	// Admin HTTP server
	adminMux := http.NewServeMux()
	s.admin.RegisterRoutes(adminMux)
	s.ui.RegisterRoutes(adminMux)
	for _, fn := range s.extraRoutes {
		fn(adminMux)
	}
	// Capture the live mux so routes registered after Start() (via
	// RegisterRoutes) attach directly instead of being lost.
	s.adminMux = adminMux
	s.httpServer = &http.Server{
		Addr:    s.config.AdminAddr,
		Handler: adminMux,
	}

	// Start listeners
	wsListener, err := net.Listen("tcp", s.config.WebSocketAddr)
	if err != nil {
		return fmt.Errorf("websocket listen: %w", err)
	}
	adminListener, err := net.Listen("tcp", s.config.AdminAddr)
	if err != nil {
		return fmt.Errorf("admin listen: %w", err)
	}

	// Wrap with TLS if configured
	if tlsCfg != nil {
		wsListener = tls.NewListener(wsListener, tlsCfg)
		adminListener = tls.NewListener(adminListener, tlsCfg)
	}

	// Start the board lease sweeper only once listeners are up: an expiry
	// handled before the server can dispatch would just re-queue the task into
	// a scheduler nobody is feeding.
	if s.board != nil {
		s.board.SetExpireHandler(func(taskID, holder string) {
			if err := s.scheduler.RequeueExpired(taskID, holder); err != nil {
				s.logger.Warn("board: requeue after lease expiry failed",
					slog.String("task_id", taskID),
					slog.String("error", err.Error()))
			}
		})
		s.board.StartSweeper(ctx)
	}

	// Agent 注册表：announce 一次（幂等，静态信息没变就不写账本），
	// 之后每 30 秒发一次心跳 —— 心跳只更新内存，绝不写账本。
	s.startAgentRegistry(ctx)

	wsScheme := "ws"
	adminScheme := "http"
	if tlsCfg != nil {
		wsScheme = "wss"
		adminScheme = "https"
	}

	go func() {
		s.logger.Info("websocket server listening",
			slog.String("addr", s.config.WebSocketAddr),
			slog.String("scheme", wsScheme))
		if err := s.wsHTTPServer.Serve(wsListener); err != nil && err != http.ErrServerClosed {
			s.logger.Error("websocket server error", slog.String("error", err.Error()))
		}
	}()

	go func() {
		s.logger.Info("admin server listening",
			slog.String("addr", s.config.AdminAddr),
			slog.String("scheme", adminScheme))
		if err := s.httpServer.Serve(adminListener); err != nil && err != http.ErrServerClosed {
			s.logger.Error("admin server error", slog.String("error", err.Error()))
		}
	}()

	// Heartbeat scanner
	go s.heartbeatScanner(ctx)

	// Timeout scanner
	if s.timeoutScanner != nil {
		go s.timeoutScanner.Run(ctx)
	}

	return nil
}

// Stop gracefully shuts down the server.
func (s *Server) Stop() error {
	if s.cancelCtx != nil {
		s.cancelCtx()
	}

	// Stop timeout scanner
	if s.timeoutScanner != nil {
		s.timeoutScanner.Stop()
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if s.wsHTTPServer != nil {
		_ = s.wsHTTPServer.Shutdown(shutdownCtx)
	}
	if s.httpServer != nil {
		_ = s.httpServer.Shutdown(shutdownCtx)
	}

	// Close the board last so any in-flight event write lands before the file
	// is closed. Losing the final events of a run would leave the ledger with a
	// task stuck in "running" forever.
	if s.board != nil {
		if err := s.board.Close(); err != nil {
			s.logger.Warn("board: close ledger failed", slog.String("error", err.Error()))
		}
	}

	s.logger.Info("server stopped")
	return nil
}

// heartbeatScanner periodically checks for stale clients.
func (s *Server) heartbeatScanner(ctx context.Context) {
	ticker := time.NewTicker(s.config.HeartbeatScan)
	defer ticker.Stop()
	cleanupTicker := time.NewTicker(1 * time.Minute)
	defer cleanupTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-cleanupTicker.C:
			removed := s.registry.CleanupDisconnected(10 * time.Minute)
			if removed > 0 {
				s.logger.Info("cleaned up disconnected clients", slog.Int("count", removed))
			}
		case <-ticker.C:
			staleIDs := s.registry.ScanStale(s.config.HeartbeatTimeout)
			for _, id := range staleIDs {
				// Pause any in-flight tasks for this client (via locked scheduler method)
				for _, task := range s.scheduler.TasksSnapshot() {
					if task.AssignedClient == id && task.Status == reef.TaskRunning {
						_ = s.scheduler.HandleTaskPaused(task.ID, "disconnect")
					}
				}
			}
			// Also expire old queued tasks
			expired := s.queue.Expire(time.Now())
			for _, task := range expired {
				s.logger.Warn("task expired from queue", slog.String("task_id", task.ID))
				_ = s.scheduler.HandleTaskFailed(task.ID, &reef.TaskError{
					Type:    "expired",
					Message: "task expired from queue",
				}, nil)
			}
		}
	}
}

// Registry exposes the client registry for testing.
func (s *Server) Registry() *Registry { return s.registry }

// Scheduler exposes the task scheduler for testing.
func (s *Server) Scheduler() *Scheduler { return s.scheduler }

// Queue exposes the task queue for testing.
func (s *Server) Queue() Queue { return s.queue }

// WSServer exposes the WebSocket server for testing.
func (s *Server) WSServer() *WebSocketServer { return s.wsServer }

// AdminHandler exposes the admin server for external route registration.
func (s *Server) AdminHandler() *AdminServer { return s.admin }

// UIHandler exposes the UI handler for external access (e.g., event publishing).
func (s *Server) UIHandler() *ui.Handler { return s.ui }

// SetEvolutionHub sets the evolution hub and wires it into WebSocket server and admin server.
func (s *Server) SetEvolutionHub(hub *evolutionsrv.EvolutionHub) {
	s.evolutionHub = hub
	s.wsServer.SetEvolutionHub(hub)
	s.admin.SetEvolutionHub(hub)
}

// GetEvolutionHub returns the current evolution hub, or nil if not set.
func (s *Server) GetEvolutionHub() *evolutionsrv.EvolutionHub {
	return s.evolutionHub
}

// msgTaskDispatch creates a task_dispatch message populated from the full task.
func msgTaskDispatch(task *reef.Task) reef.Message {
	msg, _ := reef.NewMessage(reef.MsgTaskDispatch, task.ID, reef.TaskDispatchPayload{
		TaskID:         task.ID,
		Instruction:    task.Instruction,
		RequiredRole:   task.RequiredRole,
		RequiredSkills: task.RequiredSkills,
		MaxRetries:     task.MaxRetries,
		TimeoutMs:      task.TimeoutMs,
		ModelHint:      task.ModelHint,
		CreatedAt:      task.CreatedAt.UnixMilli(),
		ReplyTo:        task.ReplyTo,
		// 预算随派发下发：client 靠它建 Budget，硬闸才有电。
		BudgetTokens: task.BudgetTokens,
		MaxRounds:    task.MaxRounds,
		// 任务级 gate 也随派发下发。判据在 server（Task 上），
		// 但脚本只能在 client 的工作目录跑 —— 不下发，client 不知道该跑什么。
		GateRequired: task.GateRequired,
		GateScript:   task.GateScript,
	})
	return msg
}

// ============================================================================
// Agent 注册表：启动 announce + 30 秒内存心跳
// ============================================================================

// agentVersion 可由 ldflags 注入：
//
//	go build -ldflags "-X github.com/zhazhaku/reef/pkg/reef/server.agentVersion=v1.4.0"
//
// 未注入时用 Go 版本 + 架构当构建指纹 —— 至少能区分「同一份代码在不同机器上编译」。
var agentVersion = "dev"

func buildVersion() string {
	if agentVersion != "" && agentVersion != "dev" {
		return agentVersion
	}
	return "dev+" + runtime.Version() + "/" + runtime.GOARCH
}

// startAgentRegistry 在启动时把本机注册进白板，然后启动心跳 goroutine。
//
// 没配 REEF_AGENT_ID 就直接返回：白板不替 agent 编名字（用户 Q2=a：
// 名字写在各自配置里）。这样一个进程完全可以不参与注册表。
func (s *Server) startAgentRegistry(ctx context.Context) {
	agentID := strings.TrimSpace(os.Getenv("REEF_AGENT_ID"))
	if agentID == "" || s.board == nil {
		return
	}
	display := strings.TrimSpace(os.Getenv("REEF_AGENT_DISPLAY"))
	if display == "" {
		display = agentID
	}
	caps := collectCaps()
	info := AgentAnnounce{
		AgentID:   agentID,
		Display:   display,
		Addresses: parseAgentAddrs(os.Getenv("REEF_AGENT_ADDRS"), s.config.AdminAddr),
		Skills:    caps.Tools,
		Executors: s.executorIDs(),
		Version:   buildVersion(),
		Caps:      caps.Resources,
	}
	if err := s.board.Announce(info); err != nil {
		// 注册失败是运维事件：别的 agent 会查不到自己。
		s.logger.Warn("agent-registry: announce failed",
			slog.String("agent_id", agentID),
			slog.String("error", err.Error()))
	} else {
		s.logger.Info("agent-registry: announced",
			slog.String("agent_id", agentID),
			slog.String("display", display),
			slog.Int("skills", len(caps.Tools)),
			slog.Int("addresses", len(info.Addresses)))
	}

	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.board.AgentHeartbeat(agentID, s.activeTaskIDs(), s.currentLoad())
			}
		}
	}()
}

// executorIDs 是本 server 名下所有执行节点（client）的 id。
// 注册粒度是 server（用户 Q3=b）：client 作为 executors 附在一行里，不展开成多条。
func (s *Server) executorIDs() []string {
	clients := s.registry.List()
	out := make([]string, 0, len(clients))
	for _, c := range clients {
		out = append(out, c.ID)
	}
	sort.Strings(out)
	return out
}

// activeTaskIDs 是本 server 的 client 正在跑的任务。
//
// 用调度器快照而不是账本 claim 表：这块信息要能同时服务本地白板和远端白板
// 两种部署，而 AllClaims 只在本地 *Board 上存在。
func (s *Server) activeTaskIDs() []string {
	own := make(map[string]struct{}, 8)
	for _, c := range s.registry.List() {
		own[c.ID] = struct{}{}
	}
	out := make([]string, 0, 8)
	for _, t := range s.scheduler.TasksSnapshot() {
		if _, ok := own[t.AssignedClient]; !ok {
			continue
		}
		if t.Status == reef.TaskRunning {
			out = append(out, t.ID)
		}
	}
	sort.Strings(out)
	return out
}

// currentLoad 是本 server 名下 client 的负载总和。
func (s *Server) currentLoad() int {
	n := 0
	for _, c := range s.registry.List() {
		n += c.CurrentLoad
	}
	return n
}

// portFromAddr 从 ":8081" / "0.0.0.0:8081" 里取端口。
func portFromAddr(addr string) int {
	if i := strings.LastIndexByte(addr, ':'); i >= 0 {
		if p, err := strconv.Atoi(addr[i+1:]); err == nil {
			return p
		}
	}
	return 0
}

// parseAgentAddrs 解析 REEF_AGENT_ADDRS；为空时自动探测（探测失败就留空，
// 绝不编造地址）。
//
//	显式：  wg=10.8.0.1:8081,lan=192.168.50.173:8081
//	也接受：10.8.0.1:8081,192.168.50.173:8081（10.8.0.x 判 wg，其余判 lan）
func parseAgentAddrs(raw, adminAddr string) []AgentAddress {
	port := portFromAddr(adminAddr)
	if port <= 0 {
		port = 8081
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return detectAgentAddrs(port)
	}
	out := make([]AgentAddress, 0, 2)
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		kind := ""
		if i := strings.IndexByte(item, '='); i > 0 {
			kind = strings.ToLower(strings.TrimSpace(item[:i]))
			item = strings.TrimSpace(item[i+1:])
		}
		host, p := splitHostPort(item, port)
		if host == "" {
			continue
		}
		if kind == "" {
			kind = inferAddrKind(host)
		}
		out = append(out, AgentAddress{Kind: kind, Host: host, Port: p, Priority: len(out) + 1})
	}
	return out
}

// splitHostPort 拆 "host:port"；没写端口时用默认端口。
func splitHostPort(s string, defPort int) (string, int) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		if n, cErr := strconv.Atoi(p); cErr == nil && n > 0 {
			return h, n
		}
		return h, defPort
	}
	return s, defPort
}

// inferAddrKind：10.8.0.0/24 是 wg 网段（与本项目既有部署一致），其余按 lan。
func inferAddrKind(host string) string {
	if strings.HasPrefix(host, "10.8.0.") {
		return "wg"
	}
	return "lan"
}

// detectAgentAddrs 自动探测地址。
//
//	wg  ：wg0 接口的第一个 IPv4
//	lan ：默认路由出口地址（UDP dial 只让内核选路，不实际发包）
//
// 探测不到就返回空切片 —— 「不知道地址」比「编一个地址」诚实得多。
func detectAgentAddrs(port int) []AgentAddress {
	out := make([]AgentAddress, 0, 2)
	seen := map[string]struct{}{}
	add := func(kind, host string) {
		if host == "" || host == "<nil>" {
			return
		}
		if _, dup := seen[host]; dup {
			return
		}
		seen[host] = struct{}{}
		out = append(out, AgentAddress{Kind: kind, Host: host, Port: port, Priority: len(out) + 1})
	}

	if iface, err := net.InterfaceByName("wg0"); err == nil {
		if addrs, err := iface.Addrs(); err == nil {
			for _, a := range addrs {
				ipnet, ok := a.(*net.IPNet)
				if !ok {
					continue
				}
				if ip4 := ipnet.IP.To4(); ip4 != nil {
					add("wg", ip4.String())
					break
				}
			}
		}
	}

	if conn, err := net.Dial("udp", "1.1.1.1:53"); err == nil {
		if ua, ok := conn.LocalAddr().(*net.UDPAddr); ok {
			add("lan", ua.IP.String())
		}
		_ = conn.Close()
	}
	return out
}

// ledgerSpoolDir 决定 spool 文件放哪。
//
// 优先跟着 workspace 走（SessionDir 的父目录 = workspace），这样：
//
//	<workspace>/sessions  ->  <workspace>/ledger-spool
//
// 运维清理会话目录时能一眼看到 spool 在哪，不用去猜。
//
// 都没配时退回系统临时目录 —— spool 会在重启后失效，但总比没有强，
// 而且这种情况下场景本身就没配置好，日志里会有 warn。
func ledgerSpoolDir(cfg Config) string {
	if cfg.SessionDir != "" {
		return filepath.Join(filepath.Dir(cfg.SessionDir), "ledger-spool")
	}
	if cfg.BoardDir != "" {
		return filepath.Join(filepath.Dir(cfg.BoardDir), "ledger-spool")
	}
	return filepath.Join(os.TempDir(), "reef-ledger-spool")
}
