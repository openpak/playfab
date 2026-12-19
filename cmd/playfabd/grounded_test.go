package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"openpak/playfab/internal/party"
)

func TestGameRoomStoreLifecycle(t *testing.T) {
	rooms := newGameRoomStore()
	id := rooms.createRoom(groundedTitle, "PFHOST1", map[string]any{
		"NetworkData":      "base64-descriptor",
		"LeaderRelayId":    "4",
		"SearchHandleId":   "12345",
		"DisplayName":      "Backyard Co-op",
		"SessionType":      "public",
		"MaxPlayers":       4,
		"JoinedMemberList": []any{"PFHOST1"},
		"SessionData":      map[string]any{"searchtag_version": "ver1234"},
	})
	if id == "" {
		t.Fatal("expected generated room ID")
	}

	got := rooms.getUserRooms(groundedTitle, []string{"PFHOST1"})
	if len(got) != 1 || got[0]["RoomId"] != id || got[0]["NetworkData"] != "base64-descriptor" {
		t.Fatalf("unexpected rooms: %+v", got)
	}

	if _, ok := rooms.updateRoom(groundedTitle, "PFHOST1", map[string]any{
		"RoomId":           id,
		"State":            "Closed",
		"JoinedMemberList": []any{"PFHOST1", "PFJOIN2"},
	}); !ok {
		t.Fatal("updateRoom failed")
	}
	got = rooms.getUserRooms(groundedTitle, []string{"PFHOST1"})
	if len(got) != 1 || got[0]["State"] != "Closed" || len(got[0]["JoinedMemberList"].([]any)) != 2 {
		t.Fatalf("updated room mismatch: %+v", got)
	}

	if !rooms.destroyRoom(groundedTitle, "PFHOST1", id) {
		t.Fatal("destroyRoom failed")
	}
	if len(rooms.getUserRooms(groundedTitle, []string{"PFHOST1"})) != 0 {
		t.Fatal("room still present after destroy")
	}
}

