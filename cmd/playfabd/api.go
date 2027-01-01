package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"openpak/playfab/internal/party"
	"openpak/playfab/internal/routing"

	emit "github.com/openpak/rewards-emit"
)

const maxBody = 32 << 10

type server struct {
	state         *store
	ids           identityClient
	xbl           *xblClient
	now           func() time.Time
	qos           *partyQos
	party         *party.Relay
	roomsOnce     sync.Once
	rooms         *gameRoomStore
	lobbiesOnce   sync.Once
	lobbies       *lobbyStore
	pubsubOnce    sync.Once
	pubsub        *pubsubHub
	roomcodesOnce sync.Once
	roomcodes     *roomcodeStore
	memStatsOnce  sync.Once
	memStats      *playerStatsMemStore
	pubKeyOnce    sync.Once
	pubKeyB64     string
	pubKeyMod     string
	pubKeyErr     error
	routing       *routing.Client                                            // nil or no URL: federation off, home only
	titles         map[string]titleConfig                                     // lowercase host -> title; defaultTitles()
	rewards        map[string]*rewardsTitle                                   // uppercase PlayFab TitleId -> opt-in Rewards wallet
	bedrockServers []bedrockFeaturedServer                                    // optional 3PServerContent_V1.2 featured servers for 20CA2
	rw             *emit.Client                                               // optional Rewards event emitter
	verifySession func(token, title string, now time.Time) (credential, error) // optional test override; nil uses s.verify
}

func (s *server) roomStore() *gameRoomStore {
	s.roomsOnce.Do(func() {
		if s.rooms == nil {
			s.rooms = newGameRoomStore()
		}
	})
	return s.rooms
}

type entityKey struct {
	ID   string `json:"Id"`
	Type string `json:"Type"`
}
type entityResult struct {
	Entity          entityKey `json:"Entity"`
	EntityToken     string    `json:"EntityToken"`
	TokenExpiration time.Time `json:"TokenExpiration"`
}

// MarshalJSON formats TokenExpiration with millisecond precision (.000Z) so
// PlayFab C++ SDKs parsing "%Y-%m-%dT%H:%M:%S.000Z" (e.g. Minecraft Legends)
// do not treat the timestamp as epoch 0 and loop on GetEntityToken.
func (e entityResult) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Entity          entityKey `json:"Entity"`
		EntityToken     string    `json:"EntityToken"`
		TokenExpiration string    `json:"TokenExpiration"`
	}{
		Entity:          e.Entity,
		EntityToken:     e.EntityToken,
		TokenExpiration: e.TokenExpiration.UTC().Format("2006-01-02T15:04:05.000Z"),
	})
}
type loginRequest struct {
	TitleID               string      `json:"TitleId"`
	IdentityToken         string      `json:"IdentityToken"`
	Token                 string      `json:"Token"`
	CreateAccount         bool        `json:"CreateAccount"`
	InfoRequestParameters *infoParams `json:"InfoRequestParameters"`
	EncryptedRequest      string      `json:"EncryptedRequest"`
	PlayerSecret          string      `json:"PlayerSecret"`
}
type loginResult struct {
	PlayFabID         string          `json:"PlayFabId"`
	SessionTicket     string          `json:"SessionTicket"`
	EntityToken       entityResult    `json:"EntityToken"`
	NewlyCreated      bool            `json:"NewlyCreated"`
	LastLoginTime     time.Time       `json:"LastLoginTime"`
	InfoResultPayload map[string]any  `json:"InfoResultPayload,omitempty"`
	SettingsForUser   map[string]bool `json:"SettingsForUser"`
}

