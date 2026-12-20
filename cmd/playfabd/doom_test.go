package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestDoomRoomcodeStoreAndDefaultTitle(t *testing.T) {
	titles := defaultTitles()
	cfg, ok := titles[doomHost]
	if !ok || cfg.Title != "A0C71" || cfg.Application != doomApplication {
		t.Fatalf("defaultTitles[%q] = %+v (ok=%v), want A0C71 / %s", doomHost, cfg, ok, doomApplication)
	}
	if got := partySessionMetrics[doomTitle]; got != "game_sessions.doom-plus-doom-ii" {
		t.Fatalf("partySessionMetrics[%s] = %q, want game_sessions.doom-plus-doom-ii", doomTitle, got)
	}
	rs := newRoomcodeStore()
	now := time.Date(2026, 12, 20, 19, 0, 0, 0, time.UTC)
	code := rs.put("A0C71", "d00m", "conn-1", now)
	if code != "D00M" {
		t.Fatalf("put normalized code = %q, want D00M", code)
	}
	if got, ok := rs.get("A0C71", "d00m"); !ok || got != "conn-1" {
		t.Fatalf("get(d00m) = %q, %v", got, ok)
	}
	gen := rs.put("A0C71", "", "conn-2", now)
	if len(gen) != 4 {
		t.Fatalf("generated code = %q, want len 4", gen)
	}
	if got, ok := rs.get("A0C71", gen); !ok || got != "conn-2" {
		t.Fatalf("get(%s) = %q, %v", gen, got, ok)
	}
	rs.del("A0C71", "D00M")
	if _, ok := rs.get("A0C71", "D00M"); ok {
		t.Fatal("expected D00M deleted")
	}
}