func TestGroundedEndToEndFlow(t *testing.T) {
	s, _, _ := testServiceWithApp(t, groundedApplication)

	// Wire mock openpak/xbl internal verify endpoint.
	xblMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/xsts/verify" || r.Header.Get("X-Internal-Key") != "xbl-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			XboxToken string `json:"xbox_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.XboxToken != "XBL3.0 x=uhs1;good-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(xblIdentity{
			AccountID:    "acc-4",
			XUID:         "2535412345678901",
			Gamertag:     "GroundedTester",
			TitleID:      "2105342780",
			RelyingParty: "https://playfabapi.com/",
		})
	}))
	defer xblMock.Close()
	s.xbl = newXBLClient(xblMock.URL, "xbl-key")

	// Start real embedded PlayFab Party DTLS relay.
	relay, err := party.NewRelay(party.Config{
		ListenAddr:    "127.0.0.1:0",
		PublicHost:    "127.0.0.1",
		TokenVerifier: s.verifyEntityForParty,
	})
	if err != nil {
		t.Fatalf("party.NewRelay: %v", err)
	}
	defer relay.Close()
	s.party = relay

	// 1. Login using Grounded's "Token" field (instead of "IdentityToken").
	w := callHost(s, groundedHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"DB8C6","Token":"proven-nintendo-token","CreateAccount":true}`, nil)
	login := loginData(t, w)
	sessionHdr := map[string]string{"X-Authorization": login.SessionTicket}
	entityHdr := map[string]string{"X-EntityToken": login.EntityToken.EntityToken}

	// 2. Post-login step 1: GetPlayerProfile (NintendoSwitchAccount linked).
	w = callHost(s, groundedHost, "/Client/GetPlayerProfile", `{"ProfileConstraints":{"ShowDisplayName":true,"ShowLinkedAccounts":true}}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Platform":"NintendoSwitchAccount"`) {
		t.Fatalf("GetPlayerProfile failed: %d %s", w.Code, w.Body)
	}

	// 3. Post-login step 2: UpdateUserTitleDisplayName.
	w = callHost(s, groundedHost, "/Client/UpdateUserTitleDisplayName", `{"DisplayName":"SwitchRunner"}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"DisplayName":"SwitchRunner"`) {
		t.Fatalf("UpdateUserTitleDisplayName failed: %d %s", w.Code, w.Body)
	}

	// 4. Post-login steps 3 & 4: GetTitleData + GetUserReadOnlyData.
	if w := callHost(s, groundedHost, "/Client/GetTitleData", `{"Keys":["OnlineConstant","Constants","ServiceState"]}`, sessionHdr); w.Code != 200 {
		t.Fatalf("GetTitleData failed: %d %s", w.Code, w.Body)
	}
	if w := callHost(s, groundedHost, "/Client/GetUserReadOnlyData", `{}`, sessionHdr); w.Code != 200 {
		t.Fatalf("GetUserReadOnlyData failed: %d %s", w.Code, w.Body)
	}

	// 5. UserData roundtrip.
	if w := callHost(s, groundedHost, "/Client/UpdateUserData", `{"Data":{"prefs":"v1"},"Permission":"Public"}`, sessionHdr); w.Code != 200 {
		t.Fatalf("UpdateUserData failed: %d %s", w.Code, w.Body)
	}
	if w := callHost(s, groundedHost, "/Client/GetUserData", `{"Keys":["prefs"]}`, sessionHdr); w.Code != 200 || !strings.Contains(w.Body.String(), `"Value":"v1"`) {
		t.Fatalf("GetUserData failed: %d %s", w.Code, w.Body)
	}

	// 6. Crossplay: LinkXboxAccount + verify LinkedAccounts + friend ID lookups.
	if w := callHost(s, groundedHost, "/Client/LinkXboxAccount", `{"XboxToken":"XBL3.0 x=uhs1;bad"}`, sessionHdr); w.Code != 400 {
		t.Fatalf("expected invalid XBL token 400, got %d", w.Code)
	}
	if w := callHost(s, groundedHost, "/Client/LinkXboxAccount", `{"XboxToken":"XBL3.0 x=uhs1;good-token"}`, sessionHdr); w.Code != 200 {
		t.Fatalf("LinkXboxAccount failed: %d %s", w.Code, w.Body)
	}
	w = callHost(s, groundedHost, "/Client/GetPlayerProfile", `{"ProfileConstraints":{"ShowDisplayName":true,"ShowLinkedAccounts":true}}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Platform":"XboxLive"`) || !strings.Contains(w.Body.String(), `"2535412345678901"`) {
		t.Fatalf("linked Xbox account missing from profile: %d %s", w.Code, w.Body)
	}
	w = callHost(s, groundedHost, "/Client/GetPlayFabIDsFromNintendoServiceAccountIds", `{"NintendoAccountIds":["aaaa","missing"]}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), login.PlayFabID) {
		t.Fatalf("NSA ID lookup failed: %d %s", w.Code, w.Body)
	}
	// Verify unpadded hex ("4ec9d9ae62425ec") and decimal uint64 ("354831351477241324") both resolve a 0-padded 16-char NSA ID.
	if err := s.state.upsertPlatformLink("DB8C6", "acct-1", platformNintendoSwitchAccount, "04ec9d9ae62425ec", s.now()); err != nil {
		t.Fatalf("upsert padded NSA: %v", err)
	}
	for _, variant := range []string{"4ec9d9ae62425ec", "04EC9D9AE62425EC", "354831351477241324"} {
		w = callHost(s, groundedHost, "/Client/GetPlayFabIDsFromNintendoServiceAccountIds", `{"NintendoAccountIds":["`+variant+`"]}`, sessionHdr)
		if w.Code != 200 || !strings.Contains(w.Body.String(), login.PlayFabID) {
			t.Fatalf("NSA ID lookup variant %q failed: %d %s", variant, w.Code, w.Body)
		}
	}
	w = callHost(s, groundedHost, "/Client/GetPlayFabIDsFromXboxLiveIDs", `{"XboxLiveAccountIDs":["2535412345678901"],"Sandbox":"RETAIL"}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), login.PlayFabID) {
		t.Fatalf("XBL ID lookup failed: %d %s", w.Code, w.Body)
	}

	// Verify AddFriend + GetFriendsList includes XboxInfo.XboxUserId and Profile.LastLogin for Crossplay friend discovery.
	w = callHost(s, groundedHost, "/Client/AddFriend", `{"FriendPlayFabId":"`+login.PlayFabID+`"}`, sessionHdr)
	if w.Code != 200 {
		t.Fatalf("AddFriend failed: %d %s", w.Code, w.Body)
	}
	w = callHost(s, groundedHost, "/Client/GetFriendsList", `{}`, sessionHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"XboxInfo":{"XboxUserId":"2535412345678901"}`) {
		t.Fatalf("GetFriendsList missing XboxInfo: %d %s", w.Code, w.Body)
	}

	// 7. CloudScript Revision 80: CreateGameRoom (FunctionResult MUST be string!) -> GetUserGameRooms (MUST be array!) -> DestroyGameRoom.
	w = callHost(s, groundedHost, "/Client/ExecuteCloudScript",
		`{"FunctionName":"CreateGameRoom","RevisionSelection":"Specific","SpecificRevision":80,"FunctionParameter":{"NetworkData":"desc123","LeaderRelayId":"4","SearchHandleId":"999","SessionType":"public","MaxPlayers":4}}`,
		sessionHdr)
	if w.Code != 200 {
		t.Fatalf("CreateGameRoom failed: %d %s", w.Code, w.Body)
	}
	var csCreate struct {
		Data struct {
			FunctionResult string `json:"FunctionResult"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &csCreate); err != nil || csCreate.Data.FunctionResult == "" {
		t.Fatalf("CreateGameRoom FunctionResult must be a non-empty JSON string: %s", w.Body)
	}

	w = callHost(s, groundedHost, "/Client/ExecuteCloudScript",
		`{"FunctionName":"GetUserGameRooms","RevisionSelection":"Specific","SpecificRevision":80,"FunctionParameter":{"UserIds":["`+login.PlayFabID+`"]}}`,
		sessionHdr)
	if w.Code != 200 {
		t.Fatalf("GetUserGameRooms failed: %d %s", w.Code, w.Body)
	}
	var csGet struct {
		Data struct {
			FunctionResult []map[string]any `json:"FunctionResult"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &csGet); err != nil || len(csGet.Data.FunctionResult) != 1 || csGet.Data.FunctionResult[0]["RoomId"] != csCreate.Data.FunctionResult {
		t.Fatalf("GetUserGameRooms FunctionResult must be array with created room: %s", w.Body)
	}

	w = callHost(s, groundedHost, "/Client/ExecuteCloudScript",
		`{"FunctionName":"DestroyGameRoom","RevisionSelection":"Specific","SpecificRevision":80,"FunctionParameter":{"RoomId":"`+csCreate.Data.FunctionResult+`"}}`,
		sessionHdr)
	if w.Code != 200 {
		t.Fatalf("DestroyGameRoom failed: %d %s", w.Code, w.Body)
	}

	// 8. POST /Party/RequestParty allocates network on real relay & validates EntityToken.
	cookieEnc := party.EncodeCreationCookie(party.DefaultCreationCookie())
	w = callHost(s, groundedHost, "/Party/RequestParty",
		`{"PartyId":"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee","PreferredRegions":["EastUs"],"SessionCookie":"`+cookieEnc+`","Version":"3.9.0"}`,
		entityHdr)
	if w.Code != 200 {
		t.Fatalf("RequestParty failed: %d %s", w.Code, w.Body)
	}
	var rpResp struct {
		Data party.Allocation `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rpResp); err != nil {
		t.Fatalf("decode RequestParty: %v", err)
	}
	connInfo, err := rpResp.Data.Connection()
	if err != nil {
		t.Fatalf("RequestParty allocation invalid: %v", err)
	}
	if int(connInfo.Port) != relay.Port() || rpResp.Data.DTLSCertificateSHA2Thumbprint != relay.Thumbprint() {
		t.Fatalf("unexpected allocation: %+v", rpResp.Data)
	}
	if err := s.verifyEntityForParty(login.EntityToken.EntityToken, login.EntityToken.Entity.ID); err != nil {
		t.Fatalf("verifyEntityForParty failed: %v", err)
	}

	// 9. Account erasure clears all Grounded tables for this account.
	n, err := s.state.erase(context.Background(), "acc-4")
	if err != nil || n < 3 {
		t.Fatalf("expected erase to delete player + links + userdata, got n=%d err=%v", n, err)
	}
}
