package main

import (
	"net"
	"net/http"
	"strings"
	"time"

	"openpak/playfab/internal/party"
)

// requestParty serves POST /Party/RequestParty for PlayFab Party 1.8.5 clients.
// It requires a valid X-EntityToken, decodes SessionCookie, registers the
// network on the embedded DTLS/XRNM/Cofa relay, and returns a validated
// Allocation descriptor.
func (s *server) requestParty(w http.ResponseWriter, r *http.Request, cfg titleConfig) {
	if s.party == nil {
		unavailable(w)
		return
	}
	headers := r.Header.Values("X-EntityToken")
	if len(headers) != 1 {
		failure(w, 401, "NotAuthenticated", 1074, "An entity token is required.")
		return
	}
	now := s.now().UTC()
	if _, err := s.verify(headers[0], entityAudience, cfg.Title, now); err != nil {
		failure(w, 401, "NotAuthenticated", 1074, "Credential is invalid or expired.")
		return
	}
	var in party.Request
	if !decodeBody(w, r, &in) {
		return
	}
	if strings.TrimSpace(in.PartyID) == "" {
		failure(w, 400, "InvalidParams", 1000, "PartyId is required.")
		return
	}
	cookie, err := party.DecodeCreationCookie(in.SessionCookie)
	if err != nil {
		failure(w, 400, "InvalidParams", 1000, "Invalid SessionCookie.")
		return
	}
	if _, err := s.party.RegisterNetworkWithTitle(in.PartyID, cfg.Title, cookie); err != nil {
		failure(w, 400, "InvalidParams", 1000, "Invalid PartyId GUID.")
		return
	}

	region := party.HomeRegion
	for _, pref := range in.PreferredRegions {
		if pref == party.HomeRegion {
			region = pref
			break
		}
	}
	host := s.party.PublicHost()
	ipv4 := ""
	if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
		ipv4 = ip.To4().String()
	}
	ts := now.Truncate(time.Second)
	alloc := party.Allocation{
		BuildID:                       "00000000-0000-0000-0000-000000000000",
		PartyID:                       in.PartyID,
		Region:                        region,
		FQDN:                          host,
		IPV4Address:                   ipv4,
		DTLSCertificateSHA2Thumbprint: s.party.Thumbprint(),
		Ports: []party.Port{
			{Name: "XRNM", Num: s.party.Port(), Protocol: "UDP"},
		},
		ServerID:                "openpak-party-1",
		State:                   "Active",
		VMID:                    "openpak-party-vm-1",
		LastStateTransitionTime: &ts,
	}
	if _, err := alloc.Connection(); err != nil {
		unavailable(w)
		return
	}
	success(w, map[string]any{
		"BuildId":                       alloc.BuildID,
		"ConnectedPlayers":              []any{},
		"DTLSCertificateSHA2Thumbprint": alloc.DTLSCertificateSHA2Thumbprint,
		"FQDN":                          alloc.FQDN,
		"IPV4Address":                   alloc.IPV4Address,
		"LastStateTransitionTime":       alloc.LastStateTransitionTime,
		"PartyId":                       alloc.PartyID,
		"Ports":                         alloc.Ports,
		"Region":                        alloc.Region,
		"ServerId":                      alloc.ServerID,
		"State":                         alloc.State,
		"VmId":                          alloc.VMID,
	})
}
