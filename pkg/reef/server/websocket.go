package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zhazhaku/reef/pkg/reef"
	evolutionsrv "github.com/zhazhaku/reef/pkg/reef/evolution/server"
)

var upgrader = websocket.Upgrader{
	CheckOrigin:     func(r *http.Request) bool { return true },
	ReadBufferSize:  4096,
	WriteBufferSize: 4096,
}

// Conn represents a single WebSocket connection to a Client.
type Conn struct {
	id        string
	ws        *websocket.Conn
	sendCh    chan reef.Message
	registry  *Registry
	scheduler *Scheduler
	token     string
	mu        sync.Mutex
	closed    bool
}

// WebSocketServer accepts and manages Client connections.
type WebSocketServer struct {
	registry  *Registry
	scheduler *Scheduler
	token     string
	conns     sync.Map // map[string]*Conn
	logger    *slog.Logger
	// board is the task whiteboard. nil disables event recording (the server
	// then behaves exactly as before this feature existed).
	board BoardClient

	pendingMu       sync.Mutex
	pendingControls map[string][]reef.Message // buffered control messages for disconnected clients

	// evolutionHub is the server-side evolution engine hub.
	// When nil (default), gene_submit messages are silently accepted and logged.
	evolutionHub *evolutionsrv.EvolutionHub

	// traceArchiver 归档完成任务对应的会话文件（P1-A）。
	// nil = 未配置（REEF_TRACE_SESSION_DIRS 为空），行为与改动前完全一致。
	traceArchiver *TraceArchiver
}

// NewWebSocketServer creates a WebSocket acceptor.
func NewWebSocketServer(registry *Registry, scheduler *Scheduler, token string, logger *slog.Logger) *WebSocketServer {
	return &WebSocketServer{
		registry:        registry,
		scheduler:       scheduler,
		token:           token,
		logger:          logger,
		pendingControls: make(map[string][]reef.Message),
	}
}

// SetTraceArchiver 注入会话归档器。nil 表示禁用。
// 与 SetBoard 一样，必须在连接建立前调用。
func (s *WebSocketServer) SetTraceArchiver(a *TraceArchiver) {
	s.traceArchiver = a
}

// ServeHTTP implements http.Handler for WebSocket upgrade.
func (s *WebSocketServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.token != "" {
		if r.Header.Get("x-reef-token") != s.token {
			s.logger.Warn("websocket upgrade rejected: invalid token",
				slog.String("remote", r.RemoteAddr))
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.logger.Warn("websocket upgrade failed", slog.String("error", err.Error()))
		return
	}

	conn := &Conn{
		ws:        ws,
		sendCh:    make(chan reef.Message, 64),
		registry:  s.registry,
		scheduler: s.scheduler,
		token:     s.token,
	}

	// Wait for register message before fully accepting
	if err := s.handshake(conn); err != nil {
		s.logger.Warn("websocket handshake failed", slog.String("error", err.Error()))
		ws.Close()
		return
	}

	s.conns.Store(conn.id, conn)
	s.logger.Info("client connected", slog.String("client_id", conn.id))

	// P1-A: WebSocket-level ping/pong for rapid dead-connection detection.
	// Without this, silent TCP disconnects take ~2 hours (OS keepalive) to detect.
	conn.ws.SetPongHandler(func(string) error {
		conn.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
		return nil
	})
	go func() {
		pingTicker := time.NewTicker(30 * time.Second)
		defer pingTicker.Stop()
		for range pingTicker.C {
			conn.mu.Lock()
			if conn.closed {
				conn.mu.Unlock()
				return
			}
			conn.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err := conn.ws.WriteMessage(websocket.PingMessage, nil)
			conn.mu.Unlock()
			if err != nil {
				return
			}
		}
	}()

	go conn.writeLoop()
	go conn.readLoop(s)
}

// handshake reads the first message which MUST be register.
func (s *WebSocketServer) handshake(conn *Conn) error {
	conn.ws.SetReadDeadline(time.Now().Add(5 * time.Second))
	defer conn.ws.SetReadDeadline(time.Time{})

	_, data, err := conn.ws.ReadMessage()
	if err != nil {
		return fmt.Errorf("read register message: %w", err)
	}

	var msg reef.Message
	if err := json.Unmarshal(data, &msg); err != nil {
		return fmt.Errorf("unmarshal: %w", err)
	}
	if msg.MsgType != reef.MsgRegister {
		return fmt.Errorf("expected register, got %s", msg.MsgType)
	}

	var payload reef.RegisterPayload
	if err := msg.DecodePayload(&payload); err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}

	if err := reef.ValidateProtocolVersion(payload.ProtocolVersion); err != nil {
		_ = conn.sendMessage(reef.MsgRegisterNack, "", reef.RegisterNackPayload{Reason: err.Error()})
		return err
	}

	conn.id = payload.ClientID
	if conn.id == "" {
		conn.id = "client-" + strconv.Itoa(int(time.Now().UnixMilli()%100000)) + "-" + strconv.FormatInt(time.Now().UnixNano()%1000000, 36)
		s.logger.Info("auto-assigned client ID", slog.String("client_id", conn.id))
	}
	info := &reef.ClientInfo{
		ID:            conn.id,
		Role:          payload.Role,
		Skills:        payload.Skills,
		Providers:     payload.Providers,
		Capacity:      payload.Capacity,
		CurrentLoad:   0,
		LastHeartbeat: time.Now(),
		State:         reef.ClientConnected,
	}
	conn.registry.Register(info)

	// Notify scheduler that a new client is available for task dispatch
	s.scheduler.HandleClientAvailable(conn.id)

	// Flush any pending control messages for this client
	s.pendingMu.Lock()
	pending := s.pendingControls[conn.id]
	delete(s.pendingControls, conn.id)
	s.pendingMu.Unlock()
	for _, m := range pending {
		conn.sendCh <- m
	}

	ack, _ := reef.NewMessage(reef.MsgRegisterAck, "", reef.RegisterAckPayload{
		ClientID:   conn.id,
		ServerTime: time.Now().UnixMilli(),
	})
	conn.sendCh <- ack
	return nil
}

