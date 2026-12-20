package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	platformNintendoSwitchAccount = "NintendoSwitchAccount"
	platformNintendoSwitchPID     = "NintendoSwitchPID"
	platformXboxLive              = "XboxLive"
)

// gameRoomStore holds ephemeral active CloudScript game rooms (Grounded
// Revision 80: CreateGameRoom / UpdateGameRoom / GetUserGameRooms / DestroyGameRoom)
// and an ephemeral in-memory display-name cache (no player identity columns in SQL).
type gameRoomStore struct {
	mu           sync.RWMutex
	rooms        map[string]map[string]any // title:roomID -> room JSON map
	byCreator    map[string]string         // title:playfabID -> roomID
	displayNames map[string]string         // title:playfabID -> latest display name
}

func newGameRoomStore() *gameRoomStore {
	return &gameRoomStore{
		rooms:        make(map[string]map[string]any),
		byCreator:    make(map[string]string),
		displayNames: make(map[string]string),
	}
}

func (g *gameRoomStore) setDisplayName(title, playfabID, name string) {
	if g == nil || strings.TrimSpace(name) == "" {
		return
	}
	g.mu.Lock()
	g.displayNames[title+":"+strings.ToUpper(playfabID)] = name
	g.mu.Unlock()
}

func (g *gameRoomStore) getDisplayName(title, playfabID string) string {
	if g == nil {
		return ""
	}
	g.mu.RLock()
	name := g.displayNames[title+":"+strings.ToUpper(playfabID)]
	g.mu.RUnlock()
	return name
}

func cloneMap(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func newRoomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}

func (g *gameRoomStore) createRoom(title, creatorPlayFabID string, params map[string]any) string {
	g.mu.Lock()
	defer g.mu.Unlock()

	creatorKey := title + ":" + strings.ToUpper(creatorPlayFabID)
	if oldID, ok := g.byCreator[creatorKey]; ok {
		delete(g.rooms, title+":"+oldID)
		delete(g.byCreator, creatorKey)
	}

	room := cloneMap(params)
	roomID := stringField(room, "RoomId")
	if roomID == "" {
		roomID = stringField(room, "Id")
	}
	if roomID == "" {
		roomID = newRoomID()
	}
	room["RoomId"] = roomID
	room["Id"] = roomID
	if stringField(room, "CreatorUserId") == "" {
		room["CreatorUserId"] = creatorPlayFabID
	}
	if stringField(room, "State") == "" {
		room["State"] = "Opened"
	}
	if _, ok := room["JoinedMemberList"]; !ok {
		room["JoinedMemberList"] = []any{}
	}

	g.rooms[title+":"+roomID] = room
	g.byCreator[creatorKey] = roomID
	return roomID
}

func (g *gameRoomStore) updateRoom(title, creatorPlayFabID string, params map[string]any) (string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()

	roomID := stringField(params, "RoomId")
	if roomID == "" {
		roomID = stringField(params, "Id")
	}
	if roomID == "" {
		roomID = g.byCreator[title+":"+strings.ToUpper(creatorPlayFabID)]
	}
	if roomID == "" {
		return "", false
	}
	existing, ok := g.rooms[title+":"+roomID]
	if !ok {
		return "", false
	}
	for k, v := range params {
		if v != nil {
			existing[k] = v
		}
	}
	existing["RoomId"] = roomID
	existing["Id"] = roomID
	return roomID, true
}

func (g *gameRoomStore) destroyRoom(title, creatorPlayFabID, roomID string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()

	creatorKey := title + ":" + strings.ToUpper(creatorPlayFabID)
	if roomID == "" {
		roomID = g.byCreator[creatorKey]
	}
	if roomID == "" {
		return false
	}
	if cur, ok := g.rooms[title+":"+roomID]; ok {
		if strings.EqualFold(stringField(cur, "CreatorUserId"), creatorPlayFabID) || g.byCreator[creatorKey] == roomID {
			delete(g.rooms, title+":"+roomID)
			if g.byCreator[creatorKey] == roomID {
				delete(g.byCreator, creatorKey)
			}
			return true
		}
	}
	return false
}

