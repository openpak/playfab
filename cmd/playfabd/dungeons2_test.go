package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMinecraftDungeons2LoginQosAndEntityVerify(t *testing.T) {
	s, _, _ := testServiceWithApp(t, dungeons2Application)
	qos, err := openPartyQos("127.0.0.1:0", "145.241.199.19")
	if err != nil {
		t.Fatalf("openPartyQos: %v", err)
	}
	defer qos.conn.Close()
	s.qos = qos

	// 1. Login on 83156.playfabapi.com with Nintendo Service Account (including UE5 double-slash prefix).
	loginBody := `{"TitleId":"83156","IdentityToken":"tok-mcd2","CreateAccount":true}`
	rec := callHost(s, dungeons2Host, "//Client/LoginWithNintendoServiceAccount", loginBody, nil)
	if rec.Code != 200 {
		t.Fatalf("mcd2 login (double slash): %d %s", rec.Code, rec.Body.String())
	}
	var lr struct {
		Data loginResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	if lr.Data.PlayFabID == "" || lr.Data.EntityToken.EntityToken == "" {
		t.Fatalf("missing PlayFabID or EntityToken: %+v", lr.Data)
	}

	// 2. /MultiplayerServer/ListQosServersForTitle returns QosServers list.
	rec = callHost(s, dungeons2Host, "/MultiplayerServer/ListQosServersForTitle", `{}`, map[string]string{
		"X-EntityToken": lr.Data.EntityToken.EntityToken,
	})
	if rec.Code != 200 {
		t.Fatalf("ListQosServersForTitle: %d %s", rec.Code, rec.Body.String())
	}
	var qr struct {
		Data struct {
			QosServers []struct {
				Region    string `json:"Region"`
				ServerUrl string `json:"ServerUrl"`
			} `json:"QosServers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &qr); err != nil {
		t.Fatalf("decode qos: %v", err)
	}
	if len(qr.Data.QosServers) == 0 || qr.Data.QosServers[0].ServerUrl != "145.241.199.19" {
		t.Fatalf("unexpected qos servers: %+v", qr.Data.QosServers)
	}

	// 3. Internal /internal/v1/entity/verify accepts both EntityToken and SessionTicket.
	vh := s.internalVerifyEntityHandler("secret-key")
	for _, tok := range []string{lr.Data.EntityToken.EntityToken, lr.Data.SessionTicket} {
		vreq := httptest.NewRequest(http.MethodPost, "/internal/v1/entity/verify", bytes.NewBufferString(`{"entity_token":"`+tok+`"}`))
		vreq.Header.Set("X-Internal-Key", "secret-key")
		vrec := httptest.NewRecorder()
		vh.ServeHTTP(vrec, vreq)
		if vrec.Code != 200 {
			t.Fatalf("internal verify (%s): %d %s", tok[:5], vrec.Code, vrec.Body.String())
		}
		var verified map[string]any
		_ = json.Unmarshal(vrec.Body.Bytes(), &verified)
		if verified["title_id"] != "83156" {
			t.Fatalf("unexpected title_id: %v", verified)
		}
	}

	// 4. Staging host 511ee.playfabapi.com also works.
	rec = callHost(s, dungeons2StagingHost, "/Client/LoginWithNintendoServiceAccount",
		`{"TitleId":"511EE","IdentityToken":"tok-mcd2-stg","CreateAccount":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("mcd2 staging login: %d %s", rec.Code, rec.Body.String())
	}
}
