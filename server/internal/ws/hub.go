package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/RichToyo/Gian-IM/server/internal/auth"
	"github.com/RichToyo/Gian-IM/server/internal/model"
	"github.com/RichToyo/Gian-IM/server/internal/store"
	"github.com/gorilla/websocket"
)

const (
	MaxInlineReplay  = 500
	CloseAuthRevoked = 4001
	CloseProtocolErr = 4002
	writeTimeout     = 10 * time.Second
)

type HelloFrame struct {
	Type                string          `json:"type"`
	DeviceID            string          `json:"device_id"`
	MemberID            string          `json:"member_id"`
	LatestSeq           uint64          `json:"latest_seq"`
	HeartbeatIntervalMs int64           `json:"heartbeat_interval_ms"`
	ServerTime          model.Timestamp `json:"server_time"`
}

type ReplayCompleteFrame struct {
	Type       string `json:"type"`
	ThroughSeq uint64 `json:"through_seq"`
	HasMore    bool   `json:"has_more"`
}

type PingPongFrame struct {
	Type string `json:"type"`
	TS   int64  `json:"ts"`
}

type ErrorFrame struct {
	Type    string          `json:"type"`
	Code    model.ErrorCode `json:"code"`
	Message string          `json:"message"`
	Fatal   bool            `json:"fatal"`
}

type outboundFrame struct {
	payload   []byte
	closeCode int
	closeMsg  string
}

type client struct {
	deviceID  string
	memberID  string
	platform  model.DevicePlatform
	conn      *websocket.Conn
	send      chan outboundFrame
	closedCh  chan struct{}
	mu        sync.Mutex
	replaying bool
	pending   []model.Event
	lastSent  uint64
	closed    bool
}

func (c *client) enqueue(frame outboundFrame) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	select {
	case c.send <- frame:
		return true
	default:
		return false
	}
}

// enqueueBlocking delivers replay frames without dropping slow consumers during
// large after_seq catch-up bursts (up to MaxInlineReplay=500 frames).
func (c *client) enqueueBlocking(ctx context.Context, frame outboundFrame) bool {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return false
	}
	sendCh := c.send
	closedCh := c.closedCh
	c.mu.Unlock()

	select {
	case sendCh <- frame:
		return true
	case <-closedCh:
		return false
	case <-ctx.Done():
		return false
	}
}

func (c *client) closeLocked() {
	if !c.closed {
		c.closed = true
		close(c.closedCh)
	}
}

func (c *client) closeQueue() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closeLocked()
}

type wakeSubscriber struct {
	deviceID string
	memberID string
	ch       chan struct{}
	once     sync.Once
}

type externalConn struct {
	deviceID string
	memberID string
	platform model.DevicePlatform
	once     sync.Once
}

type Hub struct {
	store             store.Store
	heartbeatInterval time.Duration
	upgrader          websocket.Upgrader

	mu           sync.RWMutex
	clients      map[string]map[*client]struct{}         // deviceID -> active connections
	wakers       map[string]map[*wakeSubscriber]struct{} // deviceID -> active wake subscribers
	external     map[string]map[*externalConn]struct{}   // deviceID -> active V2/external connections
	memberCounts map[string]int                          // memberID -> total active connection count
}

func NewHub(s store.Store, heartbeatInterval time.Duration) *Hub {
	if heartbeatInterval <= 0 {
		heartbeatInterval = 25 * time.Second
	}
	return &Hub{
		store:             s,
		heartbeatInterval: heartbeatInterval,
		upgrader: websocket.Upgrader{
			ReadBufferSize:  4096,
			WriteBufferSize: 4096,
			CheckOrigin:     func(r *http.Request) bool { return true },
		},
		clients:      make(map[string]map[*client]struct{}),
		wakers:       make(map[string]map[*wakeSubscriber]struct{}),
		external:     make(map[string]map[*externalConn]struct{}),
		memberCounts: make(map[string]int),
	}
}

// SubscribeWake registers a coalesced wake-up channel for a device/member
// (such as a Remote Web session keyed by webdev_<sessionID>). Callers must
// invoke the returned unsubscribe function on disconnect to avoid leaks.
func (h *Hub) SubscribeWake(deviceID, memberID string) (<-chan struct{}, func()) {
	sub := &wakeSubscriber{
		deviceID: deviceID,
		memberID: memberID,
		ch:       make(chan struct{}, 1),
	}
	h.mu.Lock()
	set := h.wakers[deviceID]
	if set == nil {
		set = make(map[*wakeSubscriber]struct{})
		h.wakers[deviceID] = set
	}
	set[sub] = struct{}{}
	if memberID != "" {
		h.memberCounts[memberID]++
	}
	h.mu.Unlock()

	unsubscribe := func() {
		sub.once.Do(func() {
			h.mu.Lock()
			if set := h.wakers[deviceID]; set != nil {
				delete(set, sub)
				if len(set) == 0 {
					delete(h.wakers, deviceID)
				}
			}
			if memberID != "" {
				if n := h.memberCounts[memberID] - 1; n <= 0 {
					delete(h.memberCounts, memberID)
				} else {
					h.memberCounts[memberID] = n
				}
			}
			h.mu.Unlock()
		})
	}
	return sub.ch, unsubscribe
}

