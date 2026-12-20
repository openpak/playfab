package main

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	wsGUID              = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	signalRRecordSep    = byte(0x1e)
	pubsubPingInterval  = 5 * time.Second
	pubsubMaxFrameBytes = 1 << 20
)

type pubsubPendingConn struct {
	title      string
	entityID   string
	entityType string
	createdAt  time.Time
}

type pubsubSession struct {
	handle     string
	title      string
	entityID   string
	entityType string
	ws         *wsConn
	topics     map[string]struct{}
	closed     chan struct{}
}

type pubsubHub struct {
	mu       sync.RWMutex
	pending  map[string]pubsubPendingConn // connToken/connID -> metadata
	sessions map[string]*pubsubSession    // connectionHandle -> session
	byTopic  map[string]map[string]*pubsubSession // topic -> handle -> session
}

func newPubSubHub() *pubsubHub {
	return &pubsubHub{
		pending:  make(map[string]pubsubPendingConn),
		sessions: make(map[string]*pubsubSession),
		byTopic:  make(map[string]map[string]*pubsubSession),
	}
}

func (s *server) pubsubStore() *pubsubHub {
	s.pubsubOnce.Do(func() {
		if s.pubsub == nil {
			s.pubsub = newPubSubHub()
		}
	})
	return s.pubsub
}

func randomHexID(nbytes int) string {
	var b [32]byte
	if nbytes > len(b) {
		nbytes = len(b)
	}
	_, _ = rand.Read(b[:nbytes])
	return hex.EncodeToString(b[:nbytes])
}

func newTraceID() string { return randomHexID(16) }

func lobbyChangeTopic(title, lobbyID string) string {
	return "LobbyChange~" + strings.ToUpper(title) + "~" + strings.TrimSpace(lobbyID)
}

func lobbyInviteTopic(title, entityID string) string {
	return "LobbyInvite~" + strings.ToUpper(title) + "~" + strings.ToUpper(strings.TrimSpace(entityID))
}

func (h *pubsubHub) registerPending(connID, connToken string, meta pubsubPendingConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	cutoff := time.Now().Add(-5 * time.Minute)
	for k, v := range h.pending {
		if v.createdAt.Before(cutoff) {
			delete(h.pending, k)
		}
	}
	h.pending[connID] = meta
	if connToken != "" && connToken != connID {
		h.pending[connToken] = meta
	}
}

func (h *pubsubHub) takePending(id string) (pubsubPendingConn, bool) {
	if id == "" {
		return pubsubPendingConn{}, false
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.pending[id]
	if ok {
		delete(h.pending, id)
	}
	return m, ok
}

func (h *pubsubHub) startOrRecover(oldHandle string, title, entityID, entityType string, ws *wsConn) (*pubsubSession, []string) {
	handle := "openpak-ps-" + randomHexID(16)
	sess := &pubsubSession{
		handle:     handle,
		title:      title,
		entityID:   entityID,
		entityType: entityType,
		ws:         ws,
		topics:     make(map[string]struct{}),
		closed:     make(chan struct{}),
	}
	recovered := make([]string, 0)
	h.mu.Lock()
	if oldHandle != "" {
		if old, ok := h.sessions[oldHandle]; ok {
			for topic := range old.topics {
				sess.topics[topic] = struct{}{}
				recovered = append(recovered, topic)
				if subs := h.byTopic[topic]; subs != nil {
					delete(subs, oldHandle)
					subs[handle] = sess
				}
			}
			delete(h.sessions, oldHandle)
		}
	}
	h.sessions[handle] = sess
	h.mu.Unlock()
	return sess, recovered
}

func (h *pubsubHub) removeSession(handle string) {
	if handle == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[handle]
	if !ok {
		return
	}
	for topic := range sess.topics {
		if subs := h.byTopic[topic]; subs != nil {
			delete(subs, handle)
			if len(subs) == 0 {
				delete(h.byTopic, topic)
			}
		}
	}
	delete(h.sessions, handle)
}

func (h *pubsubHub) subscribe(handle, topic, entityID, entityType string) *pubsubSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[handle]
	if !ok {
		return nil
	}
	if sess.entityID == "" && entityID != "" {
		sess.entityID = entityID
		sess.entityType = entityType
	}
	sess.topics[topic] = struct{}{}
	subs := h.byTopic[topic]
	if subs == nil {
		subs = make(map[string]*pubsubSession)
		h.byTopic[topic] = subs
	}
	subs[handle] = sess
	return sess
}

