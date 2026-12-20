package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	emit "github.com/openpak/rewards-emit"
)

type fakeRewards struct {
	mu           sync.Mutex
	account      string
	balance      int64
	frozen       bool
	down         bool
	owned        map[string]bool
	offers       []emit.Ref
	redeemCode   string
	redeemStatus int
	lastTransID  string
	redeemCalls  int
}

func newFakeRewards(t *testing.T) (*fakeRewards, *httptest.Server) {
	t.Helper()
	fr := &fakeRewards{
		account: "acc-sar-1",
		balance: 500,
		owned:   map[string]bool{"hat_starter": true},
		offers: []emit.Ref{
			{GameRef: "hat_crown", Slot: "hat", Price: 300},
			{GameRef: "outfit_fox", Slot: "outfit", Price: 800},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Key") != "secret-key" {
			w.WriteHeader(401)
			return
		}
		fr.mu.Lock()
		defer fr.mu.Unlock()
		if fr.down {
			w.WriteHeader(500)
			return
		}
		switch r.URL.Path {
		case "/internal/v1/adapter/inventory":
			owned := []emit.Ref{}
			for ref := range fr.owned {
				owned = append(owned, emit.Ref{GameRef: ref, Slot: "hat"})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account": fr.account,
				"balance": fr.balance,
				"frozen":  fr.frozen,
				"owned":   owned,
				"base":    []emit.Ref{{GameRef: "hat_base", Slot: "hat"}},
			})
		case "/internal/v1/adapter/shop":
			items := make([]emit.Ref, 0, len(fr.offers))
			for _, it := range fr.offers {
				it.Owned = fr.owned[it.GameRef]
				items = append(items, it)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account": fr.account,
				"balance": fr.balance,
				"frozen":  fr.frozen,
				"items":   items,
			})
		case "/internal/v1/adapter/redeem":
			fr.redeemCalls++
			var body struct {
				GameRef       string `json:"game_ref"`
				TransID       string `json:"trans_id"`
				ExpectedPrice int    `json:"expected_price"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			fr.lastTransID = body.TransID
			if fr.redeemStatus != 0 {
				w.WriteHeader(fr.redeemStatus)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": fr.redeemCode})
				return
			}
			if fr.owned[body.GameRef] {
				w.WriteHeader(409)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "already_owned"})
				return
			}
			if fr.balance < int64(body.ExpectedPrice) {
				w.WriteHeader(400)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "insufficient_funds"})
				return
			}
			fr.balance -= int64(body.ExpectedPrice)
			fr.owned[body.GameRef] = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"account": fr.account,
				"balance": fr.balance,
				"receipt": 42,
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return fr, srv
}

func newRewardsServer(t *testing.T, url string) *server {
	t.Helper()
	t.Setenv("PLAYFAB_REWARDS_TITLES", "D36D=super-animal-royale:ST")
	t.Setenv("REWARDS_EVENTS_URL", url)
	t.Setenv("REWARDS_EVENTS_KEY", "secret-key")
	return &server{
		now:     func() time.Time { return time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC) },
		titles:  defaultTitles(),
		rewards: rewardsFromEnv(),
		verifySession: func(token, title string, _ time.Time) (credential, error) {
			if token == "good-sar" && title == superAnimalRoyaleTitle {
				return credential{Subject: "PF123", TitleID: title, AccountID: "acc-sar-1", BaasUserID: "baas-1"}, nil
			}
			return credential{}, errors.New("bad token")
		},
	}
}

func TestRewardsDefaultTitlesAndDisabled(t *testing.T) {
	titles := defaultTitles()
	cfg, ok := titles[superAnimalRoyaleHost]
	if !ok || cfg.Title != "D36D" || cfg.Application != "0100db3011e8c000" {
		t.Fatalf("unexpected SAR title config: %+v ok=%v", cfg, ok)
	}
	s := &server{now: time.Now, titles: titles}
	for _, path := range []string{"/Client/GetUserInventory", "/Client/GetCatalogItems", "/Client/GetStoreItems", "/Client/PurchaseItem"} {
		w := callHost(s, superAnimalRoyaleHost, path, "{}", map[string]string{"X-Authentication": "good-sar"})
		if w.Code != 503 {
			t.Fatalf("%s disabled status = %d, want 503", path, w.Code)
		}
	}
}

func TestRewardsKeyFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(p, []byte("file-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PLAYFAB_REWARDS_TITLES", "d36d=super-animal-royale:st, badentry")
	t.Setenv("REWARDS_EVENTS_URL", "http://127.0.0.1:20180")
	t.Setenv("REWARDS_EVENTS_KEY", "")
	t.Setenv("REWARDS_EVENTS_KEY_FILE", p)
	m := rewardsFromEnv()
	if len(m) != 1 || m["D36D"].currency != "ST" || m["D36D"].wallet.Key != "file-key" {
		t.Fatalf("unexpected rewardsFromEnv: %+v", m)
	}
}

func TestRewardsAuthAndInventory(t *testing.T) {
	fr, srv := newFakeRewards(t)
	s := newRewardsServer(t, srv.URL)

	// Missing / wrong auth -> 401.
	if w := callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "{}", nil); w.Code != 401 {
		t.Fatalf("missing auth = %d, want 401", w.Code)
	}
	if w := callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "{}", map[string]string{"X-Authentication": "bad"}); w.Code != 401 {
		t.Fatalf("bad auth = %d, want 401", w.Code)
	}
	// Disabled title returns 503.
	if w := callHost(s, coreKeeperHost, "/Client/GetUserInventory", "{}", map[string]string{"X-Authentication": "good-sar"}); w.Code != 503 {
		t.Fatalf("unconfigured title = %d, want 503", w.Code)
	}

	// Happy path.
	w := callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "{}", map[string]string{"X-Authentication": "good-sar"})
	if w.Code != 200 {
		t.Fatalf("inventory = %d %s", w.Code, w.Body)
	}
	var resp struct {
		Data struct {
			Inventory       []map[string]any `json:"Inventory"`
			VirtualCurrency map[string]int64 `json:"VirtualCurrency"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Data.VirtualCurrency["ST"] != 500 || len(resp.Data.Inventory) != 2 {
		t.Fatalf("unexpected inventory: %+v", resp.Data)
	}

	// Frozen account -> 0 balance, empty inventory.
	fr.mu.Lock()
	fr.frozen = true
	fr.mu.Unlock()
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "", map[string]string{"X-Authentication": "good-sar"})
	if w.Code != 200 {
		t.Fatalf("frozen inventory = %d", w.Code)
	}
	resp.Data.Inventory = nil
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.VirtualCurrency["ST"] != 0 || len(resp.Data.Inventory) != 0 {
		t.Fatalf("frozen should hide balance/items: %+v", resp.Data)
	}

	// Unlinked account -> 0 balance, empty inventory.
	fr.mu.Lock()
	fr.frozen = false
	fr.account = ""
	fr.mu.Unlock()
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "{}", map[string]string{"X-Authentication": "good-sar"})
	if w.Code != 200 {
		t.Fatalf("unlinked inventory = %d", w.Code)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Data.VirtualCurrency["ST"] != 0 || len(resp.Data.Inventory) != 0 {
		t.Fatalf("unlinked should hide balance/items: %+v", resp.Data)
	}

	// Outage -> 503.
	fr.mu.Lock()
	fr.account = "acc-sar-1"
	fr.down = true
	fr.mu.Unlock()
	if w := callHost(s, superAnimalRoyaleHost, "/Client/GetUserInventory", "{}", map[string]string{"X-Authentication": "good-sar"}); w.Code != 503 {
		t.Fatalf("outage = %d, want 503", w.Code)
	}
}

