package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const platformCustomID = "Custom"

type bedrockFeaturedServer struct {
	ID          string
	Name        string
	Description string
	Host        string
	Port        int
}

func bedrockServersFromEnv() []bedrockFeaturedServer {
	raw := strings.TrimSpace(os.Getenv("PLAYFAB_BEDROCK_SERVERS"))
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("BEDROCK_FEATURED_SERVERS"))
	}
	return parseBedrockFeaturedServers(raw)
}

func parseBedrockFeaturedServers(raw string) []bedrockFeaturedServer {
	var out []bedrockFeaturedServer
	for i, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if strings.Contains(part, "|") {
			fields := strings.Split(part, "|")
			if len(fields) >= 3 {
				id := strings.TrimSpace(fields[0])
				if id == "" {
					id = "openpak-" + strconv.Itoa(i+1)
				}
				name := strings.TrimSpace(fields[1])
				if name == "" {
					name = "OpenPak Community Server"
				}
				host := strings.TrimSpace(fields[2])
				port := 19132
				if len(fields) >= 4 {
					if p, err := strconv.Atoi(strings.TrimSpace(fields[3])); err == nil && p > 0 {
						port = p
					}
				}
				desc := "Community-hosted OpenPak Bedrock server"
				if len(fields) >= 5 && strings.TrimSpace(fields[4]) != "" {
					desc = strings.TrimSpace(fields[4])
				}
				if host != "" {
					out = append(out, bedrockFeaturedServer{ID: id, Name: name, Description: desc, Host: host, Port: port})
				}
				continue
			}
		}
		id := "openpak-" + strconv.Itoa(i+1)
		name := "OpenPak Community Server"
		rest := part
		if k, v, ok := strings.Cut(part, "="); ok {
			id = strings.TrimSpace(k)
			rest = strings.TrimSpace(v)
		}
		if n, hp, ok := strings.Cut(rest, "@"); ok {
			name = strings.TrimSpace(n)
			rest = strings.TrimSpace(hp)
		}
		host, portStr, ok := strings.Cut(rest, ":")
		port := 19132
		if ok {
			if p, err := strconv.Atoi(strings.TrimSpace(portStr)); err == nil && p > 0 {
				port = p
			}
		}
		if host = strings.TrimSpace(host); host != "" {
			out = append(out, bedrockFeaturedServer{
				ID:          id,
				Name:        name,
				Description: "Community-hosted OpenPak Bedrock server",
				Host:        host,
				Port:        port,
			})
		}
	}
	return out
}

func bedrockServerUUID(id string) string {
	sum := sha256.Sum256([]byte("openpak:bedrock:server:" + strings.ToLower(strings.TrimSpace(id))))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(sum[0:4]),
		hex.EncodeToString(sum[4:6]),
		hex.EncodeToString(sum[6:8]),
		hex.EncodeToString(sum[8:10]),
		hex.EncodeToString(sum[10:16]),
	)
}

type lobbyRecord struct {
	LobbyID                 string                    `json:"LobbyId"`
	ConnectionString        string                    `json:"ConnectionString"`
	AccessPolicy            string                    `json:"AccessPolicy"`
	MaxPlayers              int                       `json:"MaxPlayers"`
	MembershipLock          string                    `json:"MembershipLock"`
	Owner                   entityKey                 `json:"Owner"`
	OwnerMigrationPolicy    string                    `json:"OwnerMigrationPolicy"`
	UseConnections          bool                      `json:"UseConnections"`
	LobbyData               map[string]string         `json:"LobbyData"`
	SearchData              map[string]string         `json:"SearchData"`
	Members                 []lobbyMember             `json:"Members"`
	ChangeNumber            int                       `json:"ChangeNumber"`
	UpdatedAt               time.Time                 `json:"-"`
}

type lobbyMember struct {
	MemberEntity entityKey         `json:"MemberEntity"`
	MemberData   map[string]string `json:"MemberData,omitempty"`
	PubSubConnID string            `json:"PubSubConnectionHandle,omitempty"`
}

type lobbyStore struct {
	mu      sync.RWMutex
	lobbies map[string]*lobbyRecord // title:lobbyID -> lobby
	byConn  map[string]string       // connectionString -> title:lobbyID
	reviews map[string]map[string]any // title:itemID:entityID -> review
}

func newLobbyStore() *lobbyStore {
	return &lobbyStore{
		lobbies: make(map[string]*lobbyRecord),
		byConn:  make(map[string]string),
		reviews: make(map[string]map[string]any),
	}
}

func (s *server) lobbiesStore() *lobbyStore {
	s.lobbiesOnce.Do(func() {
		if s.lobbies == nil {
			s.lobbies = newLobbyStore()
		}
	})
	return s.lobbies
}

func (s *server) titlePublicKey() (string, string, error) {
	s.pubKeyOnce.Do(func() {
		priv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			s.pubKeyErr = err
			return
		}
		pubDER, err := x509.MarshalPKIXPublicKey(&priv.PublicKey)
		if err != nil {
			s.pubKeyErr = err
			return
		}
		s.pubKeyB64 = base64.StdEncoding.EncodeToString(pubDER)
		s.pubKeyMod = base64.StdEncoding.EncodeToString(priv.PublicKey.N.Bytes())
	})
	return s.pubKeyB64, s.pubKeyMod, s.pubKeyErr
}

func (s *server) verifyEntityToken(tok, title string, now time.Time) (credential, error) {
	if s.verifySession != nil {
		return s.verifySession(tok, title, now)
	}
	return s.verify(tok, entityAudience, title, now)
}