func (h *pubsubHub) unsubscribe(handle, topic string) *pubsubSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	sess, ok := h.sessions[handle]
	if !ok {
		return nil
	}
	delete(sess.topics, topic)
	if subs := h.byTopic[topic]; subs != nil {
		delete(subs, handle)
		if len(subs) == 0 {
			delete(h.byTopic, topic)
		}
	}
	return sess
}

func (h *pubsubHub) subscribers(topic string) []*pubsubSession {
	h.mu.RLock()
	defer h.mu.RUnlock()
	subs := h.byTopic[topic]
	if len(subs) == 0 {
		return nil
	}
	out := make([]*pubsubSession, 0, len(subs))
	for _, s := range subs {
		out = append(out, s)
	}
	return out
}

func (h *pubsubHub) clearTopic(topic string) []*pubsubSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	subs := h.byTopic[topic]
	if len(subs) == 0 {
		return nil
	}
	out := make([]*pubsubSession, 0, len(subs))
	for _, s := range subs {
		delete(s.topics, topic)
		out = append(out, s)
	}
	delete(h.byTopic, topic)
	return out
}

func (sess *pubsubSession) sendSignalR(v any) error {
	if sess == nil || sess.ws == nil {
		return nil
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	raw = append(raw, signalRRecordSep)
	return sess.ws.writeText(raw)
}

func (sess *pubsubSession) sendSubscriptionChange(entityType, entityID, topic, status, reason string) {
	if sess == nil {
		return
	}
	if entityType == "" {
		entityType = sess.entityType
	}
	if entityType == "" {
		entityType = "title_player_account"
	}
	if entityID == "" {
		entityID = sess.entityID
	}
	msg := map[string]any{
		"type":   1,
		"target": "ReceiveSubscriptionChangeMessage",
		"arguments": []any{
			map[string]any{
				"entityType":        entityType,
				"entityId":          entityID,
				"topic":             topic,
				"status":            status,
				"unsubscribeReason": reason,
				"traceId":           newTraceID(),
			},
		},
	}
	_ = sess.sendSignalR(msg)
}

func (h *pubsubHub) publishPayload(topic string, payload any) {
	subs := h.subscribers(topic)
	if len(subs) == 0 {
		return
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return
	}
	b64 := base64.StdEncoding.EncodeToString(raw)
	traceID := newTraceID()
	msg := map[string]any{
		"type":   1,
		"target": "ReceiveMessage",
		"arguments": []any{
			map[string]any{
				"topic":   topic,
				"payload": b64,
				"traceId": traceID,
			},
		},
	}
	for _, sess := range subs {
		_ = sess.sendSignalR(msg)
	}
}

func (h *pubsubHub) publishLobbyChange(title, lobbyID string, change map[string]any) {
	topic := lobbyChangeTopic(title, lobbyID)
	h.publishPayload(topic, map[string]any{
		"lobbyId":      lobbyID,
		"lobbyChanges": []any{change},
	})
}

func (h *pubsubHub) publishLobbyDeleted(title, lobbyID string) {
	topic := lobbyChangeTopic(title, lobbyID)
	subs := h.clearTopic(topic)
	for _, sess := range subs {
		sess.sendSubscriptionChange(sess.entityType, sess.entityID, topic, "UnsubscribeSuccess", "LobbyDeleted")
	}
}

// --- HTTP / WebSocket handlers ---

func (s *server) handlePubSubNegotiate(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		failure(w, http.StatusMethodNotAllowed, "InvalidParams", 1000, "Use POST.")
		return
	}
	meta := pubsubPendingConn{title: cfg.Title, createdAt: time.Now().UTC()}
	if tok := strings.TrimSpace(r.Header.Get("X-EntityToken")); tok != "" {
		if c, err := s.verifyEntityToken(tok, cfg.Title, s.now().UTC()); err == nil {
			meta.entityID = c.EntityID
			meta.entityType = c.entityType()
		}
	}
	connID := randomHexID(16)
	connToken := randomHexID(16)
	s.pubsubStore().registerPending(connID, connToken, meta)

	resp := map[string]any{
		"connectionId": connID,
		"availableTransports": []map[string]any{
			{
				"transport":       "WebSockets",
				"transferFormats": []string{"Text", "Binary"},
			},
		},
	}
	if nv, err := strconv.Atoi(r.URL.Query().Get("negotiateVersion")); err == nil && nv >= 1 {
		resp["negotiateVersion"] = 1
		resp["connectionToken"] = connToken
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *server) handlePubSubWS(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		failure(w, http.StatusBadRequest, "InvalidParams", 1000, "WebSocket upgrade required.")
		return
	}
	meta, _ := s.pubsubStore().takePending(r.URL.Query().Get("id"))
	if meta.title == "" {
		meta.title = cfg.Title
	}
	if meta.entityID == "" {
		tok := strings.TrimSpace(r.Header.Get("X-EntityToken"))
		if tok == "" {
			tok = strings.TrimSpace(r.URL.Query().Get("access_token"))
		}
		if tok != "" {
			if c, err := s.verifyEntityToken(tok, cfg.Title, s.now().UTC()); err == nil {
				meta.entityID = c.EntityID
				meta.entityType = c.entityType()
			}
		}
	}

	ws, err := upgradeWebSocket(w, r)
	if err != nil {
		log.Printf("[playfab] pubsub ws upgrade failed title=%s: %v", cfg.Title, err)
		return
	}
	defer ws.close()

	hub := s.pubsubStore()
	var sess *pubsubSession
	defer func() {
		if sess != nil {
			hub.removeSession(sess.handle)
		}
	}()

	// 1. SignalR JSON handshake: client sends {"protocol":"json","version":1}\x1e
	handshakeDone := false
	stopPing := make(chan struct{})
	defer close(stopPing)

	for {
		opcode, payload, err := ws.readMessage()
		if err != nil {
			return
		}
		if opcode == 0x8 { // Close
			_ = ws.writeClose()
			return
		}
		if opcode != 0x1 && opcode != 0x2 {
			continue
		}
		// One WebSocket frame may carry multiple \x1e-delimited SignalR messages.
		parts := strings.Split(string(payload), string(signalRRecordSep))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			if !handshakeDone {
				// Reply with empty JSON object + record separator to confirm protocol.
				if err := ws.writeText([]byte("{}\x1e")); err != nil {
					return
				}
				handshakeDone = true
				go func() {
					ticker := time.NewTicker(pubsubPingInterval)
					defer ticker.Stop()
					for {
						select {
						case <-stopPing:
							return
						case <-ticker.C:
							if err := ws.writeText([]byte(`{"type":6}` + "\x1e")); err != nil {
								return
							}
						}
					}
				}()
				continue
			}
			var frame struct {
				Type         int               `json:"type"`
				InvocationID string            `json:"invocationId"`
				Target       string            `json:"target"`
				Arguments    []json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal([]byte(part), &frame); err != nil {
				continue
			}
			switch frame.Type {
			case 6: // Ping
				_ = ws.writeText([]byte(`{"type":6}` + "\x1e"))
			case 7: // Close
				return
			case 1: // Invocation
				result := s.dispatchPubSubInvocation(hub, ws, &sess, &meta, frame.Target, frame.Arguments)
				if frame.InvocationID != "" {
					reply := map[string]any{
						"type":         3,
						"invocationId": frame.InvocationID,
						"result":       result,
					}
					raw, err := json.Marshal(reply)
					if err == nil {
						raw = append(raw, signalRRecordSep)
						if err := ws.writeText(raw); err != nil {
							return
						}
					}
				}
			}
		}
	}
}