func (g *gameRoomStore) getUserRooms(title string, userIDs []string) []map[string]any {
	g.mu.RLock()
	defer g.mu.RUnlock()

	out := make([]map[string]any, 0)
	if len(userIDs) == 0 {
		prefix := title + ":"
		for k, room := range g.rooms {
			if strings.HasPrefix(k, prefix) {
				out = append(out, cloneMap(room))
			}
		}
		return out
	}
	seen := make(map[string]bool)
	for _, uid := range userIDs {
		uid = strings.TrimSpace(uid)
		if uid == "" {
			continue
		}
		roomID, ok := g.byCreator[title+":"+strings.ToUpper(uid)]
		if !ok || seen[roomID] {
			continue
		}
		if room, ok := g.rooms[title+":"+roomID]; ok {
			seen[roomID] = true
			out = append(out, cloneMap(room))
		}
	}
	return out
}

func stringField(m map[string]any, key string) string {
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// --- Session Auth Helper ---

func (s *server) requireSession(w http.ResponseWriter, r *http.Request, cfg titleConfig) (credential, bool) {
	// PlayFab Client APIs send SessionTicket in X-Authorization (while
	// /Authentication/GetEntityToken uses X-Authentication); accept either.
	tickets := append([]string(nil), r.Header.Values("X-Authorization")...)
	tickets = append(tickets, r.Header.Values("X-Authentication")...)
	if len(tickets) != 1 || len(r.Header.Values("X-SecretKey")) != 0 {
		failure(w, 401, "NotAuthenticated", 1074, "A session ticket is required.")
		return credential{}, false
	}
	now := s.now().UTC()
	var (
		c   credential
		err error
	)
	if s.verifySession != nil {
		c, err = s.verifySession(tickets[0], cfg.Title, now)
	} else {
		c, err = s.verify(tickets[0], sessionAudience, cfg.Title, now)
	}
	if err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return credential{}, false
	}
	return c, true
}

func (s *server) buildLinkedAccounts(title, account, fallbackName string) []map[string]any {
	links, err := s.state.listPlatformLinks(title, account)
	if err != nil || len(links) == 0 {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(links))
	for _, l := range links {
		if l.Platform == platformNintendoSwitchPID {
			continue // internal lookup alias, not a PlayFab LoginIdentityProvider
		}
		out = append(out, map[string]any{
			"Platform":       l.Platform,
			"PlatformUserId": l.PlatformUserID,
			"Username":       fallbackName,
		})
	}
	return out
}

// --- Grounded & Extended PlayFab Client Endpoints ---

