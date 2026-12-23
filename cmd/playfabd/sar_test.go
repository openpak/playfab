package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

func newSARTestServer(t *testing.T, rewardsURL string) *server {
	t.Helper()
	fixed := time.Date(2026, 12, 23, 14, 30, 0, 0, time.UTC)
	s := &server{
		now:    func() time.Time { return fixed },
		titles: defaultTitles(),
		verifySession: func(token, title string, _ time.Time) (credential, error) {
			if token == "good-sar" && title == superAnimalRoyaleTitle {
				return credential{
					Subject:    "PFSAR1",
					EntityID:   "ENTSAR1",
					TitleID:    title,
					AccountID:  "acc-sar-1",
					BaasUserID: "baas-1",
					PID:        1800000004,
				}, nil
			}
			if token == "good-grounded" && title == groundedTitle {
				return credential{
					Subject:    "PFGRD1",
					EntityID:   "ENTGRD1",
					TitleID:    title,
					AccountID:  "acc-grd-1",
					BaasUserID: "baas-2",
					PID:        1800000005,
				}, nil
			}
			return credential{}, errors.New("bad token")
		},
	}
	if rewardsURL != "" {
		t.Setenv("PLAYFAB_REWARDS_TITLES", "D36D=super-animal-royale:ST")
		t.Setenv("REWARDS_EVENTS_URL", rewardsURL)
		t.Setenv("REWARDS_EVENTS_KEY", "secret-key")
		s.rewards = rewardsFromEnv()
	}
	return s
}