func writeJSON(w http.ResponseWriter, code int, data any) {
	body, err := json.Marshal(data)
	if err != nil {
		code = http.StatusInternalServerError
		body = []byte(`{"code":500,"status":"InternalServerError","error":"InternalServerError","errorCode":1110,"errorMessage":"Response encoding failed."}`)
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	// Keep replies finitely framed through the streaming nx-baas proxy, including
	// login envelopes larger than net/http's automatic Content-Length buffer.
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(code)
	_, _ = w.Write(body)
}
func success(w http.ResponseWriter, data any) {
	writeJSON(w, 200, map[string]any{"code": 200, "status": "OK", "data": data})
}
func failure(w http.ResponseWriter, status int, name string, code int, message string) {
	writeJSON(w, status, map[string]any{"code": status, "status": http.StatusText(status), "error": name, "errorCode": code, "errorMessage": message})
}
func unavailable(w http.ResponseWriter) {
	failure(w, 503, "ServiceUnavailable", 1123, "This PlayFab operation is not available on OpenPak.")
}

type responseStatus struct {
	http.ResponseWriter
	code int
}

func (w *responseStatus) WriteHeader(code int) { w.code = code; w.ResponseWriter.WriteHeader(code) }

func (w *responseStatus) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseStatus) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("responseStatus: underlying ResponseWriter is not a Hijacker")
	}
	w.code = http.StatusSwitchingProtocols
	return h.Hijack()
}