func (s *server) getPlayerProfile(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		PlayFabID          string          `json:"PlayFabId"`
		ProfileConstraints map[string]bool `json:"ProfileConstraints"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	targetID := strings.TrimSpace(in.PlayFabID)
	if targetID == "" {
		targetID = c.Subject
	}
	p, found := s.state.playerByPlayFabID(cfg.Title, targetID)
	if !found {
		failure(w, 400, "AccountNotFound", 1001, "Player profile not found.")
		return
	}
	displayName := s.roomStore().getDisplayName(cfg.Title, p.PlayFabID)
	if displayName == "" && p.AccountID == c.AccountID && c.PID != 0 {
		if id, err := s.ids.lookup(r.Context(), map[string]uint64{"pid": c.PID}); err == nil && id.Nickname != "" {
			displayName = id.Nickname
		}
	}
	if displayName == "" {
		displayName = p.PlayFabID
	}

	profile := map[string]any{
		"PublisherId": "OPENPAK",
		"TitleId":     cfg.Title,
		"PlayerId":    p.PlayFabID,
	}
	if in.ProfileConstraints == nil || in.ProfileConstraints["ShowDisplayName"] {
		profile["DisplayName"] = displayName
	}
	if in.ProfileConstraints == nil || in.ProfileConstraints["ShowCreated"] {
		profile["Created"] = p.Created
	}
	if in.ProfileConstraints == nil || in.ProfileConstraints["ShowLastLogin"] {
		profile["LastLogin"] = p.LastLogin
	}
	if in.ProfileConstraints == nil || in.ProfileConstraints["ShowLinkedAccounts"] {
		profile["LinkedAccounts"] = s.buildLinkedAccounts(cfg.Title, p.AccountID, displayName)
	}
	success(w, map[string]any{"PlayerProfile": profile})
}

func (s *server) updateUserTitleDisplayName(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		DisplayName string `json:"DisplayName"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	name := strings.TrimSpace(in.DisplayName)
	if len(name) == 0 || len(name) > 64 {
		failure(w, 400, "InvalidParams", 1000, "DisplayName must be 1 to 64 characters.")
		return
	}
	s.roomStore().setDisplayName(cfg.Title, c.Subject, name)
	success(w, map[string]any{"DisplayName": name})
}

func (s *server) getTitleData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		Keys []string `json:"Keys"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	data := map[string]string{}
	if cfg.Title == doomTitle {
		defaults := map[string]string{
			"CuratedCollectionID":     "featured",
			"CertCuratedCollectionID": "featured",
			"IntCuratedCollectionID":  "featured",
		}
		if len(in.Keys) == 0 {
			data = defaults
		} else {
			for _, k := range in.Keys {
				if v, ok := defaults[k]; ok {
					data[k] = v
				}
			}
		}
	}
	success(w, map[string]any{"Data": data})
}

func (s *server) getUserReadOnlyData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		PlayFabID string   `json:"PlayFabId"`
		Keys      []string `json:"Keys"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	success(w, map[string]any{
		"Data":        map[string]any{},
		"DataVersion": 0,
	})
}

func (s *server) getUserData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		PlayFabID string   `json:"PlayFabId"`
		Keys      []string `json:"Keys"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	targetAccount := c.AccountID
	publicOnly := false
	if id := strings.TrimSpace(in.PlayFabID); id != "" && !strings.EqualFold(id, c.Subject) {
		p, found := s.state.playerByPlayFabID(cfg.Title, id)
		if !found {
			failure(w, 400, "AccountNotFound", 1001, "Player not found.")
			return
		}
		targetAccount = p.AccountID
		publicOnly = true
	}
	records, err := s.state.getUserData(cfg.Title, targetAccount, in.Keys, publicOnly)
	if err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"Data":        records,
		"DataVersion": len(records),
	})
}

func (s *server) updateUserData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Data         map[string]*string `json:"Data"`
		KeysToRemove []string           `json:"KeysToRemove"`
		Permission   string             `json:"Permission"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if len(in.Data) > 64 || len(in.KeysToRemove) > 64 {
		failure(w, 400, "InvalidParams", 1000, "Too many user data keys.")
		return
	}
	if err := s.state.updateUserData(cfg.Title, c.AccountID, in.Data, in.KeysToRemove, in.Permission, s.now()); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{"DataVersion": 1})
}