func TestSARClientEndpoints(t *testing.T) {
	fr, rSrv := newFakeRewards(t)
	s := newSARTestServer(t, rSrv.URL)
	authz := map[string]string{"X-Authorization": "good-sar"}
	authn := map[string]string{"X-Authentication": "good-sar"}

	// Unauthenticated requests are rejected with 401 across all authenticated routes.
	for _, ep := range []string{
		"/Client/GetPlayerCombinedInfo",
		"/Client/GetPlayerStatistics",
		"/Client/UpdatePlayerStatistics",
		"/Client/GetAccountInfo",
		"/Client/GetTime",
		"/Client/ConsumeItem",
		"/Client/PayForPurchase",
		"/Client/WriteTitleEvent",
		"/Client/AddUsernamePassword",
	} {
		if w := callHost(s, superAnimalRoyaleHost, ep, `{}`, nil); w.Code != 401 {
			t.Fatalf("%s unauthenticated = %d, want 401", ep, w.Code)
		}
	}

	// /Client/GetTime returns UTC millisecond ISO-8601 timestamp (accepts X-Authorization and empty body).
	w := callHost(s, superAnimalRoyaleHost, "/Client/GetTime", "", authz)
	if w.Code != 200 {
		t.Fatalf("GetTime = %d %s", w.Code, w.Body)
	}
	var timeResp struct {
		Code   int    `json:"code"`
		Status string `json:"status"`
		Data   struct {
			Time string `json:"Time"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &timeResp); err != nil || timeResp.Data.Time != "2026-12-23T14:30:00.000Z" {
		t.Fatalf("unexpected GetTime response: %s", w.Body)
	}

	// /Client/WriteTitleEvent returns an EventId without logging body contents.
	var logs bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(prevOut) })
	w = callHost(s, superAnimalRoyaleHost, "/Client/WriteTitleEvent", `{"EventName":"menu_open","Body":{"secret_field":"do-not-log"}}`, authz)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"EventId"`) {
		t.Fatalf("WriteTitleEvent = %d %s", w.Code, w.Body)
	}
	if strings.Contains(logs.String(), "do-not-log") {
		t.Fatalf("WriteTitleEvent leaked request payload into logs")
	}

	// /Client/UpdatePlayerStatistics + /Client/GetPlayerStatistics round trip and filtering.
	if w := callHost(s, superAnimalRoyaleHost, "/Client/UpdatePlayerStatistics", `{"Statistics":[]}`, authz); w.Code != 400 {
		t.Fatalf("empty UpdatePlayerStatistics = %d, want 400", w.Code)
	}
	w = callHost(s, superAnimalRoyaleHost, "/Client/UpdatePlayerStatistics",
		`{"Statistics":[{"StatisticName":"Kills","Value":42,"Version":1},{"StatisticName":"Wins","Value":7}]}`, authz)
	if w.Code != 200 {
		t.Fatalf("UpdatePlayerStatistics = %d %s", w.Code, w.Body)
	}
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerStatistics", `{}`, authn)
	if w.Code != 200 {
		t.Fatalf("GetPlayerStatistics = %d %s", w.Code, w.Body)
	}
	var statsResp struct {
		Data struct {
			Statistics []playerStat `json:"Statistics"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &statsResp); err != nil || len(statsResp.Data.Statistics) != 2 {
		t.Fatalf("unexpected GetPlayerStatistics: %s", w.Body)
	}
	if statsResp.Data.Statistics[0].StatisticName != "Kills" || statsResp.Data.Statistics[0].Value != 42 || statsResp.Data.Statistics[0].Version != 1 {
		t.Fatalf("unexpected Kills stat: %+v", statsResp.Data.Statistics[0])
	}
	// Filter by StatisticNames.
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerStatistics", `{"StatisticNames":["Wins"]}`, authz)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &statsResp) != nil || len(statsResp.Data.Statistics) != 1 || statsResp.Data.Statistics[0].StatisticName != "Wins" {
		t.Fatalf("filtered GetPlayerStatistics failed: %d %s", w.Code, w.Body)
	}
	// Filter by StatisticNameVersions (mismatch vs match).
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerStatistics", `{"StatisticNameVersions":[{"StatisticName":"Kills","Version":99}]}`, authz)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &statsResp) != nil || len(statsResp.Data.Statistics) != 0 {
		t.Fatalf("version-filtered mismatch failed: %d %s", w.Code, w.Body)
	}
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerStatistics", `{"StatisticNameVersions":[{"StatisticName":"Kills","Version":1}]}`, authz)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &statsResp) != nil || len(statsResp.Data.Statistics) != 1 {
		t.Fatalf("version-filtered match failed: %d %s", w.Code, w.Body)
	}

	// /Client/GetAccountInfo returns local AccountInfo with PrivateInfo for self.
	s.roomStore().setDisplayName(superAnimalRoyaleTitle, "PFSAR1", "SuperFox")
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetAccountInfo", `{}`, authz)
	if w.Code != 200 {
		t.Fatalf("GetAccountInfo = %d %s", w.Code, w.Body)
	}
	var acctResp struct {
		Data struct {
			AccountInfo map[string]any `json:"AccountInfo"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &acctResp); err != nil {
		t.Fatalf("decode GetAccountInfo: %v", err)
	}
	if acctResp.Data.AccountInfo["PlayFabId"] != "PFSAR1" {
		t.Fatalf("unexpected AccountInfo.PlayFabId: %+v", acctResp.Data.AccountInfo)
	}
	titleInfo, _ := acctResp.Data.AccountInfo["TitleInfo"].(map[string]any)
	if titleInfo["DisplayName"] != "SuperFox" {
		t.Fatalf("unexpected AccountInfo.TitleInfo: %+v", titleInfo)
	}
	if _, ok := acctResp.Data.AccountInfo["PrivateInfo"].(map[string]any); !ok {
		t.Fatalf("expected PrivateInfo on self GetAccountInfo: %+v", acctResp.Data.AccountInfo)
	}
	// Lookup by email/username returns AccountNotFound (no identity directory in playfabd).
	if w := callHost(s, superAnimalRoyaleHost, "/Client/GetAccountInfo", `{"Email":"fox@example.com"}`, authz); w.Code != 400 || !strings.Contains(w.Body.String(), `"AccountNotFound"`) {
		t.Fatalf("GetAccountInfo(Email) = %d %s, want 400 AccountNotFound", w.Code, w.Body)
	}

	// /Client/GetPlayerCombinedInfo returns AccountInfo, PlayerProfile, PlayerStatistics, TitleData, Rewards Inventory + VC.
	combBody := `{"InfoRequestParameters":{"GetUserAccountInfo":true,"GetPlayerProfile":true,"GetPlayerStatistics":true,"GetTitleData":true,"GetUserData":true,"GetUserReadOnlyData":true,"GetUserInventory":true,"GetUserVirtualCurrency":true,"ProfileConstraints":{"ShowDisplayName":true,"ShowCreated":true}}}`
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerCombinedInfo", combBody, authz)
	if w.Code != 200 {
		t.Fatalf("GetPlayerCombinedInfo = %d %s", w.Code, w.Body)
	}
	var combResp struct {
		Data struct {
			PlayFabID         string         `json:"PlayFabId"`
			InfoResultPayload map[string]any `json:"InfoResultPayload"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &combResp); err != nil {
		t.Fatalf("decode GetPlayerCombinedInfo: %v", err)
	}
	if combResp.Data.PlayFabID != "PFSAR1" {
		t.Fatalf("combined PlayFabId = %q, want PFSAR1", combResp.Data.PlayFabID)
	}
	payload := combResp.Data.InfoResultPayload
	if profile, _ := payload["PlayerProfile"].(map[string]any); profile["DisplayName"] != "SuperFox" {
		t.Fatalf("combined PlayerProfile = %+v", profile)
	}
	if stats, _ := payload["PlayerStatistics"].([]any); len(stats) != 2 {
		t.Fatalf("combined PlayerStatistics len = %d, want 2: %+v", len(stats), stats)
	}
	if vc, _ := payload["UserVirtualCurrency"].(map[string]any); vc["ST"] != float64(500) {
		t.Fatalf("combined UserVirtualCurrency = %+v, want ST=500", vc)
	}
	if inv, _ := payload["UserInventory"].([]any); len(inv) != 2 {
		t.Fatalf("combined UserInventory = %+v, want 2 items", inv)
	}

	// Rewards outage fails open on GetPlayerCombinedInfo (still 200 with empty inventory/VC).
	fr.mu.Lock()
	fr.down = true
	fr.mu.Unlock()
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerCombinedInfo", combBody, authz)
	if w.Code != 200 {
		t.Fatalf("GetPlayerCombinedInfo during rewards outage = %d %s", w.Code, w.Body)
	}

	// /Client/ConsumeItem validates params and returns RemainingUses: 0.
	if w := callHost(s, superAnimalRoyaleHost, "/Client/ConsumeItem", `{"ItemInstanceId":"","ConsumeCount":1}`, authz); w.Code != 400 {
		t.Fatalf("ConsumeItem empty id = %d, want 400", w.Code)
	}
	if w := callHost(s, superAnimalRoyaleHost, "/Client/ConsumeItem", `{"ItemInstanceId":"warn-1","ConsumeCount":0}`, authz); w.Code != 400 {
		t.Fatalf("ConsumeItem zero count = %d, want 400", w.Code)
	}
	w = callHost(s, superAnimalRoyaleHost, "/Client/ConsumeItem", `{"ItemInstanceId":"warn-1","ConsumeCount":1}`, authz)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ItemInstanceId":"warn-1"`) || !strings.Contains(w.Body.String(), `"RemainingUses":0`) {
		t.Fatalf("ConsumeItem = %d %s", w.Code, w.Body)
	}

	// /Client/PayForPurchase rejects missing OrderId with 400 InvalidParams and unknown order with 400 PurchaseDoesNotExist (1054).
	if w := callHost(s, superAnimalRoyaleHost, "/Client/PayForPurchase", `{"OrderId":""}`, authz); w.Code != 400 || !strings.Contains(w.Body.String(), `"InvalidParams"`) {
		t.Fatalf("PayForPurchase empty order = %d %s", w.Code, w.Body)
	}
	if w := callHost(s, superAnimalRoyaleHost, "/Client/PayForPurchase", `{"OrderId":"ord-1","ProviderName":"Steam","Currency":"RM"}`, authz); w.Code != 400 || !strings.Contains(w.Body.String(), `"PurchaseDoesNotExist"`) || !strings.Contains(w.Body.String(), `1054`) {
		t.Fatalf("PayForPurchase unknown order = %d %s", w.Code, w.Body)
	}

	// Email/username auth routes validate TitleId, never log secrets, and return clean 503 ServiceUnavailable.
	logs.Reset()
	for _, ep := range []string{
		"/Client/RegisterPlayFabUser",
		"/Client/LoginWithEmailAddress",
		"/Client/LoginWithPlayFab",
		"/Client/SendAccountRecoveryEmail",
	} {
		if w := callHost(s, superAnimalRoyaleHost, ep, `{"TitleId":"WRONG","Email":"secret@example.com","Password":"super-secret-password"}`, nil); w.Code != 400 || !strings.Contains(w.Body.String(), `"InvalidTitleId"`) {
			t.Fatalf("%s wrong TitleId = %d %s", ep, w.Code, w.Body)
		}
		if w := callHost(s, superAnimalRoyaleHost, ep, `{"TitleId":"D36D","Email":"secret@example.com","Password":"super-secret-password"}`, nil); w.Code != 503 || !strings.Contains(w.Body.String(), `"ServiceUnavailable"`) {
			t.Fatalf("%s disabled = %d %s", ep, w.Code, w.Body)
		}
	}
	if w := callHost(s, superAnimalRoyaleHost, "/Client/AddUsernamePassword", `{"Username":"fox","Email":"secret@example.com","Password":"super-secret-password"}`, authz); w.Code != 503 || !strings.Contains(w.Body.String(), `"ServiceUnavailable"`) {
		t.Fatalf("AddUsernamePassword disabled = %d %s", w.Code, w.Body)
	}
	for _, leak := range []string{"secret@example.com", "super-secret-password"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("email auth handler leaked %q into logs", leak)
		}
	}
}

func TestSARCloudScriptAll14Functions(t *testing.T) {
	s := newSARTestServer(t, "")
	sarHdr := map[string]string{"X-Authorization": "good-sar"}
	grdHdr := map[string]string{"X-Authorization": "good-grounded"}

	execCS := func(host string, hdr map[string]string, fn string, params map[string]any) (int, any, string) {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"FunctionName":      fn,
			"FunctionParameter": params,
		})
		w := callHost(s, host, "/Client/ExecuteCloudScript", string(reqBody), hdr)
		var resp struct {
			Data struct {
				FunctionName   string `json:"FunctionName"`
				FunctionResult any    `json:"FunctionResult"`
			} `json:"data"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		return w.Code, resp.Data.FunctionResult, w.Body.String()
	}

	// 1. getItemStore (both StoreCoinsInfo1.9.2 and StoreTicketsInfo1.9.2) returns JSON string with expected schema.
	for _, storeKey := range []string{"StoreCoinsInfo1.9.2", "StoreTicketsInfo1.9.2"} {
		code, res, raw := execCS(superAnimalRoyaleHost, sarHdr, "getItemStore", map[string]any{"storeKey": storeKey})
		if code != 200 {
			t.Fatalf("getItemStore(%s) = %d %s", storeKey, code, raw)
		}
		str, ok := res.(string)
		if !ok || strings.HasPrefix(str, "Error:") {
			t.Fatalf("getItemStore(%s) FunctionResult = %#v", storeKey, res)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(str), &parsed); err != nil {
			t.Fatalf("getItemStore(%s) FunctionResult not JSON: %v (%q)", storeKey, err, str)
		}
		for _, k := range []string{"endDateFeatured", "endDateDaily", "featuredItems", "dailyItems", "simplePricing", "pricing"} {
			if _, exists := parsed[k]; !exists {
				t.Fatalf("getItemStore(%s) missing key %q in %v", storeKey, k, parsed)
			}
		}
	}

	// 2-14. Remaining 13 SAR CloudScript functions.
	cases := []struct {
		fn       string
		params   map[string]any
		wantSub  string
		wantNull bool
	}{
		{"purchaseFromItemStore4", map[string]any{"storeKey": "StoreCoinsInfo1.9.2", "buyItem": "hat_1", "type": "daily", "entityToken": "tok"}, "Error: store is missing requested item.", false},
		{"attemptClaimMilestoneReward", map[string]any{"listKey": "Milestones_1.9.1", "key": "wins_1"}, "Success", false},
		{"attemptClaimMilestoneReward", map[string]any{"listKey": "Milestones_1.9.1"}, "Error:", false},
		{"attemptClaimAllMilestoneRewards", map[string]any{"listKey": "Milestones_1.9.1"}, "Success", false},
		{"attemptPurchaseAnimalPassOrArchiveS10", map[string]any{"passID": "BP_S10.0", "entityToken": "tok"}, "Error:", false},
		{"attemptPurchaseAnimalPassTierWithClaim", map[string]any{"passID": "BP_S10.0", "tier": 5, "entityToken": "tok"}, "Error:", false},
		{"attemptActivateAnimalPassArchive", map[string]any{"passID": "BP_S5.0", "entityToken": "tok"}, "Success:activate", false},
		{"attemptActivateAnimalPassArchive", map[string]any{"passID": "", "entityToken": "tok"}, "Success:deactivate", false},
		{"claimAllTiersAnimalPass", map[string]any{"passID": "BP_S10.0", "entityToken": "tok"}, "Success", false},
		{"attemptRefreshDailiesAndWeeklies6", map[string]any{"entityToken": "tok"}, "Success", false},
		{"attemptUnlockAnimal", map[string]any{"animalId": "fox_red"}, "Success", false},
		{"attemptUnlockAnimal", map[string]any{}, "", true},
		{"attemptUseMagnet", map[string]any{"dna": "dna_fox"}, "Success", false},
		{"attemptUseMagnet", map[string]any{}, "Error:", false},
		{"attemptRedeemCouponCode", map[string]any{"theCode": "TESTCODE"}, "Error redeeming code:", false},
		{"reportPlayerPostMatch", map[string]any{"targetId": "PF999", "targetName": "Griefer", "reason": "cheating", "matchId": "m-1", "myName": "Fox"}, "Success", false},
		{"onConsoleUnlink", nil, "Success", false},
	}

	for _, tc := range cases {
		code, res, raw := execCS(superAnimalRoyaleHost, sarHdr, tc.fn, tc.params)
		if code != 200 {
			t.Fatalf("%s = %d %s", tc.fn, code, raw)
		}
		if tc.wantNull {
			if res != nil {
				t.Fatalf("%s FunctionResult = %#v, want nil", tc.fn, res)
			}
			continue
		}
		str, ok := res.(string)
		if !ok || !strings.Contains(str, tc.wantSub) {
			t.Fatalf("%s FunctionResult = %#v, want substring %q", tc.fn, res, tc.wantSub)
		}
	}

	// Unknown function on D36D still returns 400 CloudScriptNotFound.
	if code, _, raw := execCS(superAnimalRoyaleHost, sarHdr, "unknownSarFunction", nil); code != 400 || !strings.Contains(raw, `"CloudScriptNotFound"`) {
		t.Fatalf("unknown SAR function = %d %s, want 400 CloudScriptNotFound", code, raw)
	}

	// Cross-title isolation: SAR CloudScript functions are NOT exposed on Grounded (DB8C6).
	if code, _, raw := execCS(groundedHost, grdHdr, "getItemStore", map[string]any{"storeKey": "StoreCoinsInfo1.9.2"}); code != 400 || !strings.Contains(raw, `"CloudScriptNotFound"`) {
		t.Fatalf("SAR CloudScript leaked onto Grounded host: %d %s", code, raw)
	}
}

func TestSARConcurrentStatsAndCloudScript(t *testing.T) {
	s := newSARTestServer(t, "")
	hdr := map[string]string{"X-Authorization": "good-sar"}

	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if w := callHost(s, superAnimalRoyaleHost, "/Client/UpdatePlayerStatistics", `{"Statistics":[{"StatisticName":"Kills","Value":10}]}`, hdr); w.Code != 200 {
				t.Errorf("worker %d UpdatePlayerStatistics = %d", n, w.Code)
			}
			if w := callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerStatistics", `{}`, hdr); w.Code != 200 {
				t.Errorf("worker %d GetPlayerStatistics = %d", n, w.Code)
			}
			if w := callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerCombinedInfo", `{"InfoRequestParameters":{"GetPlayerStatistics":true,"GetUserAccountInfo":true}}`, hdr); w.Code != 200 {
				t.Errorf("worker %d GetPlayerCombinedInfo = %d", n, w.Code)
			}
			if w := callHost(s, superAnimalRoyaleHost, "/Client/ExecuteCloudScript", `{"FunctionName":"getItemStore","FunctionParameter":{"storeKey":"StoreCoinsInfo1.9.2"}}`, hdr); w.Code != 200 {
				t.Errorf("worker %d ExecuteCloudScript = %d", n, w.Code)
			}
		}(i)
	}
	wg.Wait()
}

func TestSuperAnimalRoyaleEndToEnd(t *testing.T) {
	s, _, _ := testServiceWithApp(t, superAnimalRoyaleApplication)

	// 1. LoginWithNintendoServiceAccount on d36d.playfabapi.com
	w := callHost(s, superAnimalRoyaleHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"D36D","IdentityToken":"proven-nintendo-token","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true,"GetPlayerStatistics":true}}`, nil)
	login := loginData(t, w)
	hdr := map[string]string{"X-Authorization": login.SessionTicket}

	// 2. Write user data and stats; confirm GetUserData does not leak internal "stat:" keys.
	if w := callHost(s, superAnimalRoyaleHost, "/Client/UpdateUserData", `{"Data":{"loadout":"fox"},"Permission":"Private"}`, hdr); w.Code != 200 {
		t.Fatalf("UpdateUserData = %d %s", w.Code, w.Body)
	}
	if w := callHost(s, superAnimalRoyaleHost, "/Client/UpdatePlayerStatistics", `{"Statistics":[{"StatisticName":"Kills","Value":15}]}`, hdr); w.Code != 200 {
		t.Fatalf("UpdatePlayerStatistics = %d %s", w.Code, w.Body)
	}
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetUserData", `{}`, hdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"loadout"`) || strings.Contains(w.Body.String(), `"stat:Kills"`) {
		t.Fatalf("GetUserData leaked internal stat key or missed loadout: %d %s", w.Code, w.Body)
	}

	// 3. GetPlayerCombinedInfo returns persisted UserData, PlayerStatistics, and NintendoSwitchAccountInfo.
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetPlayerCombinedInfo",
		`{"InfoRequestParameters":{"GetUserAccountInfo":true,"GetUserData":true,"GetPlayerStatistics":true,"GetPlayerProfile":true}}`, hdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"NintendoSwitchAccountInfo"`) || !strings.Contains(w.Body.String(), `"loadout"`) || !strings.Contains(w.Body.String(), `"StatisticName":"Kills"`) {
		t.Fatalf("GetPlayerCombinedInfo = %d %s", w.Code, w.Body)
	}

	// 4. GetAccountInfo includes NintendoSwitchAccountInfo.
	w = callHost(s, superAnimalRoyaleHost, "/Client/GetAccountInfo", `{}`, hdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"NintendoSwitchAccountInfo"`) {
		t.Fatalf("GetAccountInfo = %d %s", w.Code, w.Body)
	}

	// 5. SAR CloudScript getItemStore succeeds on live DB-backed server.
	w = callHost(s, superAnimalRoyaleHost, "/Client/ExecuteCloudScript",
		`{"FunctionName":"getItemStore","FunctionParameter":{"storeKey":"StoreCoinsInfo1.9.2"}}`, hdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `endDateDaily`) {
		t.Fatalf("ExecuteCloudScript(getItemStore) = %d %s", w.Code, w.Body)
	}
}
