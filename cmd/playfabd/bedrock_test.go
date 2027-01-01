package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	emit "github.com/openpak/rewards-emit"
)

func TestMinecraftBedrockCustomHostMasterEntityCatalogAndLobby(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)

	// 1. Login via custom host b980a380.minecraft.playfabapi.com.
	loginBody := `{"TitleId":"20CA2","IdentityToken":"proven-nintendo-token","CreateAccount":true}`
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
	entHdr := map[string]string{"X-EntityToken": lr.Data.EntityToken.EntityToken}
	rec = callHost(s, minecraftHost, "/Client/GetUserPublisherData", `{}`, entHdr)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"mc_pref"`)) {
		t.Fatalf("GetUserPublisherData with X-EntityToken: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Client/WritePlayerEvent", `{"EventName":"mc_boot","Body":{}}`, entHdr)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte(`"EventId"`)) {
		t.Fatalf("WritePlayerEvent with X-EntityToken: %d %s", rec.Code, rec.Body.String())
	}

	// 5. PlayFab Multiplayer Lobby SDK create -> find -> get -> update -> leave.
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
	rec = callHost(s, minecraftHost, "/Catalog/Search", `{"Count":true,"Top":10,"Filter":"contentType eq 'PersonaDurable'"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("Catalog/Search boolean Count: %d %s", rec.Code, rec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Lobby/LeaveLobby", `{"LobbyId":"`+cr.Data.LobbyID+`"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("LeaveLobby: %d %s", rec.Code, rec.Body.String())
	}

	// 6. LoginWithCustomID works for device-scoped Bedrock bootstrap and does not fabricate NintendoSwitchAccountInfo.
	rec = callHost(s, minecraftCustomHost, "/Client/LoginWithCustomID", `{"TitleId":"20CA2","CustomId":"dev-switch-1","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true}}`, nil)
	if rec.Code != 200 {
		t.Fatalf("LoginWithCustomID: %d %s", rec.Code, rec.Body.String())
	}
	var customLR struct {
		Data loginResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &customLR); err != nil {
		t.Fatalf("decode custom login: %v", err)
	}
	customAcctInfo, _ := customLR.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	if _, hasNSA := customAcctInfo["NintendoSwitchAccountInfo"]; hasNSA {
		t.Fatalf("LoginWithCustomID must not fabricate NintendoSwitchAccountInfo: %v", customAcctInfo)
	}
	customInfo, _ := customAcctInfo["CustomIdInfo"].(map[string]any)
	if customInfo["CustomId"] != "dev-switch-1" {
		t.Fatalf("LoginWithCustomID missing CustomIdInfo: %v", customAcctInfo)
	}
}