// readLoop continuously reads messages from the WebSocket.
func (c *Conn) readLoop(s *WebSocketServer) {
	defer func() {
		c.close()
		s.conns.Delete(c.id)
		s.registry.MarkDisconnected(c.id)
		s.logger.Info("client disconnected", slog.String("client_id", c.id))
	}()

	// P1-A: Set initial read deadline; pong handler resets it on each pong.
	c.ws.SetReadDeadline(time.Now().Add(60 * time.Second))

	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				s.logger.Warn("websocket read error",
					slog.String("client_id", c.id),
					slog.String("error", err.Error()))
			}
			return
		}

		var msg reef.Message
		if err := json.Unmarshal(data, &msg); err != nil {
			s.logger.Warn("unmarshal message failed",
				slog.String("client_id", c.id),
				slog.String("error", err.Error()))
			continue
		}

		if !msg.MsgType.IsValid() {
			s.logger.Warn("unknown message type",
				slog.String("client_id", c.id),
				slog.String("msg_type", string(msg.MsgType)))
			continue
		}

		s.handleMessage(c, msg)
		// P1-A: Reset read deadline after successful message read.
		c.ws.SetReadDeadline(time.Now().Add(60 * time.Second))
	}
}

// writeLoop sends outbound messages through the WebSocket.
func (c *Conn) writeLoop() {
	ticker := time.NewTicker(30 * time.Second)
	defer func() {
		ticker.Stop()
		c.close()
	}()

	for {
		select {
		case msg, ok := <-c.sendCh:
			if !ok {
				_ = c.ws.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}
			data, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			c.mu.Lock()
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err = c.ws.WriteMessage(websocket.TextMessage, data)
			c.mu.Unlock()
			if err != nil {
				return
			}

		case <-ticker.C:
			c.mu.Lock()
			_ = c.ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
			err := c.ws.WriteMessage(websocket.PingMessage, nil)
			c.mu.Unlock()
			if err != nil {
				return
			}
		}
	}
}

