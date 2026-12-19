package party

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// Cofa application protocol constants (Little-Endian).
// Relay supports Cofa 3.9 (PlayFab Party 1.8.x, e.g. Grounded) through
// Cofa 3.10 (PlayFab Party 1.10.x, e.g. Core Keeper).
const (
	CofaMajorVersion    uint8 = 3
	CofaMinorVersion    uint8 = 9
	CofaMaxMinorVersion uint8 = 10
)

// Client -> Relay administrative opcodes (wireChannelId = 1).
const (
	CofaC2RNoMoreTrafficToRemoteEndpoint uint8 = 0x06
	CofaC2RDeauthenticateUser            uint8 = 0x0c
	CofaC2RAuthenticationRequest         uint8 = 0x11
	CofaC2RMigrationDeprecationComplete  uint8 = 0x17
	CofaC2RRelayCommand                  uint8 = 0x19
	CofaC2RReadyForDirectPeer            uint8 = 0x1c
	CofaC2RDirectPeerComplete            uint8 = 0x1d
	CofaC2RDirectLinkDisconnected        uint8 = 0x22
	CofaC2RReportDirectPeerConnectivity  uint8 = 0x24
	CofaC2RLocalAddressChanged           uint8 = 0x26
)

// Client -> Relay invitation opcodes (wireChannelId = 2).
const (
	CofaC2RCreateInvitation uint8 = 0x01
	CofaC2RRevokeInvitation uint8 = 0x02
)

// Relay -> Client administrative opcodes (wireChannelId = 1).
const (
	CofaR2CNoMoreTrafficToEndpoint   uint8 = 0x05
	CofaR2CRemoteDeviceLeft          uint8 = 0x07
	CofaR2CAuthenticationResponse    uint8 = 0x0d
	CofaR2CRemoteDeviceJoinedV1      uint8 = 0x0e
	CofaR2CCreateInvitationResponse  uint8 = 0x12
	CofaR2CRevokeInvitationResponse  uint8 = 0x13
	CofaR2CRemoteInvitationCreated   uint8 = 0x14
	CofaR2CRemoteInvitationRevoked   uint8 = 0x15
	CofaR2CRemoteDeviceJoinedV2      uint8 = 0x1a
	CofaR2CNetworkInformation        uint8 = 0x20
	CofaR2CNoNewRemoteDevicesWillSee uint8 = 0x25
)

// AuthenticationResponse wire status codes (0x30c370).
const (
	CofaAuthStatusSucceeded       uint8 = 0x01
	CofaAuthStatusInvalidToken    uint8 = 0x02
	CofaAuthStatusInvalidInvite   uint8 = 0x03
	CofaAuthStatusReauthenticated uint8 = 0x08
)

// Endpoint domains.
const (
	EndpointDomainPublic  uint8 = 1
	EndpointDomainPrivate uint8 = 2
)

// DeviceInfoV5 is the CONNECTREQUEST application payload (0x06, >= 39 bytes).
type DeviceInfoV5 struct {
	NetworkID                     [16]byte
	DeviceInstanceID              [16]byte
	ProtoMajor                    uint8
	ProtoMinor                    uint8
	PrereleaseVersion             uint16
	Platform                      uint8
	DirectPeerConnectivityOptions uint8
}

// DecodeDeviceInfoV5 parses DeviceInformationMessageV5 (0x06).
func DecodeDeviceInfoV5(b []byte) (DeviceInfoV5, error) {
	var d DeviceInfoV5
	if len(b) < 39 || b[0] != 0x06 {
		return d, fmt.Errorf("invalid DeviceInformationMessageV5 (len=%d)", len(b))
	}
	copy(d.NetworkID[:], b[1:17])
	copy(d.DeviceInstanceID[:], b[17:33])
	d.ProtoMajor = b[33]
	d.ProtoMinor = b[34]
	d.PrereleaseVersion = binary.LittleEndian.Uint16(b[35:37])
	d.Platform = b[37]
	d.DirectPeerConnectivityOptions = b[38]
	return d, nil
}

// EncodeDeviceInfoV5 serializes DeviceInformationMessageV5 (used in tests).
func EncodeDeviceInfoV5(d DeviceInfoV5) []byte {
	out := make([]byte, 39)
	out[0] = 0x06
	copy(out[1:17], d.NetworkID[:])
	copy(out[17:33], d.DeviceInstanceID[:])
	out[33] = d.ProtoMajor
	out[34] = d.ProtoMinor
	binary.LittleEndian.PutUint16(out[35:37], d.PrereleaseVersion)
	out[37] = d.Platform
	out[38] = d.DirectPeerConnectivityOptions
	return out
}

