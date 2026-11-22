package client

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/zhazhaku/reef/pkg/reef"
)

// Connector manages the WebSocket connection to a Reef Server.
type Connector struct {
	serverURL   string
	token       string
	clientID    string
	role        string
	skills      []string
	providers   []string
	capacity    int
	opts        ConnectorOptions

	conn      *websocket.Conn
	mu        sync.Mutex
	sendCh    chan reef.Message
	msgInCh   chan reef.Message // messages received from server
	closed    bool

	backoff            *Backoff
	heartbeatInterval  time.Duration
	logger             *slog.Logger

	// reconnectCallbacks are invoked (each in its own goroutine) after
	// a successful reconnection, receiving the new *websocket.Conn.
	reconnectCallbacks []func(conn *websocket.Conn)
	rcbMu              sync.Mutex

	// onGeneBroadcast is called when a gene_broadcast message is received
	// from the server. The callback receives the parsed payload.
	onGeneBroadcast func(reef.GeneBroadcastPayload)

	// activeTasksFn reports the task IDs currently executing. It is invoked on
	// every heartbeat so the server can renew those leases. nil = no tasks.
	activeTasksFn func() []string
	atMu          sync.RWMutex
}

// ConnectorOptions configures a new Connector.
type ConnectorOptions struct {
	ServerURL         string
	Token             string
	ClientID          string
	Role              string
	Skills            []string
	Providers         []string
	Capacity          int
	HeartbeatInterval time.Duration
	MaxBackoff        time.Duration // Max reconnect backoff (0 = default 60s)
	Logger            *slog.Logger
	TLSCertFile       string // Client certificate (optional, for mutual TLS)
	TLSKeyFile        string // Client key (optional, for mutual TLS)
	TLSCAFile         string // Custom CA certificate (for self-signed servers)
	TLSSkipVerify     bool   // Skip certificate verification (dev only)
}

// NewConnector creates a new WebSocket connector.
func NewConnector(opts ConnectorOptions) *Connector {
	if opts.Capacity <= 0 {
		opts.Capacity = 1
	}
	if opts.HeartbeatInterval <= 0 {
		opts.HeartbeatInterval = 10 * time.Second
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 60 * time.Second
	}
	return &Connector{
		serverURL:         opts.ServerURL,
		token:             opts.Token,
		clientID:          opts.ClientID,
		role:              opts.Role,
		skills:            opts.Skills,
		providers:         opts.Providers,
		capacity:          opts.Capacity,
		opts:              opts,
		sendCh:            make(chan reef.Message, 64),
		msgInCh:           make(chan reef.Message, 16),
		backoff:           NewBackoff(1*time.Second, maxBackoff),
		heartbeatInterval: opts.HeartbeatInterval,
		logger:            opts.Logger,
	}
}

// Connect establishes the WebSocket connection and starts background loops.
func (c *Connector) Connect(ctx context.Context) error {
	if err := c.dialAndRegister(ctx); err != nil {
		return err
	}
	go c.readLoop(ctx)
	go c.writeLoop(ctx)
	go c.heartbeatLoop(ctx)
	go c.reconnectLoop(ctx)
	return nil
}

// Messages returns the channel of incoming server messages.
func (c *Connector) Messages() <-chan reef.Message { return c.msgInCh }

// Send queues a message for transmission to the server.
func (c *Connector) Send(msg reef.Message) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return fmt.Errorf("connector closed")
	}
	c.mu.Unlock()
	select {
	case c.sendCh <- msg:
		return nil
	default:
		// P2-A: Buffer full = connection likely broken, trigger reconnect.
		c.logger.Warn("send buffer full, triggering reconnect")
		go c.triggerReconnect()
		return fmt.Errorf("send buffer full")
	}
}

// ClientID returns the configured client ID.
func (c *Connector) ClientID() string { return c.clientID }

// Role returns the configured role.
func (c *Connector) Role() string { return c.role }

// Skills returns the skills this client advertised at registration.
func (c *Connector) Skills() []string { return c.skills }

// Capacity returns how many tasks this client is willing to run concurrently.
func (c *Connector) Capacity() int { return c.capacity }

// ServerURL returns the configured server URL.
func (c *Connector) ServerURL() string { return c.serverURL }

// WSConn returns the current WebSocket connection (read-locked).
// Returns nil if not connected.
func (c *Connector) WSConn() *websocket.Conn {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn
}

// OnReconnect registers a callback that is invoked after each successful
// reconnection. The callback receives the new *websocket.Conn and runs in
// its own goroutine so it cannot block the Connector's reconnect loop.
func (c *Connector) OnReconnect(cb func(conn *websocket.Conn)) {
	c.rcbMu.Lock()
	defer c.rcbMu.Unlock()
	c.reconnectCallbacks = append(c.reconnectCallbacks, cb)
}