// handleMessage dispatches incoming messages to the appropriate handler.
func (s *WebSocketServer) handleMessage(c *Conn, msg reef.Message) {
	switch msg.MsgType {
	case reef.MsgHeartbeat:
		var payload reef.HeartbeatPayload
		_ = msg.DecodePayload(&payload)
		c.registry.UpdateHeartbeat(c.id)
		// Board: renew the leases of every task this client reports as active.
		// This is what lets a long silent task (one big LLM call, a 30-minute
		// render) keep its lease without fabricating progress events.
		if s.board != nil && len(payload.ActiveTasks) > 0 {
			for _, taskID := range payload.ActiveTasks {
				if _, err := s.board.Renew(taskID, c.id); err != nil {
					s.logger.Debug("board: renew on heartbeat failed",
						slog.String("task_id", taskID),
						slog.String("client_id", c.id),
						slog.String("error", err.Error()))
				}
			}
		}

	case reef.MsgTaskClaim:
		// Pull-model claim: a client that saw task_available asks for the task.
		// Claim is atomic, so N simultaneous claimants produce exactly one
		// winner and the losers get ok=false rather than a silent double-run.
		var payload reef.TaskClaimPayload
		if err := msg.DecodePayload(&payload); err != nil {
			s.logger.Warn("decode task_claim payload failed",
				slog.String("client_id", c.id),
				slog.String("error", err.Error()))
			break
		}
		taskID := payload.TaskID
		if taskID == "" {
			taskID = msg.TaskID
		}
		ok := false
		var holder string
		var leaseUntil int64

		// Prefer seizing a still-queued task: the pull path. This dispatches
		// immediately, so the client gets a normal task_dispatch right after
		// and needs no separate execution path.
		if s.scheduler != nil {
			claimed, h, err := s.scheduler.ClaimAndDispatch(taskID, c.id)
			switch {
			case err != nil:
				// Not queued (already running, or unknown). Fall through to the
				// board check so the client still learns who holds it.
				s.logger.Debug("scheduler claim skipped",
					slog.String("task_id", taskID),
					slog.String("client_id", c.id),
					slog.String("reason", err.Error()))
			case claimed:
				ok = true
			default:
				holder = h
			}
		}

		// Board bookkeeping: claim the lease (also covers tasks that are not in
		// the scheduler queue, e.g. ones created straight through the board API).
		if !ok && s.board != nil && holder == "" {
			var err error
			ok, holder, err = s.board.Claim(taskID, c.id, 0)
			if err != nil {
				s.logger.Warn("board: claim failed",
					slog.String("task_id", taskID),
					slog.String("client_id", c.id),
					slog.String("error", err.Error()))
				ok = false
			}
		}
		if ok && s.board != nil {
			if claim, found := s.board.ClaimOf(taskID); found {
				leaseUntil = claim.LeaseUntil
			}
		}
		// Acknowledge either way: rejection is a normal outcome that the client
		// must be able to see, otherwise it would start work on a task it does
		// not own.
		okCopy := ok
		ack := reef.TaskClaimedPayload{
			TaskID:     taskID,
			ClaimedBy:  c.id,
			ClaimedAt:  time.Now().UnixMilli(),
			OK:         &okCopy,
			LeaseUntil: leaseUntil,
		}
		if !ok && holder != "" {
			ack.Reason = "already claimed by " + holder
		}
		if m, err := reef.NewMessage(reef.MsgTaskClaimed, taskID, ack); err == nil {
			if err := s.SendMessage(c.id, m); err != nil {
				s.logger.Debug("send task_claimed failed",
					slog.String("client_id", c.id),
					slog.String("error", err.Error()))
			}
		}

	case reef.MsgTaskProgress:
		var payload reef.TaskProgressPayload
		_ = msg.DecodePayload(&payload)
		task := s.scheduler.GetTask(payload.TaskID)
		if task != nil {
			// Update status based on progress type
			switch payload.Status {
			case "started":
				_ = task.Transition(reef.TaskRunning)
			case "paused":
				_ = task.Transition(reef.TaskPaused)
			}
		}
		// Board: progress doubles as the lease renewal signal, so a working
		// client never needs a separate heartbeat. Persisted events are
		// throttled inside Board.Progress.
		if s.board != nil && payload.TaskID != "" {
			extra := map[string]any{"status": payload.Status}
			if payload.ProgressPercent > 0 {
				extra["progress_percent"] = payload.ProgressPercent
			}
			// 预算软闸的输入：客户端上报的【累计】token 消耗。
			// 累计值丢一条下次自动纠正；增量丢一条就永久错。
			if payload.TokensUsed > 0 {
				extra["tokens_used"] = payload.TokensUsed
			}
			s.board.Progress(payload.TaskID, c.id, payload.Message, extra)
		}

	case reef.MsgTaskCompleted:
		var payload reef.TaskCompletedPayload
		if err := msg.DecodePayload(&payload); err != nil {
			s.logger.Warn("decode task_completed payload failed",
				slog.String("client_id", c.id),
				slog.String("task_id", msg.TaskID),
				slog.String("error", err.Error()))
			break
		}

		// 任务级 gate：声明了 gate_required 的任务，只有 gate 过（或未声明门控）
		// 才算完成。没过门 → 重新入队；连续同样失败 → 已升级人工，停住。
		// 其余任务走下面的原路径，行为与改动前完全一致。
		if gated, done := s.applyTaskGate(msg.TaskID, c.id, payload); gated && !done {
			break
		}
		result := &reef.TaskResult{Metadata: payload.Result}
		// Extract text from metadata if present (client sends {"text": result})
		if text, ok := payload.Result["text"].(string); ok && text != "" {
			result.Text = text
		}
		if err := s.scheduler.HandleTaskCompleted(msg.TaskID, result); err != nil {
			s.logger.Warn("handle task completed failed",
				slog.String("client_id", c.id),
				slog.String("task_id", msg.TaskID),
				slog.String("error", err.Error()))
		}
		if s.board != nil {
			detail := s.completedDetail(msg.TaskID, &payload, len(result.Text))
			s.finishTask(msg.TaskID, c.id, true, detail)
		}
		// 会话归档：同步做，但 fail-open —— 失败只 WARN，不影响本分支其它动作。
		// 放在 Finish 之后：账本先记「任务完成」，再记「过程已归档」。
		if s.traceArchiver != nil {
			_ = s.traceArchiver.ArchiveForTask(msg.TaskID, c.id)
		}

	case reef.MsgTaskFailed:
		var payload reef.TaskFailedPayload
		if err := msg.DecodePayload(&payload); err != nil {
			s.logger.Warn("decode task_failed payload failed",
				slog.String("client_id", c.id),
				slog.String("task_id", msg.TaskID),
				slog.String("error", err.Error()))
			break
		}
		taskErr := &reef.TaskError{
			Type:    payload.ErrorType,
			Message: payload.ErrorMessage,
			Detail:  payload.ErrorDetail,
		}
		if err := s.scheduler.HandleTaskFailed(msg.TaskID, taskErr, payload.AttemptHistory); err != nil {
			s.logger.Warn("handle task failed failed",
				slog.String("client_id", c.id),
				slog.String("task_id", msg.TaskID),
				slog.String("error", err.Error()))
		}
		if s.board != nil {
			detail := map[string]any{
				"error_type":    payload.ErrorType,
				"error_message": truncateForLedger(payload.ErrorMessage, 500),
			}
			s.finishTask(msg.TaskID, c.id, false, detail)
		}

	case reef.MsgControlAck:
		// Log control acknowledgments
		var payload reef.ControlAckPayload
		_ = msg.DecodePayload(&payload)
		s.logger.Info("control ack received",
			slog.String("client_id", c.id),
			slog.String("control_type", payload.ControlType),
			slog.String("task_id", payload.TaskID))

	case reef.MsgGeneSubmit:
		if s.evolutionHub == nil {
			s.logger.Warn("gene_submit received but EvolutionHub not initialized",
				slog.String("client_id", c.id))
			break
		}
		if err := s.evolutionHub.HandleGeneSubmission(context.Background(), msg, c.id); err != nil {
			s.logger.Error("handle gene submission",
				slog.String("client_id", c.id),
				slog.String("error", err.Error()))
		}

	default:
		s.logger.Warn("unexpected message type from client",
			slog.String("client_id", c.id),
			slog.String("msg_type", string(msg.MsgType)))
	}
}

