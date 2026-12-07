package gateway

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/zhazhaku/reef/pkg/agent"
	"github.com/zhazhaku/reef/pkg/audio/asr"
	"github.com/zhazhaku/reef/pkg/audio/tts"
	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/channels"
	_ "github.com/zhazhaku/reef/pkg/channels/dingtalk"
	_ "github.com/zhazhaku/reef/pkg/channels/discord"
	_ "github.com/zhazhaku/reef/pkg/channels/feishu"
	_ "github.com/zhazhaku/reef/pkg/channels/irc"
	_ "github.com/zhazhaku/reef/pkg/channels/line"
	_ "github.com/zhazhaku/reef/pkg/channels/maixcam"
	_ "github.com/zhazhaku/reef/pkg/channels/onebot"
	_ "github.com/zhazhaku/reef/pkg/channels/pico"
	_ "github.com/zhazhaku/reef/pkg/channels/qq"
	_ "github.com/zhazhaku/reef/pkg/channels/slack"
	"github.com/zhazhaku/reef/pkg/channels/swarm"
	_ "github.com/zhazhaku/reef/pkg/channels/swarm"
	_ "github.com/zhazhaku/reef/pkg/channels/teams_webhook"
	_ "github.com/zhazhaku/reef/pkg/channels/telegram"
	channelui "github.com/zhazhaku/reef/pkg/channels/ui"
	_ "github.com/zhazhaku/reef/pkg/channels/vk"
	_ "github.com/zhazhaku/reef/pkg/channels/wecom"
	_ "github.com/zhazhaku/reef/pkg/channels/weixin"
	_ "github.com/zhazhaku/reef/pkg/channels/whatsapp"
	_ "github.com/zhazhaku/reef/pkg/channels/whatsapp_native"
	"github.com/zhazhaku/reef/pkg/config"
	"github.com/zhazhaku/reef/pkg/cron"
	"github.com/zhazhaku/reef/pkg/devices"
	"github.com/zhazhaku/reef/pkg/health"
	"github.com/zhazhaku/reef/pkg/heartbeat"
	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/media"
	"github.com/zhazhaku/reef/pkg/netbind"
	"github.com/zhazhaku/reef/pkg/pid"
	"github.com/zhazhaku/reef/pkg/providers"
	"github.com/zhazhaku/reef/pkg/reef/lht"
	reefserver "github.com/zhazhaku/reef/pkg/reef/server"
	"github.com/zhazhaku/reef/pkg/reef/server/ui"
	"github.com/zhazhaku/reef/pkg/state"
	"github.com/zhazhaku/reef/pkg/tools"
)

const (
	serviceShutdownTimeout  = 30 * time.Second
	providerReloadTimeout   = 30 * time.Second
	gracefulShutdownTimeout = 15 * time.Second

	logPath   = "logs"
	panicFile = "gateway_panic.log"
	logFile   = "gateway.log"
)

type services struct {
	CronService      *cron.CronService
	HeartbeatService *heartbeat.HeartbeatService
	MediaStore       media.MediaStore
	ChannelManager   *channels.Manager
	DeviceService    *devices.Service
	HealthServer     *health.Server
	VoiceAgentCancel context.CancelFunc
	manualReloadChan chan struct{}
	reloading        atomic.Bool
	authToken        string
	reefServer       *reefserver.Server // background Reef server (coordinator mode)
	lhtRoleMgr       *lht.RoleManager   // LHT role configs (lht-gen/eval/rev) loaded at wiring time
}

// channelSenderAdapter adapts *channels.Manager to the reef ChannelSender interface.
type channelSenderAdapter struct {
	mgr *channels.Manager
}

func (a *channelSenderAdapter) Send(channel, chatID string, content string) error {
	return a.mgr.SendToChannel(context.Background(), channel, chatID, content)
}

// lhtLogNotifier implements lht.Notifier: it logs every notification and,
// when a send callback is wired, also delivers to the user's chat channel.
type lhtLogNotifier struct {
	send func(channel, chatID, text string)
}

func (n lhtLogNotifier) Send(channel, chatID, text string) {
	logger.InfoCF("lht", "notification", map[string]any{
		"channel": channel, "chat_id": chatID, "text": text,
	})
	if n.send != nil {
		n.send(channel, chatID, text)
	}
}

// lhtRoleNames are the three LHT sub-task roles wired into the engine.
var lhtRoleNames = []string{"lht-gen", "lht-eval", "lht-rev"}

// defaultLHTRolesDir is the project-root skills/roles directory used when the
// gateway home (REEF_HOME) does not contain the LHT role YAMLs (e.g. dev
// workspace where the module root differs from the runtime home).
const defaultLHTRolesDir = "/root/reef_server/.reef/workspace/picoclaw/skills/roles"

// lhtRolesDirFromHome returns the directory holding the LHT role YAMLs. It
// prefers the conventional home-relative location and falls back to the
// project-root skills/roles directory when the gateway runs from a different
// home.
func lhtRolesDirFromHome(homePath string) string {
	candidates := []string{
		filepath.Join(homePath, "skills", "roles"),
		defaultLHTRolesDir,
	}
	for _, dir := range candidates {
		if _, err := os.Stat(filepath.Join(dir, "lht-gen.yaml")); err == nil {
			return dir
		}
	}
	return candidates[0]
}

