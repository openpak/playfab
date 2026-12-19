package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMinecraftBedrockCustomHostMasterEntityCatalogAndLobby(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)

	// 1. Login via custom host b980a380.minecraft.playfabapi.com.
	loginBody := `{"TitleId":"20CA2","IdentityToken":"tok-mc","CreateAccount":true}`
	rec := callHost(s, minecraftCustomHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if rec.Code != 200 {
		t.Fatalf("custom host login: %d %s", rec.Code, rec.Body.String())
	}
	var lr struct {
		Data loginResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatalf("decode login: %v", err)
	}

	// 2. Request master_player_account entity token (used by Bedrock AuthServiceApi).
	masterReq := `{"Entity":{"Id":"` + lr.Data.PlayFabID + `","Type":"master_player_account"}}`
	rec = callHost(s, minecraftHost, "/Authentication/GetEntityToken", masterReq, map[string]string{
		"X-Authentication": lr.Data.SessionTicket,
	})
	if rec.Code != 200 {
		t.Fatalf("master entity token: %d %s", rec.Code, rec.Body.String())
	}
	var mr struct {
		Data entityResult `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &mr)
	if mr.Data.Entity.Type != "master_player_account" || mr.Data.Entity.ID != lr.Data.PlayFabID {
		t.Fatalf("unexpected master entity: %+v", mr.Data.Entity)
	}

	// 3. Internal /internal/v1/entity/verify accepts master_player_account token.
	vh := s.internalVerifyEntityHandler("secret-key")
	vreq := httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify", bytes.NewBufferString(`{"entity_token":"`+mr.Data.EntityToken+`"}`))
	vreq.Header.Set("X-Internal-Key", "secret-key")
	vrec := httptest.NewRecorder()
	vh.ServeHTTP(vrec, vreq)
	if vrec.Code != 200 {
		t.Fatalf("internal verify: %d %s", vrec.Code, vrec.Body.String())
	}
	var verified map[string]any
	_ = json.Unmarshal(vrec.Body.Bytes(), &verified)
	if verified["title_id"] != "20CA2" || verified["entity_type"] != "master_player_account" {
		t.Fatalf("unexpected verified payload: %v", verified)
	}

	// 4. GetTitlePublicKey, PublisherData, and WritePlayerEvent work.
	rec = callHost(s, minecraftCustomHost, "/Client/GetTitlePublicKey", `{"TitleId":"20CA2"}`, nil)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("RSAPublicKey")) {
		t.Fatalf("GetTitlePublicKey: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Client/UpdateUserPublisherData", `{"Data":{"mc_pref":"1"}}`, map[string]string{
		"X-Authorization": lr.Data.SessionTicket,
	})
	if rec.Code != 200 {
		t.Fatalf("UpdateUserPublisherData: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Client/GetUserPublisherData", `{"Keys":["mc_pref"]}`, map[string]string{
		"X-Authorization": lr.Data.SessionTicket,
	})
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"mc_pref"`)) {
		t.Fatalf("GetUserPublisherData: %d %s", rec.Code, rec.Body.String())
	}

	// 5. PlayFab Multiplayer Lobby SDK create -> find -> get -> update -> leave.
	entHdr := map[string]string{"X-EntityToken": lr.Data.EntityToken.EntityToken}
	rec = callHost(s, minecraftHost, "/Lobby/CreateLobby", `{"AccessPolicy":"Public","MaxPlayers":8,"SearchData":{"string_key1":"Bedrock"}}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("CreateLobby: %d %s", rec.Code, rec.Body.String())
	}
	var cr struct {
		Data struct {
			LobbyID          string `json:"LobbyId"`
			ConnectionString string `json:"ConnectionString"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &cr)
	if cr.Data.LobbyID == "" || cr.Data.ConnectionString == "" {
		t.Fatalf("empty lobby id/conn: %+v", cr.Data)
	}
	rec = callHost(s, minecraftHost, "/Lobby/FindLobbies", `{}`, entHdr)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(cr.Data.LobbyID)) {
		t.Fatalf("FindLobbies: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Lobby/GetLobby", `{"LobbyId":"`+cr.Data.LobbyID+`"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("GetLobby: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Catalog/Search", `{"Count":10}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("Catalog/Search: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Lobby/LeaveLobby", `{"LobbyId":"`+cr.Data.LobbyID+`"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("LeaveLobby: %d %s", rec.Code, rec.Body.String())
	}

	// 6. LoginWithCustomID works for device-scoped Bedrock bootstrap.
	rec = callHost(s, minecraftCustomHost, "/Client/LoginWithCustomID", `{"TitleId":"20CA2","CustomId":"dev-switch-1","CreateAccount":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("LoginWithCustomID: %d %s", rec.Code, rec.Body.String())
	}
}