// TrackConnection tracks an active external connection (such as a V2 WebSocket)
// for O(1) online presence lookups and connection stats. Call the returned
// function when the connection closes.
func (h *Hub) TrackConnection(deviceID, memberID string, platform model.DevicePlatform) func() {
	if h == nil || (deviceID == "" && memberID == "") {
		return func() {}
	}
	conn := &externalConn{
		deviceID: deviceID,
		memberID: memberID,
		platform: platform,
	}
	h.mu.Lock()
	if deviceID != "" {
		set := h.external[deviceID]
		if set == nil {
			set = make(map[*externalConn]struct{})
			h.external[deviceID] = set
		}
		set[conn] = struct{}{}
	}
	if memberID != "" {
		h.memberCounts[memberID]++
	}
	h.mu.Unlock()

	return func() {
		conn.once.Do(func() {
			h.mu.Lock()
			if deviceID != "" {
				if set := h.external[deviceID]; set != nil {
					delete(set, conn)
					if len(set) == 0 {
						delete(h.external, deviceID)
					}
				}
			}
			if memberID != "" {
				if n := h.memberCounts[memberID] - 1; n <= 0 {
					delete(h.memberCounts, memberID)
				} else {
					h.memberCounts[memberID] = n
				}
			}
			h.mu.Unlock()
		})
	}
}

// WakeSubscriberCount returns the number of active wake subscriptions.
func (h *Hub) WakeSubscriberCount() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	total := 0
	for _, set := range h.wakers {
		total += len(set)
	}
	return total
}

// ConnectionStats reports live WebSocket connection counts grouped by client type.
type ConnectionStats struct {
	Total int `json:"total"`
	Hosts int `json:"hosts"`
	IOS   int `json:"ios"`
	Web   int `json:"web"`
}

// ConnectionStats returns the current active WebSocket connection counts.
func (h *Hub) ConnectionStats() ConnectionStats {
	if h == nil {
		return ConnectionStats{}
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var stats ConnectionStats
	for deviceID, set := range h.clients {
		for c := range set {
			switch {
			case c.platform == model.DevicePlatformIOS:
				stats.IOS++
			case strings.HasPrefix(deviceID, "webdev_"):
				stats.Web++
			default:
				stats.Hosts++
			}
		}
	}
	for _, set := range h.wakers {
		stats.Web += len(set)
	}
	for deviceID, set := range h.external {
		for ec := range set {
			switch {
			case ec.platform == model.DevicePlatformIOS:
				stats.IOS++
			case strings.HasPrefix(deviceID, "webdev_"):
				stats.Web++
			default:
				stats.Hosts++
			}
		}
	}
	stats.Total = stats.Hosts + stats.IOS + stats.Web
	return stats
}

// IsDeviceConnected reports whether deviceID currently has at least one active
// WebSocket connection or wake subscription registered on the hub.
func (h *Hub) IsDeviceConnected(deviceID string) bool {
	if h == nil || deviceID == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients[deviceID]) > 0 || len(h.wakers[deviceID]) > 0 || len(h.external[deviceID]) > 0
}