// SendMessage sends a message to a specific client by ID.
// If the client is disconnected, control messages are buffered for replay on reconnect.
func (s *WebSocketServer) SendMessage(clientID string, msg reef.Message) error {
	v, ok := s.conns.Load(clientID)
	if !ok {
		// Buffer control messages for disconnected clients
		if isControlMessage(msg.MsgType) {
			s.pendingMu.Lock()
			s.pendingControls[clientID] = append(s.pendingControls[clientID], msg)
			s.pendingMu.Unlock()
			return nil
		}
		return fmt.Errorf("client %s not connected", clientID)
	}
	conn := v.(*Conn)
	select {
	case conn.sendCh <- msg:
		return nil
	default:
		return fmt.Errorf("client %s send buffer full", clientID)
	}
}

// SetBoard injects the task whiteboard. When unset, all board bookkeeping is
// skipped and behaviour is identical to a server built without the board.
func (s *WebSocketServer) SetBoard(b BoardClient) { s.board = b }

func isControlMessage(mt reef.MessageType) bool {
	switch mt {
	case reef.MsgCancel, reef.MsgPause, reef.MsgResume, reef.MsgShutdown:
		return true
	}
	return false
}

// Broadcast sends a message to all connected clients.
func (s *WebSocketServer) Broadcast(msg reef.Message) {
	s.conns.Range(func(key, value any) bool {
		conn := value.(*Conn)
		select {
		case conn.sendCh <- msg:
		default:
			// drop if buffer full
		}
		return true
	})
}

