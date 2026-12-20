package main

import (
	"bufio"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func dialTestWS(t *testing.T, rawURL string, host string) (net.Conn, *bufio.Reader) {
	t.Helper()
	addr := strings.TrimPrefix(rawURL, "http://")
	pathIdx := strings.IndexByte(addr, '/')
	path := "/"
	if pathIdx >= 0 {
		path = addr[pathIdx:]
		addr = addr[:pathIdx]
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial %s: %v", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := "GET " + path + " HTTP/1.1\r\n" +
		"Host: " + host + "\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\n\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write upgrade: %v", err)
	}
	br := bufio.NewReader(conn)
	statusLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(statusLine, "101") {
		t.Fatalf("upgrade status: %q err=%v", statusLine, err)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read header: %v", err)
		}
		if line == "\r\n" {
			break
		}
	}
	return conn, br
}

func writeMaskedWS(t *testing.T, conn net.Conn, payload []byte) {
	t.Helper()
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x81) // FIN + text
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		t.Fatalf("payload too large")
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := conn.Write(append(hdr, masked...)); err != nil {
		t.Fatalf("write ws: %v", err)
	}
}

func readServerWS(t *testing.T, br *bufio.Reader) string {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read ws hdr: %v", err)
	}
	plen := int(hdr[1] & 0x7f)
	if plen == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ws ext16: %v", err)
		}
		plen = int(binary.BigEndian.Uint16(ext[:]))
	}
	buf := make([]byte, plen)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read ws payload: %v", err)
	}
	return string(buf)
}

func TestPubSubNegotiateSignalRAndLobbyChanges(t *testing.T) {
	s := &server{
		now:    time.Now,
		titles: defaultTitles(),
		verifySession: func(token, title string, _ time.Time) (credential, error) {
			if token == "host-ent" {
				return credential{Subject: "PFHOST1234", EntityID: "ENTHOST1234", EntityType: "title_player_account", TitleID: title, AccountID: "acc-host", Audience: entityAudience}, nil
			}
			return credential{Subject: "PFJOIN1234", EntityID: "ENTJOIN1234", EntityType: "title_player_account", TitleID: title, AccountID: "acc-join", Audience: entityAudience}, nil
		},
	}
	hostEnt := "host-ent"
	joinEnt := "join-ent"

	ts := httptest.NewServer(s)
	defer ts.Close()

	// 1. Negotiate
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/pubsub/negotiate?negotiateVersion=1", nil)
	req.Host = doomHost
	req.Header.Set("X-EntityToken", hostEnt)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("negotiate: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("negotiate status = %d", resp.StatusCode)
	}
	var neg struct {
		NegotiateVersion int    `json:"negotiateVersion"`
		ConnectionID     string `json:"connectionId"`
		ConnectionToken  string `json:"connectionToken"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&neg); err != nil {
		t.Fatalf("decode negotiate: %v", err)
	}
	if neg.NegotiateVersion != 1 || neg.ConnectionToken == "" {
		t.Fatalf("unexpected negotiate body: %+v", neg)
	}

	// 2. WebSocket upgrade + SignalR handshake + StartOrRecoverSession
	conn, br := dialTestWS(t, ts.URL+"/pubsub?id="+neg.ConnectionToken, doomHost)
	defer conn.Close()

	writeMaskedWS(t, conn, []byte(`{"protocol":"json","version":1}`+"\x1e"))
	if got := readServerWS(t, br); got != "{}\x1e" {
		t.Fatalf("handshake reply = %q", got)
	}

	writeMaskedWS(t, conn, []byte(`{"type":1,"invocationId":"1","target":"StartOrRecoverSession","arguments":[{"oldConnectionHandle":"","traceParent":"00-1234-5678-01"}]}`+"\x1e"))
	raw := strings.TrimSuffix(readServerWS(t, br), "\x1e")
	var startResp struct {
		Type         int    `json:"type"`
		InvocationID string `json:"invocationId"`
		Result       struct {
			NewConnectionHandle string   `json:"newConnectionHandle"`
			RecoveredTopics     []string `json:"recoveredTopics"`
			Status              string   `json:"status"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(raw), &startResp); err != nil {
		t.Fatalf("decode StartOrRecoverSession: %v (%s)", err, raw)
	}
	if startResp.Type != 3 || startResp.InvocationID != "1" || startResp.Result.Status != "Success" || startResp.Result.NewConnectionHandle == "" {
		t.Fatalf("unexpected StartOrRecoverSession reply: %+v", startResp)
	}
	handle := startResp.Result.NewConnectionHandle

	// 3. Create lobby + SubscribeToLobbyResource
	post := func(path, tok, body string) map[string]any {
		r, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		r.Host = doomHost
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-EntityToken", tok)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer res.Body.Close()
		if res.StatusCode != 200 {
			b, _ := io.ReadAll(res.Body)
			t.Fatalf("%s status=%d body=%s", path, res.StatusCode, b)
		}
		var out map[string]any
		if err := json.NewDecoder(res.Body).Decode(&out); err != nil {
			t.Fatalf("%s decode: %v", path, err)
		}
		return out["data"].(map[string]any)
	}

	created := post("/Lobby/CreateLobby", hostEnt, `{"AccessPolicy":"Public","MaxPlayers":4,"UseConnections":true}`)
	lobbyID := created["LobbyId"].(string)
	connStr := created["ConnectionString"].(string)

	sub := post("/Lobby/SubscribeToLobbyResource", hostEnt, `{"PubSubConnectionHandle":"`+handle+`","ResourceId":"`+lobbyID+`","SubscriptionVersion":1,"Type":"LobbyChange"}`)
	topic := sub["Topic"].(string)
	if topic == "" {
		t.Fatal("empty Topic from SubscribeToLobbyResource")
	}

	// Expect ReceiveSubscriptionChangeMessage with SubscribeSuccess
	subMsg := strings.TrimSuffix(readServerWS(t, br), "\x1e")
	if !strings.Contains(subMsg, `"ReceiveSubscriptionChangeMessage"`) || !strings.Contains(subMsg, `"SubscribeSuccess"`) || !strings.Contains(subMsg, topic) {
		t.Fatalf("unexpected sub change message: %s", subMsg)
	}

	// 4. Join lobby from second player -> host receives ReceiveMessage with lobbyChanges
	post("/Lobby/JoinLobby", joinEnt, `{"ConnectionString":"`+connStr+`","MemberData":{"name":"Joiner"}}`)
	joinPush := strings.TrimSuffix(readServerWS(t, br), "\x1e")
	var inv struct {
		Target    string `json:"target"`
		Arguments []struct {
			Topic   string `json:"topic"`
			Payload string `json:"payload"`
		} `json:"arguments"`
	}
	if err := json.Unmarshal([]byte(joinPush), &inv); err != nil {
		t.Fatalf("decode ReceiveMessage: %v (%s)", err, joinPush)
	}
	if inv.Target != "ReceiveMessage" || len(inv.Arguments) != 1 || inv.Arguments[0].Topic != topic {
		t.Fatalf("unexpected ReceiveMessage: %+v", inv)
	}
	decoded, err := base64.StdEncoding.DecodeString(inv.Arguments[0].Payload)
	if err != nil {
		t.Fatalf("base64 decode payload: %v", err)
	}
	if !strings.Contains(string(decoded), `"lobbyChanges"`) || !strings.Contains(string(decoded), `"ENTJOIN1234"`) {
		t.Fatalf("unexpected decoded lobbyChanges: %s", decoded)
	}
}

