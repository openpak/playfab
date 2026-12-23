package main

import (
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

const statKeyPrefix = "stat:"

type playerStat struct {
	StatisticName string `json:"StatisticName"`
	Value         int32  `json:"Value"`
	Version       uint32 `json:"Version"`
}

type storedStat struct {
	Value   int32  `json:"v"`
	Version uint32 `json:"ver"`
}

// playerStatsMemStore is an ephemeral fallback used only in unit tests where
// s.state (Postgres) is nil. Production always persists statistics in
// playfab_user_data under the "stat:" key prefix (zero identity columns).
type playerStatsMemStore struct {
	mu    sync.RWMutex
	stats map[string]map[string]storedStat // title:account -> statName -> value
}

func newPlayerStatsMemStore() *playerStatsMemStore {
	return &playerStatsMemStore{
		stats: make(map[string]map[string]storedStat),
	}
}

func (s *server) statsMemStore() *playerStatsMemStore {
	s.memStatsOnce.Do(func() {
		if s.memStats == nil {
			s.memStats = newPlayerStatsMemStore()
		}
	})
	return s.memStats
}

func isInternalUserDataKey(k string) bool {
	return strings.HasPrefix(k, entityObjectKeyPrefix) ||
		strings.HasPrefix(k, "pub:") ||
		strings.HasPrefix(k, statKeyPrefix)
}

func (s *server) titleDataFor(cfg titleConfig, keys []string) map[string]string {
	data := map[string]string{}
	if cfg.Title == doomTitle {
		defaults := map[string]string{
			"CuratedCollectionID":     "featured",
			"CertCuratedCollectionID": "featured",
			"IntCuratedCollectionID":  "featured",
		}
		if len(keys) == 0 {
			for k, v := range defaults {
				data[k] = v
			}
		} else {
			for _, k := range keys {
				if v, ok := defaults[k]; ok {
					data[k] = v
				}
			}
		}
	}
	return data
}

func (s *server) resolvePlayerForSession(r *http.Request, cfg titleConfig, c credential, targetPlayFabID string) (titlePlayer, string, bool, bool) {
	targetID := strings.TrimSpace(targetPlayFabID)
	if targetID == "" {
		targetID = c.Subject
	}
	isSelf := strings.EqualFold(targetID, c.Subject)
	now := s.now().UTC()

	var p titlePlayer
	if s.state != nil {
		var found bool
		p, found = s.state.playerByPlayFabID(cfg.Title, targetID)
		if !found {
			return titlePlayer{}, "", false, false
		}
		isSelf = p.AccountID == c.AccountID
	} else {
		if !isSelf {
			return titlePlayer{}, "", false, false
		}
		p = titlePlayer{
			AccountID: c.AccountID,
			TitleID:   cfg.Title,
			PlayFabID: c.Subject,
			EntityID:  c.EntityID,
			Created:   now,
			LastLogin: now,
		}
	}

	displayName := s.roomStore().getDisplayName(cfg.Title, p.PlayFabID)
	if displayName == "" && isSelf && c.PID != 0 && s.ids.url != "" {
		if id, err := s.ids.lookup(r.Context(), map[string]uint64{"pid": c.PID}); err == nil && id.Nickname != "" {
			displayName = id.Nickname
		}
	}
	if displayName == "" {
		displayName = p.PlayFabID
	}
	return p, displayName, isSelf, true
}

func (s *server) loadPlayerStats(title, account string, names []string, versionFilter map[string]*uint32) ([]playerStat, error) {
	want := map[string]bool{}
	for _, n := range names {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}
	for n := range versionFilter {
		if n = strings.TrimSpace(n); n != "" {
			want[n] = true
		}
	}

	raw := map[string]storedStat{}
	if s.state != nil {
		var keys []string
		if len(want) > 0 {
			keys = make([]string, 0, len(want))
			for n := range want {
				keys = append(keys, statKeyPrefix+n)
			}
		}
		records, err := s.state.getUserData(title, account, keys, false)
		if err != nil {
			return nil, err
		}
		for k, rec := range records {
			if !strings.HasPrefix(k, statKeyPrefix) {
				continue
			}
			var st storedStat
			if json.Unmarshal([]byte(rec.Value), &st) == nil {
				raw[strings.TrimPrefix(k, statKeyPrefix)] = st
			}
		}
	} else {
		ms := s.statsMemStore()
		ms.mu.RLock()
		for k, v := range ms.stats[title+":"+account] {
			if len(want) == 0 || want[k] {
				raw[k] = v
			}
		}
		ms.mu.RUnlock()
	}

	out := make([]playerStat, 0, len(raw))
	for name, st := range raw {
		if len(want) > 0 && !want[name] {
			continue
		}
		if ver, ok := versionFilter[name]; ok && ver != nil && *ver != st.Version {
			continue
		}
		out = append(out, playerStat{
			StatisticName: name,
			Value:         st.Value,
			Version:       st.Version,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StatisticName < out[j].StatisticName })
	return out, nil
}

func (s *server) savePlayerStats(title, account string, stats []playerStat, now time.Time) error {
	if s.state != nil {
		updates := make(map[string]*string, len(stats))
		for _, st := range stats {
			b, err := json.Marshal(storedStat{Value: st.Value, Version: st.Version})
			if err != nil {
				return err
			}
			v := string(b)
			updates[statKeyPrefix+st.StatisticName] = &v
		}
		return s.state.updateUserData(title, account, updates, nil, "Private", now)
	}
	ms := s.statsMemStore()
	ms.mu.Lock()
	key := title + ":" + account
	m := ms.stats[key]
	if m == nil {
		m = make(map[string]storedStat, len(stats))
		ms.stats[key] = m
	}
	for _, st := range stats {
		m[st.StatisticName] = storedStat{Value: st.Value, Version: st.Version}
	}
	ms.mu.Unlock()
	return nil
}

// --- Extended PlayFab Client Endpoints (used by Super Animal Royale D36D and general titles) ---

func (s *server) getPlayerCombinedInfo(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		PlayFabID             string      `json:"PlayFabId"`
		InfoRequestParameters *infoParams `json:"InfoRequestParameters"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	p, displayName, isSelf, found := s.resolvePlayerForSession(r, cfg, c, in.PlayFabID)
	if !found {
		failure(w, 400, "AccountNotFound", 1001, "Player not found.")
		return
	}
	params := infoParams{}
	if in.InfoRequestParameters != nil {
		params = *in.InfoRequestParameters
	}
	now := s.now().UTC()
	var linked []map[string]any
	if s.state != nil {
		linked = s.buildLinkedAccounts(cfg.Title, p.AccountID, displayName)
	}
	synthID := identity{
		PID:        c.PID,
		AccountID:  p.AccountID,
		BaasUserID: c.BaasUserID,
		Nickname:   displayName,
	}
	payload := combinedInfo(params, p, synthID, false, now, linked)
	if params.GetTitleData {
		td := map[string]any{}
		for k, v := range s.titleDataFor(cfg, params.TitleDataKeys) {
			td[k] = v
		}
		payload["TitleData"] = td
	}
	if params.GetUserData && s.state != nil {
		if records, err := s.state.getUserData(cfg.Title, p.AccountID, params.UserDataKeys, !isSelf); err == nil {
			ud := make(map[string]any, len(records))
			for k, rec := range records {
				if len(params.UserDataKeys) == 0 && isInternalUserDataKey(k) {
					continue
				}
				ud[k] = rec
			}
			payload["UserData"] = ud
			payload["UserDataVersion"] = len(ud)
		}
	}
	if params.GetPlayerStatistics {
		if stats, err := s.loadPlayerStats(cfg.Title, p.AccountID, params.PlayerStatisticNames, nil); err == nil {
			list := make([]any, 0, len(stats))
			for _, st := range stats {
				list = append(list, st)
			}
			payload["PlayerStatistics"] = list
		}
	}
	if isSelf && (params.GetUserInventory || params.GetUserVirtualCurrency) {
		if rt, ok := s.rewardsFor(cfg); ok && c.BaasUserID != "" {
			if inv, vc, err := buildRewardsInventory(r.Context(), rt, c.BaasUserID); err == nil {
				if params.GetUserInventory {
					payload["UserInventory"] = inv
				}
				if params.GetUserVirtualCurrency {
					payload["UserVirtualCurrency"] = vc
				}
			}
		}
	}
	success(w, map[string]any{
		"PlayFabId":         p.PlayFabID,
		"InfoResultPayload": payload,
	})
}

func (s *server) getPlayerStatistics(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		StatisticNames        []string `json:"StatisticNames"`
		StatisticNameVersions []struct {
			StatisticName string  `json:"StatisticName"`
			Version       *uint32 `json:"Version"`
		} `json:"StatisticNameVersions"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	if len(in.StatisticNames) > 128 || len(in.StatisticNameVersions) > 128 {
		failure(w, 400, "InvalidParams", 1000, "Too many statistic names requested.")
		return
	}
	var verFilter map[string]*uint32
	if len(in.StatisticNameVersions) > 0 {
		verFilter = make(map[string]*uint32, len(in.StatisticNameVersions))
		for _, nv := range in.StatisticNameVersions {
			if name := strings.TrimSpace(nv.StatisticName); name != "" {
				verFilter[name] = nv.Version
			}
		}
	}
	stats, err := s.loadPlayerStats(cfg.Title, c.AccountID, in.StatisticNames, verFilter)
	if err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{"Statistics": stats})
}

func (s *server) updatePlayerStatistics(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		Statistics []struct {
			StatisticName string  `json:"StatisticName"`
			Value         int32   `json:"Value"`
			Version       *uint32 `json:"Version"`
		} `json:"Statistics"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if len(in.Statistics) == 0 || len(in.Statistics) > 64 {
		failure(w, 400, "InvalidParams", 1000, "Statistics must contain 1 to 64 entries.")
		return
	}
	stats := make([]playerStat, 0, len(in.Statistics))
	for _, st := range in.Statistics {
		name := strings.TrimSpace(st.StatisticName)
		if name == "" || len(name) > 128 {
			failure(w, 400, "InvalidParams", 1000, "Each StatisticName must be 1 to 128 characters.")
			return
		}
		var ver uint32
		if st.Version != nil {
			ver = *st.Version
		}
		stats = append(stats, playerStat{StatisticName: name, Value: st.Value, Version: ver})
	}
	if err := s.savePlayerStats(cfg.Title, c.AccountID, stats, s.now().UTC()); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{})
}

func (s *server) getAccountInfo(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	c, ok := s.requireSession(w, r, cfg)
	if !ok {
		return
	}
	var in struct {
		PlayFabID        string `json:"PlayFabId"`
		Username         string `json:"Username"`
		Email            string `json:"Email"`
		TitleDisplayName string `json:"TitleDisplayName"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.PlayFabID) == "" && (strings.TrimSpace(in.Username) != "" || strings.TrimSpace(in.Email) != "" || strings.TrimSpace(in.TitleDisplayName) != "") {
		failure(w, 400, "AccountNotFound", 1001, "Account lookup by username, email, or display name is not available.")
		return
	}
	p, displayName, isSelf, found := s.resolvePlayerForSession(r, cfg, c, in.PlayFabID)
	if !found {
		failure(w, 400, "AccountNotFound", 1001, "Player account not found.")
		return
	}
	var linked []map[string]any
	if s.state != nil {
		linked = s.buildLinkedAccounts(cfg.Title, p.AccountID, displayName)
	}
	account := buildAccountInfo(p, displayName, s.now().UTC(), linked, isSelf)
	success(w, map[string]any{"AccountInfo": account})
}