// CloseConnection forcibly closes a client connection.
func (s *WebSocketServer) CloseConnection(clientID string) {
	if v, ok := s.conns.Load(clientID); ok {
		v.(*Conn).close()
		s.conns.Delete(clientID)
	}
}

func (c *Conn) sendMessage(msgType reef.MessageType, taskID string, payload any) error {
	msg, err := reef.NewMessage(msgType, taskID, payload)
	if err != nil {
		return err
	}
	select {
	case c.sendCh <- msg:
		return nil
	default:
		return fmt.Errorf("send buffer full")
	}
}

func (c *Conn) close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.mu.Unlock()
	close(c.sendCh)
	c.ws.Close()
}

// SetEvolutionHub sets the evolution hub for gene submission handling.
func (s *WebSocketServer) SetEvolutionHub(hub *evolutionsrv.EvolutionHub) {
	s.evolutionHub = hub
}

// GetEvolutionHub returns the current evolution hub, or nil if not set.
func (s *WebSocketServer) GetEvolutionHub() *evolutionsrv.EvolutionHub {
	return s.evolutionHub
}

// BroadcastTaskAvailable announces a queued task to every connected client.
//
// Clients filter by role/skills/capacity themselves, so the server does not
// duplicate matchClient's logic here. The announcement is advisory: a client
// that ignores it loses nothing, because TryDispatch still runs the push path.
func (s *WebSocketServer) BroadcastTaskAvailable(task *reef.Task) {
	if task == nil {
		return
	}
	summary := task.Instruction
	if len(summary) > 200 {
		summary = truncateForLedger(summary, 200)
	}
	payload := reef.TaskAvailablePayload{
		TaskID:         task.ID,
		RequiredRole:   task.RequiredRole,
		RequiredSkills: task.RequiredSkills,
		Priority:       task.Priority,
		Instruction:    summary,
		ExpiresAt:      time.Now().Add(2 * time.Minute).UnixMilli(),
	}
	msg, err := reef.NewMessage(reef.MsgTaskAvailable, task.ID, payload)
	if err != nil {
		s.logger.Debug("build task_available failed", slog.String("error", err.Error()))
		return
	}
	s.Broadcast(msg)
	s.logger.Debug("announced task_available",
		slog.String("task_id", task.ID),
		slog.String("required_role", task.RequiredRole))
}