// wireLHTEngine connects the LHT engine into a running gateway: it injects
// the real executor (in-process ServerBridge), loads the three role configs
// (lht-gen / lht-eval / lht-rev), registers the REST/SSE routes and the
// /lht command handler, and recovers persisted non-terminal goals after a
// crash/restart.
func wireLHTEngine(
	svc *services,
	agentLoop *agent.AgentLoop,
	homePath string,
	serverToken string,
	reefSrv *reefserver.Server,
) {
	lhtStore := lht.NewStore(filepath.Join(homePath, "workspace", "longhorizon"))
	lhtNotifier := lhtLogNotifier{send: func(channel, chatID, text string) {
		if err := svc.ChannelManager.SendToChannel(context.Background(), channel, chatID, text); err != nil {
			logger.InfoCF("lht", "notification-send-failed", map[string]any{"channel": channel, "chat_id": chatID, "err": err.Error()})
		}
	}}
	lhtEngine := lht.NewEngine(lht.DefaultConfig(), lhtStore, lhtNotifier)

	// 1) Executor injection: LHT subtasks dispatch to the real in-process
	//    scheduler through the ServerBridge instead of the simulated one.
	if bridge := reefSrv.Bridge(); bridge != nil {
		lhtEngine.SetExecutor(lht.NewBridgeExecutor(bridge))
	} else {
		logger.InfoCF("lht", "executor-bridge-unavailable", map[string]any{"mode": "simulated"})
	}

	// 2) Three role configs (lht-gen / lht-eval / lht-rev): load and
	//    validate. Real Launch() is intentionally deferred to the future
	//    EXECUTING stage — spawning role processes here would create
	//    duplicate connections. EnsureRole failure is non-fatal.
	roleMgr := lht.NewRoleManager(lhtRolesDirFromHome(homePath))
	for _, roleName := range lhtRoleNames {
		if _, err := roleMgr.EnsureRole(roleName); err != nil {
			logger.InfoCF("lht", "role-ensure-failed", map[string]any{"role": roleName, "err": err.Error()})
		} else {
			logger.InfoCF("lht", "role-ensured", map[string]any{"role": roleName})
		}
	}
	svc.lhtRoleMgr = roleMgr

	lhtAPI := lht.NewAPIHandler(lhtEngine, lhtStore)
	reefSrv.RegisterRoutes(lhtAPI.RegisterRoutes)

	// Forward LHT events to the UI EventBus (lht.js listens on /api/v2/events).
	if uiHandler := reefSrv.UIHandler(); uiHandler != nil {
		uiBus := uiHandler.EventBus()
		origHook := lhtEngine.EventHook
		lhtEngine.EventHook = func(evt, goalID string, data any) {
			if origHook != nil {
				origHook(evt, goalID, data)
			}
			uiBus.Publish(ui.Event{Type: evt, Data: map[string]any{"goal_id": goalID, "data": data}})
		}
	}

	// /lht command family on message channels (with doctor health check).
	handler := lht.NewLhtHandler(lhtEngine)
	handler.SetDoctor(lht.NewDoctor(lhtStore).WithBaseURL("http://127.0.0.1:8081").WithEngine(lhtEngine))
	agentLoop.SetLhtHandler(handler)

	// 3) Crash recovery: reload persisted goals and resume non-terminal
	//    tasks after a restart. serverToken is reserved for future role
	//    Launch() calls.
	recovered := lhtEngine.Recover()
	logger.InfoCF("lht", "LHT engine recovered %d task(s)", map[string]any{"count": len(recovered), "server_token": serverToken != ""})
	for _, g := range recovered {
		lhtNotifier.Send("", "", fmt.Sprintf("[RECOVER] 已恢复任务 %s（状态: %s）", g.GoalID, g.State))
	}

	logger.InfoCF("lht", "LHT Engine wired (REST /api/v2/lht/* + SSE + /lht + executor + roles + recovery)", nil)
}

type startupBlockedProvider struct {
	reason string
}

func logChannelVoiceCapabilities(cm *channels.Manager, asrAvailable bool, ttsAvailable bool) {
	if cm == nil {
		return
	}

	names := cm.GetEnabledChannels()
	sort.Strings(names)
	for _, name := range names {
		ch, ok := cm.GetChannel(name)
		if !ok {
			continue
		}
		caps := channels.DetectVoiceCapabilities(name, ch, asrAvailable, ttsAvailable)
		logger.InfoCF("voice", "Channel voice capabilities", map[string]any{
			"channel": name,
			"asr":     caps.ASR,
			"tts":     caps.TTS,
		})
	}
}

func (p *startupBlockedProvider) Chat(
	_ context.Context,
	_ []providers.Message,
	_ []providers.ToolDefinition,
	_ string,
	_ map[string]any,
) (*providers.LLMResponse, error) {
	return nil, fmt.Errorf("%s", p.reason)
}

func (p *startupBlockedProvider) GetDefaultModel() string {
	return ""
}