func (s *server) getTime(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{
		"Time": s.now().UTC().Format("2006-01-02T15:04:05.000Z"),
	})
}

func (s *server) consumeItem(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		ItemInstanceID string `json:"ItemInstanceId"`
		ConsumeCount   int    `json:"ConsumeCount"`
		CharacterID    string `json:"CharacterId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	id := strings.TrimSpace(in.ItemInstanceID)
	if id == "" || in.ConsumeCount < 1 {
		failure(w, 400, "InvalidParams", 1000, "ItemInstanceId and ConsumeCount >= 1 are required.")
		return
	}
	success(w, map[string]any{
		"ItemInstanceId": id,
		"RemainingUses":  0,
	})
}

func (s *server) payForPurchase(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in struct {
		OrderID               string `json:"OrderId"`
		ProviderName          string `json:"ProviderName"`
		Currency              string `json:"Currency"`
		ProviderTransactionID string `json:"ProviderTransactionId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.OrderID) == "" {
		failure(w, 400, "InvalidParams", 1000, "OrderId is required.")
		return
	}
	// Real-money IAP orders are not minted or fabricated on OpenPak.
	failure(w, 400, "PurchaseDoesNotExist", 1054, "Purchase order does not exist.")
}

func (s *server) writeTitleEvent(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	success(w, map[string]any{"EventId": newRoomID()})
}