// NegotiateCofaMinor picks a compatible Cofa minor version for a Cofa 3.x client.
// Party.nro rejects any relay minor version lower than its own, so clients
// speaking 3.9 receive 3.9 and clients speaking 3.10 receive 3.10.
func NegotiateCofaMinor(clientMinor uint8) uint8 {
	if clientMinor <= CofaMinorVersion {
		return CofaMinorVersion
	}
	if clientMinor >= CofaMaxMinorVersion {
		return CofaMaxMinorVersion
	}
	return clientMinor
}

// EncodeConnectAcceptedV2 returns CofaRelayConnectionAcceptedMessageV2 (5 bytes)
// using the default Cofa minor version (3.9).
func EncodeConnectAcceptedV2() []byte {
	return EncodeConnectAcceptedV2For(CofaMinorVersion)
}

// EncodeConnectAcceptedV2For returns CofaRelayConnectionAcceptedMessageV2 (5 bytes)
// negotiated for the client's requested Cofa minor version.
func EncodeConnectAcceptedV2For(clientMinor uint8) []byte {
	return []byte{0x02, CofaMajorVersion, NegotiateCofaMinor(clientMinor), 0x00, 0x00}
}

// EncodeNetworkInformation builds NetworkInformation (0x20, 18 bytes).
// directPeerConnectivityOptions is always forced to 0x00 for clean relay-only mode.
func EncodeNetworkInformation(c CreationCookie, localDeviceIndex uint16) []byte {
	out := make([]byte, 18)
	out[0] = CofaR2CNetworkInformation
	binary.LittleEndian.PutUint32(out[1:5], c.MaxUsers)
	binary.LittleEndian.PutUint16(out[5:7], c.MaxDevices)
	binary.LittleEndian.PutUint16(out[7:9], c.MaxUsersPerDevice)
	binary.LittleEndian.PutUint16(out[9:11], c.MaxDevicesPerUser)
	binary.LittleEndian.PutUint16(out[11:13], c.MaxPublicEndpointsPerDevice)
	binary.LittleEndian.PutUint16(out[13:15], c.MaxPrivateEndpointsPerDevice)
	out[15] = 0x00 // relay-only mode
	binary.LittleEndian.PutUint16(out[16:18], localDeviceIndex)
	return out
}

// AuthRequest is a parsed AuthenticationRequest (0x11).
type AuthRequest struct {
	UserID       string
	InvitationID string
	EntityToken  string
}

// DecodeAuthRequest parses AuthenticationRequest (0x11).
func DecodeAuthRequest(b []byte) (AuthRequest, error) {
	var a AuthRequest
	if len(b) < 3 || b[0] != CofaC2RAuthenticationRequest {
		return a, errors.New("invalid AuthenticationRequest")
	}
	var err error
	rest := b[1:]
	a.UserID, rest, err = DecodePackedString(rest)
	if err != nil {
		return a, err
	}
	a.InvitationID, rest, err = DecodePackedString(rest)
	if err != nil {
		return a, err
	}
	a.EntityToken = string(rest)
	return a, nil
}

// EncodeAuthRequest serializes AuthenticationRequest (used in tests).
func EncodeAuthRequest(userID, invitationID, entityToken string) []byte {
	var out []byte
	out = append(out, CofaC2RAuthenticationRequest)
	out = append(out, EncodePackedString(userID)...)
	out = append(out, EncodePackedString(invitationID)...)
	out = append(out, entityToken...)
	return out
}

// EncodeAuthResponse builds AuthenticationResponse (0x0d).
// Party.nro's HandleAuthenticationResponseMessage (0x389bbc) parses byte 2..end
// via CopyAndNullTerminateNetworkString (raw UTF-8 bytes, no length prefix).
func EncodeAuthResponse(status uint8, userID string) []byte {
	out := make([]byte, 2+len(userID))
	out[0] = CofaR2CAuthenticationResponse
	out[1] = status
	copy(out[2:], userID)
	return out
}

// EncodeRemoteDeviceJoinedV1 builds RemoteDeviceJoinedV1 (0x0e, 21 bytes).
func EncodeRemoteDeviceJoinedV1(deviceIndex uint16, instanceID [16]byte, major, minor uint8) []byte {
	out := make([]byte, 21)
	out[0] = CofaR2CRemoteDeviceJoinedV1
	binary.LittleEndian.PutUint16(out[1:3], deviceIndex)
	copy(out[3:19], instanceID[:])
	out[19] = major
	out[20] = minor
	return out
}

