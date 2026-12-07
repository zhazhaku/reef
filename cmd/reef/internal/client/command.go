// Package client implements the `reef client` command — a standalone
// Reef worker node that connects to a Reef Server, receives tasks, and
// executes them using Reef's AgentLoop.
package client

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/zhazhaku/reef/cmd/reef/internal"
	"github.com/zhazhaku/reef/pkg/agent"
	"github.com/zhazhaku/reef/pkg/bus"
	"github.com/zhazhaku/reef/pkg/config"
	"github.com/zhazhaku/reef/pkg/logger"
	"github.com/zhazhaku/reef/pkg/media"
	"github.com/zhazhaku/reef/pkg/providers"
	"github.com/zhazhaku/reef/pkg/reef"
	"github.com/zhazhaku/reef/pkg/reef/client"
	"github.com/zhazhaku/reef/pkg/utils"
)

func NewClientCommand() *cobra.Command {
	var (
		serverURL  string
		clientID   string
		role       string
		skills     []string
		capacity   int
		token      string
		debug      bool
		noTruncate bool
		model      string
	)

	cmd := &cobra.Command{
		Use:   "client",
		Short: "Start Reef as a Reef worker node",
		Long: `Start Reef as a standalone worker node that connects to a Reef Server,
receives tasks, and executes them using Reef's AgentLoop.

This is the counterpart to 'reef server'. While the server coordinates
and delegates, the client executes tasks using all available tools.

Examples:
  reef client --server ws://reef-server:9999 --role executor --skills web_search,code_execution
  reef client --server wss://reef.example.com:9999 --token my-secret --role coder`,
		Args: cobra.NoArgs,
		PreRunE: func(_ *cobra.Command, _ []string) error {
			if noTruncate && !debug {
				return fmt.Errorf("--no-truncate requires --debug")
			}
			if serverURL == "" {
				return fmt.Errorf("--server is required")
			}
			if role == "" {
				return fmt.Errorf("--role is required")
			}
			return nil
		},
		RunE: func(_ *cobra.Command, _ []string) error {
			if noTruncate {
				utils.SetDisableTruncation(true)
			}

			// Load config for model settings
			configPath := internal.GetConfigPath()
			cfg, err := config.LoadConfig(configPath)
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}

			// Force Hermes Executor mode
			cfg.Hermes.Mode = "executor"

			// CLI --model overrides config default
			if model != "" {
				cfg.Agents.Defaults.ModelName = model
			}

			// Build connector options
			connectorOpts := client.ConnectorOptions{
				ServerURL: serverURL,
				Token:     token,
				ClientID:  clientID,
				Role:      role,
				Skills:    skills,
				Capacity:  capacity,
			}

			return runClient(cfg, connectorOpts, debug)
		},
	}

	cmd.Flags().StringVar(&serverURL, "server", "", "Reef Server WebSocket URL (required)")
	cmd.Flags().StringVar(&clientID, "id", "", "Client ID (auto-generated if empty)")
	cmd.Flags().StringVar(&role, "role", "", "Client role (required)")
	cmd.Flags().StringSliceVar(&skills, "skills", nil, "Skills this client supports (comma-separated or repeated)")
	cmd.Flags().IntVarP(&capacity, "capacity", "c", 3, "Max concurrent tasks")
	cmd.Flags().StringVar(&token, "token", "", "Authentication token")
	cmd.Flags().BoolVarP(&debug, "debug", "d", false, "Enable debug logging")
	cmd.Flags().BoolVarP(&noTruncate, "no-truncate", "T", false, "Disable string truncation in debug logs")
	cmd.Flags().StringVar(&model, "model", "", "Override default LLM model (must exist in model_list)")

	return cmd
}