func TestRewardsCatalogStoreAndPurchase(t *testing.T) {
	fr, srv := newFakeRewards(t)
	s := newRewardsServer(t, srv.URL)
	hdr := map[string]string{"X-Authentication": "good-sar"}

	// Catalog.
	w := callHost(s, superAnimalRoyaleHost, "/Client/GetCatalogItems", `{"CatalogVersion":"v1"}`, hdr)
	if w.Code != 200 {
		t.Fatalf("catalog = %d %s", w.Code, w.Body)
	}
	// Store.
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetStoreItems", `{"StoreId":"featured"}`, hdr)
	if w.Code != 200 {
		t.Fatalf("store = %d %s", w.Code, w.Body)
	}

	// Wrong currency -> 400.
	w = callHost(s, superAnimalRoyaleHost, "/Client/PurchaseItem", `{"ItemId":"hat_crown","VirtualCurrency":"GC","Price":300}`, hdr)
	if w.Code != 400 {
		t.Fatalf("wrong currency = %d, want 400", w.Code)
	}
	// Price mismatch -> 400.
	w = callHost(s, superAnimalRoyaleHost, "/Client/PurchaseItem", `{"ItemId":"hat_crown","VirtualCurrency":"ST","Price":100}`, hdr)
	if w.Code != 400 {
		t.Fatalf("price mismatch = %d, want 400", w.Code)
	}
	// Insufficient funds -> 400.
	w = callHost(s, superAnimalRoyaleHost, "/Client/PurchaseItem", `{"ItemId":"outfit_fox","VirtualCurrency":"ST","Price":800}`, hdr)
	if w.Code != 400 {
		t.Fatalf("insufficient funds = %d, want 400", w.Code)
	}

	// Happy purchase.
	w = callHost(s, superAnimalRoyaleHost, "/Client/PurchaseItem", `{"ItemId":"hat_crown","VirtualCurrency":"ST","Price":300}`, hdr)
	if w.Code != 200 {
		t.Fatalf("purchase = %d %s", w.Code, w.Body)
	}
	var presp struct {
		Data struct {
			Items []struct {
				ItemID    string `json:"ItemId"`
				UnitPrice int    `json:"UnitPrice"`
			} `json:"Items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &presp); err != nil {
		t.Fatal(err)
	}
	if len(presp.Data.Items) != 1 || presp.Data.Items[0].ItemID != "hat_crown" || presp.Data.Items[0].UnitPrice != 300 {
		t.Fatalf("unexpected purchase reply: %+v", presp.Data)
	}
	wantSum := sha256.Sum256([]byte("acc-sar-1\x00hat_crown"))
	wantTrans := fmt.Sprintf("pf_%x", wantSum[:16])
	fr.mu.Lock()
	gotTrans, gotBal, calls := fr.lastTransID, fr.balance, fr.redeemCalls
	fr.mu.Unlock()
	if gotTrans != wantTrans || gotBal != 200 {
		t.Fatalf("trans=%s (want %s) bal=%d", gotTrans, wantTrans, gotBal)
	}

	// Idempotent retry -> 200 with UnitPrice 0, no second redeem.
	w = callHost(s, superAnimalRoyaleHost, "/Client/PurchaseItem", `{"ItemId":"hat_crown","VirtualCurrency":"ST","Price":300}`, hdr)
	if w.Code != 200 {
		t.Fatalf("retry = %d %s", w.Code, w.Body)
	}
	_ = json.Unmarshal(w.Body.Bytes(), &presp)
	if presp.Data.Items[0].UnitPrice != 0 {
		t.Fatalf("retry UnitPrice = %d, want 0", presp.Data.Items[0].UnitPrice)
	}
	fr.mu.Lock()
	if fr.redeemCalls != calls {
		t.Fatalf("retry triggered extra redeem call")
	}
	fr.mu.Unlock()
}

func TestRewardsInlineLoginInventory(t *testing.T) {
	fr, srv := newFakeRewards(t)
	t.Setenv("PLAYFAB_REWARDS_TITLES", "D36D=super-animal-royale:ST")
	t.Setenv("REWARDS_EVENTS_URL", srv.URL)
	t.Setenv("REWARDS_EVENTS_KEY", "secret-key")
	s, _, _ := testServiceWithApp(t, superAnimalRoyaleApplication)
	s.rewards = rewardsFromEnv()

	loginBody := `{"TitleId":"D36D","IdentityToken":"proven-nintendo-token","CreateAccount":true,"InfoRequestParameters":{"GetUserInventory":true,"GetUserVirtualCurrency":true}}`
	w := callHost(s, superAnimalRoyaleHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if w.Code != 200 {
		t.Fatalf("login = %d %s", w.Code, w.Body)
	}
	var resp struct {
		Data struct {
			InfoResultPayload struct {
				UserInventory []struct {
					ItemID string `json:"ItemId"`
				} `json:"UserInventory"`
				UserVirtualCurrency map[string]int64 `json:"UserVirtualCurrency"`
			} `json:"InfoResultPayload"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, it := range resp.Data.InfoResultPayload.UserInventory {
		got[it.ItemID] = true
	}
	if !got["hat_base"] || !got["hat_starter"] {
		t.Fatalf("inline UserInventory missing base/owned items: %+v", resp.Data.InfoResultPayload.UserInventory)
	}
	if resp.Data.InfoResultPayload.UserVirtualCurrency["ST"] != 500 {
		t.Fatalf("inline UserVirtualCurrency = %+v, want ST=500", resp.Data.InfoResultPayload.UserVirtualCurrency)
	}

	// Outage fails open: login still succeeds with empty UserInventory / UserVirtualCurrency.
	fr.mu.Lock()
	fr.down = true
	fr.mu.Unlock()
	w = callHost(s, superAnimalRoyaleHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if w.Code != 200 {
		t.Fatalf("login during rewards outage = %d %s, want 200 fail-open", w.Code, w.Body)
	}
}