// EncodeRemoteDeviceLeft builds RemoteDeviceLeft (0x07, 3 bytes).
func EncodeRemoteDeviceLeft(deviceIndex uint16) []byte {
	out := make([]byte, 3)
	out[0] = CofaR2CRemoteDeviceLeft
	binary.LittleEndian.PutUint16(out[1:3], deviceIndex)
	return out
}

// EncodeRemoteInvitationCreated builds RemoteInvitationCreated (0x14).
func EncodeRemoteInvitationCreated(modelID uint32, inv InvitationConfig) []byte {
	var out []byte
	out = append(out, CofaR2CRemoteInvitationCreated)
	out = binary.LittleEndian.AppendUint32(out, modelID)
	out = append(out, EncodeInvitationConfig(inv)...)
	return out
}

// EncodeRemoteInvitationRevoked builds RemoteInvitationRevoked (0x15, 5 bytes).
func EncodeRemoteInvitationRevoked(modelID uint32) []byte {
	var out [5]byte
	out[0] = CofaR2CRemoteInvitationRevoked
	binary.LittleEndian.PutUint32(out[1:5], modelID)
	return out[:]
}

// EncodeCreateInvitationResponse builds CreateInvitationResponse (0x12, 9 bytes).
func EncodeCreateInvitationResponse(modelID, resultCode uint32) []byte {
	var out [9]byte
	out[0] = CofaR2CCreateInvitationResponse
	binary.LittleEndian.PutUint32(out[1:5], modelID)
	binary.LittleEndian.PutUint32(out[5:9], resultCode)
	return out[:]
}

// EncodeRevokeInvitationResponse builds RevokeInvitationResponse (0x13, 9 bytes).
func EncodeRevokeInvitationResponse(modelID, resultCode uint32) []byte {
	var out [9]byte
	out[0] = CofaR2CRevokeInvitationResponse
	binary.LittleEndian.PutUint32(out[1:5], modelID)
	binary.LittleEndian.PutUint32(out[5:9], resultCode)
	return out[:]
}

// EncodeNoNewRemoteDevicesWillSee builds 0x25 (4 bytes).
func EncodeNoNewRemoteDevicesWillSee(domain uint8, endpointID uint16) []byte {
	var out [4]byte
	out[0] = CofaR2CNoNewRemoteDevicesWillSee
	out[1] = domain
	binary.LittleEndian.PutUint16(out[2:4], endpointID)
	return out[:]
}

// EncodeNoMoreTrafficToEndpoint builds 0x05 (4 bytes).
func EncodeNoMoreTrafficToEndpoint(domain uint8, endpointID uint16) []byte {
	var out [4]byte
	out[0] = CofaR2CNoMoreTrafficToEndpoint
	out[1] = domain
	binary.LittleEndian.PutUint16(out[2:4], endpointID)
	return out[:]
}

// ClientCreateEndpoint is the parsed channelData of a client CREATE_CHANNEL.
type ClientCreateEndpoint struct {
	Domain        uint8
	CreatorUserID string
	CustomData    []byte
}

// DecodeClientCreateEndpoint parses CreateEndpointV2 (0x02) or V3 (0x07).
func DecodeClientCreateEndpoint(b []byte) (ClientCreateEndpoint, error) {
	var e ClientCreateEndpoint
	if len(b) < 3 {
		return e, errors.New("CreateEndpoint metadata too short")
	}
	typ := b[0]
	e.Domain = b[1]
	rest := b[2:]
	var err error
	if typ == 0x04 {
		// CreateEndpointMigration: skip 4 bytes (endpointId + nextEligibleIndexOffset)
		if len(rest) < 4 {
			return e, errors.New("CreateEndpointMigration too short")
		}
		rest = rest[4:]
	}
	e.CreatorUserID, rest, err = DecodePackedString(rest)
	if err != nil {
		return e, err
	}
	if typ == 0x07 {
		// Skip PropertyBag: uint16 count + count*(PackedString key + uint32 len + bytes)
		if len(rest) < 2 {
			return e, errors.New("CreateEndpointV3 property bag truncated")
		}
		cnt := int(binary.LittleEndian.Uint16(rest[:2]))
		rest = rest[2:]
		for i := 0; i < cnt; i++ {
			_, rest, err = DecodePackedString(rest)
			if err != nil {
				return e, err
			}
			if len(rest) < 4 {
				return e, errors.New("CreateEndpointV3 property value length truncated")
			}
			vlen := int(binary.LittleEndian.Uint32(rest[:4]))
			rest = rest[4:]
			if vlen > len(rest) {
				return e, errors.New("CreateEndpointV3 property value truncated")
			}
			rest = rest[vlen:]
		}
	}
	e.CustomData = append([]byte(nil), rest...)
	return e, nil
}