// applyTaskGate 处理「任务声明了门控」的完成上报。
//
// 返回 (gated, done)：
//   - gated=false          → 不是门控任务，调用方走原有完成路径
//   - gated=true,  done=true  → 门过了，调用方继续走完成路径
//   - gated=true,  done=false → 门没过，调用方必须 break（已重新入队或已升级人工）
func (s *WebSocketServer) applyTaskGate(taskID, clientID string, payload reef.TaskCompletedPayload) (bool, bool) {
	task := s.scheduler.GetTask(taskID)
	if task == nil {
		// 以前这里和「没声明门控」合在一个分支里静默放行，于是「门没生效」
		// 和「根本没声明门」在日志上无法区分 —— 排查时只能靠猜。
		s.logger.Warn("task gate skipped: task not in scheduler index",
			slog.String("task_id", taskID),
			slog.String("client_id", clientID))
		return false, false
	}
	if !task.GateRequired {
		return false, false
	}
	// gate 结果必须落账本 —— 这是「机器验门」唯一的证据链。
	//
	// 曾经这里有一句 `lb, ok := s.board.(*Board); if !ok { return false, false }`，
	// 远端白板模式下 s.board 是 *RemoteBoard，断言必然失败，于是：
	// client 明明跑完了 gate（日志 `task gate executed ok=true`），
	// server 侧却直接放弃，task_gate_result 一条都写不进去。
	// 2026-11-27 的端到端验证就是这么卡住的。
	// 现在 GateResult 进了 BoardClient 接口，远端实现带事件名 fallback。
	if s.board == nil {
		s.logger.Warn("task gate skipped: no board configured",
			slog.String("task_id", taskID),
			slog.String("client_id", clientID),
			slog.Bool("client_reported_gate_ok", payload.GateOK))
		return false, false
	}
	// streak / requeue 只有本地白板能派生（要扫本任务历史 gate 事件）。
	// 远端模式下 GateResult 返回 0,0，即「只记录不重排」。
	_, isLocal := s.board.(*Board)

	requeue, streak, err := s.board.GateResult(taskID, clientID, payload.GateOK, payload.GateFailed, "")
	if err != nil {
		s.logger.Warn("board: gate_result failed",
			slog.String("task_id", taskID),
			slog.String("error", err.Error()))
	}
	if payload.GateOK {
		s.logger.Info("task gate passed",
			slog.String("task_id", taskID),
			slog.String("client_id", clientID))
		return true, true
	}
	if !isLocal {
		s.logger.Warn("task gate failed but board is remote: recorded only, no requeue",
			slog.String("task_id", taskID),
			slog.String("client_id", clientID),
			slog.String("failed_ids", payload.GateFailed))
		return true, true
	}
	if requeue && streak < gateStreakEscalateAt {
		if err := s.scheduler.RequeueExpired(taskID, clientID); err != nil {
			s.logger.Warn("scheduler: requeue after gate failure failed",
				slog.String("task_id", taskID),
				slog.String("error", err.Error()))
		}
		// 账本侧也要放掉租约：否则 claim 表里仍占着这个任务，
		// 下一次 Claim/派发会被 "already held" 挡住。
		if lb, ok := s.board.(*Board); ok {
			_ = lb.Release(taskID, clientID, "gate_failed")
		}
		s.logger.Info("task gate failed, requeued",
			slog.String("task_id", taskID),
			slog.Int("streak", streak),
			slog.String("failed_ids", payload.GateFailed))
		return true, false
	}
	s.logger.Warn("task gate escalated to human (streak limit)",
		slog.String("task_id", taskID),
		slog.Int("streak", streak),
		slog.String("failed_ids", payload.GateFailed))
	return true, false
}

// finishTask 记录任务终态。
//
// 配置了异步 writer（P3）时只入队就返回；否则同步写白板。
//
// 为什么终态必须走这条路：任务完成事件是 P1-A 归档、trace 分析、
// watcher 推进的共同依据。2026-11-29 实测白板不可达 20 分钟，
// 期间跑完的任务在账本里一条 task_completed 都没有 —— 它们只活在进程内存里。
func (s *WebSocketServer) finishTask(taskID, clientID string, success bool, detail map[string]any) {
	if s.scheduler != nil {
		if lw := s.scheduler.ledgerWriter(); lw != nil {
			lw.Enqueue(ledgerJob{
				Op: "finish", TaskID: taskID, Client: clientID,
				Success: success, Detail: detail,
			})
			return
		}
	}
	if s.board == nil {
		return
	}
	if err := s.board.Finish(taskID, clientID, success, detail); err != nil {
		s.logger.Warn("board: finish failed",
			slog.String("task_id", taskID),
			slog.Bool("success", success),
			slog.String("error", err.Error()))
	}
}

// completedDetail 组装写进账本的 task_completed payload。
//
// 抽成独立函数是为了可测：这段逻辑以前内联在 handleMessage 里，
// 只能靠「重启 server 派探针看账本」来验证，改一行要等一次部署。
//
// 两个要点：
//   - tokens_used 只在 >0 时写，避免给纯脚本任务写 0 污染 EWMA；
//   - required_role 是从 Scheduler 的**内存 task** 抄的，不是读账本。
//     task_created 会偶发丢失（2026-12-04 实测 3 条丢 1 条，无 Warn、spool 也为空），
//     账本里那条 created 本身可能就是丢的那条，所以必须走内存才有冗余意义。
func (s *WebSocketServer) completedDetail(taskID string, payload *reef.TaskCompletedPayload, resultLen int) map[string]any {
	detail := map[string]any{
		"execution_time_ms": payload.ExecutionTimeMs,
		"result_len":        resultLen,
	}
	if payload.TokensUsed > 0 {
		detail["tokens_used"] = payload.TokensUsed
	}
	if s.scheduler != nil {
		if t := s.scheduler.GetTask(taskID); t != nil && t.RequiredRole != "" {
			detail["required_role"] = t.RequiredRole
		}
	}
	return detail
}
