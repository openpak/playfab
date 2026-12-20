package main

import (
	"bufio"
	"bytes"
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
	useMsgPack bool
	ws         *wsConn
	topics     map[string]struct{}
	closed     chan struct{}
}

type pubsubHub struct {
	mu       sync.RWMutex
	pending  map[string]pubsubPendingConn         // connToken/connID -> metadata
	sessions map[string]*pubsubSession            // connectionHandle -> session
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

func (h *pubsubHub) startOrRecover(oldHandle string, title, entityID, entityType string, useMsgPack bool, ws *wsConn) (*pubsubSession, []string) {
	handle := "openpak-ps-" + randomHexID(16)
	sess := &pubsubSession{
		handle:     handle,
		title:      title,
		entityID:   entityID,
		entityType: entityType,
		useMsgPack: useMsgPack,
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

func (sess *pubsubSession) sendInvocation(target string, arg map[string]any) error {
	if sess == nil || sess.ws == nil {
		return nil
	}
	if sess.useMsgPack {
		frame := []any{1, map[string]any{}, nil, target, []any{arg}}
		return sess.ws.writeBinary(encodeSignalRMsgPack(frame))
	}
	msg := map[string]any{
		"type":      1,
		"target":    target,
		"arguments": []any{arg},
	}
	raw, err := json.Marshal(msg)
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
	_ = sess.sendInvocation("ReceiveSubscriptionChangeMessage", map[string]any{
		"entityType":        entityType,
		"entityId":          entityID,
		"topic":             topic,
		"status":            status,
		"unsubscribeReason": reason,
		"traceId":           newTraceID(),
	})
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
	for _, sess := range subs {
		var p any = b64
		if sess.useMsgPack {
			p = raw
		}
		_ = sess.sendInvocation("ReceiveMessage", map[string]any{
			"topic":   topic,
			"payload": p,
			"traceId": traceID,
		})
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

	handshakeDone := false
	useMsgPack := false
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

		if !handshakeDone {
			sep := bytes.IndexByte(payload, signalRRecordSep)
			if sep < 0 {
				continue
			}
			var hs struct {
				Protocol string `json:"protocol"`
				Version  int    `json:"version"`
			}
			_ = json.Unmarshal(payload[:sep], &hs)
			useMsgPack = strings.EqualFold(hs.Protocol, "messagepack")
			log.Printf("[playfab] pubsub handshake title=%s protocol=%s version=%d", meta.title, hs.Protocol, hs.Version)
			if err := ws.writeFrame(opcode, []byte("{}\x1e")); err != nil {
				return
			}
			handshakeDone = true
			go func(mp bool) {
				ticker := time.NewTicker(pubsubPingInterval)
				defer ticker.Stop()
				for {
					select {
					case <-stopPing:
						return
					case <-ticker.C:
						var err error
						if mp {
							err = ws.writeBinary([]byte{0x02, 0x91, 0x06})
						} else {
							err = ws.writeText([]byte(`{"type":6}` + "\x1e"))
						}
						if err != nil {
							return
						}
					}
				}
			}(useMsgPack)
			payload = payload[sep+1:]
			if len(payload) == 0 {
				continue
			}
		}

		if useMsgPack {
			if !s.handlePubSubMsgPackFrame(hub, ws, &sess, &meta, payload) {
				return
			}
			continue
		}

		// JSON SignalR protocol: one WebSocket frame may carry multiple \x1e-delimited messages.
		parts := strings.Split(string(payload), string(signalRRecordSep))
		for _, part := range parts {
			part = strings.TrimSpace(part)
			if part == "" {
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
				var argMap map[string]any
				if len(frame.Arguments) > 0 {
					_ = json.Unmarshal(frame.Arguments[0], &argMap)
				}
				result := s.dispatchPubSubInvocation(hub, ws, &sess, &meta, false, frame.Target, argMap)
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

func (s *server) handlePubSubMsgPackFrame(hub *pubsubHub, ws *wsConn, sess **pubsubSession, meta *pubsubPendingConn, data []byte) bool {
	for len(data) > 0 {
		msgLen, n := binary.Uvarint(data)
		if n <= 0 || uint64(len(data)-n) < msgLen {
			return true
		}
		body := data[n : n+int(msgLen)]
		data = data[n+int(msgLen):]

		val, _, err := decodeMsgPack(body)
		if err != nil {
			continue
		}
		arr, ok := val.([]any)
		if !ok || len(arr) == 0 {
			continue
		}
		msgType, ok := asInt(arr[0])
		if !ok {
			continue
		}
		switch msgType {
		case 6: // Ping
			_ = ws.writeBinary([]byte{0x02, 0x91, 0x06})
		case 7: // Close
			return false
		case 1: // Invocation: [1, headers, invocationId, target, arguments]
			if len(arr) < 5 {
				continue
			}
			invID, _ := arr[2].(string)
			target, _ := arr[3].(string)
			var argMap map[string]any
			if args, ok := arr[4].([]any); ok && len(args) > 0 {
				argMap, _ = args[0].(map[string]any)
			}
			result := s.dispatchPubSubInvocation(hub, ws, sess, meta, true, target, argMap)
			if invID != "" {
				// Completion with non-void result (kind=3): [3, headers, invocationId, 3, result]
				completion := []any{3, map[string]any{}, invID, 3, result}
				if err := ws.writeBinary(encodeSignalRMsgPack(completion)); err != nil {
					return false
				}
			}
		}
	}
	return true
}

func (s *server) dispatchPubSubInvocation(hub *pubsubHub, ws *wsConn, sess **pubsubSession, meta *pubsubPendingConn, useMsgPack bool, target string, arg map[string]any) map[string]any {
	traceID := newTraceID()
	strArg := func(k string) string {
		if arg == nil {
			return ""
		}
		v, _ := arg[k].(string)
		return v
	}
	switch target {
	case "StartOrRecoverSession":
		oldHandle := strArg("oldConnectionHandle")
		if *sess != nil {
			hub.removeSession((*sess).handle)
		}
		newSess, recovered := hub.startOrRecover(oldHandle, meta.title, meta.entityID, meta.entityType, useMsgPack, ws)
		*sess = newSess
		log.Printf("[playfab] pubsub StartOrRecoverSession title=%s msgpack=%v recovered=%d", meta.title, useMsgPack, len(recovered))
		return map[string]any{
			"newConnectionHandle": newSess.handle,
			"recoveredTopics":     recovered,
			"status":              "Success",
			"traceId":             traceID,
		}
	case "AddEntityToSession":
		if tok := strArg("entityToken"); tok != "" {
			if c, err := s.verifyEntityToken(tok, meta.title, s.now().UTC()); err == nil {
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

// --- Minimal SignalR MessagePack codec (stdlib-only) ---

func encodeSignalRMsgPack(v any) []byte {
	var body bytes.Buffer
	writeMsgPack(&body, v)
	var lenBuf [binary.MaxVarintLen64]byte
	n := binary.PutUvarint(lenBuf[:], uint64(body.Len()))
	out := make([]byte, n+body.Len())
	copy(out, lenBuf[:n])
	copy(out[n:], body.Bytes())
	return out
}

func writeMsgPack(b *bytes.Buffer, v any) {
	switch x := v.(type) {
	case nil:
		b.WriteByte(0xc0)
	case bool:
		if x {
			b.WriteByte(0xc3)
		} else {
			b.WriteByte(0xc2)
		}
	case int:
		writeMsgPackInt(b, int64(x))
	case int64:
		writeMsgPackInt(b, x)
	case uint64:
		writeMsgPackUint(b, x)
	case string:
		n := len(x)
		switch {
		case n < 32:
			b.WriteByte(0xa0 | byte(n))
		case n <= 0xff:
			b.WriteByte(0xd9)
			b.WriteByte(byte(n))
		case n <= 0xffff:
			b.WriteByte(0xda)
			_ = binary.Write(b, binary.BigEndian, uint16(n))
		default:
			b.WriteByte(0xdb)
			_ = binary.Write(b, binary.BigEndian, uint32(n))
		}
		b.WriteString(x)
	case []byte:
		n := len(x)
		switch {
		case n <= 0xff:
			b.WriteByte(0xc4)
			b.WriteByte(byte(n))
		case n <= 0xffff:
			b.WriteByte(0xc5)
			_ = binary.Write(b, binary.BigEndian, uint16(n))
		default:
			b.WriteByte(0xc6)
			_ = binary.Write(b, binary.BigEndian, uint32(n))
		}
		b.Write(x)
	case []string:
		writeMsgPackArrayHeader(b, len(x))
		for _, item := range x {
			writeMsgPack(b, item)
		}
	case []any:
		writeMsgPackArrayHeader(b, len(x))
		for _, item := range x {
			writeMsgPack(b, item)
		}
	case map[string]any:
		writeMsgPackMapHeader(b, len(x))
		for k, val := range x {
			writeMsgPack(b, k)
			writeMsgPack(b, val)
		}
	default:
		b.WriteByte(0xc0)
	}
}

func writeMsgPackInt(b *bytes.Buffer, n int64) {
	switch {
	case n >= 0 && n <= 127:
		b.WriteByte(byte(n))
	case n < 0 && n >= -32:
		b.WriteByte(byte(n))
	case n >= 0:
		writeMsgPackUint(b, uint64(n))
	case n >= -128:
		b.WriteByte(0xd0)
		b.WriteByte(byte(int8(n)))
	case n >= -32768:
		b.WriteByte(0xd1)
		_ = binary.Write(b, binary.BigEndian, int16(n))
	default:
		b.WriteByte(0xd2)
		_ = binary.Write(b, binary.BigEndian, int32(n))
	}
}

func writeMsgPackUint(b *bytes.Buffer, n uint64) {
	switch {
	case n <= 127:
		b.WriteByte(byte(n))
	case n <= 0xff:
		b.WriteByte(0xcc)
		b.WriteByte(byte(n))
	case n <= 0xffff:
		b.WriteByte(0xcd)
		_ = binary.Write(b, binary.BigEndian, uint16(n))
	case n <= 0xffffffff:
		b.WriteByte(0xce)
		_ = binary.Write(b, binary.BigEndian, uint32(n))
	default:
		b.WriteByte(0xcf)
		_ = binary.Write(b, binary.BigEndian, n)
	}
}

func writeMsgPackArrayHeader(b *bytes.Buffer, n int) {
	switch {
	case n < 16:
		b.WriteByte(0x90 | byte(n))
	case n <= 0xffff:
		b.WriteByte(0xdc)
		_ = binary.Write(b, binary.BigEndian, uint16(n))
	default:
		b.WriteByte(0xdd)
		_ = binary.Write(b, binary.BigEndian, uint32(n))
	}
}

func writeMsgPackMapHeader(b *bytes.Buffer, n int) {
	switch {
	case n < 16:
		b.WriteByte(0x80 | byte(n))
	case n <= 0xffff:
		b.WriteByte(0xde)
		_ = binary.Write(b, binary.BigEndian, uint16(n))
	default:
		b.WriteByte(0xdf)
		_ = binary.Write(b, binary.BigEndian, uint32(n))
	}
}

func decodeMsgPack(data []byte) (any, int, error) {
	if len(data) == 0 {
		return nil, 0, io.ErrUnexpectedEOF
	}
	tag := data[0]
	switch {
	case tag <= 0x7f:
		return int64(tag), 1, nil
	case tag >= 0xe0:
		return int64(int8(tag)), 1, nil
	case tag >= 0xa0 && tag <= 0xbf:
		n := int(tag & 0x1f)
		if len(data) < 1+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return string(data[1 : 1+n]), 1 + n, nil
	case tag >= 0x90 && tag <= 0x9f:
		return decodeMsgPackArray(data[1:], int(tag&0x0f), 1)
	case tag >= 0x80 && tag <= 0x8f:
		return decodeMsgPackMap(data[1:], int(tag&0x0f), 1)
	}
	switch tag {
	case 0xc0:
		return nil, 1, nil
	case 0xc2:
		return false, 1, nil
	case 0xc3:
		return true, 1, nil
	case 0xcc:
		if len(data) < 2 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(data[1]), 2, nil
	case 0xcd:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(binary.BigEndian.Uint16(data[1:3])), 3, nil
	case 0xce:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(binary.BigEndian.Uint32(data[1:5])), 5, nil
	case 0xcf:
		if len(data) < 9 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return binary.BigEndian.Uint64(data[1:9]), 9, nil
	case 0xd0:
		if len(data) < 2 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(int8(data[1])), 2, nil
	case 0xd1:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(int16(binary.BigEndian.Uint16(data[1:3]))), 3, nil
	case 0xd2:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(int32(binary.BigEndian.Uint32(data[1:5]))), 5, nil
	case 0xd3:
		if len(data) < 9 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return int64(binary.BigEndian.Uint64(data[1:9])), 9, nil
	case 0xd9:
		if len(data) < 2 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(data[1])
		if len(data) < 2+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return string(data[2 : 2+n]), 2 + n, nil
	case 0xda:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint16(data[1:3]))
		if len(data) < 3+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return string(data[3 : 3+n]), 3 + n, nil
	case 0xdb:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint32(data[1:5]))
		if len(data) < 5+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return string(data[5 : 5+n]), 5 + n, nil
	case 0xc4:
		if len(data) < 2 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(data[1])
		if len(data) < 2+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		cp := make([]byte, n)
		copy(cp, data[2:2+n])
		return cp, 2 + n, nil
	case 0xc5:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint16(data[1:3]))
		if len(data) < 3+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		cp := make([]byte, n)
		copy(cp, data[3:3+n])
		return cp, 3 + n, nil
	case 0xc6:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		n := int(binary.BigEndian.Uint32(data[1:5]))
		if len(data) < 5+n {
			return nil, 0, io.ErrUnexpectedEOF
		}
		cp := make([]byte, n)
		copy(cp, data[5:5+n])
		return cp, 5 + n, nil
	case 0xdc:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return decodeMsgPackArray(data[3:], int(binary.BigEndian.Uint16(data[1:3])), 3)
	case 0xdd:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return decodeMsgPackArray(data[5:], int(binary.BigEndian.Uint32(data[1:5])), 5)
	case 0xde:
		if len(data) < 3 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return decodeMsgPackMap(data[3:], int(binary.BigEndian.Uint16(data[1:3])), 3)
	case 0xdf:
		if len(data) < 5 {
			return nil, 0, io.ErrUnexpectedEOF
		}
		return decodeMsgPackMap(data[5:], int(binary.BigEndian.Uint32(data[1:5])), 5)
	default:
		return nil, 0, fmt.Errorf("unsupported msgpack tag 0x%02x", tag)
	}
}

func decodeMsgPackArray(data []byte, count, headerLen int) ([]any, int, error) {
	out := make([]any, 0, count)
	off := 0
	for i := 0; i < count; i++ {
		v, n, err := decodeMsgPack(data[off:])
		if err != nil {
			return nil, 0, err
		}
		out = append(out, v)
		off += n
	}
	return out, headerLen + off, nil
}

func decodeMsgPackMap(data []byte, count, headerLen int) (map[string]any, int, error) {
	out := make(map[string]any, count)
	off := 0
	for i := 0; i < count; i++ {
		k, n, err := decodeMsgPack(data[off:])
		if err != nil {
			return nil, 0, err
		}
		off += n
		v, n2, err := decodeMsgPack(data[off:])
		if err != nil {
			return nil, 0, err
		}
		off += n2
		if ks, ok := k.(string); ok {
			out[ks] = v
		}
	}
	return out, headerLen + off, nil
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case uint64:
		return int(x), true
	default:
		return 0, false
	}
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

func (ws *wsConn) writeText(payload []byte) error   { return ws.writeFrame(0x1, payload) }
func (ws *wsConn) writeBinary(payload []byte) error { return ws.writeFrame(0x2, payload) }
func (ws *wsConn) writePong(payload []byte) error   { return ws.writeFrame(0xA, payload) }
func (ws *wsConn) writeClose() error                { return ws.writeFrame(0x8, nil) }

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