// RunWithConfig starts the gateway runtime using an already-loaded configuration.
// This bypasses LoadConfig to avoid re-serializing SecureString fields.
func RunWithConfig(cfg *config.Config, debug bool, homePath string, allowEmptyStartup bool) (runErr error) {
	panicPath := filepath.Join(homePath, logPath, panicFile)
	panicFunc, err := logger.InitPanic(panicPath)
	if err != nil {
		return fmt.Errorf("error initializing panic log: %w", err)
	}
	defer panicFunc()

	if err = logger.EnableFileLogging(filepath.Join(homePath, logPath, logFile)); err != nil {
		logger.Fatal(fmt.Sprintf("error enabling file logging: %v", err))
	}
	defer logger.DisableFileLogging()

	if debug {
		logger.SetLevel(logger.DEBUG)
	} else {
		logger.SetLevelFromString(config.EffectiveGatewayLogLevel(cfg))
	}
	defer func() {
		if runErr != nil {
			logger.ErrorCF("gateway", "Gateway startup failed", map[string]any{
				"error":       runErr.Error(),
				"home_path":   homePath,
				"allow_empty": allowEmptyStartup,
				"debug":       debug,
			})
		}
	}()

	if err = preCheckConfig(cfg); err != nil {
		return fmt.Errorf("config pre-check failed: %w", err)
	}

	// Check for Reef Server mode
	if reefErr := runReefServerMode(cfg); reefErr != nil {
		return reefErr
	}

	// Debug mode permanently overrides the config log level to DEBUG.
	if debug {
		fmt.Println("🔍 Debug mode enabled")
	} else {
		effectiveLogLevel := config.EffectiveGatewayLogLevel(cfg)
		logger.SetLevelFromString(effectiveLogLevel)
		logger.Infof("Log level set to %q", effectiveLogLevel)
	}

	bindPlan, listenResult, err := openGatewayListeners(cfg.Gateway.Host, cfg.Gateway.Port)
	if err != nil {
		return fmt.Errorf("error opening gateway listeners: %w", err)
	}

	// Enforce singleton: write PID file with generated token.
	pidData, err := pid.WritePidFile(homePath, bindPlan.ProbeHost, cfg.Gateway.Port)
	if err != nil {
		logger.Warnf("write pid file failed: %v", err)
		for _, ln := range listenResult.Listeners {
			_ = ln.Close()
		}
		return fmt.Errorf("singleton check failed: %w", err)
	}
	defer pid.RemovePidFile(homePath)
	closeListeners := true
	defer func() {
		if !closeListeners {
			return
		}
		for _, ln := range listenResult.Listeners {
			_ = ln.Close()
		}
	}()

	provider, modelID, err := createStartupProvider(cfg, allowEmptyStartup)
	if err != nil {
		return fmt.Errorf("error creating provider: %w", err)
	}

	if modelID != "" {
		cfg.Agents.Defaults.ModelName = modelID
	}

	msgBus := bus.NewMessageBus()
	agentLoop := agent.NewAgentLoop(cfg, msgBus, provider)

	// If Hermes Coordinator mode, start Reef Server in background and
	// register coordination tools on the AgentLoop.
	var reefSrv *reefserver.Server
	if cfg.Hermes.IsCoordinator() {
		reefSrv = startReefServerBackground(cfg)
		if reefSrv != nil {
			bridge := reefSrv.Bridge()
			agentLoop.RegisterReefTools(bridge)
			// 事件驱动唤醒（docs/EVENT_DRIVEN_DESIGN_V1.md 的 A1）：
			// 把 agent 注入端点接上。未装配时 POST /api/v2/agent/inject 返回 503，
			// 所以对现有行为零影响。
			if adm := reefSrv.AdminHandler(); adm != nil {
				adm.SetAgentInjector(newAgentInjector(agentLoop), 50)
				logger.InfoCF("reef", "agent inject endpoint enabled (max 50 wakes/day)", nil)
			}
			logger.InfoCF("reef", "Reef coordination tools registered for Hermes Coordinator", nil)
		}
	}

	fmt.Println("\n📦 Agent Status:")
	startupInfo := agentLoop.GetStartupInfo()
	toolsInfo := startupInfo["tools"].(map[string]any)
	skillsInfo := startupInfo["skills"].(map[string]any)
	fmt.Printf("  • Tools: %d loaded\n", toolsInfo["count"])
	fmt.Printf("  • Skills: %d/%d available\n", skillsInfo["available"], skillsInfo["total"])

	logger.InfoCF("agent", "Agent initialized",
		map[string]any{
			"tools_count":      toolsInfo["count"],
			"skills_total":     skillsInfo["total"],
			"skills_available": skillsInfo["available"],
		})

	runningServices, err := setupAndStartServices(cfg, agentLoop, msgBus, pidData.Token, listenResult)
	if err != nil {
		return err
	}
	closeListeners = false

	// Wire GatewayBridge so task results are delivered back to chat channels.
	if reefSrv != nil {
		runningServices.reefServer = reefSrv
		// 通知端点必须在 services 起来之后装配：ChannelManager 是在
		// setupAndStartServices 里创建的，在那之前它还是 nil。
		if adm := reefSrv.AdminHandler(); adm != nil && runningServices.ChannelManager != nil {
			adm.SetNotifier(newAgentNotifier(runningServices.ChannelManager))
			logger.InfoCF("reef", "agent notify endpoint enabled", nil)
		}
		gb := reefserver.NewGatewayBridge(reefSrv.Scheduler(), nil)
		gb.SetChannelSender(&channelSenderAdapter{mgr: runningServices.ChannelManager})
		_ = gb.Start(context.Background())
		logger.InfoCF("reef", "GatewayBridge wired for result delivery", nil)
		// ── UI live-step bridge: forward bus outbound (thought/tool_call/
		// tool_feedback/final) to the UI SSE event bus (阶段 B B2).
		if uiHandler := reefSrv.UIHandler(); uiHandler != nil {
			uiHandler.StartBridge(msgBus)
			logger.InfoCF("ui", "UI agent-step bridge started", nil)
			// Wire the in-process UI channel to the UI handler so that UI chat
			// session messages can trigger agent execution (阶段 C 生产接线 P2-1).
			if uiCh, ok := runningServices.ChannelManager.GetChannel("ui"); ok {
				if uc, ok := uiCh.(*channelui.UIChannel); ok {
					uiHandler.SetUIChannel(uc)
					logger.InfoCF("ui", "UI channel wired to UI handler", nil)
				}
			}
		}
		// ── LHT Engine wiring (executor + roles + recovery + REST/SSE + /lht) ──
		wireLHTEngine(runningServices, agentLoop, homePath, pidData.Token, reefSrv)
	}

	// Setup manual reload channel for /reload endpoint
	manualReloadChan := make(chan struct{}, 1)
	runningServices.manualReloadChan = manualReloadChan
	reloadTrigger := func() error {
		if !runningServices.reloading.CompareAndSwap(false, true) {
			return fmt.Errorf("reload already in progress")
		}
		select {
		case manualReloadChan <- struct{}{}:
			return nil
		default:
			runningServices.reloading.Store(false)
			return fmt.Errorf("reload already queued")
		}
	}
	runningServices.HealthServer.SetReloadFunc(reloadTrigger)
	agentLoop.SetReloadFunc(reloadTrigger)

	for _, bindHost := range listenResult.BindHosts {
		fmt.Printf("✓ Gateway started on %s\n", net.JoinHostPort(bindHost, strconv.Itoa(cfg.Gateway.Port)))
	}
	fmt.Println("Press Ctrl+C to stop")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go agentLoop.Run(ctx)

	// Wire SwarmChannel to AgentLoop for event observation
	if swarmCh, ok := runningServices.ChannelManager.GetChannel("swarm"); ok {
		if sc, ok := swarmCh.(*swarm.SwarmChannel); ok {
			sc.SetAgentLoop(agentLoop)
		}
	}

	var configReloadChan <-chan *config.Config
	stopWatch := func() {}
	if cfg.Gateway.HotReload {
		// Hot reload via RunWithConfig requires a config path; use workspace dir.
		configPath := filepath.Join(homePath, "config.json")
		configReloadChan, stopWatch = setupConfigWatcherPolling(configPath, debug)
		logger.Info("Config hot reload enabled")
	}
	defer stopWatch()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	for {
		select {
		case <-sigChan:
			logger.Info("Shutting down...")
			shutdownGateway(runningServices, agentLoop, provider, true)
			return nil
		case newCfg := <-configReloadChan:
			if !runningServices.reloading.CompareAndSwap(false, true) {
				logger.Warn("Config reload skipped: another reload is in progress")
				continue
			}
			err := executeReload(ctx, agentLoop, newCfg, &provider, runningServices, msgBus, allowEmptyStartup, debug)
			if err != nil {
				logger.Errorf("Config reload failed: %v", err)
			}
		case <-manualReloadChan:
			logger.Info("Manual reload triggered via /reload endpoint")
			configPath := filepath.Join(homePath, "config.json")
			newCfg, err := config.LoadConfig(configPath)
			if err != nil {
				logger.Errorf("Error loading config for manual reload: %v", err)
				runningServices.reloading.Store(false)
				continue
			}
			if err = newCfg.ValidateModelList(); err != nil {
				logger.Errorf("Config validation failed: %v", err)
				runningServices.reloading.Store(false)
				continue
			}
			err = executeReload(ctx, agentLoop, newCfg, &provider, runningServices, msgBus, allowEmptyStartup, debug)
			if err != nil {
				logger.Errorf("Manual reload failed: %v", err)
			} else {
				logger.Info("Manual reload completed successfully")
			}
		}
	}
}