// IsMemberConnected reports whether memberID currently has at least one active
// device or web session connected to the hub in O(1) time.
func (h *Hub) IsMemberConnected(memberID string) bool {
	if h == nil || memberID == "" {
		return false
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.memberCounts[memberID] > 0
}

func (h *Hub) register(c *client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	set := h.clients[c.deviceID]
	if set == nil {
		set = make(map[*client]struct{})
		h.clients[c.deviceID] = set
	}
	set[c] = struct{}{}
	if c.memberID != "" {
		h.memberCounts[c.memberID]++
	}
}

func (h *Hub) unregister(c *client) {
	h.mu.Lock()
	if set := h.clients[c.deviceID]; set != nil {
		if _, existed := set[c]; existed {
			delete(set, c)
			if c.memberID != "" {
				if n := h.memberCounts[c.memberID] - 1; n <= 0 {
					delete(h.memberCounts, c.memberID)
				} else {
					h.memberCounts[c.memberID] = n
				}
			}
		}
		if len(set) == 0 {
			delete(h.clients, c.deviceID)
		}
	}
	h.mu.Unlock()
	c.closeQueue()
}

// Publish broadcasts a committed domain event to all connected devices and
// wake subscribers whose visibility set V(D) permits seeing it.
func (h *Hub) Publish(ctx context.Context, ev model.Event) {
	if h.store == nil {
		return
	}

	h.mu.RLock()
	deviceIDs := make([]string, 0, len(h.clients))
	for did := range h.clients {
		deviceIDs = append(deviceIDs, did)
	}
	wakeDeviceIDs := make([]string, 0, len(h.wakers))
	for did := range h.wakers {
		wakeDeviceIDs = append(wakeDeviceIDs, did)
	}
	h.mu.RUnlock()

	if len(deviceIDs) == 0 && len(wakeDeviceIDs) == 0 {
		return
	}

	visibility := make(map[string]bool, len(deviceIDs)+len(wakeDeviceIDs))
	isVisible := func(did string) bool {
		if v, ok := visibility[did]; ok {
			return v
		}
		v, err := h.store.IsEventVisibleToDevice(ctx, did, ev)
		if err != nil {
			v = false
		}
		visibility[did] = v
		return v
	}

	if len(deviceIDs) > 0 {
		raw, err := json.Marshal(ev)
		if err == nil {
			for _, did := range deviceIDs {
				if !isVisible(did) {
					continue
				}

				h.mu.RLock()
				conns := make([]*client, 0, len(h.clients[did]))
				for c := range h.clients[did] {
					conns = append(conns, c)
				}
				h.mu.RUnlock()

				for _, c := range conns {
					c.mu.Lock()
					if c.closed {
						c.mu.Unlock()
						continue
					}
					if c.replaying {
						c.pending = append(c.pending, ev)
						c.mu.Unlock()
						continue
					}
					if ev.Seq <= c.lastSent {
						c.mu.Unlock()
						continue
					}
					c.lastSent = ev.Seq
					select {
					case c.send <- outboundFrame{payload: raw}:
					default:
						// Slow consumer: drop connection so client reconnects via after_seq.
						c.closeLocked()
						_ = c.conn.Close()
					}
					c.mu.Unlock()
				}
			}
		}
	}

	for _, did := range wakeDeviceIDs {
		if !isVisible(did) {
			continue
		}

		h.mu.RLock()
		subs := make([]*wakeSubscriber, 0, len(h.wakers[did]))
		for sub := range h.wakers[did] {
			subs = append(subs, sub)
		}
		h.mu.RUnlock()

		for _, sub := range subs {
			select {
			case sub.ch <- struct{}{}:
			default:
			}
		}
	}
}

// DisconnectDevice sends a fatal error frame and closes all active WS connections
// for deviceID with close code 4001.
func (h *Hub) DisconnectDevice(deviceID string, code model.ErrorCode, message string) {
	h.mu.RLock()
	conns := make([]*client, 0, len(h.clients[deviceID]))
	for c := range h.clients[deviceID] {
		conns = append(conns, c)
	}
	h.mu.RUnlock()

	errBytes, _ := json.Marshal(ErrorFrame{
		Type:    "error",
		Code:    code,
		Message: message,
		Fatal:   true,
	})

	for _, c := range conns {
		c.enqueue(outboundFrame{payload: errBytes})
		c.enqueue(outboundFrame{closeCode: CloseAuthRevoked, closeMsg: string(code)})
	}
}

// ServeWS handles authenticated GET /v1/ws upgrade requests.
// Authentication must run before this handler so failed auth returns HTTP 401/403 JSON.
func (h *Hub) ServeWS(w http.ResponseWriter, r *http.Request, writeErr func(http.ResponseWriter, error)) {
	principal, ok := auth.PrincipalFromContext(r.Context())
	if !ok {
		writeErr(w, model.NewError(model.CodeAuthMissingHeaders, "Authentication required."))
		return
	}

	var (
		hasAfterSeq bool
		afterSeq    uint64
	)
	if rawAfter := r.URL.Query().Get("after_seq"); rawAfter != "" {
		parsed, err := strconv.ParseUint(rawAfter, 10, 64)
		if err != nil {
			writeErr(w, model.NewError(model.CodeInvalidArgument, "after_seq must be an unsigned 64-bit integer."))
			return
		}
		hasAfterSeq = true
		afterSeq = parsed
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}

	c := &client{
		deviceID:  principal.Device.ID,
		memberID:  principal.Member.ID,
		platform:  principal.Device.Platform,
		conn:      conn,
		send:      make(chan outboundFrame, 1024),
		closedCh:  make(chan struct{}),
		replaying: true,
	}
	h.register(c)

	done := make(chan struct{})
	go h.writeLoop(c, done)

	// Perform initial hello + optional inline replay before flushing buffered live events.
	if err := h.initialSync(r.Context(), c, hasAfterSeq, afterSeq); err != nil {
		h.unregister(c)
		_ = conn.Close()
		<-done
		return
	}

	h.readLoop(c)
	h.unregister(c)
	_ = conn.Close()
	<-done
}

func (h *Hub) initialSync(ctx context.Context, c *client, hasAfterSeq bool, afterSeq uint64) error {
	latestSeq, err := h.store.LatestSeq(ctx)
	if err != nil {
		return err
	}

	helloBytes, err := json.Marshal(HelloFrame{
		Type:                "hello",
		DeviceID:            c.deviceID,
		MemberID:            c.memberID,
		LatestSeq:           latestSeq,
		HeartbeatIntervalMs: h.heartbeatInterval.Milliseconds(),
		ServerTime:          model.Now(),
	})
	if err != nil {
		return err
	}
	if !c.enqueueBlocking(ctx, outboundFrame{payload: helloBytes}) {
		return context.Canceled
	}

	throughSeq := latestSeq
	if hasAfterSeq {
		vis, err := h.store.GetVisibilityMemberIDs(ctx, c.deviceID)
		if err != nil {
			return err
		}
		res, err := h.store.ListVisibleEvents(ctx, vis, afterSeq, MaxInlineReplay)
		if err != nil {
			return err
		}
		for _, ev := range res.Events {
			evBytes, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if !c.enqueueBlocking(ctx, outboundFrame{payload: evBytes}) {
				return context.Canceled
			}
		}
		if res.HasMore && len(res.Events) > 0 {
			throughSeq = res.Events[len(res.Events)-1].Seq
		} else {
			throughSeq = max(afterSeq, res.LatestSeq)
			if len(res.Events) > 0 && res.Events[len(res.Events)-1].Seq > throughSeq {
				throughSeq = res.Events[len(res.Events)-1].Seq
			}
		}

		rcBytes, err := json.Marshal(ReplayCompleteFrame{
			Type:       "replay.complete",
			ThroughSeq: throughSeq,
			HasMore:    res.HasMore,
		})
		if err != nil {
			return err
		}
		if !c.enqueueBlocking(ctx, outboundFrame{payload: rcBytes}) {
			return context.Canceled
		}
	}

	// Switch from replaying -> live mode and drain any buffered live events with seq > throughSeq.
	c.mu.Lock()
	defer c.mu.Unlock()
	c.replaying = false
	c.lastSent = throughSeq
	if len(c.pending) > 0 && !c.closed {
		sort.Slice(c.pending, func(i, j int) bool { return c.pending[i].Seq < c.pending[j].Seq })
		for _, ev := range c.pending {
			if ev.Seq <= c.lastSent {
				continue
			}
			c.lastSent = ev.Seq
			if raw, err := json.Marshal(ev); err == nil {
				select {
				case c.send <- outboundFrame{payload: raw}:
				default:
					c.closeLocked()
					return context.Canceled
				}
			}
		}
		c.pending = nil
	}
	return nil
}

func (h *Hub) readLoop(c *client) {
	idleTimeout := 3 * h.heartbeatInterval
	c.conn.SetReadLimit(64 * 1024)
	_ = c.conn.SetReadDeadline(time.Now().Add(idleTimeout))

	for {
		msgType, data, err := c.conn.ReadMessage()
		if err != nil {
			return
		}
		_ = c.conn.SetReadDeadline(time.Now().Add(idleTimeout))
		if msgType != websocket.TextMessage {
			continue
		}

		var frame PingPongFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			errBytes, _ := json.Marshal(ErrorFrame{
				Type:    "error",
				Code:    model.CodeInvalidArgument,
				Message: "Malformed client WebSocket frame.",
				Fatal:   true,
			})
			c.enqueue(outboundFrame{payload: errBytes})
			c.enqueue(outboundFrame{closeCode: CloseProtocolErr, closeMsg: "protocol_error"})
			return
		}
		if frame.Type == "ping" {
			pongBytes, _ := json.Marshal(PingPongFrame{
				Type: "pong",
				TS:   frame.TS,
			})
			c.enqueue(outboundFrame{payload: pongBytes})
		}
	}
}

func (h *Hub) writeLoop(c *client, done chan struct{}) {
	defer close(done)
	for {
		select {
		case frame := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if frame.closeCode != 0 {
				msg := websocket.FormatCloseMessage(frame.closeCode, frame.closeMsg)
				_ = c.conn.WriteMessage(websocket.CloseMessage, msg)
				_ = c.conn.Close()
				return
			}
			if err := c.conn.WriteMessage(websocket.TextMessage, frame.payload); err != nil {
				return
			}
		case <-c.closedCh:
			return
		}
	}
}