// Standalone PlayFab email/username authentication is intentionally disabled on
// OpenPak: openpak/account and nx-baas own player identity, and playfabd never
// stores email addresses, usernames, or passwords.
func (s *server) emailAuthDisabled(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	var in struct {
		TitleID string `json:"TitleId"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	if in.TitleID != "" && !strings.EqualFold(strings.TrimSpace(in.TitleID), cfg.Title) {
		failure(w, 400, "InvalidTitleId", 1004, "TitleId does not match this host.")
		return
	}
	failure(w, 503, "ServiceUnavailable", 1123, "Email/username PlayFab accounts are not enabled on OpenPak; sign in with your Nintendo account.")
}

func (s *server) addUsernamePasswordDisabled(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if _, ok := s.requireSession(w, r, cfg); !ok {
		return
	}
	var in map[string]any
	if !decodeBody(w, r, &in) {
		return
	}
	failure(w, 503, "ServiceUnavailable", 1123, "Email/username PlayFab accounts are not enabled on OpenPak; sign in with your Nintendo account.")
}

// --- Super Animal Royale (D36D) Legacy CloudScript Handlers ---
//
// Super Animal Royale's Switch client (v1703936) invokes 14 custom CloudScript
// functions via /Client/ExecuteCloudScript and inspects FunctionResult as a
// string ("Success", "Success:<payload>", "Error:<reason>", or a JSON-encoded
// store object for getItemStore).

func (s *server) executeSARCloudScript(cfg titleConfig, c credential, fn string, params map[string]any, now time.Time) (any, bool) {
	switch fn {
	case "getItemStore":
		// Client expects a JSON string (not starting with "Error:") containing
		// endDateFeatured, endDateDaily, featuredItems, dailyItems, simplePricing, pricing.
		nextDay := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		nextWeek := nextDay.Add(6 * 24 * time.Hour)
		payload := map[string]any{
			"endDateFeatured": nextWeek.Format("2006-01-02T15:04:05.000Z"),
			"endDateDaily":    nextDay.Format("2006-01-02T15:04:05.000Z"),
			"featuredItems":   []any{},
			"dailyItems":      []any{},
			"simplePricing":   map[string]any{},
			"pricing":         map[string]any{},
		}
		raw, _ := json.Marshal(payload)
		return string(raw), true

	case "purchaseFromItemStore4":
		// Rotating SAW/Carl shop listings are empty; fail cleanly with the
		// exact message the Switch UI maps to Menu.StoreRotationError.
		return "Error: store is missing requested item.", true

	case "attemptClaimMilestoneReward":
		if stringField(params, "key") == "" {
			return "Error: missing milestone key.", true
		}
		return "Success", true

	case "attemptClaimAllMilestoneRewards":
		return "Success", true

	case "attemptPurchaseAnimalPassOrArchiveS10":
		if stringField(params, "passID") == "" {
			return "Error: missing passID.", true
		}
		return "Error: Animal Pass purchases are not available.", true

	case "attemptPurchaseAnimalPassTierWithClaim":
		if stringField(params, "passID") == "" {
			return "Error: missing passID.", true
		}
		return "Error: Animal Pass tier purchases are not available.", true

	case "attemptActivateAnimalPassArchive":
		passID := stringField(params, "passID")
		if passID == "" || strings.EqualFold(passID, "none") {
			return "Success:deactivate", true
		}
		return "Success:activate", true

	case "claimAllTiersAnimalPass":
		return "Success", true

	case "attemptRefreshDailiesAndWeeklies6":
		return "Success", true

	case "attemptUnlockAnimal":
		if stringField(params, "animalId") == "" {
			return nil, true
		}
		return "Success", true

	case "attemptUseMagnet":
		if stringField(params, "dna") == "" {
			return "Error: missing dna.", true
		}
		return "Success", true

	case "attemptRedeemCouponCode":
		return "Error redeeming code: Invalid coupon code.", true

	case "reportPlayerPostMatch":
		log.Printf("[playfab] title=%s CloudScript reportPlayerPostMatch recorded", cfg.Title)
		return "Success", true

	case "onConsoleUnlink":
		_ = c
		return "Success", true

	default:
		return nil, false
	}
}