// Run starts the gateway runtime using the configuration loaded from configPath.
func Run(debug bool, homePath, configPath string, allowEmptyStartup bool) (runErr error) {
	panicPath := filepath.Join(homePath, logPath, panicFile)
	panicFunc, err := logger.InitPanic(panicPath)
	if err != nil {
		return fmt.Errorf("error initializing panic log: %w", err)
	}
	defer panicFunc()

	if err = logger.EnableFileLogging(filepath.Join(homePath, logPath, logFile)); err != nil {
		logger.Fatal(fmt.Sprintf("error enabling file logging: %v", err))
	}
	defer logger.DisableFileLogging()

	if debug {
		logger.SetLevel(logger.DEBUG)
	} else {
		logger.SetLevelFromString(config.ResolveGatewayLogLevel(configPath))
	}
	defer func() {
		if runErr != nil {
			logger.ErrorCF("gateway", "Gateway startup failed", map[string]any{
				"config_path": configPath,
				"error":       runErr.Error(),
				"home_path":   homePath,
				"allow_empty": allowEmptyStartup,
				"debug":       debug,
			})
		}
	}()

	cfg, err := config.LoadConfig(configPath)
	if err != nil {
		return fmt.Errorf("error loading config: %w", err)
	}

	if err = preCheckConfig(cfg); err != nil {
		return fmt.Errorf("config pre-check failed: %w", err)
	}

	// Check for Reef Server mode — if swarm channel is configured with mode=server,
	// start the Reef Server instead of the normal gateway.
	if reefErr := runReefServerMode(cfg); reefErr != nil {
		return reefErr
	}

	// Debug mode permanently overrides the config log level to DEBUG.
	if debug {
		fmt.Println("🔍 Debug mode enabled")
	} else {
		effectiveLogLevel := config.EffectiveGatewayLogLevel(cfg)
		logger.SetLevelFromString(effectiveLogLevel)
		logger.Infof("Log level set to %q", effectiveLogLevel)
	}

	bindPlan, listenResult, err := openGatewayListeners(cfg.Gateway.Host, cfg.Gateway.Port)
	if err != nil {
		return fmt.Errorf("error opening gateway listeners: %w", err)
	}

	// Enforce singleton: write PID file with generated token.
	pidData, err := pid.WritePidFile(homePath, bindPlan.ProbeHost, cfg.Gateway.Port)
	if err != nil {
		logger.Warnf("write pid file failed: %v", err)
		for _, ln := range listenResult.Listeners {
			_ = ln.Close()
		}
		return fmt.Errorf("singleton check failed: %w", err)
	}
	defer pid.RemovePidFile(homePath)
	closeListeners := true
	defer func() {
		if !closeListeners {
			return
		}
		for _, ln := range listenResult.Listeners {
			_ = ln.Close()
		}
	}()

	provider, modelID, err := createStartupProvider(cfg, allowEmptyStartup)
	if err != nil {
		return fmt.Errorf("error creating provider: %w", err)
	}

	if modelID != "" {
		cfg.Agents.Defaults.ModelName = modelID
	}

	msgBus := bus.NewMessageBus()
	agentLoop := agent.NewAgentLoop(cfg, msgBus, provider)

	// If Hermes Coordinator mode, start Reef Server in background and
	// register coordination tools on the AgentLoop.
	var reefSrv *reefserver.Server
	if cfg.Hermes.IsCoordinator() {
		reefSrv = startReefServerBackground(cfg)
		if reefSrv != nil {
			bridge := reefSrv.Bridge()
			agentLoop.RegisterReefTools(bridge)
			// 事件驱动唤醒（docs/EVENT_DRIVEN_DESIGN_V1.md 的 A1）：
			// 把 agent 注入端点接上。未装配时 POST /api/v2/agent/inject 返回 503，
			// 所以对现有行为零影响。
			if adm := reefSrv.AdminHandler(); adm != nil {
				adm.SetAgentInjector(newAgentInjector(agentLoop), 50)
				logger.InfoCF("reef", "agent inject endpoint enabled (max 50 wakes/day)", nil)
			}
			logger.InfoCF("reef", "Reef coordination tools registered for Hermes Coordinator", nil)
		}
	}

	fmt.Println("\n📦 Agent Status:")
	startupInfo := agentLoop.GetStartupInfo()
	toolsInfo := startupInfo["tools"].(map[string]any)
	skillsInfo := startupInfo["skills"].(map[string]any)
	fmt.Printf("  • Tools: %d loaded\n", toolsInfo["count"])
	fmt.Printf("  • Skills: %d/%d available\n", skillsInfo["available"], skillsInfo["total"])

	logger.InfoCF("agent", "Agent initialized",
		map[string]any{
			"tools_count":      toolsInfo["count"],
			"skills_total":     skillsInfo["total"],
			"skills_available": skillsInfo["available"],
		})

	runningServices, err := setupAndStartServices(cfg, agentLoop, msgBus, pidData.Token, listenResult)
	if err != nil {
		return err
	}
	closeListeners = false

	// Wire GatewayBridge so task results are delivered back to chat channels.
	if reefSrv != nil {
		runningServices.reefServer = reefSrv
		// 通知端点必须在 services 起来之后装配：ChannelManager 是在
		// setupAndStartServices 里创建的，在那之前它还是 nil。
		if adm := reefSrv.AdminHandler(); adm != nil && runningServices.ChannelManager != nil {
			adm.SetNotifier(newAgentNotifier(runningServices.ChannelManager))
			logger.InfoCF("reef", "agent notify endpoint enabled", nil)
		}
		gb := reefserver.NewGatewayBridge(reefSrv.Scheduler(), nil)
		gb.SetChannelSender(&channelSenderAdapter{mgr: runningServices.ChannelManager})
		_ = gb.Start(context.Background())
		logger.InfoCF("reef", "GatewayBridge wired for result delivery", nil)
		// ── UI live-step bridge: forward bus outbound (thought/tool_call/
		// tool_feedback/final) to the UI SSE event bus (阶段 B B2).
		if uiHandler := reefSrv.UIHandler(); uiHandler != nil {
			uiHandler.StartBridge(msgBus)
			logger.InfoCF("ui", "UI agent-step bridge started", nil)
			// Wire the in-process UI channel to the UI handler so that UI chat
			// session messages can trigger agent execution (阶段 C 生产接线 P2-1).
			if uiCh, ok := runningServices.ChannelManager.GetChannel("ui"); ok {
				if uc, ok := uiCh.(*channelui.UIChannel); ok {
					uiHandler.SetUIChannel(uc)
					logger.InfoCF("ui", "UI channel wired to UI handler", nil)
				}
			}
		}
		// ── LHT Engine wiring (executor + roles + recovery + REST/SSE + /lht) ──
		wireLHTEngine(runningServices, agentLoop, homePath, pidData.Token, reefSrv)
	}

	// Setup manual reload channel for /reload endpoint
	manualReloadChan := make(chan struct{}, 1)
	runningServices.manualReloadChan = manualReloadChan
	reloadTrigger := func() error {
		if !runningServices.reloading.CompareAndSwap(false, true) {
			return fmt.Errorf("reload already in progress")
		}
		select {
		case manualReloadChan <- struct{}{}:
			return nil
		default:
			// Should not happen, but reset flag if channel is full
			runningServices.reloading.Store(false)
			return fmt.Errorf("reload already queued")
		}
	}
	runningServices.HealthServer.SetReloadFunc(reloadTrigger)
	agentLoop.SetReloadFunc(reloadTrigger)

	for _, bindHost := range listenResult.BindHosts {
		fmt.Printf("✓ Gateway started on %s\n", net.JoinHostPort(bindHost, strconv.Itoa(cfg.Gateway.Port)))
	}
	fmt.Println("Press Ctrl+C to stop")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go agentLoop.Run(ctx)

	// Wire SwarmChannel to AgentLoop for event observation
	if swarmCh, ok := runningServices.ChannelManager.GetChannel("swarm"); ok {
		if sc, ok := swarmCh.(*swarm.SwarmChannel); ok {
			sc.SetAgentLoop(agentLoop)
		}
	}

	var configReloadChan <-chan *config.Config
	stopWatch := func() {}
	if cfg.Gateway.HotReload {
		configReloadChan, stopWatch = setupConfigWatcherPolling(configPath, debug)
		logger.Info("Config hot reload enabled")
	}
	defer stopWatch()

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)

	for {
		select {
		case <-sigChan:
			logger.Info("Shutting down...")
			shutdownGateway(runningServices, agentLoop, provider, true)
			return nil
		case newCfg := <-configReloadChan:
			if !runningServices.reloading.CompareAndSwap(false, true) {
				logger.Warn("Config reload skipped: another reload is in progress")
				continue
			}
			err := executeReload(ctx, agentLoop, newCfg, &provider, runningServices, msgBus, allowEmptyStartup, debug)
			if err != nil {
				logger.Errorf("Config reload failed: %v", err)
			}
		case <-manualReloadChan:
			logger.Info("Manual reload triggered via /reload endpoint")
			newCfg, err := config.LoadConfig(configPath)
			if err != nil {
				logger.Errorf("Error loading config for manual reload: %v", err)
				runningServices.reloading.Store(false)
				continue
			}
			if err = newCfg.ValidateModelList(); err != nil {
				logger.Errorf("Config validation failed: %v", err)
				runningServices.reloading.Store(false)
				continue
			}
			err = executeReload(ctx, agentLoop, newCfg, &provider, runningServices, msgBus, allowEmptyStartup, debug)
			if err != nil {
				logger.Errorf("Manual reload failed: %v", err)
			} else {
				logger.Info("Manual reload completed successfully")
			}
		}
	}
}