func (s *server) linkXboxAccount(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		XboxToken string `json:"XboxToken"`
		ForceLink bool   `json:"ForceLink"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.XboxToken) == "" {
		failure(w, 400, "InvalidParams", 1000, "XboxToken is required.")
		return
	}
	xblID, err := s.xbl.verifyXSTS(r.Context(), in.XboxToken)
	if err != nil {
		switch {
		case errors.Is(err, errLocked):
			failure(w, 403, "AccountBanned", 1002, "Account is locked.")
		case errors.Is(err, errXBLInvalid):
			failure(w, 400, "InvalidXboxLiveToken", 1075, "Xbox Live token is invalid.")
		default:
			unavailable(w)
		}
		return
	}
	if existingAcct, exists := s.state.lookupAccountByPlatform(cfg.Title, platformXboxLive, xblID.XUID); exists && existingAcct != c.AccountID && !in.ForceLink {
		failure(w, 400, "LinkedAccountAlreadyClaimed", 1012, "Xbox account is already linked to another PlayFab account.")
		return
	}
	if err := s.state.upsertPlatformLink(cfg.Title, c.AccountID, platformXboxLive, xblID.XUID, s.now()); err != nil {
		unavailable(w)
		return
	}
	if xblID.Gamertag != "" {
		s.roomStore().setDisplayName(cfg.Title, c.Subject, xblID.Gamertag)
	}
	success(w, map[string]any{})
}

func (s *server) unlinkXboxAccount(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		XboxToken string `json:"XboxToken"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if err := s.state.deletePlatformLink(cfg.Title, c.AccountID, platformXboxLive); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{})
}

func (s *server) linkNintendoServiceAccount(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		IdentityToken string `json:"IdentityToken"`
		Token         string `json:"Token"`
		ForceLink     bool   `json:"ForceLink"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	tok := strings.TrimSpace(in.IdentityToken)
	if tok == "" {
		tok = strings.TrimSpace(in.Token)
	}
	if tok == "" || len(tok) > 6144 {
		failure(w, 400, "InvalidParams", 1000, "IdentityToken is required.")
		return
	}
	id, err := s.ids.lookup(r.Context(), map[string]string{"id_token": tok})
	if err != nil {
		identityFailure(w, err)
		return
	}
	if !strings.EqualFold(id.ApplicationID, cfg.Application) {
		failure(w, 400, "InvalidTitleId", 1004, "Nintendo token is not scoped to this title.")
		return
	}
	if existingAcct, exists := s.state.lookupAccountByPlatform(cfg.Title, platformNintendoSwitchAccount, id.BaasUserID); exists && existingAcct != c.AccountID && !in.ForceLink {
		failure(w, 400, "LinkedAccountAlreadyClaimed", 1012, "Nintendo Service Account is already linked to another PlayFab account.")
		return
	}
	now := s.now().UTC()
	if err := s.state.upsertPlatformLink(cfg.Title, c.AccountID, platformNintendoSwitchAccount, id.BaasUserID, now); err != nil {
		unavailable(w)
		return
	}
	if id.PID != 0 {
		_ = s.state.upsertPlatformLink(cfg.Title, c.AccountID, platformNintendoSwitchPID, strconv.FormatUint(id.PID, 10), now)
	}
	success(w, map[string]any{})
}

func (s *server) unlinkNintendoServiceAccount(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBody))
	if err := s.state.deletePlatformLink(cfg.Title, c.AccountID, platformNintendoSwitchAccount); err != nil {
		unavailable(w)
		return
	}
	_ = s.state.deletePlatformLink(cfg.Title, c.AccountID, platformNintendoSwitchPID)
	success(w, map[string]any{})
}

func (s *server) attributeInstall(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBody))
	success(w, map[string]any{})
}

func (s *server) getTelemetryIngestionConfig(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, maxBody))
	success(w, map[string]any{
		"TenantId":                 cfg.Title,
		"IngestionKey":             "",
		"TelemetryJwtHeaderKey":    "",
		"TelemetryJwtHeaderPrefix": "",
	})
}

const entityObjectKeyPrefix = "entity_obj:"

func (s *server) objectGetObjects(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity       *entityKey `json:"Entity"`
		EscapeObject bool       `json:"EscapeObject"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ent := entityKey{ID: c.Subject, Type: "title_player_account"}
	if in.Entity != nil && strings.TrimSpace(in.Entity.ID) != "" {
		ent.ID = strings.TrimSpace(in.Entity.ID)
		if strings.TrimSpace(in.Entity.Type) != "" {
			ent.Type = strings.TrimSpace(in.Entity.Type)
		}
	}
	all, err := s.state.getUserData(cfg.Title, c.AccountID, nil, false)
	if err != nil {
		unavailable(w)
		return
	}
	objects := map[string]any{}
	for k, rec := range all {
		if !strings.HasPrefix(k, entityObjectKeyPrefix) {
			continue
		}
		name := strings.TrimPrefix(k, entityObjectKeyPrefix)
		obj := map[string]any{
			"ObjectName": name,
		}
		if in.EscapeObject {
			obj["EscapedDataObject"] = rec.Value
		} else {
			var parsed any
			if json.Unmarshal([]byte(rec.Value), &parsed) == nil {
				obj["DataObject"] = parsed
			} else {
				obj["DataObject"] = rec.Value
			}
		}
		objects[name] = obj
	}
	success(w, map[string]any{
		"Entity":         ent,
		"Objects":        objects,
		"ProfileVersion": 1,
	})
}