func TestMinecraftBedrockXboxAccountInfoMatchesRealSwitchLink(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)

	xblMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/xsts/verify" || r.Header.Get("X-Internal-Key") != "xbl-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			XboxToken string `json:"xbox_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.XboxToken {
		case "XBL3.0 x=uhs1;unlinked-xbl":
			_ = json.NewEncoder(w).Encode(xblIdentity{
				AccountID: "acct-unlinked",
				XUID:      "2535412345678999",
				Gamertag:  "FreshSteve",
			})
		case "XBL3.0 x=uhs1;linked-xbl":
			// Matches testServiceWithApp default identity AccountID ("acc-4") and BaasUserID ("aaaa").
			_ = json.NewEncoder(w).Encode(xblIdentity{
				AccountID: "acc-4",
				XUID:      "2535412345678901",
				Gamertag:  "LinkedSteve",
			})
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer xblMock.Close()
	s.xbl = newXBLClient(xblMock.URL, "xbl-key")

	// 1. Unlinked Xbox login must NOT return NintendoSwitchAccountInfo (would trigger
	// "Microsoft account already linked to another Nintendo account" on Switch).
	rec := callHost(s, minecraftHost, "/Client/LoginWithXbox",
		`{"TitleId":"20CA2","XboxToken":"XBL3.0 x=uhs1;unlinked-xbl","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true}}`, nil)
	if rec.Code != 200 {
		t.Fatalf("unlinked LoginWithXbox: %d %s", rec.Code, rec.Body.String())
	}
	var unlinked struct {
		Data loginResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &unlinked); err != nil {
		t.Fatalf("decode unlinked login: %v", err)
	}
	acctInfo, _ := unlinked.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	if _, hasNSA := acctInfo["NintendoSwitchAccountInfo"]; hasNSA {
		t.Fatalf("unlinked LoginWithXbox leaked NintendoSwitchAccountInfo: %v", acctInfo)
	}
	xboxInfo, _ := acctInfo["XboxInfo"].(map[string]any)
	if xboxInfo["XboxUserId"] != "2535412345678999" {
		t.Fatalf("unlinked LoginWithXbox missing XboxInfo: %v", acctInfo)
	}

	// Internal entity verify for an unlinked Xbox token must not leak XUID into baas_user_id.
	vh := s.internalVerifyEntityHandler("secret-key")
	vreq := httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify", bytes.NewBufferString(`{"entity_token":"`+unlinked.Data.EntityToken.EntityToken+`"}`))
	vreq.Header.Set("X-Internal-Key", "secret-key")
	vrec := httptest.NewRecorder()
	vh.ServeHTTP(vrec, vreq)
	if vrec.Code != 200 {
		t.Fatalf("internal verify unlinked: %d %s", vrec.Code, vrec.Body.String())
	}
	var verified map[string]any
	_ = json.Unmarshal(vrec.Body.Bytes(), &verified)
	if verified["baas_user_id"] != "" {
		t.Fatalf("unlinked entity verify leaked baas_user_id=%q", verified["baas_user_id"])
	}
	if verified["xuid"] != "2535412345678999" {
		t.Fatalf("unlinked entity verify xuid=%q, want 2535412345678999", verified["xuid"])
	}

	// 2. When the OpenPak account IS linked to a Nintendo Switch Account, LoginWithXbox
	// returns the real NintendoSwitchAccountSubjectId (not the XUID) and internal verify
	// resolves that same real baas_user_id.
	rec = callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"20CA2","IdentityToken":"proven-nintendo-token","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true}}`, nil)
	if rec.Code != 200 {
		t.Fatalf("NSA login: %d %s", rec.Code, rec.Body.String())
	}
	var nsaLogin struct {
		Data loginResult `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &nsaLogin)
	nsaInfo, _ := nsaLogin.Data.InfoResultPayload["AccountInfo"].(map[string]any)["NintendoSwitchAccountInfo"].(map[string]any)
	wantBaas, _ := nsaInfo["NintendoSwitchAccountSubjectId"].(string)
	if wantBaas == "" {
		t.Fatalf("NSA login missing NintendoSwitchAccountSubjectId: %v", nsaLogin.Data.InfoResultPayload)
	}

	rec = callHost(s, minecraftHost, "/Client/LoginWithXbox",
		`{"TitleId":"20ca2","XboxToken":"XBL3.0 x=uhs1;linked-xbl","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true}}`, nil)
	if rec.Code != 200 {
		t.Fatalf("linked LoginWithXbox (lowercase TitleId): %d %s", rec.Code, rec.Body.String())
	}
	var linked struct {
		Data loginResult `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &linked)
	linkedAcctInfo, _ := linked.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	linkedNSA, _ := linkedAcctInfo["NintendoSwitchAccountInfo"].(map[string]any)
	if linkedNSA["NintendoSwitchAccountSubjectId"] != wantBaas {
		t.Fatalf("linked LoginWithXbox NintendoSwitchAccountSubjectId=%q, want %q", linkedNSA["NintendoSwitchAccountSubjectId"], wantBaas)
	}
	linkedXbox, _ := linkedAcctInfo["XboxInfo"].(map[string]any)
	if linkedXbox["XboxUserId"] != "2535412345678901" {
		t.Fatalf("linked LoginWithXbox XboxUserId=%q, want 2535412345678901", linkedXbox["XboxUserId"])
	}

	vreq = httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify", bytes.NewBufferString(`{"entity_token":"`+linked.Data.EntityToken.EntityToken+`"}`))
	vreq.Header.Set("X-Internal-Key", "secret-key")
	vrec = httptest.NewRecorder()
	vh.ServeHTTP(vrec, vreq)
	if vrec.Code != 200 {
		t.Fatalf("internal verify linked: %d %s", vrec.Code, vrec.Body.String())
	}
	verified = map[string]any{}
	_ = json.Unmarshal(vrec.Body.Bytes(), &verified)
	if verified["baas_user_id"] != wantBaas {
		t.Fatalf("linked entity verify baas_user_id=%q, want %q", verified["baas_user_id"], wantBaas)
	}
}

func TestXBLInternalKeyFallbackAndAuthError(t *testing.T) {
	t.Setenv("XBL_INTERNAL_KEY", "")
	t.Setenv("WEBSITE_INTERNAL_KEY", "")
	if got := xblInternalKey("nx-key"); got != "nx-key" {
		t.Fatalf("fallback without XBL/WEBSITE keys = %q, want nx-key", got)
	}
	t.Setenv("WEBSITE_INTERNAL_KEY", "web-key")
	if got := xblInternalKey("nx-key"); got != "web-key" {
		t.Fatalf("fallback with WEBSITE_INTERNAL_KEY = %q, want web-key", got)
	}
	t.Setenv("XBL_INTERNAL_KEY", "xbl-key")
	if got := xblInternalKey("nx-key"); got != "xbl-key" {
		t.Fatalf("explicit XBL_INTERNAL_KEY = %q, want xbl-key", got)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Internal-Key") != "web-key" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
	}))
	defer srv.Close()

	badKeyClient := newXBLClient(srv.URL, "wrong-key")
	if _, err := badKeyClient.verifyXSTS(context.Background(), "XBL3.0 x=u;tok"); !errors.Is(err, errXBLUnavailable) {
		t.Fatalf("mismatched internal key error = %v, want errXBLUnavailable", err)
	}
	goodKeyClient := newXBLClient(srv.URL, "web-key")
	if _, err := goodKeyClient.verifyXSTS(context.Background(), "XBL3.0 x=u;tok"); !errors.Is(err, errXBLInvalid) {
		t.Fatalf("invalid user token error = %v, want errXBLInvalid", err)
	}
}

func TestInternalPlatformLinkUpdatesLoginAccountInfo(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)

	loginBody := `{"TitleId":"20CA2","IdentityToken":"proven-nintendo-token","CreateAccount":true,"InfoRequestParameters":{"GetUserAccountInfo":true,"GetPlayerProfile":true,"ProfileConstraints":{"ShowLinkedAccounts":true}}}`
	// 1. Before linking XboxLive, LoginWithNintendoServiceAccount omits XboxInfo.
	rec := callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if rec.Code != 200 {
		t.Fatalf("initial nsa login: %d %s", rec.Code, rec.Body.String())
	}
	var before struct {
		Data struct {
			EntityToken       entityResult   `json:"EntityToken"`
			InfoResultPayload map[string]any `json:"InfoResultPayload"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &before); err != nil {
		t.Fatalf("decode before: %v", err)
	}
	acctBefore, _ := before.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	if _, hasXbox := acctBefore["XboxInfo"]; hasXbox {
		t.Fatalf("expected no XboxInfo before linking, got %v", acctBefore["XboxInfo"])
	}

	// 2. Reject bad internal key on /internal/v1/platform-link.
	lh := s.internalPlatformLinkHandler("secret-key")
	badReq := httptest.NewRequest(http.MethodPost, "/internal/v1/platform-link", bytes.NewBufferString(`{"title_id":"20ca2","account_id":"acc-1","platform":"XboxLive","platform_user_id":"2535412345678999"}`))
	badReq.Header.Set("X-Internal-Key", "wrong-key")
	badRec := httptest.NewRecorder()
	lh.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnauthorized {
		t.Fatalf("bad key status = %d, want 401", badRec.Code)
	}

	// 3. Link XboxLive via /internal/v1/platform-link (lowercase title_id normalized to 20CA2).
	linkReq := httptest.NewRequest(http.MethodPost, "/internal/v1/platform-link", bytes.NewBufferString(`{"title_id":"20ca2","account_id":"acc-1","platform":"XboxLive","platform_user_id":"2535412345678999","display_name":"BedrockPlayer"}`))
	linkReq.Header.Set("X-Internal-Key", "secret-key")
	linkRec := httptest.NewRecorder()
	lh.ServeHTTP(linkRec, linkReq)
	if linkRec.Code != http.StatusOK {
		t.Fatalf("platform-link status = %d %s", linkRec.Code, linkRec.Body.String())
	}

	// 4. Re-running LoginWithNintendoServiceAccount now includes XboxInfo.XboxUserId.
	rec = callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if rec.Code != 200 {
		t.Fatalf("post-link nsa login: %d %s", rec.Code, rec.Body.String())
	}
	var after struct {
		Data struct {
			EntityToken       entityResult   `json:"EntityToken"`
			InfoResultPayload map[string]any `json:"InfoResultPayload"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &after); err != nil {
		t.Fatalf("decode after: %v", err)
	}
	acctAfter, _ := after.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	xboxInfo, _ := acctAfter["XboxInfo"].(map[string]any)
	if xboxInfo["XboxUserId"] != "2535412345678999" {
		t.Fatalf("post-link XboxInfo = %v, want XboxUserId=2535412345678999", acctAfter["XboxInfo"])
	}

	// 5. /internal/v1/entity/verify now returns the linked XUID too.
	vh := s.internalVerifyEntityHandler("secret-key")
	vreq := httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify", bytes.NewBufferString(`{"entity_token":"`+after.Data.EntityToken.EntityToken+`"}`))
	vreq.Header.Set("X-Internal-Key", "secret-key")
	vrec := httptest.NewRecorder()
	vh.ServeHTTP(vrec, vreq)
	if vrec.Code != 200 {
		t.Fatalf("verify after link: %d %s", vrec.Code, vrec.Body.String())
	}
	var verified map[string]any
	_ = json.Unmarshal(vrec.Body.Bytes(), &verified)
	if verified["xuid"] != "2535412345678999" {
		t.Fatalf("verify xuid = %v, want 2535412345678999", verified["xuid"])
	}

	// 6. Linking the same XUID to a different OpenPak account returns 409.
	conflictReq := httptest.NewRequest(http.MethodPost, "/internal/v1/platform-link", bytes.NewBufferString(`{"title_id":"20CA2","account_id":"acc-other","platform":"XboxLive","platform_user_id":"2535412345678999"}`))
	conflictReq.Header.Set("X-Internal-Key", "secret-key")
	conflictRec := httptest.NewRecorder()
	lh.ServeHTTP(conflictRec, conflictReq)
	if conflictRec.Code != http.StatusConflict {
		t.Fatalf("conflict status = %d, want 409 (%s)", conflictRec.Code, conflictRec.Body.String())
	}

	// 7. Unlinking removes XboxInfo on the next login.
	unlinkReq := httptest.NewRequest(http.MethodPost, "/internal/v1/platform-link", bytes.NewBufferString(`{"title_id":"20CA2","account_id":"acc-1","platform":"XboxLive","unlink":true}`))
	unlinkReq.Header.Set("X-Internal-Key", "secret-key")
	unlinkRec := httptest.NewRecorder()
	lh.ServeHTTP(unlinkRec, unlinkReq)
	if unlinkRec.Code != http.StatusOK {
		t.Fatalf("unlink status = %d %s", unlinkRec.Code, unlinkRec.Body.String())
	}
	rec = callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if rec.Code != 200 {
		t.Fatalf("post-unlink nsa login: %d %s", rec.Code, rec.Body.String())
	}
	var afterUnlink struct {
		Data struct {
			InfoResultPayload map[string]any `json:"InfoResultPayload"`
		} `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &afterUnlink)
	acctUnlinked, _ := afterUnlink.Data.InfoResultPayload["AccountInfo"].(map[string]any)
	if _, hasXbox := acctUnlinked["XboxInfo"]; hasXbox {
		t.Fatalf("expected no XboxInfo after unlink, got %v", acctUnlinked["XboxInfo"])
	}
}

func TestCatalogSearchThirdPartyServers(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)
	s.bedrockServers = parseBedrockFeaturedServers("openpak-survival|OpenPak Survival|mc.openpak.org|19132|Survival Hub,classic=Classic@play.openpak.org:19133")
	if len(s.bedrockServers) != 2 {
		t.Fatalf("parsed servers = %+v, want 2", s.bedrockServers)
	}

	rec := callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"20CA2","IdentityToken":"proven-nintendo-token","CreateAccount":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var lr struct {
		Data loginResult `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &lr)
	entHdr := map[string]string{"X-EntityToken": lr.Data.EntityToken.EntityToken}

	// Filter specifically for 3PServerContent_V1.2 returns both featured servers.
	rec = callHost(s, minecraftHost, "/Catalog/Search",
		`{"Count":true,"Top":20,"Filter":"(contentType eq '3PServerContent_V1.2') and platforms/any(pl: pl eq 'NintendoSwitch')"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("Catalog/Search 3PServerContent_V1.2: %d %s", rec.Code, rec.Body.String())
	}
	var sr struct {
		Data struct {
			Items []struct {
				ID                string         `json:"Id"`
				ContentType       string         `json:"ContentType"`
				DisplayProperties map[string]any `json:"DisplayProperties"`
			} `json:"Items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
		t.Fatalf("decode search: %v", err)
	}
	if len(sr.Data.Items) != 2 || sr.Data.Items[0].ContentType != "3PServerContent_V1.2" {
		t.Fatalf("unexpected 3PServer items: %+v", sr.Data.Items)
	}
	if sr.Data.Items[0].DisplayProperties["url"] != "mc.openpak.org" || sr.Data.Items[0].DisplayProperties["port"] != float64(19132) {
		t.Fatalf("unexpected DisplayProperties: %+v", sr.Data.Items[0].DisplayProperties)
	}

	// Filter for PersonaDurable must not return 3PServerContent_V1.2 entries.
	rec = callHost(s, minecraftHost, "/Catalog/Search",
		`{"Count":true,"Top":20,"Filter":"contentType eq 'PersonaDurable'"}`, entHdr)
	if rec.Code != 200 || bytes.Contains(rec.Body.Bytes(), []byte("3PServerContent_V1.2")) {
		t.Fatalf("PersonaDurable filter leaked servers: %d %s", rec.Code, rec.Body.String())
	}

	// GetPublishedItem resolves the server by its catalog UUID.
	rec = callHost(s, minecraftHost, "/Catalog/GetPublishedItem", `{"Id":"`+sr.Data.Items[0].ID+`"}`, entHdr)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("mc.openpak.org")) {
		t.Fatalf("GetPublishedItem 3PServer: %d %s", rec.Code, rec.Body.String())
	}
}

func TestCatalogSearchBedrockRewardsPersonaDurable(t *testing.T) {
	s, _, _ := testServiceWithApp(t, minecraftApplication)
	rwSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"account": "acc-1",
			"balance": 500,
			"frozen":  false,
			"items": []map[string]any{
				{"game_ref": "openpak-cape-founder", "slot": "persona_capes", "price": 50, "owned": false},
				{"game_ref": "openpak-emote-victory", "slot": "persona_emote", "price": 75, "owned": false},
				{"game_ref": "openpak-skinpack-explorers", "slot": "skin_pack", "price": 150, "owned": true},
			},
		})
	}))
	defer rwSrv.Close()
	s.rewards = map[string]*rewardsTitle{
		"20CA2": {
			currency: "MC",
			wallet: emit.Wallet{
				Profile: emit.Profile{Game: "minecraft", Namespace: "switch", Inventory: true, Shop: true, Redeem: true, Currency: "MC"},
				URL:     rwSrv.URL,
				Key:     "test-key",
			},
		},
	}

	rec := callHost(s, minecraftHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"20CA2","IdentityToken":"proven-nintendo-token","CreateAccount":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("login: %d %s", rec.Code, rec.Body.String())
	}
	var lr struct {
		Data loginResult `json:"data"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &lr)
	entHdr := map[string]string{"X-EntityToken": lr.Data.EntityToken.EntityToken}

	// 1. PersonaDurable filter returns persona_capes & persona_emote (not skin_pack).
	rec = callHost(s, minecraftHost, "/Catalog/Search",
		`{"Count":true,"Top":50,"Filter":"(contentType eq 'PersonaDurable') and (displayProperties/pieceType ne 'persona_emote')"}`, entHdr)
	if rec.Code != 200 {
		t.Fatalf("PersonaDurable search: %d %s", rec.Code, rec.Body.String())
	}
	var sr struct {
		Data struct {
			Items []struct {
				ID                string              `json:"Id"`
				ContentType       string              `json:"ContentType"`
				AlternateIds      []map[string]string `json:"AlternateIds"`
				Images            []map[string]any    `json:"Images"`
				Contents          []map[string]any    `json:"Contents"`
				DisplayProperties map[string]any      `json:"DisplayProperties"`
			} `json:"Items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sr); err != nil {
		t.Fatalf("decode PersonaDurable search: %v", err)
	}
	if len(sr.Data.Items) != 1 {
		t.Fatalf("want 1 cape item (emote excluded, skin_pack excluded), got %+v", sr.Data.Items)
	}
	it := sr.Data.Items[0]
	if it.ContentType != "PersonaDurable" || it.DisplayProperties["pieceType"] != "persona_capes" || it.DisplayProperties["packType"] != "Persona" {
		t.Fatalf("unexpected PersonaDurable item: %+v", it)
	}
	if len(it.Images) != 1 || it.Images[0]["Url"] != "https://cdn.gatherings.franchise.minecraft-services.net/public/openpak/openpak-cape-founder-preview.png" {
		t.Fatalf("unexpected image URL: %+v", it.Images)
	}
	if len(it.Contents) != 1 || it.Contents[0]["Url"] != "https://cdn.gatherings.franchise.minecraft-services.net/public/openpak/openpak-cape-founder.png" {
		t.Fatalf("unexpected content URL: %+v", it.Contents)
	}

	// 2. MarketplaceDurableCatalog_V1.2 filter returns skin_pack.
	rec = callHost(s, minecraftHost, "/Catalog/Search",
		`{"Count":true,"Top":50,"Filter":"contentType eq 'MarketplaceDurableCatalog_V1.2'"}`, entHdr)
	if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("openpak-skinpack-explorers")) || bytes.Contains(rec.Body.Bytes(), []byte("openpak-cape-founder")) {
		t.Fatalf("MarketplaceDurableCatalog_V1.2 search: %d %s", rec.Code, rec.Body.String())
	}

	// 3. GetPublishedItem resolves by both UUID and FriendlyId game_ref.
	for _, id := range []string{it.ID, "openpak-cape-founder"} {
		rec = callHost(s, minecraftHost, "/Catalog/GetPublishedItem", `{"Id":"`+id+`"}`, entHdr)
		if rec.Code != 200 || !bytes.Contains(rec.Body.Bytes(), []byte("persona_capes")) {
			t.Fatalf("GetPublishedItem(%s): %d %s", id, rec.Code, rec.Body.String())
		}
	}
}