func preCheckConfig(cfg *config.Config) error {
	if cfg.Gateway.Port <= 0 || cfg.Gateway.Port > 65535 {
		return fmt.Errorf("invalid gateway port: %d, port must be between 1 and 65535", cfg.Gateway.Port)
	}
	return nil
}

func executeReload(
	ctx context.Context,
	agentLoop *agent.AgentLoop,
	newCfg *config.Config,
	provider *providers.LLMProvider,
	runningServices *services,
	msgBus *bus.MessageBus,
	allowEmptyStartup bool,
	debug bool,
) error {
	defer runningServices.reloading.Store(false)

	return handleConfigReload(ctx, agentLoop, newCfg, provider, runningServices, msgBus, allowEmptyStartup, debug)
}

func createStartupProvider(
	cfg *config.Config,
	allowEmptyStartup bool,
) (providers.LLMProvider, string, error) {
	modelName := cfg.Agents.Defaults.GetModelName()
	if modelName == "" && allowEmptyStartup {
		reason := "no default model configured; gateway started in limited mode"
		fmt.Printf("⚠ Warning: %s\n", reason)
		logger.WarnCF("gateway", "Gateway started without default model", map[string]any{
			"limited_mode": true,
		})
		return &startupBlockedProvider{reason: reason}, "", nil
	}

	return providers.CreateProvider(cfg)
}

func setupAndStartServices(
	cfg *config.Config,
	agentLoop *agent.AgentLoop,
	msgBus *bus.MessageBus,
	authToken string,
	listenResult netbind.OpenResult,
) (*services, error) {
	runningServices := &services{}

	execTimeout := time.Duration(cfg.Tools.Cron.ExecTimeoutMinutes) * time.Minute
	var err error
	runningServices.CronService, err = setupCronTool(
		agentLoop,
		msgBus,
		cfg.WorkspacePath(),
		cfg.Agents.Defaults.RestrictToWorkspace,
		execTimeout,
		cfg,
	)
	if err != nil {
		return nil, fmt.Errorf("error setting up cron service: %w", err)
	}
	if err = runningServices.CronService.Start(); err != nil {
		return nil, fmt.Errorf("error starting cron service: %w", err)
	}
	fmt.Println("✓ Cron service started")

	runningServices.HeartbeatService = heartbeat.NewHeartbeatService(
		cfg.WorkspacePath(),
		cfg.Heartbeat.Interval,
		cfg.Heartbeat.Enabled,
	)
	runningServices.HeartbeatService.SetBus(msgBus)
	runningServices.HeartbeatService.SetHandler(createHeartbeatHandler(agentLoop))
	if err = runningServices.HeartbeatService.Start(); err != nil {
		return nil, fmt.Errorf("error starting heartbeat service: %w", err)
	}
	fmt.Println("✓ Heartbeat service started")

	runningServices.MediaStore = media.NewFileMediaStoreWithCleanup(media.MediaCleanerConfig{
		Enabled:  cfg.Tools.MediaCleanup.Enabled,
		MaxAge:   time.Duration(cfg.Tools.MediaCleanup.MaxAge) * time.Minute,
		Interval: time.Duration(cfg.Tools.MediaCleanup.Interval) * time.Minute,
	})
	if fms, ok := runningServices.MediaStore.(*media.FileMediaStore); ok {
		fms.Start()
	}

	runningServices.ChannelManager, err = channels.NewManager(cfg, msgBus, runningServices.MediaStore)
	if err != nil {
		if fms, ok := runningServices.MediaStore.(*media.FileMediaStore); ok {
			fms.Stop()
		}
		return nil, fmt.Errorf("error creating channel manager: %w", err)
	}

	agentLoop.SetChannelManager(runningServices.ChannelManager)
	agentLoop.SetMediaStore(runningServices.MediaStore)

	transcriber := asr.DetectTranscriber(cfg)
	if transcriber != nil {
		agentLoop.SetTranscriber(transcriber)
		logger.InfoCF("voice", "Transcription enabled (agent-level)", map[string]any{"provider": transcriber.Name()})
	}

	ttsAvailable := tts.DetectTTS(cfg) != nil

	enabledChannels := runningServices.ChannelManager.GetEnabledChannels()
	if len(enabledChannels) > 0 {
		fmt.Printf("✓ Channels enabled: %s\n", enabledChannels)
	} else {
		fmt.Println("⚠ Warning: No channels enabled")
	}

	runningServices.authToken = authToken
	runningServices.HealthServer = health.NewServer(listenResult.ProbeHost, cfg.Gateway.Port, authToken)

	var listenAddr string
	if len(listenResult.Listeners) > 0 {
		listenAddr = listenResult.Listeners[0].Addr().String()
	} else {
		listenAddr = net.JoinHostPort(listenResult.ProbeHost, strconv.Itoa(cfg.Gateway.Port))
	}
	runningServices.ChannelManager.SetupHTTPServerListeners(
		listenResult.Listeners,
		listenAddr,
		runningServices.HealthServer,
	)

	if err = runningServices.ChannelManager.StartAll(context.Background()); err != nil {
		return nil, fmt.Errorf("error starting channels: %w", err)
	}

	logChannelVoiceCapabilities(runningServices.ChannelManager, transcriber != nil, ttsAvailable)

	if transcriber != nil {
		// Start Voice Agent Orchestrator after channels are ready.
		vaCtx, vaCancel := context.WithCancel(context.Background())
		runningServices.VoiceAgentCancel = vaCancel
		voiceAgent := asr.NewAgent(msgBus, transcriber)
		voiceAgent.Start(vaCtx)
	}

	healthAddr := net.JoinHostPort(listenResult.ProbeHost, strconv.Itoa(cfg.Gateway.Port))
	fmt.Printf(
		"✓ Health endpoints available at http://%s/health, /ready and /reload (POST)\n",
		healthAddr,
	)

	stateManager := state.NewManager(cfg.WorkspacePath())
	runningServices.DeviceService = devices.NewService(devices.Config{
		Enabled:    cfg.Devices.Enabled,
		MonitorUSB: cfg.Devices.MonitorUSB,
	}, stateManager)
	runningServices.DeviceService.SetBus(msgBus)
	if err = runningServices.DeviceService.Start(context.Background()); err != nil {
		logger.ErrorCF("device", "Error starting device service", map[string]any{"error": err.Error()})
	} else if cfg.Devices.Enabled {
		fmt.Println("✓ Device event service started")
	}

	return runningServices, nil
}