func (w *responseStatus) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rec := &responseStatus{w, 200}
	// Normalize duplicate leading slashes (UE5 PlayFab SDK sends //Client/LoginWithNintendoServiceAccount).
	cleanPath := "/" + strings.TrimLeft(r.URL.Path, "/")
	// Never record headers, bodies, queries, or arbitrary path values. The next
	// unsupported SDK call is observable by its fixed API family/operation only.
	op := logOperation(cleanPath)
	host, _, _ := strings.Cut(r.Host, ":")
	cfg, ok := s.titles[strings.ToLower(host)]
	defer func() {
		title := strings.ToLower(host)
		if ok {
			title = cfg.Title
		}
		log.Printf("[playfab] title=%s operation=%s -> %d", title, op, rec.code)
	}()
	if !ok {
		unavailable(rec)
		return
	}
	if strings.HasPrefix(cleanPath, "/File/Blob/") {
		s.fileBlobHandler(rec, r, cfg, strings.TrimPrefix(cleanPath, "/File/Blob/"))
		return
	}
	if strings.EqualFold(cleanPath, "/pubsub/negotiate") {
		s.handlePubSubNegotiate(rec, r, cfg)
		return
	}
	if strings.EqualFold(cleanPath, "/pubsub") {
		s.handlePubSubWS(rec, r, cfg)
		return
	}
	if r.Method != http.MethodPost {
		rec.Header().Set("Allow", "POST")
		failure(rec, 405, "InvalidParams", 1000, "Use POST.")
		return
	}
	switch cleanPath {
	case "/Client/LoginWithNintendoServiceAccount":
		s.login(rec, r, cfg)
	case "/Client/LoginWithXbox":
		s.loginWithXbox(rec, r, cfg)
	case "/Client/LoginWithCustomID":
		s.loginWithCustomID(rec, r, cfg)
	case "/Client/GetTitlePublicKey":
		s.getTitlePublicKey(rec, r, cfg)
	case "/Client/GetUserPublisherData":
		s.getUserPublisherData(rec, r, cfg)
	case "/Client/UpdateUserPublisherData":
		s.updateUserPublisherData(rec, r, cfg)
	case "/Client/WritePlayerEvent":
		s.writePlayerEvent(rec, r, cfg)
	case "/Client/WriteTitleEvent":
		s.writeTitleEvent(rec, r, cfg)
	case "/Client/GetTime":
		s.getTime(rec, r, cfg)
	case "/Client/GetAccountInfo":
		s.getAccountInfo(rec, r, cfg)
	case "/Client/GetPlayerCombinedInfo":
		s.getPlayerCombinedInfo(rec, r, cfg)
	case "/Client/GetPlayerStatistics":
		s.getPlayerStatistics(rec, r, cfg)
	case "/Client/UpdatePlayerStatistics":
		s.updatePlayerStatistics(rec, r, cfg)
	case "/Client/ConsumeItem":
		s.consumeItem(rec, r, cfg)
	case "/Client/PayForPurchase":
		s.payForPurchase(rec, r, cfg)
	case "/Client/RegisterPlayFabUser", "/Client/LoginWithEmailAddress", "/Client/LoginWithPlayFab", "/Client/SendAccountRecoveryEmail":
		s.emailAuthDisabled(rec, r, cfg)
	case "/Client/AddUsernamePassword":
		s.addUsernamePasswordDisabled(rec, r, cfg)
	case "/Client/LinkXboxAccount":
		s.linkXboxAccount(rec, r, cfg)
	case "/Client/UnlinkXboxAccount":
		s.unlinkXboxAccount(rec, r, cfg)
	case "/Client/LinkNintendoServiceAccount":
		s.linkNintendoServiceAccount(rec, r, cfg)
	case "/Client/UnlinkNintendoServiceAccount":
		s.unlinkNintendoServiceAccount(rec, r, cfg)
	case "/Client/AttributeInstall":
		s.attributeInstall(rec, r, cfg)
	case "/Client/GetPlayerProfile":
		s.getPlayerProfile(rec, r, cfg)
	case "/Client/UpdateUserTitleDisplayName":
		s.updateUserTitleDisplayName(rec, r, cfg)
	case "/Client/GetTitleData":
		s.getTitleData(rec, r, cfg)
	case "/Client/GetUserReadOnlyData":
		s.getUserReadOnlyData(rec, r, cfg)
	case "/Client/GetUserData":
		s.getUserData(rec, r, cfg)
	case "/Client/UpdateUserData":
		s.updateUserData(rec, r, cfg)
	case "/Client/GetPlayFabIDsFromNintendoServiceAccountIds":
		s.getPlayFabIDsFromNintendoServiceAccountIds(rec, r, cfg)
	case "/Client/GetPlayFabIDsFromXboxLiveIDs":
		s.getPlayFabIDsFromXboxLiveIDs(rec, r, cfg)
	case "/Client/GetFriendsList":
		s.getFriendsList(rec, r, cfg)
	case "/Client/AddFriend":
		s.addFriend(rec, r, cfg)
	case "/Client/RemoveFriend":
		s.removeFriend(rec, r, cfg)
	case "/Client/SetFriendTags":
		s.setFriendTags(rec, r, cfg)
	case "/Client/ReportPlayer":
		s.reportPlayer(rec, r, cfg)
	case "/Client/ExecuteCloudScript":
		s.executeCloudScript(rec, r, cfg)
	case "/CloudScript/ExecuteFunction":
		s.executeFunction(rec, r, cfg)
	case "/Client/GetUserInventory":
		s.getUserInventory(rec, r, cfg)
	case "/Client/GetCatalogItems":
		s.getCatalogItems(rec, r, cfg)
	case "/Client/GetStoreItems":
		s.getStoreItems(rec, r, cfg)
	case "/Client/PurchaseItem":
		s.purchaseItem(rec, r, cfg)
	case "/Authentication/GetEntityToken":
		s.getEntityToken(rec, r, cfg)
	case "/Event/WriteTelemetryEvents":
		s.observePartyTelemetry(rec, r, cfg)
	case "/Event/WriteEvents":
		s.writeEvents(rec, r, cfg)
	case "/Event/GetTelemetryIngestionConfig":
		s.getTelemetryIngestionConfig(rec, r, cfg)
	case "/MultiplayerServer/ListPartyQosServers", "/MultiplayerServer/ListQosServersForTitle":
		s.listPartyQosServers(rec, r, cfg)
	case "/Party/RequestParty":
		s.requestParty(rec, r, cfg)
	case "/Catalog/Search":
		s.catalogSearch(rec, r, cfg)
	case "/Catalog/SearchStores":
		s.catalogSearchStores(rec, r, cfg)
	case "/Catalog/GetPublishedItem":
		s.catalogGetPublishedItem(rec, r, cfg)
	case "/Catalog/GetItemReviewSummary":
		s.catalogGetItemReviewSummary(rec, r, cfg)
	case "/Catalog/GetMyReview":
		s.catalogGetMyReview(rec, r, cfg)
	case "/Catalog/CreateOrUpdateReview":
		s.catalogCreateOrUpdateReview(rec, r, cfg)
	case "/Lobby/CreateLobby":
		s.lobbyCreate(rec, r, cfg)
	case "/Lobby/DeleteLobby":
		s.lobbyDelete(rec, r, cfg)
	case "/Lobby/FindLobbies", "/Lobby/FindFriendLobbies":
		s.lobbyFind(rec, r, cfg)
	case "/Lobby/GetLobby":
		s.lobbyGet(rec, r, cfg)
	case "/Lobby/UpdateLobby", "/Lobby/UpdateLobbyAsServer":
		s.lobbyUpdate(rec, r, cfg)
	case "/Lobby/JoinLobby", "/Lobby/JoinArrangedLobby", "/Lobby/JoinLobbyAsServer":
		s.lobbyJoin(rec, r, cfg)
	case "/Lobby/LeaveLobby", "/Lobby/LeaveLobbyAsServer", "/Lobby/RemoveMember":
		s.lobbyLeaveOrRemove(rec, r, cfg)
	case "/Lobby/InviteToLobby":
		s.lobbyInvite(rec, r, cfg)
	case "/Lobby/SubscribeToLobbyResource":
		s.lobbySubscribeResource(rec, r, cfg)
	case "/Lobby/UnsubscribeFromLobbyResource":
		s.lobbyUnsubscribeResource(rec, r, cfg)
	case "/PubSub/ExtendConnectionLifetime":
		s.lobbyNoopOK(rec, r, cfg)
	case "/File/GetFiles":
		s.fileGetFiles(rec, r, cfg)
	case "/File/InitiateFileUploads":
		s.fileInitiateUploads(rec, r, cfg)
	case "/File/FinalizeFileUploads":
		s.fileFinalizeUploads(rec, r, cfg)
	case "/File/AbortFileUploads":
		s.fileAbortUploads(rec, r, cfg)
	case "/File/DeleteFiles":
		s.fileDeleteFiles(rec, r, cfg)
	case "/Object/GetObjects":
		s.objectGetObjects(rec, r, cfg)
	case "/Object/SetObjects":
		s.objectSetObjects(rec, r, cfg)
	default:
		unavailable(rec)
	}
}