// runClient starts the Reef client with full AgentLoop integration.
func runClient(cfg *config.Config, connectorOpts client.ConnectorOptions, debug bool) error {
	if debug {
		logger.SetLevelFromString("debug")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle SIGINT/SIGTERM
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Println("\nShutting down...")
		cancel()
	}()

	printClientBanner(connectorOpts, cfg.Agents.Defaults.ModelName)

	// Create LLM provider
	provider, _, err := providers.CreateProvider(cfg)
	if err != nil {
		return fmt.Errorf("create LLM provider: %w", err)
	}

	// Create message bus and AgentLoop
	msgBus := bus.NewMessageBus()

	// client 模式没有 Channel Manager 消费 outbound：agent 每执行完一个工具都会
	// PublishOutbound 一条「给用户看」的中间结果，而 bus 的 outbound 缓冲只有 64。
	// 填满后 publish() 会永久阻塞在 select 上（ctx 不取消、mb.done 不关闭）→
	// turn 永不返回 → TaskRunner 永不写 task_completed → 整条任务链静默卡死。
	// 实测：client 启动后约 64 次工具调用即触发，此后 CPU 静止、无子进程、无 LLM 连接。
	// client 模式本就没有 outbound 接收方（任务结果由 TaskRunner 的返回值上报），
	// 所以这里起一个 drain goroutine 把这些消息读走。
	go drainOutbound(ctx, msgBus)

	al := agent.NewAgentLoop(cfg, msgBus, provider)

	// Set Hermes Executor mode
	al.SetHermesMode(agent.HermesExecutor)

	// Configure media store so load_image / send_file / TTS tools work in
	// client mode (mirrors the gateway's agentLoop wiring).
	mediaStore := media.NewFileMediaStoreWithCleanup(media.MediaCleanerConfig{
		Enabled:  cfg.Tools.MediaCleanup.Enabled,
		MaxAge:   time.Duration(cfg.Tools.MediaCleanup.MaxAge) * time.Minute,
		Interval: time.Duration(cfg.Tools.MediaCleanup.Interval) * time.Minute,
	})
	mediaStore.Start()
	al.SetMediaStore(mediaStore)

	// Create connector
	connector := client.NewConnector(connectorOpts)

	// Create task runner
	runner := client.NewTaskRunner(client.TaskRunnerOptions{
		Connector: connector,
		Exec: func(ctx context.Context, instruction string) (string, error) {
			// Execute the task using the AgentLoop
			return al.ProcessDirectWithChannel(ctx, instruction, "reef-task", "swarm", "reef-task")
		},
	})

	// Report in-flight tasks on every heartbeat so the server keeps their
	// leases alive. Long tasks (30+ min) would otherwise be reclaimed as if the
	// worker had died, causing a second agent to redo the same work.
	connector.SetActiveTasksFunc(runner.ActiveTaskIDs)

	// Connect to server
	if err := connector.Connect(ctx); err != nil {
		return fmt.Errorf("connect to server: %w", err)
	}

	fmt.Printf("✓ Connected to %s\n", connectorOpts.ServerURL)
	fmt.Printf("  Client ID: %s\n", connectorOpts.ClientID)
	fmt.Printf("  Role:      %s\n", connectorOpts.Role)
	fmt.Printf("  Capacity:  %d\n", connectorOpts.Capacity)
	fmt.Println("Press Ctrl+C to stop")

	// Process incoming messages
	go processMessages(ctx, cancel, connector, runner)

	// Block until context is done
	<-ctx.Done()

	_ = connector.Close()
	return nil
}

// drainOutbound 消费 client 模式下无人接收的 outbound 消息。
//
// 背景：agent 每次工具执行完都会 bus.PublishOutbound 一条「给用户看」的中间结果
// （pkg/agent/pipeline_execute.go，条件：!Silent && ForUser != "" && SendResponse）。
// server 模式由 Channel Manager 消费，client 模式没有任何消费者 ——
// bus 的 outbound 缓冲（defaultBusBufferSize = 64）填满后，publish() 的
// `case ch <- msg` 永远等不到空位，于是永久阻塞，连带 turn 卡死。
//
// client 模式不需要这些消息（任务结果通过 TaskRunner 的返回值上报给 server），
// 读走丢弃即可。这里只记 debug 日志，便于排查「消息到底有没有产生」。
func drainOutbound(ctx context.Context, mb *bus.MessageBus) {
	if mb == nil {
		return
	}
	var drained int
	for {
		select {
		case <-ctx.Done():
			logger.DebugCF("client", "outbound drain stopped",
				map[string]any{"drained_total": drained})
			return
		case msg := <-mb.OutboundChan():
			drained++
			// 第一条用 Info：这是「client 模式确实产生了无人接收的 outbound」的
			// 唯一外部可见证据 —— 也是判断 drain 是否生效的观测点。
			// 之后降到 Debug，避免每次工具调用都刷一行。
			if drained == 1 {
				logger.InfoCF("client", "outbound drain active (client mode has no consumer; discarding)",
					map[string]any{
						"channel":     msg.Channel,
						"chat_id":     msg.ChatID,
						"content_len": len(msg.Content),
					})
				continue
			}
			logger.DebugCF("client", "outbound drained (client mode has no consumer)",
				map[string]any{
					"channel":       msg.Channel,
					"chat_id":       msg.ChatID,
					"content_len":   len(msg.Content),
					"drained_total": drained,
				})
		}
	}
}