func stopAndCleanupServices(runningServices *services, shutdownTimeout time.Duration, isReload bool) {
	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()

	// reload should not stop channel manager
	if !isReload && runningServices.ChannelManager != nil {
		runningServices.ChannelManager.StopAll(shutdownCtx)
	}
	if runningServices.VoiceAgentCancel != nil {
		runningServices.VoiceAgentCancel()
	}
	if runningServices.DeviceService != nil {
		runningServices.DeviceService.Stop()
	}
	if runningServices.HeartbeatService != nil {
		runningServices.HeartbeatService.Stop()
	}
	if runningServices.CronService != nil {
		runningServices.CronService.Stop()
	}
	if runningServices.MediaStore != nil {
		if fms, ok := runningServices.MediaStore.(*media.FileMediaStore); ok {
			fms.Stop()
		}
	}
}

func shutdownGateway(
	runningServices *services,
	agentLoop *agent.AgentLoop,
	provider providers.LLMProvider,
	fullShutdown bool,
) {
	if cp, ok := provider.(providers.StatefulProvider); ok && fullShutdown {
		cp.Close()
	}

	stopAndCleanupServices(runningServices, gracefulShutdownTimeout, false)

	agentLoop.Stop()
	agentLoop.Close()

	logger.Info("✓ Gateway stopped")
}

func handleConfigReload(
	ctx context.Context,
	al *agent.AgentLoop,
	newCfg *config.Config,
	providerRef *providers.LLMProvider,
	runningServices *services,
	msgBus *bus.MessageBus,
	allowEmptyStartup bool,
	debug bool,
) error {
	logger.Info("🔄 Config file changed, reloading...")

	newModel := newCfg.Agents.Defaults.ModelName

	logger.Infof(" New model is '%s', recreating provider...", newModel)

	logger.Info("  Stopping all services...")
	stopAndCleanupServices(runningServices, serviceShutdownTimeout, true)

	newProvider, newModelID, err := createStartupProvider(newCfg, allowEmptyStartup)
	if err != nil {
		logger.Errorf("  ⚠ Error creating new provider: %v", err)
		logger.Warn("  Attempting to restart services with old provider and config...")
		if restartErr := restartServices(al, runningServices, msgBus); restartErr != nil {
			logger.Errorf("  ⚠ Failed to restart services: %v", restartErr)
		}
		return fmt.Errorf("error creating new provider: %w", err)
	}

	if newModelID != "" {
		newCfg.Agents.Defaults.ModelName = newModelID
	}

	reloadCtx, reloadCancel := context.WithTimeout(context.Background(), providerReloadTimeout)
	defer reloadCancel()

	if err := al.ReloadProviderAndConfig(reloadCtx, newProvider, newCfg); err != nil {
		logger.Errorf("  ⚠ Error reloading agent loop: %v", err)
		if cp, ok := newProvider.(providers.StatefulProvider); ok {
			cp.Close()
		}
		logger.Warn("  Attempting to restart services with old provider and config...")
		if restartErr := restartServices(al, runningServices, msgBus); restartErr != nil {
			logger.Errorf("  ⚠ Failed to restart services: %v", restartErr)
		}
		return fmt.Errorf("error reloading agent loop: %w", err)
	}

	*providerRef = newProvider

	logger.Info("  Restarting all services with new configuration...")
	if err := restartServices(al, runningServices, msgBus); err != nil {
		logger.Errorf("  ⚠ Error restarting services: %v", err)
		return fmt.Errorf("error restarting services: %w", err)
	}

	logger.Info("  ✓ Provider, configuration, and services reloaded successfully (thread-safe)")

	// Debug mode permanently overrides the config log level to DEBUG.
	if !debug {
		// Update log level last so that reload-related info/warn logs above are not suppressed.
		effectiveLogLevel := config.EffectiveGatewayLogLevel(newCfg)
		logger.SetLevelFromString(effectiveLogLevel)
		logger.Infof("Log level changing from current to %q", effectiveLogLevel)
	}

	return nil
}