// requireEntity verifies an X-EntityToken header (title_player_account or master_player_account).
func (s *server) requireEntity(w http.ResponseWriter, r *http.Request, cfg titleConfig) (credential, bool) {
	tokens := r.Header.Values("X-EntityToken")
	if len(tokens) != 1 || len(r.Header.Values("X-SecretKey")) != 0 {
		failure(w, 401, "NotAuthenticated", 1074, "An entity token is required.")
		return credential{}, false
	}
	c, err := s.verifyEntityToken(tokens[0], cfg.Title, s.now().UTC())
	if err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return credential{}, false
	}
	return c, true
}

// --- Minecraft Bedrock PlayFab Client Endpoints ---

func (s *server) loginWithCustomID(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in struct {
		TitleID               string      `json:"TitleId"`
		CustomID              string      `json:"CustomId"`
		CreateAccount         bool        `json:"CreateAccount"`
		InfoRequestParameters *infoParams `json:"InfoRequestParameters"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.TitleID != "" && !strings.EqualFold(in.TitleID, cfg.Title) {
		failure(w, 400, "InvalidTitleId", 1004, "TitleId does not match this host.")
		return
	}
	cid := strings.TrimSpace(in.CustomID)
	if cid == "" || len(cid) > 128 {
		failure(w, 400, "InvalidParams", 1000, "CustomId is required.")
		return
	}
	now := s.now().UTC()
	sum := sha256.Sum256([]byte("custom:" + cfg.Title + ":" + cid))
	acctID := "custom-" + hex.EncodeToString(sum[:12])
	if existing, ok := s.state.lookupAccountByPlatform(cfg.Title, platformCustomID, cid); ok {
		acctID = existing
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
	_ = s.state.upsertPlatformLink(cfg.Title, acctID, platformCustomID, cid, now)
	synthID := identity{PID: 1, AccountID: acctID, BaasUserID: "custom:" + hex.EncodeToString(sum[:8]), Nickname: "Player"}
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
	res := loginResult{
		PlayFabID:       p.PlayFabID,
		SessionTicket:   ticket,
		EntityToken:     entity,
		NewlyCreated:    created,
		LastLoginTime:   lastLogin,
		SettingsForUser: map[string]bool{"GatherDeviceInfo": false, "GatherFocusInfo": false, "NeedsAttribution": false},
	}
	if in.InfoRequestParameters != nil {
		res.InfoResultPayload = combinedInfo(*in.InfoRequestParameters, p, synthID, created, now, s.buildLinkedAccounts(cfg.Title, acctID, synthID.Nickname))
	}
	success(w, res)
}

func (s *server) getTitlePublicKey(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in struct {
		TitleID string `json:"TitleId"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	if in.TitleID != "" && !strings.EqualFold(in.TitleID, cfg.Title) {
		failure(w, 400, "InvalidTitleId", 1004, "TitleId does not match this host.")
		return
	}
	pubB64, _, err := s.titlePublicKey()
	if err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"RSAPublicKey": pubB64,
	})
}

// requireSessionOrEntity accepts either X-EntityToken (used by Minecraft Bedrock
// Switch on /Client/GetUserPublisherData and /Client/WritePlayerEvent) or a
// session ticket (X-Authorization / X-Authentication).
func (s *server) requireSessionOrEntity(w http.ResponseWriter, r *http.Request, cfg titleConfig) (credential, bool) {
	if len(r.Header.Values("X-EntityToken")) > 0 {
		return s.requireEntity(w, r, cfg)
	}
	return s.requireSession(w, r, cfg)
}

func (s *server) getUserPublisherData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSessionOrEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		PlayFabID string   `json:"PlayFabId"`
		Keys      []string `json:"Keys"`
	}
	if !decodeOptionalBody(w, r, &in) {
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
	prefixed := make([]string, 0, len(in.Keys))
	for _, k := range in.Keys {
		prefixed = append(prefixed, "pub:"+k)
	}
	records, err := s.state.getUserData(cfg.Title, targetAccount, prefixed, publicOnly)
	if err != nil {
		unavailable(w)
		return
	}
	out := make(map[string]userDataRecord, len(records))
	for k, v := range records {
		if strings.HasPrefix(k, "pub:") {
			out[strings.TrimPrefix(k, "pub:")] = v
		}
	}
	success(w, map[string]any{
		"Data":        out,
		"DataVersion": len(out),
	})
}

func (s *server) updateUserPublisherData(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSessionOrEntity(w, r, cfg)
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
		failure(w, 400, "InvalidParams", 1000, "Too many publisher data keys.")
		return
	}
	prefixedData := make(map[string]*string, len(in.Data))
	for k, v := range in.Data {
		prefixedData["pub:"+k] = v
	}
	prefixedDel := make([]string, 0, len(in.KeysToRemove))
	for _, k := range in.KeysToRemove {
		prefixedDel = append(prefixedDel, "pub:"+k)
	}
	if err := s.state.updateUserData(cfg.Title, c.AccountID, prefixedData, prefixedDel, in.Permission, s.now()); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{"DataVersion": 1})
}

func (s *server) writePlayerEvent(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSessionOrEntity(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{"EventId": newRoomID()})
}

// --- PlayFab Economy / Catalog v2 (backed by OpenPak Rewards when configured) ---

var (
	reFilterContentType = regexp.MustCompile(`(?i)contenttype\s+eq\s+'([^']+)'`)
	reFilterPieceTypeEq = regexp.MustCompile(`(?i)displayproperties/piecetype\s+eq\s+'([^']+)'`)
	reFilterPieceTypeNe = regexp.MustCompile(`(?i)displayproperties/piecetype\s+ne\s+'([^']+)'`)
	reFilterAltID       = regexp.MustCompile(`(?i)a/value\s+eq\s+'([^']+)'`)
)