func (s *server) dispatchPubSubInvocation(hub *pubsubHub, ws *wsConn, sess **pubsubSession, meta *pubsubPendingConn, target string, args []json.RawMessage) map[string]any {
	traceID := newTraceID()
	switch target {
	case "StartOrRecoverSession":
		var req struct {
			OldConnectionHandle string `json:"oldConnectionHandle"`
			TraceParent         string `json:"traceParent"`
		}
		if len(args) > 0 {
			_ = json.Unmarshal(args[0], &req)
		}
		if *sess != nil {
			hub.removeSession((*sess).handle)
		}
		newSess, recovered := hub.startOrRecover(req.OldConnectionHandle, meta.title, meta.entityID, meta.entityType, ws)
		*sess = newSess
		log.Printf("[playfab] pubsub StartOrRecoverSession title=%s recovered=%d", meta.title, len(recovered))
		return map[string]any{
			"newConnectionHandle": newSess.handle,
			"recoveredTopics":     recovered,
			"status":              "Success",
			"traceId":             traceID,
		}
	case "AddEntityToSession":
		var req struct {
			EntityToken string `json:"entityToken"`
		}
		if len(args) > 0 {
			_ = json.Unmarshal(args[0], &req)
		}
		if req.EntityToken != "" {
			if c, err := s.verifyEntityToken(req.EntityToken, meta.title, s.now().UTC()); err == nil {
				meta.entityID = c.EntityID
				meta.entityType = c.entityType()
				if *sess != nil && (*sess).entityID == "" {
					(*sess).entityID = c.EntityID
					(*sess).entityType = c.entityType()
				}
			}
		}
		return map[string]any{"status": "Success", "traceId": traceID}
	case "RemoveEntityFromSession":
		return map[string]any{"status": "Success", "traceId": traceID}
	case "EndSession":
		if *sess != nil {
			hub.removeSession((*sess).handle)
			*sess = nil
		}
		return map[string]any{"status": "Success", "traceId": traceID}
	default:
		log.Printf("[playfab] pubsub invocation title=%s target=%s", meta.title, target)
		return map[string]any{"status": "Success", "traceId": traceID}
	}
}