func restartServices(
	al *agent.AgentLoop,
	runningServices *services,
	msgBus *bus.MessageBus,
) error {
	cfg := al.GetConfig()

	execTimeout := time.Duration(cfg.Tools.Cron.ExecTimeoutMinutes) * time.Minute
	var err error
	runningServices.CronService, err = setupCronTool(
		al,
		msgBus,
		cfg.WorkspacePath(),
		cfg.Agents.Defaults.RestrictToWorkspace,
		execTimeout,
		cfg,
	)
	if err != nil {
		return fmt.Errorf("error restarting cron service: %w", err)
	}
	if err = runningServices.CronService.Start(); err != nil {
		return fmt.Errorf("error restarting cron service: %w", err)
	}
	fmt.Println("  ✓ Cron service restarted")

	runningServices.HeartbeatService = heartbeat.NewHeartbeatService(
		cfg.WorkspacePath(),
		cfg.Heartbeat.Interval,
		cfg.Heartbeat.Enabled,
	)
	runningServices.HeartbeatService.SetBus(msgBus)
	runningServices.HeartbeatService.SetHandler(createHeartbeatHandler(al))
	if err = runningServices.HeartbeatService.Start(); err != nil {
		return fmt.Errorf("error restarting heartbeat service: %w", err)
	}
	fmt.Println("  ✓ Heartbeat service restarted")

	runningServices.MediaStore = media.NewFileMediaStoreWithCleanup(media.MediaCleanerConfig{
		Enabled:  cfg.Tools.MediaCleanup.Enabled,
		MaxAge:   time.Duration(cfg.Tools.MediaCleanup.MaxAge) * time.Minute,
		Interval: time.Duration(cfg.Tools.MediaCleanup.Interval) * time.Minute,
	})
	if fms, ok := runningServices.MediaStore.(*media.FileMediaStore); ok {
		fms.Start()
	}
	al.SetMediaStore(runningServices.MediaStore)

	al.SetChannelManager(runningServices.ChannelManager)

	if err = runningServices.ChannelManager.Reload(context.Background(), cfg); err != nil {
		return fmt.Errorf("error reload channels: %w", err)
	}
	fmt.Println("  ✓ Channels restarted.")

	enabledChannels := runningServices.ChannelManager.GetEnabledChannels()
	if len(enabledChannels) > 0 {
		fmt.Printf("  ✓ Channels enabled: %s\n", enabledChannels)
	} else {
		fmt.Println("  ⚠ Warning: No channels enabled")
	}

	stateManager := state.NewManager(cfg.WorkspacePath())
	runningServices.DeviceService = devices.NewService(devices.Config{
		Enabled:    cfg.Devices.Enabled,
		MonitorUSB: cfg.Devices.MonitorUSB,
	}, stateManager)
	runningServices.DeviceService.SetBus(msgBus)
	if err := runningServices.DeviceService.Start(context.Background()); err != nil {
		logger.WarnCF("device", "Failed to restart device service", map[string]any{"error": err.Error()})
	} else if cfg.Devices.Enabled {
		fmt.Println("  ✓ Device event service restarted")
	}

	transcriber := asr.DetectTranscriber(cfg)
	al.SetTranscriber(transcriber)
	if transcriber != nil {
		logger.InfoCF("voice", "Transcription re-enabled (agent-level)", map[string]any{"provider": transcriber.Name()})

		// Start Voice Agent Orchestrator on reload
		vaCtx, vaCancel := context.WithCancel(context.Background())
		runningServices.VoiceAgentCancel = vaCancel
		voiceAgent := asr.NewAgent(msgBus, transcriber)
		voiceAgent.Start(vaCtx)
	} else {
		logger.InfoCF("voice", "Transcription disabled", nil)
	}

	ttsAvailable := tts.DetectTTS(cfg) != nil
	logChannelVoiceCapabilities(runningServices.ChannelManager, transcriber != nil, ttsAvailable)
	// NOTE: PID file is written once at startup and not updated on reload.
	// Changing the gateway listen address requires a full restart.

	return nil
}

func setupConfigWatcherPolling(configPath string, debug bool) (chan *config.Config, func()) {
	configChan := make(chan *config.Config, 1)
	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()

		lastModTime := getFileModTime(configPath)
		lastSize := getFileSize(configPath)

		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				currentModTime := getFileModTime(configPath)
				currentSize := getFileSize(configPath)

				if currentModTime.After(lastModTime) || currentSize != lastSize {
					if debug {
						logger.Debugf("🔍 Config file change detected")
					}

					time.Sleep(500 * time.Millisecond)

					lastModTime = currentModTime
					lastSize = currentSize

					newCfg, err := config.LoadConfig(configPath)
					if err != nil {
						logger.Errorf("⚠ Error loading new config: %v", err)
						logger.Warn("  Using previous valid config")
						continue
					}

					if err := newCfg.ValidateModelList(); err != nil {
						logger.Errorf("  ⚠ New config validation failed: %v", err)
						logger.Warn("  Using previous valid config")
						continue
					}

					logger.Info("✓ Config file validated and loaded")

					select {
					case configChan <- newCfg:
					default:
						logger.Warn("⚠ Previous config reload still in progress, skipping")
					}
				}
			case <-stop:
				return
			}
		}
	}()

	stopFunc := func() {
		close(stop)
		wg.Wait()
	}

	return configChan, stopFunc
}

func getFileModTime(path string) time.Time {
	info, err := os.Stat(path)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime()
}

func getFileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func setupCronTool(
	agentLoop *agent.AgentLoop,
	msgBus *bus.MessageBus,
	workspace string,
	restrict bool,
	execTimeout time.Duration,
	cfg *config.Config,
) (*cron.CronService, error) {
	cronStorePath := filepath.Join(workspace, "cron", "jobs.json")

	cronService := cron.NewCronService(cronStorePath, nil)

	var cronTool *tools.CronTool
	if cfg.Tools.IsToolEnabled("cron") {
		var err error
		cronTool, err = tools.NewCronTool(cronService, agentLoop, msgBus, workspace, restrict, execTimeout, cfg)
		if err != nil {
			return nil, fmt.Errorf("critical error during CronTool initialization: %w", err)
		}

		agentLoop.RegisterTool(cronTool)
	}

	if cronTool != nil {
		cronService.SetOnJob(func(job *cron.CronJob) (string, error) {
			result := cronTool.ExecuteJob(context.Background(), job)
			return result, nil
		})
	}

	return cronService, nil
}

func createHeartbeatHandler(agentLoop *agent.AgentLoop) func(prompt, channel, chatID string) *tools.ToolResult {
	return func(prompt, channel, chatID string) *tools.ToolResult {
		if channel == "" || chatID == "" {
			channel, chatID = "cli", "direct"
		}

		response, err := agentLoop.ProcessHeartbeat(context.Background(), prompt, channel, chatID)
		if err != nil {
			return tools.ErrorResult(fmt.Sprintf("Heartbeat error: %v", err))
		}
		if response == "HEARTBEAT_OK" {
			return tools.SilentResult("Heartbeat OK")
		}
		return tools.SilentResult(response)
	}
}

