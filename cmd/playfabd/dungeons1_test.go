package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
)

func TestMinecraftDungeons1XboxLoginAndEntityFiles(t *testing.T) {
	s, _, _ := testServiceWithApp(t, dungeons1Application)
	xblSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/v1/xsts/verify" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"account_id": "acc-4",
			"xuid":       "2596583871592332",
			"gamertag":   "SwitchTest",
		})
	}))
	t.Cleanup(xblSrv.Close)
	s.xbl = newXBLClient(xblSrv.URL, "internal-key")

	// 1. LoginWithXbox on c839e.playfabapi.com
	rec := callHost(s, dungeons1Host, "/Client/LoginWithXbox",
		`{"TitleId":"C839E","XboxToken":"XBL3.0 x=uhs;tok","CreateAccount":true}`, nil)
	if rec.Code != 200 {
		t.Fatalf("mcd1 login: %d %s", rec.Code, rec.Body.String())
	}
	var lr struct {
		Data loginResult `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &lr); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	entTok := lr.Data.EntityToken.EntityToken
	if entTok == "" || lr.Data.PlayFabID == "" {
		t.Fatalf("missing entity token or playfab id: %+v", lr.Data)
	}
	hdr := map[string]string{"X-EntityToken": entTok}

	// 2. InitiateFileUploads
	rec = callHost(s, dungeons1Host, "/File/InitiateFileUploads",
		`{"Entity":{"Id":"`+lr.Data.EntityToken.Entity.ID+`","Type":"title_player_account"},"FileNames":["hero_slot_0.dat"]}`, hdr)
	if rec.Code != 200 {
		t.Fatalf("initiate upload: %d %s", rec.Code, rec.Body.String())
	}
	var initResp struct {
		Data struct {
			UploadDetails []struct {
				FileName  string `json:"FileName"`
				UploadUrl string `json:"UploadUrl"`
			} `json:"UploadDetails"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &initResp); err != nil || len(initResp.Data.UploadDetails) != 1 {
		t.Fatalf("bad initiate resp: %s", rec.Body.String())
	}
	u, err := url.Parse(initResp.Data.UploadDetails[0].UploadUrl)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}

	// 3. PUT /File/Blob/{token}
	heroBytes := []byte("DUNGEONS-HERO-SAVE-V11700-BYTES")
	putReq := httptest.NewRequest(http.MethodPut, "https://"+dungeons1Host+u.Path, bytes.NewReader(heroBytes))
	putRec := httptest.NewRecorder()
	s.ServeHTTP(putRec, putReq)
	if putRec.Code != http.StatusCreated {
		t.Fatalf("blob put: %d %s", putRec.Code, putRec.Body.String())
	}

	// 4. FinalizeFileUploads
	rec = callHost(s, dungeons1Host, "/File/FinalizeFileUploads",
		`{"Entity":{"Id":"`+lr.Data.EntityToken.Entity.ID+`","Type":"title_player_account"},"FileNames":["hero_slot_0.dat"]}`, hdr)
	if rec.Code != 200 {
		t.Fatalf("finalize: %d %s", rec.Code, rec.Body.String())
	}

	// 5. GetFiles and GET /File/Blob/{token}
	rec = callHost(s, dungeons1Host, "/File/GetFiles",
		`{"Entity":{"Id":"`+lr.Data.EntityToken.Entity.ID+`","Type":"title_player_account"}}`, hdr)
	if rec.Code != 200 {
		t.Fatalf("get files: %d %s", rec.Code, rec.Body.String())
	}
	var getResp struct {
		Data struct {
			Metadata map[string]struct {
				FileName    string `json:"FileName"`
				Size        int    `json:"Size"`
				DownloadUrl string `json:"DownloadUrl"`
			} `json:"Metadata"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &getResp); err != nil {
		t.Fatalf("decode get files: %v", err)
	}
	meta, ok := getResp.Data.Metadata["hero_slot_0.dat"]
	if !ok || meta.Size != len(heroBytes) {
		t.Fatalf("unexpected metadata: %+v", getResp.Data.Metadata)
	}
	du, _ := url.Parse(meta.DownloadUrl)
	getReq := httptest.NewRequest(http.MethodGet, "https://"+dungeons1Host+du.Path, nil)
	getRec := httptest.NewRecorder()
	s.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK || !bytes.Equal(getRec.Body.Bytes(), heroBytes) {
		t.Fatalf("blob get: %d %q", getRec.Code, getRec.Body.String())
	}

	// 6. DeleteFiles
	rec = callHost(s, dungeons1Host, "/File/DeleteFiles",
		`{"Entity":{"Id":"`+lr.Data.EntityToken.Entity.ID+`","Type":"title_player_account"},"FileNames":["hero_slot_0.dat"]}`, hdr)
	if rec.Code != 200 {
		t.Fatalf("delete files: %d %s", rec.Code, rec.Body.String())
	}
}