// fireReconnectCallbacks invokes all registered reconnect callbacks,
// each in its own goroutine.
func (c *Connector) fireReconnectCallbacks(conn *websocket.Conn) {
	c.rcbMu.Lock()
	cbs := make([]func(conn *websocket.Conn), len(c.reconnectCallbacks))
	copy(cbs, c.reconnectCallbacks)
	c.rcbMu.Unlock()

	for _, cb := range cbs {
		go func(fn func(conn *websocket.Conn)) {
			defer func() {
				if r := recover(); r != nil {
					c.logger.Error("reconnect callback panicked",
						slog.Any("panic", r))
				}
			}()
			fn(conn)
		}(cb)
	}
}

// SetOnGeneBroadcast registers a callback for gene_broadcast messages.
// The callback is invoked in its own goroutine when a gene_broadcast
// message is received from the server.
func (c *Connector) SetOnGeneBroadcast(cb func(reef.GeneBroadcastPayload)) {
	c.onGeneBroadcast = cb
}

// Close shuts down the connector.
func (c *Connector) Close() error {
	c.mu.Lock()
	c.closed = true
	conn := c.conn
	c.mu.Unlock()
	if conn != nil {
		conn.Close()
	}
	close(c.sendCh)
	close(c.msgInCh)
	return nil
}

// ---------------------------------------------------------------------------
// Internal
// ---------------------------------------------------------------------------

func (c *Connector) dialAndRegister(ctx context.Context) error {
	header := http.Header{}
	if c.token != "" {
		header.Set("x-reef-token", c.token)
	}

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
	}

	// Configure TLS for wss:// connections
	if strings.HasPrefix(c.serverURL, "wss://") {
		tlsCfg := &tls.Config{
			InsecureSkipVerify: c.opts.TLSSkipVerify,
		}

		// Load custom CA certificate
		if c.opts.TLSCAFile != "" {
			caCert, err := os.ReadFile(c.opts.TLSCAFile)
			if err != nil {
				return fmt.Errorf("read CA file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caCert) {
				return fmt.Errorf("failed to parse CA certificate")
			}
			tlsCfg.RootCAs = pool
		}

		// Load client certificate (mutual TLS)
		if c.opts.TLSCertFile != "" && c.opts.TLSKeyFile != "" {
			cert, err := tls.LoadX509KeyPair(c.opts.TLSCertFile, c.opts.TLSKeyFile)
			if err != nil {
				return fmt.Errorf("load client certificate: %w", err)
			}
			tlsCfg.Certificates = []tls.Certificate{cert}
		}

		dialer.TLSClientConfig = tlsCfg
	}

	ws, _, err := dialer.DialContext(ctx, c.serverURL, header)
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}

	c.mu.Lock()
	c.conn = ws
	c.mu.Unlock()

	// Send register message
	reg, err := reef.NewMessage(reef.MsgRegister, "", reef.RegisterPayload{
		ProtocolVersion: reef.ProtocolVersion,
		ClientID:        c.clientID,
		Role:            c.role,
		Skills:          c.skills,
		Providers:       c.providers,
		Capacity:        c.capacity,
		Timestamp:       time.Now().UnixMilli(),
	})
	if err != nil {
		ws.Close()
		return fmt.Errorf("build register: %w", err)
	}
	if err := c.writeMessage(ws, reg); err != nil {
		ws.Close()
		return fmt.Errorf("send register: %w", err)
	}

	// P1-B: Read register_ack to capture server-assigned client ID.
	_, ackData, err := ws.ReadMessage()
	if err != nil {
		ws.Close()
		return fmt.Errorf("read register_ack: %w", err)
	}
	var ackMsg reef.Message
	if err := json.Unmarshal(ackData, &ackMsg); err != nil {
		ws.Close()
		return fmt.Errorf("unmarshal register_ack: %w", err)
	}
	switch ackMsg.MsgType {
	case reef.MsgRegisterAck:
		var ack reef.RegisterAckPayload
		if err := ackMsg.DecodePayload(&ack); err != nil {
			c.logger.Warn("decode register_ack payload failed", slog.String("error", err.Error()))
		} else if c.clientID == "" && ack.ClientID != "" {
			c.clientID = ack.ClientID
			c.logger.Info("received assigned client ID from server", slog.String("client_id", ack.ClientID))
		}
	case reef.MsgRegisterNack:
		var nack reef.RegisterNackPayload
		_ = ackMsg.DecodePayload(&nack)
		ws.Close()
		return fmt.Errorf("registration rejected: %s", nack.Reason)
	default:
		c.logger.Warn("unexpected response to register", slog.String("msg_type", string(ackMsg.MsgType)))
	}

	c.backoff.Reset()
	c.logger.Info("registered with server", slog.String("client_id", c.clientID))
	return nil
}