// runReefServerMode checks if the swarm channel is configured with mode=server.
// If so, it starts the Reef Server and blocks until SIGTERM/SIGINT, then returns nil.
// If swarm is not in server mode, it returns nil immediately.
// When Hermes is in coordinator mode, the Reef Server is started in background
// by startReefServerBackground instead, so this function skips.
func runReefServerMode(cfg *config.Config) error {
	// When running in coordinator mode (reef server command), the Reef Server
	// is started in background alongside the full gateway (channels + AgentLoop).
	// Skip standalone mode to avoid blocking before channels are initialized.
	if cfg.Hermes.IsCoordinator() {
		return nil
	}

	ch, exists := cfg.Channels["swarm"]
	if !exists || !ch.Enabled {
		return nil
	}

	decoded, err := ch.GetDecoded()
	if err != nil || decoded == nil {
		return nil
	}

	settings, ok := decoded.(*config.SwarmSettings)
	if !ok || settings.Mode != "server" {
		return nil
	}

	// Validate required fields
	if settings.WSAddr == "" {
		return fmt.Errorf("swarm mode 'server' requires ws_addr")
	}

	adminAddr := settings.AdminAddr
	if adminAddr == "" {
		adminAddr = ":8081"
	}

	maxQueue := settings.MaxQueue
	if maxQueue <= 0 {
		maxQueue = 1000
	}
	maxEscalations := settings.MaxEscalations
	if maxEscalations <= 0 {
		maxEscalations = 2
	}

	srvCfg := reefserver.Config{
		WebSocketAddr:          settings.WSAddr,
		AdminAddr:              adminAddr,
		Token:                  settings.Token,
		HeartbeatTimeout:       30 * time.Second,
		HeartbeatScan:          5 * time.Second,
		QueueMaxLen:            maxQueue,
		QueueMaxAge:            10 * time.Minute,
		MaxEscalations:         maxEscalations,
		WebhookURLs:            settings.WebhookURLs,
		StoreType:              settings.StoreType,
		StorePath:              settings.StorePath,
		Strategy:               settings.Strategy,
		DefaultTimeoutMs:       settings.DefaultTimeoutMs,
		TimeoutScanIntervalSec: settings.TimeoutScanSec,
		StarvationThresholdMs:  settings.StarvationBoostMs,
		SessionDir:             filepath.Join(cfg.WorkspacePath(), "sessions"),
		SessionDBPath:          filepath.Join(cfg.WorkspacePath(), "sessions", "seahorse.db"),
		BoardDir:               filepath.Join(cfg.WorkspacePath(), "board"),
		// REEF_BOARD_URL 指向独立白板服务时，本进程不写本地账本，改为远端模式。
		// 用环境变量而不是 config 字段：白板地址是部署形态（单机 vs 多机）的
		// 属性，不是 agent 行为配置，放进 config.json 容易跟着配置一起被复制到
		// 另一台机器上，导致两台机器都以为自己在写同一个账本。
		BoardURL: os.Getenv("REEF_BOARD_URL"),
	}

	// Configure TLS if enabled
	if settings.TLSEnabled {
		srvCfg.TLS = &reefserver.TLSConfig{
			Enabled:  true,
			CertFile: settings.TLSCertFile,
			KeyFile:  settings.TLSKeyFile,
		}
	}

	// Configure notifications
	for _, nc := range settings.Notifications {
		srvCfg.Notifications = append(srvCfg.Notifications, reefserver.NotificationConfig{
			Type:       nc.Type,
			URL:        nc.URL,
			WebhookURL: nc.WebhookURL,
			HookURL:    nc.HookURL,
			SMTPHost:   nc.SMTPHost,
			SMTPPort:   nc.SMTPPort,
			From:       nc.From,
			To:         nc.To,
			Username:   nc.Username,
			Password:   nc.Password,
		})
	}

	srv := reefserver.NewServer(srvCfg, nil)
	if err := srv.Start(); err != nil {
		return fmt.Errorf("start reef server: %w", err)
	}

	fmt.Printf("✓ Reef Server started (via config)\n")
	fmt.Printf("  WebSocket: %s\n", settings.WSAddr)
	fmt.Printf("  Admin:     %s\n", adminAddr)
	fmt.Println("Press Ctrl+C to stop")

	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	<-sigChan

	fmt.Println("\nShutting down Reef Server...")
	return srv.Stop()
}

// startReefServerBackground starts the Reef Server in the background
// (non-blocking) and returns the Server instance. Returns nil if swarm
// is not configured in server mode.
// This is used by the `reef server` command to run both the Reef
// Server and the Gateway/AgentLoop in the same process.
func startReefServerBackground(cfg *config.Config) *reefserver.Server {
	ch, exists := cfg.Channels["swarm"]
	if !exists || !ch.Enabled {
		return nil
	}

	decoded, err := ch.GetDecoded()
	if err != nil || decoded == nil {
		return nil
	}

	settings, ok := decoded.(*config.SwarmSettings)
	if !ok || settings.Mode != "server" {
		return nil
	}

	if settings.WSAddr == "" {
		logger.WarnCF("reef", "swarm mode 'server' requires ws_addr, skipping background start", nil)
		return nil
	}

	adminAddr := settings.AdminAddr
	if adminAddr == "" {
		adminAddr = ":8081"
	}

	maxQueue := settings.MaxQueue
	if maxQueue <= 0 {
		maxQueue = 1000
	}
	maxEscalations := settings.MaxEscalations
	if maxEscalations <= 0 {
		maxEscalations = 2
	}

	srvCfg := reefserver.Config{
		WebSocketAddr:          settings.WSAddr,
		AdminAddr:              adminAddr,
		Token:                  settings.Token,
		HeartbeatTimeout:       30 * time.Second,
		HeartbeatScan:          5 * time.Second,
		QueueMaxLen:            maxQueue,
		QueueMaxAge:            10 * time.Minute,
		MaxEscalations:         maxEscalations,
		WebhookURLs:            settings.WebhookURLs,
		StoreType:              settings.StoreType,
		StorePath:              settings.StorePath,
		Strategy:               settings.Strategy,
		DefaultTimeoutMs:       settings.DefaultTimeoutMs,
		TimeoutScanIntervalSec: settings.TimeoutScanSec,
		StarvationThresholdMs:  settings.StarvationBoostMs,
		SessionDir:             filepath.Join(cfg.WorkspacePath(), "sessions"),
		SessionDBPath:          filepath.Join(cfg.WorkspacePath(), "sessions", "seahorse.db"),
		BoardDir:               filepath.Join(cfg.WorkspacePath(), "board"),
		// REEF_BOARD_URL 指向独立白板服务时，本进程不写本地账本，改为远端模式。
		// 用环境变量而不是 config 字段：白板地址是部署形态（单机 vs 多机）的
		// 属性，不是 agent 行为配置，放进 config.json 容易跟着配置一起被复制到
		// 另一台机器上，导致两台机器都以为自己在写同一个账本。
		BoardURL: os.Getenv("REEF_BOARD_URL"),
	}

	if settings.TLSEnabled {
		srvCfg.TLS = &reefserver.TLSConfig{
			Enabled:  true,
			CertFile: settings.TLSCertFile,
			KeyFile:  settings.TLSKeyFile,
		}
	}

	for _, nc := range settings.Notifications {
		srvCfg.Notifications = append(srvCfg.Notifications, reefserver.NotificationConfig{
			Type:       nc.Type,
			URL:        nc.URL,
			WebhookURL: nc.WebhookURL,
			HookURL:    nc.HookURL,
			SMTPHost:   nc.SMTPHost,
			SMTPPort:   nc.SMTPPort,
			From:       nc.From,
			To:         nc.To,
			Username:   nc.Username,
			Password:   nc.Password,
		})
	}

	srv := reefserver.NewServer(srvCfg, nil)
	if err := srv.Start(); err != nil {
		logger.ErrorCF("reef", "Failed to start background Reef Server",
			map[string]any{"error": err.Error()})
		return nil
	}

	logger.InfoCF("reef", "Reef Server started in background",
		map[string]any{
			"ws_addr":    settings.WSAddr,
			"admin_addr": adminAddr,
		})

	return srv
}