// processMessages handles incoming messages from the Reef Server.
func processMessages(ctx context.Context, cancel context.CancelFunc, connector *client.Connector, runner *client.TaskRunner) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-connector.Messages():
			if !ok {
				return
			}
			switch msg.MsgType {
			case "task_dispatch":
				var payload struct {
					TaskID      string `json:"task_id"`
					Instruction string `json:"instruction"`
					MaxRetries  int    `json:"max_retries"`
					// 预算随派发下发；0 = 不限额。
					BudgetTokens int64 `json:"budget_tokens"`
					// 任务级 gate（判据脚本）。不传就等于不做校验 ——
					// 这是 11-25 那批 research 任务 gate 全是手工跑的原因。
					GateRequired bool   `json:"gate_required"`
					GateScript   string `json:"gate_script"`
				}
				if err := msg.DecodePayload(&payload); err != nil {
					continue
				}
				runner.StartTaskGate(payload.TaskID, payload.Instruction, payload.MaxRetries,
					payload.BudgetTokens, payload.GateRequired, payload.GateScript)

			case "task_available":
				// Pull mode: the server could not place this task by itself (no
				// matching client, or every capable one is busy) or it was just
				// reclaimed from a dead worker. Decide for ourselves whether to
				// take it, then ask.
				var payload reef.TaskAvailablePayload
				if err := msg.DecodePayload(&payload); err != nil {
					continue
				}
				if !clientWantsTask(connector, runner, &payload) {
					continue
				}
				claim := reef.TaskClaimPayload{
					TaskID:    payload.TaskID,
					ClientID:  connector.ClientID(),
					Role:      connector.Role(),
					ClaimedAt: time.Now().UnixMilli(),
				}
				if m, err := reef.NewMessage(reef.MsgTaskClaim, payload.TaskID, claim); err == nil {
					if err := connector.Send(m); err != nil {
						fmt.Printf("⚠️  claim %s failed: %v\n", payload.TaskID, err)
					} else {
						fmt.Printf("🙋 claiming task %s (role=%s)\n", payload.TaskID, connector.Role())
					}
				}

			case "cancel":
				var payload struct {
					TaskID string `json:"task_id"`
				}
				if err := msg.DecodePayload(&payload); err != nil {
					continue
				}
				runner.CancelTask(payload.TaskID)

			case "pause":
				var payload struct {
					TaskID string `json:"task_id"`
				}
				if err := msg.DecodePayload(&payload); err != nil {
					continue
				}
				runner.PauseTask(payload.TaskID)

			case "resume":
				var payload struct {
					TaskID string `json:"task_id"`
				}
				if err := msg.DecodePayload(&payload); err != nil {
					continue
				}
				runner.ResumeTask(payload.TaskID)

			case "shutdown":
				var payload reef.ShutdownPayload
				_ = msg.DecodePayload(&payload)
				reason := payload.Reason
				if reason == "" {
					reason = "requested by server"
				}
				fmt.Printf("\n🛑 Shutdown received: %s\n", reason)
				fmt.Println("   Waiting for running tasks to finish...")
				cancel() // triggers context cancellation → graceful shutdown
				return
			}
		}
	}
}

// printClientBanner prints the client mode startup banner.
func printClientBanner(opts client.ConnectorOptions, modelName string) {
	fmt.Println()
	fmt.Println("╔══════════════════════════════════════════════════════════════╗")
	fmt.Println("║                  Reef Client Mode                       ║")
	fmt.Println("╠══════════════════════════════════════════════════════════════╣")
	fmt.Println("║  Hermes Mode:  Executor                                     ║")
	fmt.Printf("║  Role:         %-46s ║\n", opts.Role)
	if modelName != "" {
		fmt.Printf("║  Model:        %-46s ║\n", modelName)
	}
	if len(opts.Skills) > 0 {
		fmt.Printf("║  Skills:       %-46s ║\n", strings.Join(opts.Skills, ", "))
	}
	fmt.Println("║  Tool Policy:  All tools available                          ║")
	fmt.Println("╚══════════════════════════════════════════════════════════════╝")
	fmt.Println()
}

// clientWantsTask decides whether this client should claim an announced task.
//
// The server deliberately does NOT filter announcements by role/skills — it
// would have to duplicate matchClient, and it cannot see client-local state.
// So the judgement lives here, and it errs towards "no" on every ambiguity:
// a missed announcement costs nothing (the push path still runs), while a
// wrong claim takes work away from a client that could actually do it.
func clientWantsTask(conn *client.Connector, runner *client.TaskRunner, p *reef.TaskAvailablePayload) bool {
	if p == nil || p.TaskID == "" {
		return false
	}
	// Already done with it? Never re-run something we are actively executing.
	for _, id := range runner.ActiveTaskIDs() {
		if id == p.TaskID {
			return false
		}
	}
	// Capacity check: stay under our advertised concurrency.
	if cap := conn.Capacity(); cap > 0 && len(runner.ActiveTaskIDs()) >= cap {
		return false
	}
	// Role must match when the task demands one. An empty requirement matches
	// anything.
	if p.RequiredRole != "" && p.RequiredRole != conn.Role() {
		return false
	}
	// Every required skill must be advertised by this client.
	if len(p.RequiredSkills) > 0 {
		have := make(map[string]struct{}, len(conn.Skills()))
		for _, s := range conn.Skills() {
			have[s] = struct{}{}
		}
		for _, need := range p.RequiredSkills {
			if _, ok := have[need]; !ok {
				return false
			}
		}
	}
	return true
}