func (s *server) lobbySubscribeResource(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		EntityKey              *entityKey `json:"EntityKey"`
		PubSubConnectionHandle string     `json:"PubSubConnectionHandle"`
		ResourceID             string     `json:"ResourceId"`
		SubscriptionVersion    int        `json:"SubscriptionVersion"`
		Type                   string     `json:"Type"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	entID := c.EntityID
	entType := c.entityType()
	if in.EntityKey != nil && in.EntityKey.ID != "" {
		entID = in.EntityKey.ID
		if in.EntityKey.Type != "" {
			entType = in.EntityKey.Type
		}
	}
	var topic string
	if strings.EqualFold(in.Type, "LobbyInvite") {
		topic = lobbyInviteTopic(cfg.Title, entID)
	} else {
		topic = lobbyChangeTopic(cfg.Title, in.ResourceID)
	}
	sess := s.pubsubStore().subscribe(in.PubSubConnectionHandle, topic, entID, entType)
	success(w, map[string]any{"Topic": topic})
	if sess != nil {
		// Flush HTTP 200 first so the client registers Topic before receiving SubscribeSuccess.
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		go func() {
			time.Sleep(25 * time.Millisecond)
			sess.sendSubscriptionChange(entType, entID, topic, "SubscribeSuccess", "")
		}()
	}
}

func (s *server) lobbyUnsubscribeResource(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		EntityKey              *entityKey `json:"EntityKey"`
		PubSubConnectionHandle string     `json:"PubSubConnectionHandle"`
		ResourceID             string     `json:"ResourceId"`
		Type                   string     `json:"Type"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	entID := c.EntityID
	entType := c.entityType()
	if in.EntityKey != nil && in.EntityKey.ID != "" {
		entID = in.EntityKey.ID
		if in.EntityKey.Type != "" {
			entType = in.EntityKey.Type
		}
	}
	var topic string
	if strings.EqualFold(in.Type, "LobbyInvite") {
		topic = lobbyInviteTopic(cfg.Title, entID)
	} else {
		topic = lobbyChangeTopic(cfg.Title, in.ResourceID)
	}
	sess := s.pubsubStore().unsubscribe(in.PubSubConnectionHandle, topic)
	success(w, map[string]any{})
	if sess != nil {
		go sess.sendSubscriptionChange(entType, entID, topic, "UnsubscribeSuccess", "")
	}
}