func logOperation(path string) string {
	// SDK routes are two short ASCII identifiers. Everything else may contain
	// an identifier or credential and is deliberately not logged.
	if strings.HasPrefix(path, "/File/Blob/") {
		return "/File/Blob"
	}
	if strings.EqualFold(path, "/pubsub/negotiate") {
		return "/pubsub/negotiate"
	}
	if strings.EqualFold(path, "/pubsub") {
		return "/pubsub"
	}
	parts := strings.Split(path, "/")
	if len(parts) != 3 {
		return "unsupported"
	}
	switch parts[1] {
	case "Client", "Authentication", "MultiplayerServer", "Lobby", "Match", "Party", "CloudScript", "Data", "Profile", "Event", "Events", "Catalog", "PubSub", "File", "Object":
	default:
		return "unsupported"
	}
	if len(parts[2]) == 0 || len(parts[2]) > 64 {
		return "unsupported"
	}
	for _, c := range parts[2] {
		if c < 'A' || c > 'Z' {
			if c < 'a' || c > 'z' {
				return "unsupported"
			}
		}
	}
	return path
}

func decodeBody(w http.ResponseWriter, r *http.Request, out any) bool {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			failure(w, 413, "InvalidParams", 1000, "Request body too large.")
		} else {
			failure(w, 400, "InvalidParams", 1000, "Invalid request body.")
		}
		return false
	}
	b = bytes.TrimSpace(b)
	if len(b) == 0 || b[0] != '{' || json.Unmarshal(b, out) != nil {
		failure(w, 400, "InvalidParams", 1000, "Expected one JSON object.")
		return false
	}
	return true
}

func identityFailure(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errLocked):
		failure(w, 403, "AccountBanned", 1002, "Account is locked.")
	case errors.Is(err, errIdentity):
		failure(w, 401, "NotAuthenticated", 1074, "Identity was rejected.")
	default:
		unavailable(w)
	}
}

