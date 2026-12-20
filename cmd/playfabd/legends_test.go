package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMinecraftLegendsLoginAndEntityVerify(t *testing.T) {
	s, _, _ := testServiceWithApp(t, legendsApplication)

	xblMock := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/xsts/verify" || r.Header.Get("X-Internal-Key") != "xbl-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			XboxToken string `json:"xbox_token"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.XboxToken != "XBL3.0 x=uhs1;legends-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(xblIdentity{
			AccountID:    "acc-legends",
			XUID:         "2535412345678902",
			Gamertag:     "LegendsHero",
			TitleID:      "1639060910",
			RelyingParty: "https://playfabapi.com/",
		})
	}))
	defer xblMock.Close()
	s.xbl = newXBLClient(xblMock.URL, "xbl-key")

	// 1. LoginWithNintendoServiceAccount on 1401d.playfabapi.com
	w := callHost(s, legendsHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"1401D","IdentityToken":"proven-nintendo-token","CreateAccount":true}`, nil)
	login := loginData(t, w)
	if login.PlayFabID == "" || login.EntityToken.EntityToken == "" {
		t.Fatalf("empty login response: %+v", login)
	}

	// 2. GetEntityToken for master_player_account (used by Bedrock/Legends auth)
	w = callHost(s, legendsHost, "/Authentication/GetEntityToken",
		`{"Entity":{"Id":"`+login.PlayFabID+`","Type":"master_player_account"}}`,
		map[string]string{"X-EntityToken": login.EntityToken.EntityToken})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Type":"master_player_account"`) {
		t.Fatalf("GetEntityToken master_player_account failed: %d %s", w.Code, w.Body.String())
	}

	// 3. LoginWithXbox on 1401d.playfabapi.com
	w = callHost(s, legendsHost, "/Client/LoginWithXbox",
		`{"TitleId":"1401D","XboxToken":"XBL3.0 x=uhs1;legends-token","CreateAccount":true}`, nil)
	xblLogin := loginData(t, w)
	if xblLogin.EntityToken.EntityToken == "" {
		t.Fatalf("empty XBL login entity token: %+v", xblLogin)
	}

	// 4. Internal /internal/v1/entity/verify used by openpak/minecraft-bedrock
	vh := s.internalVerifyEntityHandler("test-internal-key")
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify",
		strings.NewReader(`{"entity_token":"`+xblLogin.EntityToken.EntityToken+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Key", "test-internal-key")
	rec := httptest.NewRecorder()
	vh.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"account_id":"acc-legends"`) {
		t.Fatalf("internal entity verify failed: %d %s", rec.Code, rec.Body.String())
	}
}