func (s *server) catalogSearch(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	search, _ := in["Search"].(string)
	if search == "" {
		search, _ = in["search"].(string)
	}
	filter, _ := in["Filter"].(string)
	if filter == "" {
		filter, _ = in["filter"].(string)
	}
	limit := 0
	for _, k := range []string{"Top", "top", "Count", "count"} {
		if f, ok := in[k].(float64); ok && int(f) > 0 {
			limit = int(f)
			break
		}
	}

	var wantContentTypes map[string]bool
	for _, m := range reFilterContentType.FindAllStringSubmatch(filter, -1) {
		if wantContentTypes == nil {
			wantContentTypes = map[string]bool{}
		}
		wantContentTypes[strings.ToLower(m[1])] = true
	}
	var wantPieceTypes map[string]bool
	for _, m := range reFilterPieceTypeEq.FindAllStringSubmatch(filter, -1) {
		if wantPieceTypes == nil {
			wantPieceTypes = map[string]bool{}
		}
		wantPieceTypes[strings.ToLower(m[1])] = true
	}
	var excludePieceTypes map[string]bool
	for _, m := range reFilterPieceTypeNe.FindAllStringSubmatch(filter, -1) {
		if excludePieceTypes == nil {
			excludePieceTypes = map[string]bool{}
		}
		excludePieceTypes[strings.ToLower(m[1])] = true
	}
	var wantAltIDs map[string]bool
	for _, m := range reFilterAltID.FindAllStringSubmatch(filter, -1) {
		if wantAltIDs == nil {
			wantAltIDs = map[string]bool{}
		}
		wantAltIDs[strings.ToLower(m[1])] = true
	}

	candidates := make([]map[string]any, 0)
	if len(wantContentTypes) == 0 || wantContentTypes["3pservercontent_v1.2"] {
		candidates = append(candidates, s.bedrockServerCatalogV2Items(cfg, search)...)
	}
	onlyServers := len(wantContentTypes) == 1 && wantContentTypes["3pservercontent_v1.2"]
	if !onlyServers {
		candidates = append(candidates, s.rewardsCatalogV2Items(r.Context(), cfg, c, search)...)
	}

	items := make([]map[string]any, 0, len(candidates))
	for _, it := range candidates {
		if len(wantContentTypes) > 0 {
			ct, _ := it["ContentType"].(string)
			if !wantContentTypes[strings.ToLower(ct)] {
				continue
			}
		}
		dp, _ := it["DisplayProperties"].(map[string]any)
		pt, _ := dp["pieceType"].(string)
		if len(wantPieceTypes) > 0 && !wantPieceTypes[strings.ToLower(pt)] {
			continue
		}
		if len(excludePieceTypes) > 0 && pt != "" && excludePieceTypes[strings.ToLower(pt)] {
			continue
		}
		if len(wantAltIDs) > 0 && !matchesAltIDFilter(it, wantAltIDs) {
			continue
		}
		items = append(items, it)
	}
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	success(w, map[string]any{
		"Items":             items,
		"ContinuationToken": "",
		"Count":             len(items),
	})
}

func matchesAltIDFilter(it map[string]any, want map[string]bool) bool {
	if id, _ := it["Id"].(string); want[strings.ToLower(id)] {
		return true
	}
	if alts, ok := it["AlternateIds"].([]map[string]string); ok {
		for _, a := range alts {
			if want[strings.ToLower(a["Value"])] {
				return true
			}
		}
	}
	return false
}

func (s *server) bedrockServerCatalogV2Items(cfg titleConfig, query string) []map[string]any {
	if !strings.EqualFold(cfg.Title, "20CA2") || len(s.bedrockServers) == 0 {
		return []map[string]any{}
	}
	const ts = "2026-01-01T00:00:00Z"
	q := strings.ToLower(strings.TrimSpace(query))
	out := make([]map[string]any, 0, len(s.bedrockServers))
	for i, srv := range s.bedrockServers {
		if q != "" && !strings.Contains(strings.ToLower(srv.Name), q) && !strings.Contains(strings.ToLower(srv.ID), q) {
			continue
		}
		expUUID := bedrockServerUUID(srv.ID)
		imgUUID := bedrockServerUUID(srv.ID + ":thumb")
		desc := strings.TrimSpace(srv.Description)
		if desc == "" {
			desc = "Community-hosted OpenPak Bedrock server"
		}
		out = append(out, map[string]any{
			"Id":               expUUID,
			"Type":             "catalogItem",
			"ContentType":      "3PServerContent_V1.2",
			"Title":            map[string]string{"NEUTRAL": srv.Name, "en-US": srv.Name},
			"Description":      map[string]string{"NEUTRAL": desc, "en-US": desc},
			"Platforms":        []string{"NintendoSwitch", "Windows", "Android", "iOS", "PlayStation", "Xbox"},
			"Tags":             []string{},
			"CreationDate":     ts,
			"LastModifiedDate": ts,
			"StartDate":        ts,
			"Images": []map[string]any{{
				"Id":   imgUUID,
				"Tag":  "Thumbnail",
				"Type": "Thumbnail",
				"Url":  "https://cdn.gatherings.franchise.minecraft-services.net/public/openpak/openpak-cape-founder-preview.png",
			}},
			"DisplayProperties": map[string]any{
				"requireXBL":       true,
				"creatorName":      "OpenPak",
				"url":              srv.Host,
				"port":             srv.Port,
				"newsTitle":        srv.Name,
				"news":             desc,
				"rank":             i + 1,
				"experienceId":     expUUID,
				"minClientVersion": "1.0.0",
				"maxClientVersion": "99.0.0",
				"availableGames": []map[string]any{{
					"imageTag":    "Thumbnail",
					"title":       srv.Name,
					"subtitle":    "OpenPak",
					"description": desc,
				}},
			},
		})
	}
	return out
}