// EncodeClientCreateEndpointV2 serializes CreateEndpointV2 (0x02) (used in tests).
func EncodeClientCreateEndpointV2(domain uint8, creatorUserID string, customData []byte) []byte {
	var out []byte
	out = append(out, 0x02, domain)
	out = append(out, EncodePackedString(creatorUserID)...)
	out = append(out, customData...)
	return out
}

// EncodeRelayCreateEndpointV2 serializes Relay -> Client CREATE_CHANNEL metadata (0x03).
func EncodeRelayCreateEndpointV2(domain uint8, endpointID uint16, reason uint8, creatorUserID string, customData []byte) []byte {
	var out []byte
	out = append(out, 0x03, domain)
	out = binary.LittleEndian.AppendUint16(out, endpointID)
	out = append(out, reason)
	out = append(out, EncodePackedString(creatorUserID)...)
	out = append(out, customData...)
	return out
}

// EncodeDataFromEndpointV1 encodes DataFromEndpointV1 (0x01).
// Pass broadcast=true for targetCount=0xFFFF, or explicit targetEndpointIDs.
func EncodeDataFromEndpointV1(broadcast bool, targets []uint16, payload []byte) []byte {
	if broadcast {
		out := make([]byte, 3+len(payload))
		out[0] = 0x01
		binary.LittleEndian.PutUint16(out[1:3], 0xFFFF)
		copy(out[3:], payload)
		return out
	}
	out := make([]byte, 3+2*len(targets)+len(payload))
	out[0] = 0x01
	binary.LittleEndian.PutUint16(out[1:3], uint16(len(targets)))
	for i, id := range targets {
		binary.LittleEndian.PutUint16(out[3+2*i:5+2*i], id)
	}
	copy(out[3+2*len(targets):], payload)
	return out
}

// EndpointRing implements Party.nro's exact deterministic 2-pass reuse-averse
// table entry allocator (FindNextAvailableReuseAverseTableEntry, 0x31a090) so
// the relay assigns the exact same endpointId the client computes locally.
type EndpointRing struct {
	stride       uint16
	deviceIndex  uint16
	nextEligible uint16
	state        []uint8 // 0 = Free, 1 = Occupied, 2 = RecentlyFreed
}

func newEndpointRing(deviceIndex, stride uint16) *EndpointRing {
	if stride == 0 {
		stride = 32
	}
	return &EndpointRing{
		stride:      stride,
		deviceIndex: deviceIndex,
		state:       make([]uint8, stride),
	}
}

// Alloc returns the next deterministic endpointId = deviceIndex*stride + idx.
func (r *EndpointRing) Alloc() (uint16, bool) {
	s := int(r.stride)
	start := int(r.nextEligible)
	// Pass 1: take first Free slot; downgrade RecentlyFreed -> Free along the way.
	for i := 0; i < s; i++ {
		idx := (start + i) % s
		switch r.state[idx] {
		case 0:
			r.state[idx] = 1
			r.nextEligible = uint16((idx + 1) % s)
			return r.deviceIndex*r.stride + uint16(idx), true
		case 2:
			r.state[idx] = 0
		}
	}
	// Pass 2: take first now-Free slot.
	for i := 0; i < s; i++ {
		idx := (start + i) % s
		if r.state[idx] == 0 {
			r.state[idx] = 1
			r.nextEligible = uint16((idx + 1) % s)
			return r.deviceIndex*r.stride + uint16(idx), true
		}
	}
	return 0, false
}

// Free marks an endpointId's slot as RecentlyFreed.
func (r *EndpointRing) Free(endpointID uint16) {
	if endpointID < r.deviceIndex*r.stride {
		return
	}
	idx := int(endpointID - r.deviceIndex*r.stride)
	if idx >= 0 && idx < len(r.state) && r.state[idx] == 1 {
		r.state[idx] = 2
	}
}
