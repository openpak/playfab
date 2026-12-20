package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

const (
	tokenIssuer     = "openpak/playfab"
	sessionAudience = "playfab/client"
	entityAudience  = "playfab/entity"
	tokenLifetime   = 24 * time.Hour
)

type credential struct {
	Issuer     string `json:"iss"`
	Audience   string `json:"aud"`
	Subject    string `json:"sub"`
	TitleID    string `json:"title"`
	AccountID  string `json:"account"`
	EntityID   string `json:"entity"`
	EntityType string `json:"entity_type,omitempty"`
	PID        uint64 `json:"pid"`
	BaasUserID string `json:"baas_user_id"`
	IssuedAt   int64  `json:"iat"`
	ExpiresAt  int64  `json:"exp"`
	Nonce      string `json:"jti"`
}

func (c credential) entityType() string {
	if c.EntityType != "" {
		return c.EntityType
	}
	return "title_player_account"
}

// Local opaque credentials, not Nintendo or Microsoft JWTs. Both types have
// independent prefixes and audiences; a session ticket cannot be an entity token.
func tokenPrefix(audience string) string {
	if audience == sessionAudience {
		return "opst1"
	}
	return "opet1"
}

func (s *server) issue(p titlePlayer, id identity, audience string, now time.Time) (string, time.Time, error) {
	return s.issueWithEntity(p, id, audience, p.EntityID, "title_player_account", now)
}

func (s *server) issueWithEntity(p titlePlayer, id identity, audience, entityID, entityType string, now time.Time) (string, time.Time, error) {
	expiry := now.Truncate(time.Second).Add(tokenLifetime)
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", time.Time{}, err
	}
	et := entityType
	if et == "title_player_account" {
		et = ""
	}
	c := credential{
		Issuer:     tokenIssuer,
		Audience:   audience,
		Subject:    p.PlayFabID,
		TitleID:    p.TitleID,
		AccountID:  p.AccountID,
		EntityID:   entityID,
		EntityType: et,
		PID:        id.PID,
		BaasUserID: id.BaasUserID,
		IssuedAt:   now.Unix(),
		ExpiresAt:  expiry.Unix(),
		Nonce:      hex.EncodeToString(nonce),
	}
	b, err := json.Marshal(c)
	if err != nil {
		return "", time.Time{}, err
	}
	input := tokenPrefix(audience) + "." + base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte(input))
	return input + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), expiry, nil
}

func (s *server) verify(token, audience, title string, now time.Time) (credential, error) {
	var c credential
	bad := errors.New("invalid credential")
	if len(token) > 8192 {
		return c, bad
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != tokenPrefix(audience) {
		return c, bad
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return c, bad
	}
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return c, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, bad
	}
	if c.Issuer != tokenIssuer || c.Audience != audience || c.TitleID != title || c.ExpiresAt <= now.Unix() || c.IssuedAt > now.Unix() || c.ExpiresAt <= c.IssuedAt || c.ExpiresAt-c.IssuedAt > int64(tokenLifetime/time.Second) || c.PID == 0 || c.BaasUserID == "" || c.Nonce == "" {
		return credential{}, bad
	}
	p, ok := s.state.player(title, c.AccountID)
	if !ok || c.Subject != p.PlayFabID {
		return credential{}, bad
	}
	switch c.entityType() {
	case "title_player_account":
		if c.EntityID != p.EntityID {
			return credential{}, bad
		}
	case "master_player_account":
		if c.EntityID != p.PlayFabID {
			return credential{}, bad
		}
	default:
		return credential{}, bad
	}
	return c, nil
}

// verifyAnyEntity validates an EntityToken across any configured title for
// internal downstream services (e.g. openpak/minecraft-bedrock).
func (s *server) verifyAnyEntity(token string, now time.Time) (credential, error) {
	return s.verifyAnyAudience(token, entityAudience, now)
}

// verifyAnyCredential validates either an EntityToken (opet1) or a SessionTicket
// (opst1) across any configured title for internal downstream services (e.g.
// openpak/minecraft-dungeons /login/playfab which exchanges SessionTicket).
func (s *server) verifyAnyCredential(token string, now time.Time) (credential, error) {
	if strings.HasPrefix(token, tokenPrefix(sessionAudience)+".") {
		return s.verifyAnyAudience(token, sessionAudience, now)
	}
	return s.verifyAnyAudience(token, entityAudience, now)
}

func (s *server) verifyAnyAudience(token, audience string, now time.Time) (credential, error) {
	var c credential
	bad := errors.New("invalid entity token")
	if len(token) > 8192 {
		return c, bad
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != tokenPrefix(audience) {
		return c, bad
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return c, bad
	}
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return c, bad
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &c) != nil {
		return c, bad
	}
	if c.Issuer != tokenIssuer || c.Audience != audience || c.TitleID == "" || c.ExpiresAt <= now.Unix() || c.IssuedAt > now.Unix() || c.Nonce == "" {
		return credential{}, bad
	}
	return s.verify(token, audience, c.TitleID, now)
}

// verifyEntityForParty validates an EntityToken presented inside PlayFab Party
// Cofa AuthenticationRequest (0x11) against any configured title.
func (s *server) verifyEntityForParty(token, entityID string) error {
	now := s.now().UTC()
	bad := errors.New("invalid entity token")
	if len(token) > 8192 {
		return bad
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 || parts[0] != tokenPrefix(entityAudience) {
		return bad
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return bad
	}
	mac := hmac.New(sha256.New, s.state.signingKey())
	mac.Write([]byte(parts[0] + "." + parts[1]))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return bad
	}
	var c credential
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil || json.Unmarshal(b, &c) != nil {
		return bad
	}
	if c.Issuer != tokenIssuer || c.Audience != entityAudience || c.ExpiresAt <= now.Unix() || c.IssuedAt > now.Unix() || c.Nonce == "" {
		return bad
	}
	if !strings.EqualFold(c.EntityID, entityID) {
		return bad
	}
	p, ok := s.state.player(c.TitleID, c.AccountID)
	if !ok || c.Subject != p.PlayFabID || c.EntityID != p.EntityID {
		return bad
	}
	return nil
}