func (s *server) catalogSearchStores(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{
		"Stores":            []any{},
		"ContinuationToken": "",
	})
}

func (s *server) catalogGetPublishedItem(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		ID string `json:"Id"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	targetID := strings.TrimSpace(in.ID)
	for _, it := range s.rewardsCatalogV2Items(r.Context(), cfg, c, "") {
		if catalogItemMatchesID(it, targetID) {
			success(w, map[string]any{"Item": it})
			return
		}
	}
	for _, it := range s.bedrockServerCatalogV2Items(cfg, "") {
		if catalogItemMatchesID(it, targetID) {
			success(w, map[string]any{"Item": it})
			return
		}
	}
	failure(w, 404, "ItemNotFound", 1042, "Catalog item not found.")
}

func catalogItemMatchesID(it map[string]any, targetID string) bool {
	if id, _ := it["Id"].(string); strings.EqualFold(id, targetID) {
		return true
	}
	if alts, ok := it["AlternateIds"].([]map[string]string); ok {
		for _, a := range alts {
			if strings.EqualFold(a["Value"], targetID) {
				return true
			}
		}
	}
	return false
}

func (s *server) catalogGetItemReviewSummary(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{
		"LeastFavorableReview": nil,
		"MostFavorableReview":  nil,
		"Rating": map[string]any{
			"Average":    5.0,
			"Count1Star": 0, "Count2Star": 0, "Count3Star": 0, "Count4Star": 0, "Count5Star": 0,
			"TotalCount": 0,
		},
		"ReviewsCount": 0,
	})
}

func (s *server) catalogGetMyReview(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		ID string `json:"Id"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.RLock()
	rev := ls.reviews[cfg.Title+":"+in.ID+":"+c.EntityID]
	ls.mu.RUnlock()
	success(w, map[string]any{"Review": rev})
}