func (s *server) objectSetObjects(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntityCred(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Entity  *entityKey `json:"Entity"`
		Objects []struct {
			ObjectName        string          `json:"ObjectName"`
			DataObject        json.RawMessage `json:"DataObject"`
			EscapedDataObject string          `json:"EscapedDataObject"`
			DeleteObject      bool            `json:"DeleteObject"`
		} `json:"Objects"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	updates := map[string]*string{}
	var deletes []string
	results := make([]map[string]any, 0, len(in.Objects))
	for _, o := range in.Objects {
		name := strings.TrimSpace(o.ObjectName)
		if name == "" {
			continue
		}
		k := entityObjectKeyPrefix + name
		if o.DeleteObject {
			deletes = append(deletes, k)
			results = append(results, map[string]any{"ObjectName": name, "OperationReason": "Deleted"})
		} else {
			val := o.EscapedDataObject
			if val == "" && len(o.DataObject) > 0 {
				val = string(o.DataObject)
			}
			v := val
			updates[k] = &v
			results = append(results, map[string]any{"ObjectName": name, "OperationReason": "Updated"})
		}
	}
	if err := s.state.updateUserData(cfg.Title, c.AccountID, updates, deletes, "Private", s.now().UTC()); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"ProfileVersion": 1,
		"SetResults":     results,
	})
}

func (s *server) loginWithXbox(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in struct {
		TitleID               string      `json:"TitleId"`
		XboxToken             string      `json:"XboxToken"`
		CreateAccount         bool        `json:"CreateAccount"`
		InfoRequestParameters *infoParams `json:"InfoRequestParameters"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.TitleID != "" && in.TitleID != cfg.Title {
		failure(w, 400, "InvalidTitleId", 1004, "TitleId does not match this host.")
		return
	}
	if strings.TrimSpace(in.XboxToken) == "" {
		failure(w, 400, "InvalidParams", 1000, "XboxToken is required.")
		return
	}
	xblID, err := s.xbl.verifyXSTS(r.Context(), in.XboxToken)
	if err != nil {
		switch {
		case errors.Is(err, errLocked):
			failure(w, 403, "AccountBanned", 1002, "Account is locked.")
		case errors.Is(err, errXBLInvalid):
			failure(w, 401, "InvalidXboxLiveToken", 1075, "Xbox Live token is invalid.")
		default:
			unavailable(w)
		}
		return
	}
	now := s.now().UTC()
	acctID := xblID.AccountID
	if linkedAcct, exists := s.state.lookupAccountByPlatform(cfg.Title, platformXboxLive, xblID.XUID); exists {
		acctID = linkedAcct
	}
	p, created, err := s.state.login(cfg.Title, acctID, in.CreateAccount, now)
	if errors.Is(err, errNoAccount) {
		failure(w, 400, "AccountNotFound", 1001, "No local title player exists; use CreateAccount.")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	_ = s.state.upsertPlatformLink(cfg.Title, acctID, platformXboxLive, xblID.XUID, now)
	if xblID.Gamertag != "" {
		s.roomStore().setDisplayName(cfg.Title, p.PlayFabID, xblID.Gamertag)
	}
	// Synthesize an identity envelope carrying XUID when no Switch PID exists.
	pid, _ := strconv.ParseUint(xblID.XUID, 10, 64)
	if pid == 0 {
		pid = 1
	}
	synthID := identity{PID: pid, AccountID: acctID, BaasUserID: xblID.XUID, Nickname: xblID.Gamertag}
	ticket, _, err := s.issue(p, synthID, sessionAudience, now)
	if err != nil {
		unavailable(w)
		return
	}
	entity, err := s.entityToken(p, synthID, now)
	if err != nil {
		unavailable(w)
		return
	}
	lastLogin := p.LastLogin
	if lastLogin.IsZero() {
		lastLogin = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	result := loginResult{
		PlayFabID:       p.PlayFabID,
		SessionTicket:   ticket,
		EntityToken:     entity,
		NewlyCreated:    created,
		LastLoginTime:   lastLogin,
		SettingsForUser: map[string]bool{"GatherDeviceInfo": false, "GatherFocusInfo": false, "NeedsAttribution": false},
	}
	if in.InfoRequestParameters != nil {
		result.InfoResultPayload = combinedInfo(*in.InfoRequestParameters, p, synthID, created, now, s.buildLinkedAccounts(cfg.Title, acctID, synthID.Nickname))
	}
	success(w, result)
}

func (s *server) getPlayFabIDsFromNintendoServiceAccountIds(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		NintendoAccountIds []string `json:"NintendoAccountIds"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if len(in.NintendoAccountIds) > 256 {
		failure(w, 400, "InvalidParams", 1000, "Too many NintendoAccountIds.")
		return
	}
	matched := 0
	results := make([]map[string]string, 0, len(in.NintendoAccountIds))
	for _, nsaID := range in.NintendoAccountIds {
		trimmed := strings.TrimSpace(nsaID)
		if trimmed == "" {
			continue
		}
		pfID, ok := s.lookupNintendoPlayFabID(cfg.Title, trimmed)
		entry := map[string]string{"NintendoServiceAccountId": nsaID}
		if ok {
			entry["PlayFabId"] = pfID
			matched++
		}
		results = append(results, entry)
	}
	if len(in.NintendoAccountIds) > 0 {
		log.Printf("[playfab] title=%s GetPlayFabIDsFromNintendoServiceAccountIds requested=%d matched=%d", cfg.Title, len(in.NintendoAccountIds), matched)
	}
	success(w, map[string]any{"Data": results})
}

func (s *server) lookupNintendoPlayFabID(title, raw string) (string, bool) {
	if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchAccount, raw); ok {
		return pfID, true
	}
	if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchPID, raw); ok {
		return pfID, true
	}
	// Handle unpadded hex (e.g. "4ec9d9ae62425ec" -> "04ec9d9ae62425ec"), 0x-prefixed hex,
	// and decimal uint64 NSA IDs or NEX PIDs independently (do not skip decimal when hex parses).
	hexTrimmed := strings.TrimPrefix(strings.TrimPrefix(raw, "0x"), "0X")
	if u, err := strconv.ParseUint(hexTrimmed, 16, 64); err == nil {
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchAccount, fmt.Sprintf("%016x", u)); ok {
			return pfID, true
		}
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchAccount, strconv.FormatUint(u, 16)); ok {
			return pfID, true
		}
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchPID, strconv.FormatUint(u, 10)); ok {
			return pfID, true
		}
	}
	if u, err := strconv.ParseUint(raw, 10, 64); err == nil {
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchAccount, fmt.Sprintf("%016x", u)); ok {
			return pfID, true
		}
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchAccount, strconv.FormatUint(u, 16)); ok {
			return pfID, true
		}
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(title, platformNintendoSwitchPID, strconv.FormatUint(u, 10)); ok {
			return pfID, true
		}
	}
	return "", false
}

func (s *server) getPlayFabIDsFromXboxLiveIDs(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		XboxLiveAccountIDs []string `json:"XboxLiveAccountIDs"`
		Sandbox            string   `json:"Sandbox"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if len(in.XboxLiveAccountIDs) > 256 {
		failure(w, 400, "InvalidParams", 1000, "Too many XboxLiveAccountIDs.")
		return
	}
	results := make([]map[string]string, 0, len(in.XboxLiveAccountIDs))
	for _, xuid := range in.XboxLiveAccountIDs {
		trimmed := strings.TrimSpace(xuid)
		if trimmed == "" {
			continue
		}
		entry := map[string]string{"XboxLiveAccountId": xuid}
		if pfID, ok := s.state.lookupPlayFabIDByPlatform(cfg.Title, platformXboxLive, trimmed); ok {
			entry["PlayFabId"] = pfID
		}
		results = append(results, entry)
	}
	success(w, map[string]any{"Data": results})
}

func (s *server) getFriendsList(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		ProfileConstraints map[string]bool `json:"ProfileConstraints"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	friendIDs, err := s.state.listFriends(cfg.Title, c.AccountID)
	if err != nil {
		unavailable(w)
		return
	}
	friends := make([]map[string]any, 0, len(friendIDs))
	for _, fid := range friendIDs {
		p, found := s.state.playerByPlayFabID(cfg.Title, fid)
		if !found {
			continue
		}
		name := s.roomStore().getDisplayName(cfg.Title, p.PlayFabID)
		if name == "" {
			name = p.PlayFabID
		}
		links, _ := s.state.listPlatformLinks(cfg.Title, p.AccountID)
		linkedAccounts := make([]map[string]any, 0, len(links))
		var xboxUserID string
		for _, l := range links {
			if l.Platform == platformXboxLive && l.PlatformUserID != "" {
				xboxUserID = l.PlatformUserID
			}
			if l.Platform == platformNintendoSwitchPID {
				continue // internal lookup alias, not a PlayFab LoginIdentityProvider
			}
			linkedAccounts = append(linkedAccounts, map[string]any{
				"Platform":       l.Platform,
				"PlatformUserId": l.PlatformUserID,
				"Username":       name,
			})
		}
		entry := map[string]any{
			"FriendPlayFabId":  p.PlayFabID,
			"TitleDisplayName": name,
			"Profile": map[string]any{
				"PublisherId":    "OPENPAK",
				"TitleId":        cfg.Title,
				"PlayerId":       p.PlayFabID,
				"DisplayName":    name,
				"Created":        p.Created,
				"LastLogin":      p.LastLogin,
				"LinkedAccounts": linkedAccounts,
			},
		}
		if xboxUserID != "" {
			entry["XboxInfo"] = map[string]any{
				"XboxUserId": xboxUserID,
			}
		}
		friends = append(friends, entry)
	}
	success(w, map[string]any{"Friends": friends})
}

func (s *server) addFriend(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		FriendPlayFabID string `json:"FriendPlayFabId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	fid := strings.TrimSpace(in.FriendPlayFabID)
	if fid == "" {
		failure(w, 400, "InvalidParams", 1000, "FriendPlayFabId is required.")
		return
	}
	if _, found := s.state.playerByPlayFabID(cfg.Title, fid); !found {
		failure(w, 400, "UsersNotFound", 1001, "Friend PlayFabId not found.")
		return
	}
	if err := s.state.addFriend(cfg.Title, c.AccountID, fid, s.now()); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{"Created": true})
}

func (s *server) removeFriend(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		FriendPlayFabID string `json:"FriendPlayFabId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	fid := strings.TrimSpace(in.FriendPlayFabID)
	if fid == "" {
		failure(w, 400, "InvalidParams", 1000, "FriendPlayFabId is required.")
		return
	}
	if err := s.state.removeFriend(cfg.Title, c.AccountID, fid); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{})
}

func (s *server) executeCloudScript(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		FunctionName      string          `json:"FunctionName"`
		FunctionParameter json.RawMessage `json:"FunctionParameter"`
		RevisionSelection string          `json:"RevisionSelection"`
		SpecificRevision  int             `json:"SpecificRevision"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	params := map[string]any{}
	if len(in.FunctionParameter) > 0 && string(in.FunctionParameter) != "null" {
		_ = json.Unmarshal(in.FunctionParameter, &params)
	}
	rev := in.SpecificRevision
	if rev == 0 {
		rev = 80
	}

	var result any
	switch in.FunctionName {
	case "CreateGameRoom":
		// Grounded parses FunctionResult directly as a JSON string (FJsonValue::AsString).
		result = s.roomStore().createRoom(cfg.Title, c.Subject, params)

	case "UpdateGameRoom":
		roomID, updated := s.roomStore().updateRoom(cfg.Title, c.Subject, params)
		if !updated {
			roomID = s.roomStore().createRoom(cfg.Title, c.Subject, params)
		}
		result = roomID

	case "GetUserGameRooms":
		var userIDs []string
		for _, key := range []string{"UserIds", "userIds", "PlayFabIds", "CreatorUserIds", "Ids"} {
			if raw, exists := params[key]; exists {
				if arr, ok := raw.([]any); ok {
					for _, item := range arr {
						if str, ok := item.(string); ok {
							userIDs = append(userIDs, str)
						}
					}
				}
			}
		}
		for _, key := range []string{"UserId", "userId", "PlayFabId", "CreatorUserId", "HostUserId"} {
			if str := stringField(params, key); str != "" {
				userIDs = append(userIDs, str)
			}
		}
		// Grounded parses FunctionResult directly as a JSON array of room objects.
		result = s.roomStore().getUserRooms(cfg.Title, userIDs)

	case "DestroyGameRoom":
		roomID := stringField(params, "RoomId")
		if roomID == "" {
			roomID = stringField(params, "Id")
		}
		s.roomStore().destroyRoom(cfg.Title, c.Subject, roomID)
		result = true

	case "transferDeviceAccountToXBLAccount":
		// Minecraft Bedrock / Minecraft Legends Switch account linking calls
		// this CloudScript function before UnlinkNintendoServiceAccount +
		// LinkNintendoServiceAccount. On OpenPak both identities already share
		// the same OpenPak account, so the transfer succeeds immediately.
		result = map[string]any{"success": true}

	default:
		log.Printf("[playfab] title=%s ExecuteCloudScript unsupported function=%q", cfg.Title, in.FunctionName)
		failure(w, 400, "CloudScriptNotFound", 1072, "Unsupported CloudScript function.")
		return
	}

	success(w, map[string]any{
		"FunctionName":         in.FunctionName,
		"Revision":             rev,
		"FunctionResult":       result,
		"Logs":                 []any{},
		"ExecutionTimeSeconds": 0.001,
		"ProcessorTimeSeconds": 0.001,
		"MemoryConsumedBytes":  0,
		"APIRequestsIssued":    0,
		"HttpRequestsIssued":   0,
	})
}

func (s *server) writeEvents(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	headers := r.Header.Values("X-EntityToken")
	if len(headers) != 1 {
		failure(w, 401, "NotAuthenticated", 1074, "An entity token is required.")
		return
	}
	if _, err := s.verify(headers[0], entityAudience, cfg.Title, s.now().UTC()); err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return
	}
	var batch struct {
		Events []json.RawMessage `json:"Events"`
	}
	if !decodeBody(w, r, &batch) {
		return
	}
	success(w, map[string]any{"AssignedEventIds": []string{}})
}