func (s *server) lobbyInvite(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		LobbyID       string     `json:"LobbyId"`
		InviteeEntity *entityKey `json:"InviteeEntity"`
		MemberEntity  *entityKey `json:"MemberEntity"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.RLock()
	rec := ls.lobbies[cfg.Title+":"+strings.TrimSpace(in.LobbyID)]
	var connStr string
	if rec != nil {
		connStr = rec.ConnectionString
	}
	ls.mu.RUnlock()
	if rec == nil {
		failure(w, http.StatusNotFound, "LobbyNotFound", 4001, "Lobby not found.")
		return
	}
	inviter := entityKey{ID: c.EntityID, Type: c.entityType()}
	if in.MemberEntity != nil && in.MemberEntity.ID != "" {
		inviter = *in.MemberEntity
	}
	if in.InviteeEntity != nil && in.InviteeEntity.ID != "" {
		topic := lobbyInviteTopic(cfg.Title, in.InviteeEntity.ID)
		s.pubsubStore().publishPayload(topic, map[string]any{
			"invitingEntity":   inviter,
			"lobbyId":          rec.LobbyID,
			"connectionString": connStr,
		})
	}
	success(w, map[string]any{})
}

// --- Minimal RFC 6455 WebSocket server (stdlib-only) ---

type wsConn struct {
	conn net.Conn
	br   *bufio.Reader
	wmu  sync.Mutex
}

func upgradeWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		http.Error(w, "missing Sec-WebSocket-Key", http.StatusBadRequest)
		return nil, errors.New("missing Sec-WebSocket-Key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijack unsupported", http.StatusInternalServerError)
		return nil, errors.New("response writer is not a Hijacker")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	// Clear http.Server ReadTimeout / WriteTimeout for the long-lived WebSocket.
	_ = conn.SetDeadline(time.Time{})

	sum := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(sum[:])

	var resp strings.Builder
	resp.WriteString("HTTP/1.1 101 Switching Protocols\r\n")
	resp.WriteString("Upgrade: websocket\r\n")
	resp.WriteString("Connection: Upgrade\r\n")
	resp.WriteString("Sec-WebSocket-Accept: ")
	resp.WriteString(accept)
	resp.WriteString("\r\n\r\n")
	if _, err := rw.WriteString(resp.String()); err != nil {
		conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, br: rw.Reader}, nil
}

func (ws *wsConn) close() {
	_ = ws.conn.Close()
}

func (ws *wsConn) writeFrame(opcode byte, payload []byte) error {
	ws.wmu.Lock()
	defer ws.wmu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := len(payload)
	var hlen int
	switch {
	case n < 126:
		hdr[1] = byte(n)
		hlen = 2
	case n <= 0xffff:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(n))
		hlen = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(n))
		hlen = 10
	}
	_ = ws.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := ws.conn.Write(hdr[:hlen]); err != nil {
		return err
	}
	if n > 0 {
		if _, err := ws.conn.Write(payload); err != nil {
			return err
		}
	}
	return nil
}

func (ws *wsConn) writeText(payload []byte) error { return ws.writeFrame(0x1, payload) }
func (ws *wsConn) writePong(payload []byte) error { return ws.writeFrame(0xA, payload) }
func (ws *wsConn) writeClose() error              { return ws.writeFrame(0x8, nil) }

func (ws *wsConn) readMessage() (byte, []byte, error) {
	var msgOpcode byte
	var msg []byte
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(ws.br, hdr[:]); err != nil {
			return 0, nil, err
		}
		fin := (hdr[0] & 0x80) != 0
		opcode := hdr[0] & 0x0f
		masked := (hdr[1] & 0x80) != 0
		plen := uint64(hdr[1] & 0x7f)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(ws.br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(ws.br, ext[:]); err != nil {
				return 0, nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > pubsubMaxFrameBytes || uint64(len(msg))+plen > pubsubMaxFrameBytes {
			return 0, nil, fmt.Errorf("websocket frame too large (%d)", plen)
		}
		var maskKey [4]byte
		if masked {
			if _, err := io.ReadFull(ws.br, maskKey[:]); err != nil {
				return 0, nil, err
			}
		}
		buf := make([]byte, plen)
		if plen > 0 {
			if _, err := io.ReadFull(ws.br, buf); err != nil {
				return 0, nil, err
			}
			if masked {
				for i := range buf {
					buf[i] ^= maskKey[i%4]
				}
			}
		}
		// Control frames (ping/pong/close) may appear between fragments.
		if opcode == 0x9 { // Ping
			_ = ws.writePong(buf)
			continue
		}
		if opcode == 0xA { // Pong
			continue
		}
		if opcode == 0x8 { // Close
			return 0x8, buf, nil
		}
		if opcode != 0x0 {
			msgOpcode = opcode
		}
		msg = append(msg, buf...)
		if fin {
			return msgOpcode, msg, nil
		}
	}
}