func writeMaskedWSBin(t *testing.T, conn net.Conn, opcode byte, payload []byte) {
	t.Helper()
	var mask [4]byte
	_, _ = rand.Read(mask[:])
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	n := len(payload)
	switch {
	case n < 126:
		hdr = append(hdr, 0x80|byte(n))
	case n <= 0xffff:
		hdr = append(hdr, 0x80|126, byte(n>>8), byte(n))
	default:
		t.Fatalf("payload too large")
	}
	hdr = append(hdr, mask[:]...)
	masked := make([]byte, n)
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := conn.Write(append(hdr, masked...)); err != nil {
		t.Fatalf("write ws bin: %v", err)
	}
}

func readServerWSRaw(t *testing.T, br *bufio.Reader) (byte, []byte) {
	t.Helper()
	var hdr [2]byte
	if _, err := io.ReadFull(br, hdr[:]); err != nil {
		t.Fatalf("read ws hdr: %v", err)
	}
	plen := int(hdr[1] & 0x7f)
	if plen == 126 {
		var ext [2]byte
		if _, err := io.ReadFull(br, ext[:]); err != nil {
			t.Fatalf("read ws ext16: %v", err)
		}
		plen = int(binary.BigEndian.Uint16(ext[:]))
	}
	buf := make([]byte, plen)
	if _, err := io.ReadFull(br, buf); err != nil {
		t.Fatalf("read ws payload: %v", err)
	}
	return hdr[0] & 0x0f, buf
}

