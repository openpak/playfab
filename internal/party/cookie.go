package party

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// InvitationConfig is the binary PlayFab Party invitation configuration
// carried inside SessionCookie, CreateInvitation, and RemoteInvitationCreated.
type InvitationConfig struct {
	Identifier   string
	Revocability uint8 // 0 = Creator, 1 = Anyone
	EntityIDs    []string
}

// CreationCookie is the decoded SessionCookie sent by Party.nro in
// POST /Party/RequestParty.
type CreationCookie struct {
	Version                       uint8
	MaxUsers                      uint32
	MaxDevices                    uint16
	MaxUsersPerDevice             uint16
	MaxDevicesPerUser             uint16
	MaxPublicEndpointsPerDevice   uint16
	MaxPrivateEndpointsPerDevice  uint16
	DirectPeerConnectivityOptions uint8
	MigrationPeriodSeconds        uint32
	InitialInvitation             InvitationConfig
}

// DefaultCreationCookie returns safe fallback network limits when a request
// omits SessionCookie or supplies an empty cookie.
func DefaultCreationCookie() CreationCookie {
	return CreationCookie{
		Version:                      4,
		MaxUsers:                     32,
		MaxDevices:                   32,
		MaxUsersPerDevice:            4,
		MaxDevicesPerUser:            4,
		MaxPublicEndpointsPerDevice:  32,
		MaxPrivateEndpointsPerDevice: 8,
		MigrationPeriodSeconds:       60,
		InitialInvitation: InvitationConfig{
			Identifier:   "default",
			Revocability: 1,
		},
	}
}

// DecodeCreationCookie decodes the Base64-encoded version-4 SessionCookie.
func DecodeCreationCookie(encoded string) (CreationCookie, error) {
	if strings.TrimSpace(encoded) == "" {
		return DefaultCreationCookie(), nil
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return CreationCookie{}, fmt.Errorf("base64 decode session cookie: %w", err)
		}
	}
	if len(raw) < 20 {
		return CreationCookie{}, errors.New("session cookie too short")
	}
	c := CreationCookie{
		Version:                       raw[0],
		MaxUsers:                      binary.LittleEndian.Uint32(raw[1:5]),
		MaxDevices:                    binary.LittleEndian.Uint16(raw[5:7]),
		MaxUsersPerDevice:             binary.LittleEndian.Uint16(raw[7:9]),
		MaxDevicesPerUser:             binary.LittleEndian.Uint16(raw[9:11]),
		MaxPublicEndpointsPerDevice:   binary.LittleEndian.Uint16(raw[11:13]),
		MaxPrivateEndpointsPerDevice:  binary.LittleEndian.Uint16(raw[13:15]),
		DirectPeerConnectivityOptions: raw[15],
		MigrationPeriodSeconds:        binary.LittleEndian.Uint32(raw[16:20]),
	}
	if c.MaxUsers == 0 {
		c.MaxUsers = 32
	}
	if c.MaxDevices == 0 {
		c.MaxDevices = 32
	} else if c.MaxDevices > 128 {
		c.MaxDevices = 128
	}
	if c.MaxUsersPerDevice == 0 {
		c.MaxUsersPerDevice = 4
	}
	if c.MaxDevicesPerUser == 0 {
		c.MaxDevicesPerUser = 4
	}
	if c.MaxPublicEndpointsPerDevice == 0 && c.MaxPrivateEndpointsPerDevice == 0 {
		c.MaxPublicEndpointsPerDevice = 32
	}
	if c.MaxPublicEndpointsPerDevice > 32 {
		c.MaxPublicEndpointsPerDevice = 32
	}
	if c.MaxPrivateEndpointsPerDevice > 8 {
		c.MaxPrivateEndpointsPerDevice = 8
	}
	if len(raw) > 20 {
		inv, _, err := DecodeInvitationConfig(raw[20:])
		if err != nil {
			return CreationCookie{}, fmt.Errorf("decode initial invitation: %w", err)
		}
		c.InitialInvitation = inv
	} else {
		c.InitialInvitation = InvitationConfig{Identifier: "default", Revocability: 1}
	}
	return c, nil
}