func (s *server) catalogCreateOrUpdateReview(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		ID     string         `json:"Id"`
		Review map[string]any `json:"Review"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.ID) == "" {
		failure(w, 400, "InvalidParams", 1000, "Id is required.")
		return
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	ls.reviews[cfg.Title+":"+in.ID+":"+c.EntityID] = in.Review
	ls.mu.Unlock()
	success(w, map[string]any{})
}

func (s *server) rewardsCatalogV2Items(ctx context.Context, cfg titleConfig, c credential, query string) []map[string]any {
	rt, ok := s.rewardsFor(cfg)
	if !ok || strings.TrimSpace(c.BaasUserID) == "" {
		return []map[string]any{}
	}
	qctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	snap, err := rt.wallet.Offers(qctx, c.BaasUserID)
	if err != nil || snap.Account == "" || snap.Frozen {
		return []map[string]any{}
	}
	q := strings.ToLower(strings.TrimSpace(query))
	isBedrock := strings.EqualFold(cfg.Title, "20CA2")
	ts := s.now().UTC().Format(time.RFC3339)
	out := make([]map[string]any, 0, len(snap.Items))
	for _, it := range snap.Items {
		if it.GameRef == "" {
			continue
		}
		displayTitle := humanizeGameRef(it.GameRef)
		if q != "" &&
			!strings.Contains(strings.ToLower(it.GameRef), q) &&
			!strings.Contains(strings.ToLower(displayTitle), q) &&
			!strings.Contains(strings.ToLower(it.Slot), q) {
			continue
		}
		if isBedrock {
			out = append(out, formatBedrockRewardsCatalogV2Item(it.GameRef, it.Slot, displayTitle, it.Price, rt.currency, ts))
			continue
		}
		out = append(out, map[string]any{
			"Id":          it.GameRef,
			"Type":        "catalogItem",
			"ContentType": it.Slot,
			"Title":       map[string]string{"NEUTRAL": it.GameRef},
			"PriceOptions": map[string]any{
				"Prices": []map[string]any{{
					"Amounts": []map[string]any{{
						"Id":     rt.currency,
						"Amount": it.Price,
					}},
				}},
			},
			"CreationDate": ts,
		})
	}
	return out
}

const bedrockOpenPakCDNBase = "https://cdn.gatherings.franchise.minecraft-services.net/public/openpak"

func bedrockCosmeticUUID(seed string) string {
	sum := sha256.Sum256([]byte("openpak:bedrock:cosmetic:" + strings.ToLower(strings.TrimSpace(seed))))
	sum[6] = (sum[6] & 0x0f) | 0x40
	sum[8] = (sum[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(sum[0:4]),
		hex.EncodeToString(sum[4:6]),
		hex.EncodeToString(sum[6:8]),
		hex.EncodeToString(sum[8:10]),
		hex.EncodeToString(sum[10:16]),
	)
}

func humanizeGameRef(ref string) string {
	parts := strings.Split(strings.TrimSpace(ref), "-")
	words := make([]string, 0, len(parts))
	for _, p := range parts {
		if p == "" {
			continue
		}
		if strings.EqualFold(p, "openpak") {
			words = append(words, "OpenPak")
			continue
		}
		words = append(words, strings.ToUpper(p[:1])+p[1:])
	}
	if len(words) == 0 {
		return ref
	}
	return strings.Join(words, " ")
}

func bedrockSlotMetadata(slot string) (contentType, packType, identityType, assetExt, version string) {
	low := strings.ToLower(strings.TrimSpace(slot))
	switch {
	case low == "persona_capes":
		return "PersonaDurable", "Persona", "persona_piece", "png", "1.1.0"
	case strings.HasPrefix(low, "persona_"):
		return "PersonaDurable", "Persona", "persona_piece", "zip", "1.1.0"
	case low == "skin_pack":
		return "MarketplaceDurableCatalog_V1.2", "SkinPack", "skin_pack", "zip", "1.0.0"
	case low == "resource_pack":
		return "MarketplaceDurableCatalog_V1.2", "ResourcePack", "resources", "mcpack", "1.0.0"
	case low == "world_template":
		return "MarketplaceDurableCatalog_V1.2", "WorldTemplate", "world_template", "mctemplate", "1.0.0"
	case low == "addon":
		return "MarketplaceDurableCatalog_V1.2", "AddOn", "addon", "mcaddon", "1.0.0"
	default:
		return "PersonaDurable", "Persona", "persona_piece", "zip", "1.1.0"
	}
}

func formatBedrockRewardsCatalogV2Item(gameRef, slot, title string, price int, currency, ts string) map[string]any {
	contentType, packType, identityType, assetExt, version := bedrockSlotMetadata(slot)
	itemUUID := bedrockCosmeticUUID(gameRef)
	imgUUID := bedrockCosmeticUUID(gameRef + ":thumb")
	contentUUID := bedrockCosmeticUUID(gameRef + ":content")
	desc := title + " — OpenPak Rewards"
	dp := map[string]any{
		"creatorName": "OpenPak",
		"packType":    packType,
		"rarity":      "rare",
		"purchasable": true,
		"price":       price,
		"listPrice":   price,
		"packIdentity": []map[string]any{{
			"type":    identityType,
			"uuid":    itemUUID,
			"version": version,
		}},
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(slot)), "persona_") {
		dp["pieceType"] = strings.ToLower(strings.TrimSpace(slot))
	}
	return map[string]any{
		"Id":          itemUUID,
		"Type":        "catalogItem",
		"ContentType": contentType,
		"AlternateIds": []map[string]string{
			{"Type": "FriendlyId", "Value": gameRef},
		},
		"Title":            map[string]string{"NEUTRAL": title, "en-US": title},
		"Description":      map[string]string{"NEUTRAL": desc, "en-US": desc},
		"Platforms":        []string{"NintendoSwitch", "Windows", "Android", "iOS", "PlayStation", "Xbox"},
		"Tags":             []string{"openpak"},
		"CreationDate":     ts,
		"LastModifiedDate": ts,
		"StartDate":        ts,
		"Images": []map[string]any{{
			"Id":   imgUUID,
			"Tag":  "Thumbnail",
			"Type": "Thumbnail",
			"Url":  fmt.Sprintf("%s/%s-preview.png", bedrockOpenPakCDNBase, gameRef),
		}},
		"Contents": []map[string]any{{
			"Id":   contentUUID,
			"Type": identityType,
			"Url":  fmt.Sprintf("%s/%s.%s", bedrockOpenPakCDNBase, gameRef, assetExt),
			"Tags": []string{},
		}},
		"PriceOptions": map[string]any{
			"Prices": []map[string]any{{
				"Amounts": []map[string]any{{
					"Id":     currency,
					"Amount": price,
				}},
			}},
		},
		"DisplayProperties": dp,
	}
}

// --- PlayFab Multiplayer Lobby SDK (/Lobby/* and /PubSub/*) ---

func (s *server) lobbyCreate(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		AccessPolicy         string            `json:"AccessPolicy"`
		MaxPlayers           int               `json:"MaxPlayers"`
		Owner                *entityKey        `json:"Owner"`
		OwnerMigrationPolicy string            `json:"OwnerMigrationPolicy"`
		UseConnections       bool              `json:"UseConnections"`
		LobbyData            map[string]string `json:"LobbyData"`
		SearchData           map[string]string `json:"SearchData"`
		Members              []lobbyMember     `json:"Members"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.MaxPlayers <= 0 || in.MaxPlayers > 128 {
		in.MaxPlayers = 40
	}
	if in.AccessPolicy == "" {
		in.AccessPolicy = "Public"
	}
	owner := entityKey{ID: c.EntityID, Type: c.entityType()}
	if in.Owner != nil && in.Owner.ID != "" {
		owner = *in.Owner
	}
	lobbyID := newRoomID()
	connStr := base64.StdEncoding.EncodeToString([]byte("openpak:lobby:" + cfg.Title + ":" + lobbyID))
	members := in.Members
	if len(members) == 0 {
		members = []lobbyMember{{MemberEntity: owner}}
	}
	rec := &lobbyRecord{
		LobbyID:              lobbyID,
		ConnectionString:     connStr,
		AccessPolicy:         in.AccessPolicy,
		MaxPlayers:           in.MaxPlayers,
		MembershipLock:       "Unlocked",
		Owner:                owner,
		OwnerMigrationPolicy: in.OwnerMigrationPolicy,
		UseConnections:       in.UseConnections,
		LobbyData:            cloneStringMap(in.LobbyData),
		SearchData:           cloneStringMap(in.SearchData),
		Members:              members,
		ChangeNumber:         1,
		UpdatedAt:            s.now().UTC(),
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	ls.lobbies[cfg.Title+":"+lobbyID] = rec
	ls.byConn[connStr] = cfg.Title + ":" + lobbyID
	ls.mu.Unlock()
	success(w, map[string]any{
		"LobbyId":          rec.LobbyID,
		"ConnectionString": rec.ConnectionString,
	})
}

func (s *server) lobbyGet(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in struct {
		LobbyID string `json:"LobbyId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.RLock()
	rec := ls.lobbies[cfg.Title+":"+strings.TrimSpace(in.LobbyID)]
	ls.mu.RUnlock()
	if rec == nil {
		failure(w, 404, "LobbyNotFound", 4001, "Lobby not found.")
		return
	}
	success(w, map[string]any{"Lobby": rec})
}

func (s *server) lobbyFind(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in struct {
		Pagination *struct {
			PageSizeRequested int `json:"PageSizeRequested"`
		} `json:"Pagination"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.RLock()
	out := make([]map[string]any, 0)
	prefix := cfg.Title + ":"
	for k, rec := range ls.lobbies {
		if !strings.HasPrefix(k, prefix) || strings.EqualFold(rec.AccessPolicy, "Private") {
			continue
		}
		out = append(out, map[string]any{
			"LobbyId":          rec.LobbyID,
			"ConnectionString": rec.ConnectionString,
			"CurrentPlayers":   len(rec.Members),
			"MaxPlayers":       rec.MaxPlayers,
			"MembershipLock":   rec.MembershipLock,
			"Owner":            rec.Owner,
			"SearchData":       rec.SearchData,
		})
	}
	ls.mu.RUnlock()
	success(w, map[string]any{
		"Lobbies":    out,
		"Pagination": map[string]any{"TotalMatchedLobbyCount": len(out)},
	})
}

func (s *server) lobbyJoin(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		LobbyID                string            `json:"LobbyId"`
		ConnectionString       string            `json:"ConnectionString"`
		MemberEntity           *entityKey        `json:"MemberEntity"`
		MemberData             map[string]string `json:"MemberData"`
		PubSubConnectionHandle string            `json:"PubSubConnectionHandle"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	key := cfg.Title + ":" + strings.TrimSpace(in.LobbyID)
	if in.LobbyID == "" && in.ConnectionString != "" {
		key = ls.byConn[in.ConnectionString]
	}
	rec := ls.lobbies[key]
	if rec == nil {
		ls.mu.Unlock()
		failure(w, 404, "LobbyNotFound", 4001, "Lobby not found.")
		return
	}
	me := entityKey{ID: c.EntityID, Type: c.entityType()}
	if in.MemberEntity != nil && in.MemberEntity.ID != "" {
		me = *in.MemberEntity
	}
	found := false
	var mergedMember lobbyMember
	for i := range rec.Members {
		if strings.EqualFold(rec.Members[i].MemberEntity.ID, me.ID) {
			rec.Members[i].MemberData = mergeStringMap(rec.Members[i].MemberData, in.MemberData)
			if in.PubSubConnectionHandle != "" {
				rec.Members[i].PubSubConnID = in.PubSubConnectionHandle
			}
			mergedMember = rec.Members[i]
			found = true
			break
		}
	}
	if !found {
		if len(rec.Members) >= rec.MaxPlayers {
			ls.mu.Unlock()
			failure(w, 400, "LobbyFull", 4002, "Lobby is full.")
			return
		}
		mergedMember = lobbyMember{
			MemberEntity: me,
			MemberData:   cloneStringMap(in.MemberData),
			PubSubConnID: in.PubSubConnectionHandle,
		}
		rec.Members = append(rec.Members, mergedMember)
	}
	rec.ChangeNumber++
	changeNum := rec.ChangeNumber
	lobbyID := rec.LobbyID
	rec.UpdatedAt = s.now().UTC()
	ls.mu.Unlock()

	memberPatch := map[string]any{
		"memberEntity": mergedMember.MemberEntity,
	}
	if len(mergedMember.MemberData) > 0 {
		memberPatch["memberData"] = mergedMember.MemberData
	}
	if mergedMember.PubSubConnID != "" {
		memberPatch["pubSubConnectionHandle"] = mergedMember.PubSubConnID
	}
	s.pubsubStore().publishLobbyChange(cfg.Title, lobbyID, map[string]any{
		"changeNumber":  changeNum,
		"memberToMerge": memberPatch,
	})
	success(w, map[string]any{"LobbyId": lobbyID})
}

func (s *server) lobbyUpdate(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		LobbyID                string             `json:"LobbyId"`
		Owner                  *entityKey         `json:"Owner"`
		AccessPolicy           string             `json:"AccessPolicy"`
		MaxPlayers             int                `json:"MaxPlayers"`
		MembershipLock         string             `json:"MembershipLock"`
		LobbyData              map[string]*string `json:"LobbyData"`
		LobbyDataToDelete      []string           `json:"LobbyDataToDelete"`
		SearchData             map[string]*string `json:"SearchData"`
		SearchDataToDelete     []string           `json:"SearchDataToDelete"`
		MemberEntity           *entityKey         `json:"MemberEntity"`
		MemberData             map[string]*string `json:"MemberData"`
		MemberDataToDelete     []string           `json:"MemberDataToDelete"`
		PubSubConnectionHandle string             `json:"PubSubConnectionHandle"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	rec := ls.lobbies[cfg.Title+":"+strings.TrimSpace(in.LobbyID)]
	if rec == nil {
		ls.mu.Unlock()
		failure(w, 404, "LobbyNotFound", 4001, "Lobby not found.")
		return
	}
	change := map[string]any{}
	if in.Owner != nil && in.Owner.ID != "" {
		rec.Owner = *in.Owner
		change["owner"] = rec.Owner
	}
	if in.AccessPolicy != "" {
		rec.AccessPolicy = in.AccessPolicy
		change["accessPolicy"] = rec.AccessPolicy
	}
	if in.MaxPlayers > 0 && in.MaxPlayers <= 128 {
		rec.MaxPlayers = in.MaxPlayers
		change["maxPlayers"] = rec.MaxPlayers
	}
	if in.MembershipLock != "" {
		rec.MembershipLock = in.MembershipLock
		change["membershipLock"] = rec.MembershipLock
	}
	if len(in.LobbyData) > 0 || len(in.LobbyDataToDelete) > 0 {
		added, deleted := applyPatchAndDiff(rec.LobbyData, in.LobbyData, in.LobbyDataToDelete)
		if len(added) > 0 {
			change["lobbyData"] = added
		}
		if len(deleted) > 0 {
			change["lobbyDataToDelete"] = deleted
		}
	}
	if len(in.SearchData) > 0 || len(in.SearchDataToDelete) > 0 {
		added, deleted := applyPatchAndDiff(rec.SearchData, in.SearchData, in.SearchDataToDelete)
		if len(added) > 0 {
			change["searchData"] = added
		}
		if len(deleted) > 0 {
			change["searchDataToDelete"] = deleted
		}
	}
	if len(in.MemberData) > 0 || len(in.MemberDataToDelete) > 0 || in.PubSubConnectionHandle != "" {
		targetID := c.EntityID
		if in.MemberEntity != nil && in.MemberEntity.ID != "" {
			targetID = in.MemberEntity.ID
		}
		for i := range rec.Members {
			if strings.EqualFold(rec.Members[i].MemberEntity.ID, targetID) {
				if rec.Members[i].MemberData == nil {
					rec.Members[i].MemberData = map[string]string{}
				}
				mAdded, mDeleted := applyPatchAndDiff(rec.Members[i].MemberData, in.MemberData, in.MemberDataToDelete)
				if in.PubSubConnectionHandle != "" {
					rec.Members[i].PubSubConnID = in.PubSubConnectionHandle
				}
				mp := map[string]any{"memberEntity": rec.Members[i].MemberEntity}
				if len(mAdded) > 0 {
					mp["memberData"] = mAdded
				}
				if len(mDeleted) > 0 {
					mp["memberDataToDelete"] = mDeleted
				}
				if in.PubSubConnectionHandle != "" {
					mp["pubSubConnectionHandle"] = in.PubSubConnectionHandle
				}
				change["memberToMerge"] = mp
				break
			}
		}
	}
	rec.ChangeNumber++
	change["changeNumber"] = rec.ChangeNumber
	lobbyID := rec.LobbyID
	rec.UpdatedAt = s.now().UTC()
	ls.mu.Unlock()

	s.pubsubStore().publishLobbyChange(cfg.Title, lobbyID, change)
	success(w, map[string]any{})
}

func (s *server) lobbyLeaveOrRemove(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireEntity(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		LobbyID      string     `json:"LobbyId"`
		MemberEntity *entityKey `json:"MemberEntity"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	targetID := c.EntityID
	targetType := c.entityType()
	if in.MemberEntity != nil && in.MemberEntity.ID != "" {
		targetID = in.MemberEntity.ID
		if in.MemberEntity.Type != "" {
			targetType = in.MemberEntity.Type
		}
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	key := cfg.Title + ":" + strings.TrimSpace(in.LobbyID)
	rec := ls.lobbies[key]
	if rec == nil {
		ls.mu.Unlock()
		success(w, map[string]any{})
		return
	}
	removed := entityKey{ID: targetID, Type: targetType}
	kept := rec.Members[:0]
	for _, m := range rec.Members {
		if strings.EqualFold(m.MemberEntity.ID, targetID) {
			removed = m.MemberEntity
			continue
		}
		kept = append(kept, m)
	}
	rec.Members = kept
	lobbyID := rec.LobbyID
	deletedLobby := false
	var change map[string]any
	if len(rec.Members) == 0 {
		delete(ls.byConn, rec.ConnectionString)
		delete(ls.lobbies, key)
		deletedLobby = true
	} else {
		ownerChanged := false
		if strings.EqualFold(rec.Owner.ID, targetID) {
			rec.Owner = rec.Members[0].MemberEntity
			ownerChanged = true
		}
		rec.ChangeNumber++
		change = map[string]any{
			"changeNumber":   rec.ChangeNumber,
			"memberToDelete": removed,
		}
		if ownerChanged {
			change["owner"] = rec.Owner
		}
	}
	ls.mu.Unlock()

	if deletedLobby {
		s.pubsubStore().publishLobbyDeleted(cfg.Title, lobbyID)
	} else if change != nil {
		s.pubsubStore().publishLobbyChange(cfg.Title, lobbyID, change)
	}
	success(w, map[string]any{})
}

func (s *server) lobbyDelete(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in struct {
		LobbyID string `json:"LobbyId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	ls := s.lobbiesStore()
	ls.mu.Lock()
	key := cfg.Title + ":" + strings.TrimSpace(in.LobbyID)
	var lobbyID string
	if rec := ls.lobbies[key]; rec != nil {
		lobbyID = rec.LobbyID
		delete(ls.byConn, rec.ConnectionString)
		delete(ls.lobbies, key)
	}
	ls.mu.Unlock()
	if lobbyID != "" {
		s.pubsubStore().publishLobbyDeleted(cfg.Title, lobbyID)
	}
	success(w, map[string]any{})
}

func (s *server) lobbyNoopOK(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireEntity(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{"LobbyChangeNumber": 1})
}

// --- Internal Entity Token Verification (for downstream services like openpak/minecraft-bedrock) ---

func (s *server) internalVerifyEntityHandler(internalKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if internalKey == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "internal verification disabled"})
			return
		}
		got := r.Header.Get("X-Internal-Key")
		if len(got) != len(internalKey) || subtle.ConstantTimeCompare([]byte(got), []byte(internalKey)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		var in struct {
			EntityToken   string `json:"entity_token"`
			SessionTicket string `json:"session_ticket"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "entity_token is required"})
			return
		}
		tok := strings.TrimSpace(in.EntityToken)
		if tok == "" {
			tok = strings.TrimSpace(in.SessionTicket)
		}
		if tok == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "entity_token is required"})
			return
		}
		c, err := s.verifyAnyCredential(tok, s.now().UTC())
		if err != nil {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "invalid entity token"})
			return
		}
		xuid := ""
		nsaID := ""
		if links, err := s.state.listPlatformLinks(c.TitleID, c.AccountID); err == nil {
			for _, l := range links {
				switch l.Platform {
				case platformXboxLive:
					xuid = l.PlatformUserID
				case platformNintendoSwitchAccount:
					nsaID = l.PlatformUserID
				}
			}
		}
		baasUserID := nsaID
		if baasUserID == "" && c.BaasUserID != "" && c.BaasUserID != xuid && !strings.HasPrefix(c.BaasUserID, "custom:") {
			baasUserID = c.BaasUserID
		}
		displayName := s.roomStore().getDisplayName(c.TitleID, c.Subject)
		if displayName == "" {
			displayName = c.Subject
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"account_id":   c.AccountID,
			"playfab_id":   c.Subject,
			"entity_id":    c.EntityID,
			"entity_type":  c.entityType(),
			"title_id":     c.TitleID,
			"baas_user_id": baasUserID,
			"pid":          strconv.FormatUint(c.PID, 10),
			"xuid":         xuid,
			"display_name": displayName,
		})
	}
}

func (s *server) resolveTitleID(raw string) string {
	t := strings.TrimSpace(raw)
	if t == "" {
		return ""
	}
	for _, cfg := range s.titles {
		if strings.EqualFold(cfg.Title, t) {
			return cfg.Title
		}
	}
	return strings.ToUpper(t)
}

func normalizePlatformName(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "xboxlive", "xbox", "xbl":
		return platformXboxLive
	case "nintendoswitchaccount", "nintendo", "nsa":
		return platformNintendoSwitchAccount
	case "custom", "customid":
		return platformCustomID
	default:
		return ""
	}
}

// internalPlatformLinkHandler serves POST /internal/v1/platform-link on the
// internal listener so trusted OpenPak backends (such as openpak/minecraft-bedrock
// handling POST /api/v1.0/account/nintendo, /account/xbox, and /account/nintendo/unlink)
// persist or remove platform links in playfab_platform_links.
func (s *server) internalPlatformLinkHandler(internalKey string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if internalKey == "" {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "internal linking disabled"})
			return
		}
		got := r.Header.Get("X-Internal-Key")
		if len(got) != len(internalKey) || subtle.ConstantTimeCompare([]byte(got), []byte(internalKey)) != 1 {
			writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
			return
		}
		var in struct {
			TitleID        string `json:"title_id"`
			AccountID      string `json:"account_id"`
			Platform       string `json:"platform"`
			PlatformUserID string `json:"platform_user_id"`
			DisplayName    string `json:"display_name"`
			Unlink         bool   `json:"unlink"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody)).Decode(&in); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_json"})
			return
		}
		titleID := s.resolveTitleID(in.TitleID)
		accountID := strings.TrimSpace(in.AccountID)
		platform := normalizePlatformName(in.Platform)
		if titleID == "" || accountID == "" || platform == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "title_id, account_id, and valid platform are required"})
			return
		}
		if in.Unlink {
			if err := s.state.deletePlatformLink(titleID, accountID, platform); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "unlink_failed"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":         true,
				"unlinked":   true,
				"title_id":   titleID,
				"account_id": accountID,
				"platform":   platform,
			})
			return
		}
		platformUserID := strings.TrimSpace(in.PlatformUserID)
		if platformUserID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "platform_user_id is required"})
			return
		}
		if existing, exists := s.state.lookupAccountByPlatform(titleID, platform, platformUserID); exists && existing != accountID {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "already_linked"})
			return
		}
		now := s.now().UTC()
		p, _, err := s.state.login(titleID, accountID, true, now)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "player_lookup_failed"})
			return
		}
		if err := s.state.upsertPlatformLink(titleID, accountID, platform, platformUserID, now); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "link_failed"})
			return
		}
		if dn := strings.TrimSpace(in.DisplayName); dn != "" && p.PlayFabID != "" {
			s.roomStore().setDisplayName(titleID, p.PlayFabID, dn)
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"ok":               true,
			"title_id":         titleID,
			"account_id":       accountID,
			"playfab_id":       p.PlayFabID,
			"platform":         platform,
			"platform_user_id": platformUserID,
		})
	}
}