func (c *Connector) readLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		c.mu.Lock()
		ws := c.conn
		c.mu.Unlock()
		if ws == nil {
			time.Sleep(100 * time.Millisecond)
			continue
		}

		_, data, err := ws.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				c.logger.Warn("websocket read error", slog.String("error", err.Error()))
			}
			c.triggerReconnect()
			continue
		}

		var msg reef.Message
		if err := json.Unmarshal(data, &msg); err != nil {
			c.logger.Warn("unmarshal message", slog.String("error", err.Error()))
			continue
		}
		if !msg.MsgType.IsValid() {
			c.logger.Warn("unknown message type", slog.String("msg_type", string(msg.MsgType)))
			continue
		}

		// Handle gene_broadcast messages directly.
		if msg.MsgType == reef.MsgGeneBroadcast {
			c.handleGeneBroadcast(msg)
			continue
		}

		select {
		case c.msgInCh <- msg:
		default:
			c.logger.Warn("incoming message dropped, buffer full")
		}
	}
}

// handleGeneBroadcast processes an incoming gene_broadcast message.
// It decodes the payload and invokes the registered callback in a goroutine.
// Exported for testing visibility.
func (c *Connector) handleGeneBroadcast(msg reef.Message) {
	var payload reef.GeneBroadcastPayload
	if err := msg.DecodePayload(&payload); err != nil {
		c.logger.Error("decode gene_broadcast", slog.String("error", err.Error()))
		return
	}
	// Validate the payload.
	if err := payload.Validate(); err != nil {
		c.logger.Warn("invalid gene_broadcast payload", slog.String("error", err.Error()))
		return
	}
	if c.onGeneBroadcast != nil {
		go c.onGeneBroadcast(payload)
	} else {
		c.logger.Debug("gene_broadcast received but no handler registered")
	}
}

func (c *Connector) writeLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case msg, ok := <-c.sendCh:
			if !ok {
				return
			}
			c.mu.Lock()
			ws := c.conn
			c.mu.Unlock()
			if ws == nil {
				c.logger.Warn("dropped message, no connection", slog.String("msg_type", string(msg.MsgType)))
				continue
			}
			if err := c.writeMessage(ws, msg); err != nil {
				c.logger.Warn("write failed", slog.String("error", err.Error()))
				c.triggerReconnect()
			}
		}
	}
}

func (c *Connector) writeMessage(ws *websocket.Conn, msg reef.Message) error {
	data, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return ws.WriteMessage(websocket.TextMessage, data)
}

func (c *Connector) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(c.heartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.atMu.RLock()
			fn := c.activeTasksFn
			c.atMu.RUnlock()
			hb := reef.HeartbeatPayload{Timestamp: time.Now().UnixMilli()}
			if fn != nil {
				hb.ActiveTasks = fn()
			}
			msg, _ := reef.NewMessage(reef.MsgHeartbeat, "", hb)
			_ = c.Send(msg)
		}
	}
}

// SetActiveTasksFunc registers a callback that reports the task IDs this
// client is currently executing. The server renews their leases on heartbeat.
// Pass nil to stop reporting.
func (c *Connector) SetActiveTasksFunc(fn func() []string) {
	c.atMu.Lock()
	c.activeTasksFn = fn
	c.atMu.Unlock()
}

func (c *Connector) reconnectLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.backoff.Wait():
			c.mu.Lock()
			needReconnect := c.conn == nil && !c.closed
			c.mu.Unlock()
			if needReconnect {
				c.logger.Info("attempting reconnect", slog.Int("attempt", c.backoff.Attempt()))
				if err := c.dialAndRegister(ctx); err != nil {
					c.logger.Warn("reconnect failed", slog.String("error", err.Error()))
					c.triggerReconnect()
				} else {
					c.logger.Info("reconnected successfully")
					// Fire reconnect callbacks with the new connection
					c.mu.Lock()
					newConn := c.conn
					c.mu.Unlock()
					if newConn != nil {
						c.fireReconnectCallbacks(newConn)
					}
				}
			}
		}
	}
}

func (c *Connector) triggerReconnect() {
	c.mu.Lock()
	if c.conn != nil {
		c.conn.Close()
		c.conn = nil
	}
	c.mu.Unlock()
	c.backoff.Next()
}

// ---------------------------------------------------------------------------
// Backoff
// ---------------------------------------------------------------------------

// Backoff implements exponential backoff with jitter.
type Backoff struct {
	min    time.Duration
	max    time.Duration
	current time.Duration
	attempt int
	trigger chan struct{}
}

// NewBackoff creates a backoff helper.
func NewBackoff(min, max time.Duration) *Backoff {
	return &Backoff{
		min:     min,
		max:     max,
		current: min,
		trigger: make(chan struct{}, 1),
	}
}

// Next increases the backoff duration.
func (b *Backoff) Next() {
	b.attempt++
	b.current *= 2
	if b.current > b.max {
		b.current = b.max
	}
	select {
	case b.trigger <- struct{}{}:
	default:
	}
}

// Reset clears the backoff.
func (b *Backoff) Reset() {
	b.attempt = 0
	b.current = b.min
}

// Attempt returns the current attempt count.
func (b *Backoff) Attempt() int { return b.attempt }

// Wait returns a channel that fires after the current backoff duration.
func (b *Backoff) Wait() <-chan time.Time {
	return time.After(b.current)
}