func (s *server) login(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in loginRequest
	if !decodeBody(w, r, &in) {
		return
	}
	if !strings.EqualFold(in.TitleID, cfg.Title) {
		failure(w, 400, "InvalidTitleId", 1004, "TitleId does not match this host.")
		return
	}
	if in.IdentityToken == "" {
		in.IdentityToken = in.Token
	}
	if in.IdentityToken == "" || len(in.IdentityToken) > 6144 || in.EncryptedRequest != "" || in.PlayerSecret != "" {
		failure(w, 400, "InvalidParams", 1000, "A Nintendo service-account IdentityToken is required; encrypted requests and player secrets are unsupported.")
		return
	}
	id, err := s.ids.lookup(r.Context(), map[string]string{"id_token": in.IdentityToken})
	if err != nil {
		identityFailure(w, err)
		return
	}
	if !strings.EqualFold(id.ApplicationID, cfg.Application) {
		failure(w, 400, "InvalidTitleId", 1004, "Nintendo token is not scoped to this title.")
		return
	}
	now := s.now().UTC()
	p, created, err := s.state.login(cfg.Title, id.AccountID, in.CreateAccount, now)
	if errors.Is(err, errNoAccount) {
		failure(w, 400, "AccountNotFound", 1001, "No local title player exists; use CreateAccount.")
		return
	}
	if err != nil {
		unavailable(w)
		return
	}
	_ = s.state.upsertPlatformLink(cfg.Title, id.AccountID, platformNintendoSwitchAccount, id.BaasUserID, now)
	if id.PID != 0 {
		_ = s.state.upsertPlatformLink(cfg.Title, id.AccountID, platformNintendoSwitchPID, strconv.FormatUint(id.PID, 10), now)
	}
	if id.Nickname != "" && s.roomStore().getDisplayName(cfg.Title, p.PlayFabID) == "" {
		s.roomStore().setDisplayName(cfg.Title, p.PlayFabID, id.Nickname)
	}
	ticket, _, err := s.issue(p, id, sessionAudience, now)
	if err != nil {
		unavailable(w)
		return
	}
	entity, err := s.entityToken(p, id, now)
	if err != nil {
		unavailable(w)
		return
	}
	lastLogin := p.LastLogin
	if lastLogin.IsZero() {
		lastLogin = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	result := loginResult{PlayFabID: p.PlayFabID, SessionTicket: ticket, EntityToken: entity, NewlyCreated: created, LastLoginTime: lastLogin,
		SettingsForUser: map[string]bool{"GatherDeviceInfo": false, "GatherFocusInfo": false, "NeedsAttribution": false}}
	if in.InfoRequestParameters != nil {
		payload := combinedInfo(*in.InfoRequestParameters, p, id, created, now, s.buildLinkedAccounts(cfg.Title, id.AccountID, id.Nickname))
		if in.InfoRequestParameters.GetTitleData {
			td := map[string]any{}
			for k, v := range s.titleDataFor(cfg, in.InfoRequestParameters.TitleDataKeys) {
				td[k] = v
			}
			payload["TitleData"] = td
		}
		if in.InfoRequestParameters.GetUserData {
			if records, err := s.state.getUserData(cfg.Title, id.AccountID, in.InfoRequestParameters.UserDataKeys, false); err == nil {
				ud := make(map[string]any, len(records))
				for k, rec := range records {
					if len(in.InfoRequestParameters.UserDataKeys) == 0 && isInternalUserDataKey(k) {
						continue
					}
					ud[k] = rec
				}
				payload["UserData"] = ud
				payload["UserDataVersion"] = len(ud)
			}
		}
		if in.InfoRequestParameters.GetPlayerStatistics {
			if stats, err := s.loadPlayerStats(cfg.Title, id.AccountID, in.InfoRequestParameters.PlayerStatisticNames, nil); err == nil {
				list := make([]any, 0, len(stats))
				for _, st := range stats {
					list = append(list, st)
				}
				payload["PlayerStatistics"] = list
			}
		}
		if in.InfoRequestParameters.GetUserInventory || in.InfoRequestParameters.GetUserVirtualCurrency {
			if rt, ok := s.rewardsFor(cfg); ok {
				if inv, vc, err := buildRewardsInventory(r.Context(), rt, id.BaasUserID); err == nil {
					if in.InfoRequestParameters.GetUserInventory {
						payload["UserInventory"] = inv
					}
					if in.InfoRequestParameters.GetUserVirtualCurrency {
						payload["UserVirtualCurrency"] = vc
					}
				}
			}
		}
		result.InfoResultPayload = payload
	}
	success(w, result)
}

func (s *server) entityToken(p titlePlayer, id identity, now time.Time) (entityResult, error) {
	token, expiry, err := s.issue(p, id, entityAudience, now)
	return entityResult{entityKey{p.EntityID, "title_player_account"}, token, expiry}, err
}

func (s *server) getEntityToken(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in struct {
		Entity *entityKey `json:"Entity"` // older SDKs optionally request a specific entity
	}
	if !decodeBody(w, r, &in) {
		return
	}
	tickets, entities := r.Header.Values("X-Authentication"), r.Header.Values("X-EntityToken")
	if len(tickets)+len(entities) != 1 || len(r.Header.Values("X-SecretKey")) != 0 {
		failure(w, 401, "NotAuthenticated", 1074, "Supply one session ticket or entity token.")
		return
	}
	token, audience := "", sessionAudience
	if len(tickets) == 1 {
		token = tickets[0]
	} else {
		token, audience = entities[0], entityAudience
	}
	now := s.now().UTC()
	c, err := s.verify(token, audience, cfg.Title, now)
	if err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return
	}
	wantType := c.entityType()
	if in.Entity != nil {
		switch in.Entity.Type {
		case "title_player_account":
			if in.Entity.ID != "" && in.Entity.ID != pID(s, cfg.Title, c.AccountID, false) {
				failure(w, 403, "NotAuthenticated", 1074, "Requested entity does not match this credential.")
				return
			}
			wantType = "title_player_account"
		case "master_player_account":
			if in.Entity.ID != "" && in.Entity.ID != c.Subject {
				failure(w, 403, "NotAuthenticated", 1074, "Requested entity does not match this credential.")
				return
			}
			wantType = "master_player_account"
		default:
			failure(w, 403, "NotAuthenticated", 1074, "Requested entity does not match this credential.")
			return
		}
	}
	var id identity
	if strings.HasPrefix(c.BaasUserID, "custom:") || strings.HasPrefix(c.BaasUserID, "xbl:") || c.BaasUserID == strconv.FormatUint(c.PID, 10) {
		id = identity{PID: c.PID, AccountID: c.AccountID, BaasUserID: c.BaasUserID, Nickname: s.roomStore().getDisplayName(cfg.Title, c.Subject)}
	} else {
		var err error
		id, err = s.ids.lookup(r.Context(), map[string]uint64{"pid": c.PID})
		if err != nil {
			identityFailure(w, err)
			return
		}
		if id.AccountID != c.AccountID || id.BaasUserID != c.BaasUserID || id.PID != c.PID {
			failure(w, 401, "NotAuthenticated", 1074, "Linked identity changed.")
			return
		}
	}
	p, _ := s.state.player(cfg.Title, c.AccountID)
	result, err := s.entityTokenFor(p, id, wantType, now)
	if err != nil {
		unavailable(w)
		return
	}
	success(w, result)
}

// routingAccount is the caller's routing country and test allow-list status,
// from the entity token's linked Switch account. No token, an invalid one or
// federation off is the zero Account: no country, not a tester.
func (s *server) routingAccount(r *http.Request, cfg titleConfig) routing.Account {
	if s.routing == nil || s.state == nil {
		return routing.Account{}
	}
	tokens := r.Header.Values("X-EntityToken")
	if len(tokens) != 1 {
		return routing.Account{}
	}
	c, err := s.verify(tokens[0], entityAudience, cfg.Title, s.now().UTC())
	if err != nil {
		return routing.Account{}
	}
	return s.routing.Account(r.Context(), routing.AccountRef{Namespace: "switch", Subject: c.BaasUserID})
}
