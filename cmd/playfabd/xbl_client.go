package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

// xblIdentity is the verified Xbox Live caller returned by openpak/xbl's
// internal /internal/v1/xsts/verify endpoint.
type xblIdentity struct {
	AccountID    string `json:"account_id"`
	XUID         string `json:"xuid"`
	Gamertag     string `json:"gamertag"`
	TitleID      string `json:"title_id"`
	RelyingParty string `json:"relying_party"`
}

var (
	errXBLInvalid     = errors.New("invalid Xbox Live token")
	errXBLUnavailable = errors.New("Xbox Live verification unavailable")
)

type xblClient struct {
	url, key string
	client   *http.Client
}

func newXBLClient(base, key string) *xblClient {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return nil
	}
	return &xblClient{
		url: base,
		key: key,
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

func (c *xblClient) verifyXSTS(ctx context.Context, xboxToken string) (xblIdentity, error) {
	var out xblIdentity
	if c == nil || c.url == "" {
		return out, errXBLUnavailable
	}
	body, err := json.Marshal(map[string]string{"xbox_token": xboxToken})
	if err != nil {
		return out, errXBLUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/internal/v1/xsts/verify", bytes.NewReader(body))
	if err != nil {
		return out, errXBLUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Internal-Key", c.key)
	resp, err := c.client.Do(req)
	if err != nil {
		return out, errXBLUnavailable
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized:
		var errBody struct {
			Error string `json:"error"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&errBody) == nil && errBody.Error == "unauthorized" {
			log.Printf("[playfab] xbl internal verify rejected X-Internal-Key (check XBL_INTERNAL_KEY / WEBSITE_INTERNAL_KEY)")
			return out, errXBLUnavailable
		}
		return out, errXBLInvalid
	case http.StatusBadRequest:
		return out, errXBLInvalid
	case http.StatusForbidden:
		return out, errLocked
	default:
		return out, errXBLUnavailable
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out) != nil {
		return out, errXBLUnavailable
	}
	if out.AccountID == "" || out.XUID == "" {
		return out, errXBLInvalid
	}
	return out, nil
}
