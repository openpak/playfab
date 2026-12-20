package main

import (
	"crypto/rand"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
)

const roomcodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

type roomcodeEntry struct {
	ConnectionString string
	UpdatedAt        time.Time
}

// roomcodeStore maps short uppercase room codes (used by DOOM + DOOM II's
// CloudScript Azure Functions PushRoomcodeItem / GetRoomcode / DeleteRoomcodeItem)
// to PlayFab Lobby ConnectionStrings.
type roomcodeStore struct {
	mu      sync.RWMutex
	entries map[string]roomcodeEntry // title:CODE -> entry
}

func newRoomcodeStore() *roomcodeStore {
	return &roomcodeStore{entries: make(map[string]roomcodeEntry)}
}

func (s *server) roomcodeStore() *roomcodeStore {
	s.roomcodesOnce.Do(func() {
		if s.roomcodes == nil {
			s.roomcodes = newRoomcodeStore()
		}
	})
	return s.roomcodes
}

func generateRoomcode() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	out := make([]byte, 4)
	for i := range out {
		out[i] = roomcodeAlphabet[int(b[i])%len(roomcodeAlphabet)]
	}
	return string(out)
}

func (rs *roomcodeStore) put(title, code, connStr string, now time.Time) string {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// Prune entries older than 24h on write.
	cutoff := now.Add(-24 * time.Hour)
	for k, v := range rs.entries {
		if v.UpdatedAt.Before(cutoff) {
			delete(rs.entries, k)
		}
	}
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		for range 16 {
			cand := generateRoomcode()
			if _, exists := rs.entries[title+":"+cand]; !exists {
				code = cand
				break
			}
		}
		if code == "" {
			code = generateRoomcode()
		}
	}
	rs.entries[title+":"+code] = roomcodeEntry{ConnectionString: connStr, UpdatedAt: now}
	return code
}

func (rs *roomcodeStore) get(title, code string) (string, bool) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return "", false
	}
	rs.mu.RLock()
	e, ok := rs.entries[title+":"+code]
	rs.mu.RUnlock()
	if !ok || e.ConnectionString == "" {
		return "", false
	}
	return e.ConnectionString, true
}

func (rs *roomcodeStore) del(title, code string) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if code == "" {
		return
	}
	rs.mu.Lock()
	delete(rs.entries, title+":"+code)
	rs.mu.Unlock()
}

// executeFunction handles POST /CloudScript/ExecuteFunction (PlayFab Azure
// Functions API, authenticated via X-EntityToken or X-Authentication).
// DOOM + DOOM II uses PushRoomcodeItem, GetRoomcode, and DeleteRoomcodeItem
// to map short room codes to PlayFab Lobby ConnectionStrings.
func (s *server) executeFunction(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if r.Header.Get("X-EntityToken") != "" {
		if _, ok := s.requireEntity(w, r, cfg); !ok {
			return
		}
	} else {
		if _, ok := s.requireSession(w, r, cfg); !ok {
			return
		}
	}
	var in struct {
		FunctionName      string         `json:"FunctionName"`
		FunctionParameter map[string]any `json:"FunctionParameter"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	fn := strings.TrimSpace(in.FunctionName)
	if fn == "" {
		failure(w, 400, "InvalidParams", 1000, "FunctionName is required.")
		return
	}
	now := s.now().UTC()
	rs := s.roomcodeStore()

	var result any
	roomCodeParam := func() string {
		if v := stringField(in.FunctionParameter, "pfRoomCode"); v != "" {
			return v
		}
		return stringField(in.FunctionParameter, "roomcode")
	}
	switch fn {
	case "PushRoomcodeItem":
		code := roomCodeParam()
		connStr := stringField(in.FunctionParameter, "connectionString")
		if connStr == "" {
			failure(w, 400, "InvalidParams", 1000, "connectionString is required.")
			return
		}
		result = rs.put(cfg.Title, code, connStr, now)
	case "GetRoomcode":
		code := roomCodeParam()
		if connStr, ok := rs.get(cfg.Title, code); ok {
			result = connStr
		} else {
			result = nil
		}
	case "DeleteRoomcodeItem":
		code := roomCodeParam()
		rs.del(cfg.Title, code)
		result = true
	default:
		log.Printf("[playfab] %s /CloudScript/ExecuteFunction unknown function %q", cfg.Title, fn)
		result = map[string]any{}
	}

	success(w, map[string]any{
		"FunctionName":              fn,
		"FunctionResult":            result,
		"ExecutionTimeMilliseconds": 1,
	})
}

func (s *server) setFriendTags(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{})
}

func (s *server) reportPlayer(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{})
}