// EncodeCreationCookie encodes a version-4 SessionCookie (used by tests).
func EncodeCreationCookie(c CreationCookie) string {
	buf := make([]byte, 20)
	if c.Version == 0 {
		buf[0] = 4
	} else {
		buf[0] = c.Version
	}
	binary.LittleEndian.PutUint32(buf[1:5], c.MaxUsers)
	binary.LittleEndian.PutUint16(buf[5:7], c.MaxDevices)
	binary.LittleEndian.PutUint16(buf[7:9], c.MaxUsersPerDevice)
	binary.LittleEndian.PutUint16(buf[9:11], c.MaxDevicesPerUser)
	binary.LittleEndian.PutUint16(buf[11:13], c.MaxPublicEndpointsPerDevice)
	binary.LittleEndian.PutUint16(buf[13:15], c.MaxPrivateEndpointsPerDevice)
	buf[15] = c.DirectPeerConnectivityOptions
	binary.LittleEndian.PutUint32(buf[16:20], c.MigrationPeriodSeconds)
	buf = append(buf, EncodeInvitationConfig(c.InitialInvitation)...)
	return base64.StdEncoding.EncodeToString(buf)
}

// EncodePackedString encodes a 1-byte length-prefixed UTF-8 string.
func EncodePackedString(s string) []byte {
	if len(s) > 255 {
		s = s[:255]
	}
	out := make([]byte, 1+len(s))
	out[0] = byte(len(s))
	copy(out[1:], s)
	return out
}

// DecodePackedString decodes a 1-byte length-prefixed string and returns the
// string and remaining slice.
func DecodePackedString(b []byte) (string, []byte, error) {
	if len(b) < 1 {
		return "", nil, errors.New("truncated packed string length")
	}
	n := int(b[0])
	if len(b) < 1+n {
		return "", nil, errors.New("truncated packed string body")
	}
	return string(b[1 : 1+n]), b[1+n:], nil
}

// EncodeInvitationConfig serializes InvitationConfiguration in Cofa binary form.
func EncodeInvitationConfig(inv InvitationConfig) []byte {
	var out []byte
	out = append(out, EncodePackedString(inv.Identifier)...)
	out = append(out, inv.Revocability)
	cnt := make([]byte, 2)
	binary.LittleEndian.PutUint16(cnt, uint16(len(inv.EntityIDs)))
	out = append(out, cnt...)
	for _, id := range inv.EntityIDs {
		out = append(out, EncodePackedString(id)...)
	}
	return out
}

// DecodeInvitationConfig parses InvitationConfiguration from Cofa binary form.
func DecodeInvitationConfig(b []byte) (InvitationConfig, []byte, error) {
	var inv InvitationConfig
	var err error
	inv.Identifier, b, err = DecodePackedString(b)
	if err != nil {
		return inv, nil, err
	}
	if len(b) < 3 {
		return inv, nil, errors.New("truncated invitation header")
	}
	inv.Revocability = b[0]
	count := int(binary.LittleEndian.Uint16(b[1:3]))
	b = b[3:]
	if count > 1024 {
		return inv, nil, errors.New("invitation entity count too large")
	}
	if count > 0 {
		inv.EntityIDs = make([]string, 0, count)
		for i := 0; i < count; i++ {
			var id string
			id, b, err = DecodePackedString(b)
			if err != nil {
				return inv, nil, err
			}
			inv.EntityIDs = append(inv.EntityIDs, id)
		}
	}
	return inv, b, nil
}

// ParseGUID parses a canonical UUID string into Windows mixed-endian 16-byte GUID.
func ParseGUID(s string) ([16]byte, error) {
	var g [16]byte
	clean := strings.ReplaceAll(strings.Trim(strings.TrimSpace(s), "{}"), "-", "")
	if len(clean) != 32 {
		return g, errors.New("invalid GUID length")
	}
	raw, err := hex.DecodeString(clean)
	if err != nil {
		return g, err
	}
	// Data1 (4B LE), Data2 (2B LE), Data3 (2B LE), Data4 (8B big-endian)
	g[0], g[1], g[2], g[3] = raw[3], raw[2], raw[1], raw[0]
	g[4], g[5] = raw[5], raw[4]
	g[6], g[7] = raw[7], raw[6]
	copy(g[8:], raw[8:16])
	return g, nil
}

// FormatGUID formats a Windows mixed-endian 16-byte GUID into canonical lowercase UUID string.
func FormatGUID(g [16]byte) string {
	d1 := binary.LittleEndian.Uint32(g[0:4])
	d2 := binary.LittleEndian.Uint16(g[4:6])
	d3 := binary.LittleEndian.Uint16(g[6:8])
	return fmt.Sprintf("%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		d1, d2, d3, g[8], g[9], g[10], g[11], g[12], g[13], g[14], g[15])
}