func cloneStringMap(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func mergeStringMap(dst, src map[string]string) map[string]string {
	if dst == nil {
		dst = make(map[string]string, len(src))
	}
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func applyPatchMap(dst map[string]string, patch map[string]*string) {
	if dst == nil {
		return
	}
	for k, v := range patch {
		if v == nil {
			delete(dst, k)
		} else {
			dst[k] = *v
		}
	}
}

func applyPatchAndDiff(dst map[string]string, patch map[string]*string, explicitDel []string) (map[string]string, []string) {
	added := make(map[string]string)
	var deleted []string
	if dst == nil {
		return added, deleted
	}
	for k, v := range patch {
		if v == nil {
			delete(dst, k)
			deleted = append(deleted, k)
		} else {
			dst[k] = *v
			added[k] = *v
		}
	}
	for _, k := range explicitDel {
		delete(dst, k)
		deleted = append(deleted, k)
	}
	return added, deleted
}

func pID(s *server, title, accountID string, master bool) string {
	p, ok := s.state.player(title, accountID)
	if !ok {
		return ""
	}
	if master {
		return p.PlayFabID
	}
	return p.EntityID
}

func (s *server) entityTokenFor(p titlePlayer, id identity, entityType string, now time.Time) (entityResult, error) {
	eid := p.EntityID
	if entityType == "master_player_account" {
		eid = p.PlayFabID
	} else {
		entityType = "title_player_account"
	}
	token, expiry, err := s.issueWithEntity(p, id, entityAudience, eid, entityType, now)
	if err != nil {
		return entityResult{}, fmt.Errorf("issue entity token: %w", err)
	}
	return entityResult{Entity: entityKey{ID: eid, Type: entityType}, EntityToken: token, TokenExpiration: expiry}, nil
}