func TestDoomLoginRoomcodeLobbyAndPartyRewards(t *testing.T) {
	s, _, _ := testServiceWithApp(t, doomApplication)

	if got := partySessionMetrics[doomTitle]; got != "game_sessions.doom-plus-doom-ii" {
		t.Fatalf("partySessionMetrics[%s] = %q, want game_sessions.doom-plus-doom-ii", doomTitle, got)
	}

	// 1. LoginWithNintendoServiceAccount on a0c71.playfabapi.com
	w := callHost(s, doomHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"A0C71","IdentityToken":"proven-nintendo-token","CreateAccount":true}`, nil)
	login := loginData(t, w)
	if login.PlayFabID == "" || login.SessionTicket == "" || login.EntityToken.EntityToken == "" {
		t.Fatalf("incomplete DOOM login response: %+v", login)
	}
	entHdr := map[string]string{"X-EntityToken": login.EntityToken.EntityToken}
	sesHdr := map[string]string{"X-Authentication": login.SessionTicket}

	// 1b. GetTitleData returns CuratedCollectionID for DOOM + DOOM II Mods
	w = callHost(s, doomHost, "/Client/GetTitleData", `{"Keys":["CuratedCollectionID"]}`, sesHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"CuratedCollectionID":"featured"`) {
		t.Fatalf("GetTitleData CuratedCollectionID failed: %d %s", w.Code, w.Body.String())
	}

	// 2. CreateLobby
	w = callHost(s, doomHost, "/Lobby/CreateLobby",
		`{"AccessPolicy":"Public","MaxPlayers":16,"Owner":{"Id":"`+login.EntityToken.Entity.ID+`","Type":"title_player_account"},"LobbyData":{"kMaxPlayers":"16"},"SearchData":{"string_key2":"doom"}}`,
		entHdr)
	if w.Code != 200 {
		t.Fatalf("CreateLobby: %d %s", w.Code, w.Body.String())
	}
	var created struct {
		Data struct {
			LobbyID          string `json:"LobbyId"`
			ConnectionString string `json:"ConnectionString"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.Data.ConnectionString == "" {
		t.Fatalf("unexpected CreateLobby response: %s", w.Body.String())
	}

	// 3. PushRoomcodeItem via /CloudScript/ExecuteFunction (returns plain string roomcode)
	pushBody := `{"FunctionName":"PushRoomcodeItem","FunctionParameter":{"roomcode":"d00m","connectionString":"` + created.Data.ConnectionString + `"}}`
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction", pushBody, entHdr)
	if w.Code != 200 {
		t.Fatalf("PushRoomcodeItem: %d %s", w.Code, w.Body.String())
	}
	var pushResp struct {
		Data struct {
			FunctionName   string `json:"FunctionName"`
			FunctionResult string `json:"FunctionResult"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pushResp); err != nil || pushResp.Data.FunctionResult != "D00M" {
		t.Fatalf("unexpected PushRoomcodeItem response: %s", w.Body.String())
	}

	// 4. GetRoomcode returns the ConnectionString
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"GetRoomcode","FunctionParameter":{"roomcode":"d00m"}}`, entHdr)
	if w.Code != 200 {
		t.Fatalf("GetRoomcode: %d %s", w.Code, w.Body.String())
	}
	var getResp struct {
		Data struct {
			FunctionResult string `json:"FunctionResult"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &getResp); err != nil || getResp.Data.FunctionResult != created.Data.ConnectionString {
		t.Fatalf("GetRoomcode returned %q, want %q", getResp.Data.FunctionResult, created.Data.ConnectionString)
	}

	// 5. JoinLobby using the connectionString returned by GetRoomcode
	w = callHost(s, doomHost, "/Lobby/JoinLobby",
		`{"ConnectionString":"`+getResp.Data.FunctionResult+`"}`, entHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), created.Data.LobbyID) {
		t.Fatalf("JoinLobby via roomcode failed: %d %s", w.Code, w.Body.String())
	}

	// 6. DeleteRoomcodeItem clears the roomcode
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"DeleteRoomcodeItem","FunctionParameter":{"roomcode":"D00M"}}`, entHdr)
	if w.Code != 200 {
		t.Fatalf("DeleteRoomcodeItem: %d %s", w.Code, w.Body.String())
	}
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"GetRoomcode","FunctionParameter":{"roomcode":"D00M"}}`, entHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"FunctionResult":null`) {
		t.Fatalf("GetRoomcode after delete should return null, got: %d %s", w.Code, w.Body.String())
	}

	// 7. SetFriendTags and ReportPlayer succeed for authenticated sessions
	for _, ep := range []string{"/Client/SetFriendTags", "/Client/ReportPlayer"} {
		w = callHost(s, doomHost, ep, `{}`, sesHdr)
		if w.Code != 200 {
			t.Fatalf("%s failed: %d %s", ep, w.Code, w.Body.String())
		}
	}
}

func TestDoomExecuteFunctionPfRoomCode(t *testing.T) {
	s := &server{
		now:    time.Now,
		titles: defaultTitles(),
		verifySession: func(_, title string, _ time.Time) (credential, error) {
			return credential{Subject: "PF1", EntityID: "ENT1", EntityType: "title_player_account", TitleID: title, AccountID: "acc-1", Audience: entityAudience}, nil
		},
	}
	entHdr := map[string]string{"X-EntityToken": "tok"}
	w := callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"PushRoomcodeItem","FunctionParameter":{"roomcode":"bdf6","connectionString":"conn-abc"}}`, entHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"BDF6"`) {
		t.Fatalf("PushRoomcodeItem: %d %s", w.Code, w.Body.String())
	}
	// DOOM + DOOM II sends pfRoomCode to GetRoomcode and DeleteRoomcodeItem.
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"GetRoomcode","FunctionParameter":{"pfRoomCode":"bdf6"}}`, entHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"conn-abc"`) {
		t.Fatalf("GetRoomcode(pfRoomCode): %d %s", w.Code, w.Body.String())
	}
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"DeleteRoomcodeItem","FunctionParameter":{"pfRoomCode":"BDF6"}}`, entHdr)
	if w.Code != 200 {
		t.Fatalf("DeleteRoomcodeItem(pfRoomCode): %d %s", w.Code, w.Body.String())
	}
	w = callHost(s, doomHost, "/CloudScript/ExecuteFunction",
		`{"FunctionName":"GetRoomcode","FunctionParameter":{"pfRoomCode":"BDF6"}}`, entHdr)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"FunctionResult":null`) {
		t.Fatalf("GetRoomcode after delete: %d %s", w.Code, w.Body.String())
	}
}
