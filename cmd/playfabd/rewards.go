package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	emit "github.com/openpak/rewards-emit"
)

const defaultCatalogVersion = "main"

type rewardsTitle struct {
	currency string
	wallet   emit.Wallet
}

// rewardsFromEnv enables the shared PlayFab Client Rewards adapter per title.
// PLAYFAB_REWARDS_TITLES accepts comma-separated <TitleId>=<game_id>:<CURRENCY_CODE>
// entries (for example D36D=super-animal-royale:ST). It requires REWARDS_EVENTS_URL
// and REWARDS_EVENTS_KEY (or REWARDS_EVENTS_KEY_FILE). Any unset value disables all
// Rewards endpoints (503 ServiceUnavailable).
func rewardsFromEnv() map[string]*rewardsTitle {
	spec := strings.TrimSpace(os.Getenv("PLAYFAB_REWARDS_TITLES"))
	url := strings.TrimSpace(os.Getenv("REWARDS_EVENTS_URL"))
	key := readRewardsKey()
	if spec == "" || url == "" || key == "" {
		return nil
	}
	out := map[string]*rewardsTitle{}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		titleID, rhs, ok := strings.Cut(part, "=")
		gameID, currency, ok2 := strings.Cut(rhs, ":")
		titleID = strings.ToUpper(strings.TrimSpace(titleID))
		gameID = strings.TrimSpace(gameID)
		currency = strings.ToUpper(strings.TrimSpace(currency))
		if !ok || !ok2 || titleID == "" || gameID == "" || !validCurrencyCode(currency) {
			log.Printf("[playfab] ignoring malformed PLAYFAB_REWARDS_TITLES entry for title %q", titleID)
			continue
		}
		out[titleID] = &rewardsTitle{
			currency: currency,
			wallet: emit.Wallet{
				Profile: emit.Profile{
					Game:      gameID,
					Namespace: "switch",
					Inventory: true,
					Shop:      true,
					Redeem:    true,
					Currency:  currency,
				},
				URL: url,
				Key: key,
			},
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func readRewardsKey() string {
	if k := strings.TrimSpace(os.Getenv("REWARDS_EVENTS_KEY")); k != "" {
		return k
	}
	path := strings.TrimSpace(os.Getenv("REWARDS_EVENTS_KEY_FILE"))
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		log.Printf("[playfab] unable to read REWARDS_EVENTS_KEY_FILE: %v", err)
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func validCurrencyCode(cc string) bool {
	if len(cc) == 0 || len(cc) > 8 {
		return false
	}
	for _, r := range cc {
		if r < 'A' || r > 'Z' {
			return false
		}
	}
	return true
}

func (s *server) rewardsFor(cfg titleConfig) (*rewardsTitle, bool) {
	if len(s.rewards) == 0 {
		return nil, false
	}
	rt, ok := s.rewards[strings.ToUpper(cfg.Title)]
	return rt, ok && rt != nil
}

func (s *server) authSession(w http.ResponseWriter, r *http.Request, cfg titleConfig) (credential, bool) {
	tickets := r.Header.Values("X-Authentication")
	if len(tickets) != 1 || len(r.Header.Values("X-EntityToken")) != 0 || len(r.Header.Values("X-SecretKey")) != 0 {
		failure(w, 401, "NotAuthenticated", 1074, "Supply one session ticket.")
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
	if err != nil || c.BaasUserID == "" {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return credential{}, false
	}
	return c, true
}

// decodeOptionalBody accepts either an empty request body or a single JSON object.
func decodeOptionalBody(w http.ResponseWriter, r *http.Request, out any) bool {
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
	if len(b) == 0 {
		return true
	}
	if b[0] != '{' || json.Unmarshal(b, out) != nil {
		failure(w, 400, "InvalidParams", 1000, "Expected one JSON object.")
		return false
	}
	return true
}

func buildRewardsInventory(ctx context.Context, rt *rewardsTitle, baasUserID string) ([]map[string]any, map[string]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	snap, err := rt.wallet.InventoryFor(ctx, baasUserID, "")
	if err != nil {
		return nil, nil, err
	}
	inv := []map[string]any{}
	var bal int64
	if snap.Account != "" && !snap.Frozen {
		bal = snap.Balance
		if bal > math.MaxInt32 {
			bal = math.MaxInt32
		}
		seen := map[string]bool{}
		for _, list := range [][]emit.Ref{snap.Base, snap.Owned} {
			for _, ref := range list {
				if ref.GameRef == "" || seen[ref.GameRef] {
					continue
				}
				seen[ref.GameRef] = true
				entry := map[string]any{
					"ItemId":         ref.GameRef,
					"ItemInstanceId": ref.GameRef,
					"CatalogVersion": defaultCatalogVersion,
				}
				if ref.Slot != "" {
					entry["ItemClass"] = ref.Slot
				}
				inv = append(inv, entry)
			}
		}
	}
	return inv, map[string]int64{rt.currency: bal}, nil
}

func (s *server) getUserInventory(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	rt, ok := s.rewardsFor(cfg)
	if !ok {
		unavailable(w)
		return
	}
	var in struct{}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	c, ok := s.authSession(w, r, cfg)
	if !ok {
		return
	}
	inv, vc, err := buildRewardsInventory(r.Context(), rt, c.BaasUserID)
	if err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"PlayFabId":                    c.Subject,
		"Inventory":                    inv,
		"VirtualCurrency":              vc,
		"VirtualCurrencyRechargeTimes": map[string]any{},
	})
}

func (s *server) getCatalogItems(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	rt, ok := s.rewardsFor(cfg)
	if !ok {
		unavailable(w)
		return
	}
	var in struct {
		CatalogVersion string `json:"CatalogVersion"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	c, ok := s.authSession(w, r, cfg)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	snap, err := rt.wallet.Offers(ctx, c.BaasUserID)
	if err != nil {
		unavailable(w)
		return
	}
	catVer := strings.TrimSpace(in.CatalogVersion)
	if catVer == "" {
		catVer = defaultCatalogVersion
	}
	catalog := []map[string]any{}
	if snap.Account != "" && !snap.Frozen {
		for _, it := range snap.Items {
			if it.GameRef == "" || it.Price < 0 || it.Price > math.MaxInt32 {
				continue
			}
			entry := map[string]any{
				"ItemId":                it.GameRef,
				"CatalogVersion":        catVer,
				"VirtualCurrencyPrices": map[string]int{rt.currency: it.Price},
			}
			if it.Slot != "" {
				entry["ItemClass"] = it.Slot
			}
			catalog = append(catalog, entry)
		}
	}
	success(w, map[string]any{"Catalog": catalog})
}

func (s *server) getStoreItems(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	rt, ok := s.rewardsFor(cfg)
	if !ok {
		unavailable(w)
		return
	}
	var in struct {
		CatalogVersion string `json:"CatalogVersion"`
		StoreID        string `json:"StoreId"`
	}
	if !decodeOptionalBody(w, r, &in) {
		return
	}
	c, ok := s.authSession(w, r, cfg)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*time.Second)
	defer cancel()
	snap, err := rt.wallet.Offers(ctx, c.BaasUserID)
	if err != nil {
		unavailable(w)
		return
	}
	catVer := strings.TrimSpace(in.CatalogVersion)
	if catVer == "" {
		catVer = defaultCatalogVersion
	}
	storeID := strings.TrimSpace(in.StoreID)
	if storeID == "" {
		storeID = "main"
	}
	storeItems := []map[string]any{}
	if snap.Account != "" && !snap.Frozen {
		for _, it := range snap.Items {
			if it.GameRef == "" || it.Price < 0 || it.Price > math.MaxInt32 {
				continue
			}
			storeItems = append(storeItems, map[string]any{
				"ItemId":                it.GameRef,
				"VirtualCurrencyPrices": map[string]int{rt.currency: it.Price},
			})
		}
	}
	success(w, map[string]any{
		"StoreId":        storeID,
		"CatalogVersion": catVer,
		"Store":          storeItems,
	})
}

func (s *server) purchaseItem(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	rt, ok := s.rewardsFor(cfg)
	if !ok {
		unavailable(w)
		return
	}
	var in struct {
		ItemID          string `json:"ItemId"`
		VirtualCurrency string `json:"VirtualCurrency"`
		Price           *int   `json:"Price"`
		CatalogVersion  string `json:"CatalogVersion"`
	}
	if !decodeBody(w, r, &in) {
		return
	}
	c, ok := s.authSession(w, r, cfg)
	if !ok {
		return
	}
	itemID := strings.TrimSpace(in.ItemID)
	if itemID == "" || in.Price == nil || *in.Price < 0 || *in.Price > math.MaxInt32 {
		failure(w, 400, "InvalidParams", 1000, "ItemId and non-negative Price are required.")
		return
	}
	if strings.TrimSpace(in.VirtualCurrency) != rt.currency {
		failure(w, 400, "InvalidVirtualCurrency", 1075, "Unsupported virtual currency.")
		return
	}
	catVer := strings.TrimSpace(in.CatalogVersion)
	if catVer == "" {
		catVer = defaultCatalogVersion
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	offers, err := rt.wallet.Offers(ctx, c.BaasUserID)
	if err != nil {
		unavailable(w)
		return
	}
	if offers.Account == "" {
		failure(w, 401, "NotAuthenticated", 1074, "No linked Rewards account.")
		return
	}
	if offers.Frozen {
		failure(w, 403, "AccountBanned", 1002, "Rewards account is frozen.")
		return
	}
	var (
		offer emit.Ref
		found bool
	)
	for _, it := range offers.Items {
		if it.GameRef == itemID {
			offer = it
			found = true
			break
		}
	}
	if !found {
		failure(w, 400, "ItemNotFound", 1042, "Item is not available.")
		return
	}
	if offer.Owned {
		purchaseOK(w, itemID, catVer, rt.currency, 0)
		return
	}
	if *in.Price != offer.Price {
		failure(w, 400, "WrongPrice", 1076, "Price does not match current offer.")
		return
	}
	sum := sha256.Sum256([]byte(offers.Account + "\x00" + itemID))
	transID := fmt.Sprintf("pf_%x", sum[:16])
	if _, err := rt.wallet.Buy(ctx, c.BaasUserID, itemID, transID, offer.Price); err != nil {
		var refusal *emit.Refusal
		if errors.As(err, &refusal) {
			switch refusal.Code {
			case "already_owned":
				purchaseOK(w, itemID, catVer, rt.currency, 0)
			case "insufficient_funds", "insufficient_balance":
				failure(w, 400, "InsufficientFunds", 1059, "Insufficient balance.")
			case "price_changed", "price_mismatch":
				failure(w, 400, "WrongPrice", 1076, "Price does not match current offer.")
			case "frozen", "account_frozen":
				failure(w, 403, "AccountBanned", 1002, "Rewards account is frozen.")
			case "not_found":
				failure(w, 400, "ItemNotFound", 1042, "Item is not available.")
			default:
				if refusal.Status >= 400 && refusal.Status < 500 {
					failure(w, refusal.Status, "InvalidParams", 1000, "Purchase could not be completed.")
				} else {
					unavailable(w)
				}
			}
			return
		}
		unavailable(w)
		return
	}
	purchaseOK(w, itemID, catVer, rt.currency, offer.Price)
}

func purchaseOK(w http.ResponseWriter, itemID, catVer, currency string, price int) {
	success(w, map[string]any{
		"Items": []map[string]any{{
			"ItemId":         itemID,
			"ItemInstanceId": itemID,
			"CatalogVersion": catVer,
			"UnitCurrency":   currency,
			"UnitPrice":      price,
		}},
	})
}
