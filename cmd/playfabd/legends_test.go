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
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"Type":"master_player_account"`) || !strings.Contains(w.Body.String(), `.000Z"`) {
		t.Fatalf("GetEntityToken master_player_account failed: %d %s", w.Code, w.Body.String())
	}

	// 3. LoginWithXbox on 1401d.playfabapi.com
	w = callHost(s, legendsHost, "/Client/LoginWithXbox",
		`{"TitleId":"1401D","XboxToken":"XBL3.0 x=uhs1;legends-token","CreateAccount":true}`, nil)
	xblLogin := loginData(t, w)
	if xblLogin.EntityToken.EntityToken == "" {
		t.Fatalf("empty XBL login entity token: %+v", xblLogin)
	}
	w = callHost(s, legendsHost, "/Authentication/GetEntityToken",
		`{"Entity":{"Id":"`+xblLogin.PlayFabID+`","Type":"master_player_account"}}`,
		map[string]string{"X-Authentication": xblLogin.SessionTicket})
	if w.Code != 200 {
		t.Fatalf("GetEntityToken after LoginWithXbox failed: %d %s", w.Code, w.Body.String())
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

	// 5. transferDeviceAccountToXBLAccount, UnlinkNintendoServiceAccount, LinkNintendoServiceAccount, AttributeInstall, GetTelemetryIngestionConfig
	xblHdr := map[string]string{"X-Authorization": xblLogin.SessionTicket}
	if w := callHost(s, legendsHost, "/Client/ExecuteCloudScript",
		`{"FunctionName":"transferDeviceAccountToXBLAccount","FunctionParameter":{}}`, xblHdr); w.Code != 200 || !strings.Contains(w.Body.String(), `"success":true`) {
		t.Fatalf("ExecuteCloudScript transferDeviceAccountToXBLAccount failed: %d %s", w.Code, w.Body.String())
	}
	if w := callHost(s, legendsHost, "/Client/UnlinkNintendoServiceAccount", ``, xblHdr); w.Code != 200 {
		t.Fatalf("UnlinkNintendoServiceAccount (empty body) failed: %d %s", w.Code, w.Body.String())
	}
	if w := callHost(s, legendsHost, "/Client/LinkNintendoServiceAccount",
		`{"IdentityToken":"proven-nintendo-token","ForceLink":true}`, xblHdr); w.Code != 200 {
		t.Fatalf("LinkNintendoServiceAccount failed: %d %s", w.Code, w.Body.String())
	}
	if w := callHost(s, legendsHost, "/Client/AttributeInstall", ``, xblHdr); w.Code != 200 {
		t.Fatalf("AttributeInstall failed: %d %s", w.Code, w.Body.String())
	}
	if w := callHost(s, legendsHost, "/Event/GetTelemetryIngestionConfig", ``, nil); w.Code != 200 {
		t.Fatalf("GetTelemetryIngestionConfig failed: %d %s", w.Code, w.Body.String())
	}

	// 6. Entity Data API (/Object/SetObjects and /Object/GetObjects)
	entHdr := map[string]string{"X-EntityToken": xblLogin.EntityToken.EntityToken}
	if w := callHost(s, legendsHost, "/Object/SetObjects",
		`{"Entity":{"Id":"`+xblLogin.EntityToken.Entity.ID+`","Type":"title_player_account"},"Objects":[{"ObjectName":"prefs","DataObject":{"banner":"gold"}}]}`, entHdr); w.Code != 200 {
		t.Fatalf("SetObjects failed: %d %s", w.Code, w.Body.String())
	}
	if w := callHost(s, legendsHost, "/Object/GetObjects",
		`{"Entity":{"Id":"`+xblLogin.EntityToken.Entity.ID+`","Type":"title_player_account"},"EscapeObject":false}`, entHdr); w.Code != 200 || !strings.Contains(w.Body.String(), `"banner":"gold"`) {
		t.Fatalf("GetObjects failed: %d %s", w.Code, w.Body.String())
	}
}