func TestPubSubMessagePackProtocol(t *testing.T) {
	s := &server{
		now:    time.Now,
		titles: defaultTitles(),
		verifySession: func(token, title string, _ time.Time) (credential, error) {
			if token == "host-ent" {
				return credential{Subject: "PFHOST1234", EntityID: "ENTHOST1234", EntityType: "title_player_account", TitleID: title, AccountID: "acc-host", Audience: entityAudience}, nil
			}
			return credential{Subject: "PFJOIN1234", EntityID: "ENTJOIN1234", EntityType: "title_player_account", TitleID: title, AccountID: "acc-join", Audience: entityAudience}, nil
		},
	}
	ts := httptest.NewServer(s)
	defer ts.Close()

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/pubsub/negotiate?negotiateVersion=1", nil)
	req.Host = doomHost
	req.Header.Set("X-EntityToken", "host-ent")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("negotiate: %v", err)
	}
	defer resp.Body.Close()
	var neg struct {
		ConnectionToken string `json:"connectionToken"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&neg)

	conn, br := dialTestWS(t, ts.URL+"/pubsub?id="+neg.ConnectionToken, doomHost)
	defer conn.Close()

	// MessagePack SignalR handshake
	writeMaskedWSBin(t, conn, 0x2, []byte(`{"protocol":"messagepack","version":1}`+"\x1e"))
	op, hsReply := readServerWSRaw(t, br)
	if op != 0x2 || string(hsReply) != "{}\x1e" {
		t.Fatalf("msgpack handshake reply op=%d body=%q", op, hsReply)
	}

	// StartOrRecoverSession via MessagePack
	inv := encodeSignalRMsgPack([]any{1, map[string]any{}, "1", "StartOrRecoverSession", []any{map[string]any{"oldConnectionHandle": "", "traceParent": "00-1234-5678-01"}}})
	writeMaskedWSBin(t, conn, 0x2, inv)
	op, raw := readServerWSRaw(t, br)
	if op != 0x2 {
		t.Fatalf("expected binary completion frame, got opcode=%d", op)
	}
	mlen, n := binary.Uvarint(raw)
	if n <= 0 || int(mlen) != len(raw)-n {
		t.Fatalf("invalid varint framing: mlen=%d n=%d len=%d", mlen, n, len(raw))
	}
	val, _, err := decodeMsgPack(raw[n:])
	if err != nil {
		t.Fatalf("decode msgpack completion: %v", err)
	}
	arr := val.([]any)
	if arr[0].(int64) != 3 || arr[2].(string) != "1" || arr[3].(int64) != 3 {
		t.Fatalf("unexpected completion tuple: %#v", arr)
	}
	resMap := arr[4].(map[string]any)
	handle := resMap["newConnectionHandle"].(string)
	if resMap["status"].(string) != "Success" || handle == "" {
		t.Fatalf("unexpected StartOrRecoverSession result: %#v", resMap)
	}

	// Subscribe + Join -> verify binary ReceiveSubscriptionChangeMessage & ReceiveMessage (bin payload!)
	post := func(path, tok, body string) map[string]any {
		r, _ := http.NewRequest(http.MethodPost, ts.URL+path, strings.NewReader(body))
		r.Host = doomHost
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("X-EntityToken", tok)
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return out["data"].(map[string]any)
	}

	created := post("/Lobby/CreateLobby", "host-ent", `{"AccessPolicy":"Public","MaxPlayers":4,"UseConnections":true}`)
	lobbyID := created["LobbyId"].(string)
	connStr := created["ConnectionString"].(string)
	sub := post("/Lobby/SubscribeToLobbyResource", "host-ent", `{"PubSubConnectionHandle":"`+handle+`","ResourceId":"`+lobbyID+`","SubscriptionVersion":1,"Type":"LobbyChange"}`)
	topic := sub["Topic"].(string)

	// ReceiveSubscriptionChangeMessage
	_, rawSub := readServerWSRaw(t, br)
	_, nSub := binary.Uvarint(rawSub)
	subVal, _, err := decodeMsgPack(rawSub[nSub:])
	if err != nil {
		t.Fatalf("decode sub change: %v", err)
	}
	subArr := subVal.([]any)
	if subArr[3].(string) != "ReceiveSubscriptionChangeMessage" {
		t.Fatalf("expected ReceiveSubscriptionChangeMessage, got %#v", subArr)
	}

	// Join -> ReceiveMessage with bin payload
	post("/Lobby/JoinLobby", "join-ent", `{"ConnectionString":"`+connStr+`"}`)
	_, rawMsg := readServerWSRaw(t, br)
	_, nMsg := binary.Uvarint(rawMsg)
	msgVal, _, err := decodeMsgPack(rawMsg[nMsg:])
	if err != nil {
		t.Fatalf("decode ReceiveMessage: %v", err)
	}
	msgArr := msgVal.([]any)
	if msgArr[3].(string) != "ReceiveMessage" {
		t.Fatalf("expected ReceiveMessage, got %#v", msgArr)
	}
	msgArg := msgArr[4].([]any)[0].(map[string]any)
	if msgArg["topic"].(string) != topic {
		t.Fatalf("topic mismatch: %v vs %v", msgArg["topic"], topic)
	}
	binPayload, ok := msgArg["payload"].([]byte)
	if !ok || !strings.Contains(string(binPayload), `"ENTJOIN1234"`) {
		t.Fatalf("expected []byte lobbyChanges payload, got %T %q", msgArg["payload"], binPayload)
	}
}
