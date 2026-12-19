package party

import (
	"bytes"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/pion/dtls/v3"
)

func TestCookieAndGUIDRoundTrip(t *testing.T) {
	guidStr := "8011a546-1853-411b-a480-9ce819566575"
	g, err := ParseGUID(guidStr)
	if err != nil {
		t.Fatalf("ParseGUID: %v", err)
	}
	// Data1 little-endian check: 0x8011a546 -> 46 a5 11 80
	if g[0] != 0x46 || g[1] != 0xa5 || g[2] != 0x11 || g[3] != 0x80 {
		t.Fatalf("unexpected mixed-endian Data1: %x", g[:4])
	}
	if got := FormatGUID(g); got != guidStr {
		t.Fatalf("FormatGUID = %q want %q", got, guidStr)
	}

	orig := CreationCookie{
		Version:                       4,
		MaxUsers:                      16,
		MaxDevices:                    8,
		MaxUsersPerDevice:             2,
		MaxDevicesPerUser:             2,
		MaxPublicEndpointsPerDevice:   4,
		MaxPrivateEndpointsPerDevice:  4,
		DirectPeerConnectivityOptions: 0x0F,
		MigrationPeriodSeconds:        120,
		InitialInvitation: InvitationConfig{
			Identifier:   "inv-grounded-1",
			Revocability: 1,
			EntityIDs:    []string{"ENT1", "ENT2"},
		},
	}
	enc := EncodeCreationCookie(orig)
	dec, err := DecodeCreationCookie(enc)
	if err != nil {
		t.Fatalf("DecodeCreationCookie: %v", err)
	}
	if dec.MaxUsers != 16 || dec.MaxDevices != 8 || dec.MaxPublicEndpointsPerDevice != 4 {
		t.Fatalf("unexpected decoded limits: %+v", dec)
	}
	if dec.InitialInvitation.Identifier != "inv-grounded-1" || len(dec.InitialInvitation.EntityIDs) != 2 {
		t.Fatalf("unexpected decoded invitation: %+v", dec.InitialInvitation)
	}
}

func TestEndpointRingReuseAverse(t *testing.T) {
	// Stride 3, deviceIndex 2 => IDs 6, 7, 8.
	ring := newEndpointRing(2, 3)
	a, _ := ring.Alloc() // 6
	b, _ := ring.Alloc() // 7
	ring.Free(a)         // 6 -> RecentlyFreed
	c, _ := ring.Alloc() // 8 (Pass 1 takes Free slot 2)
	d, _ := ring.Alloc() // 6 (Pass 1 downgrades 6 to Free, Pass 2 takes 6)
	if a != 6 || b != 7 || c != 8 || d != 6 {
		t.Fatalf("unexpected ring sequence: %d %d %d %d", a, b, c, d)
	}
	if _, ok := ring.Alloc(); ok {
		t.Fatal("expected ring exhaustion")
	}
}

// testPartyClient is a minimal DTLS + XRNM + Cofa test harness matching Party.nro.
type testPartyClient struct {
	t         *testing.T
	conn      *dtls.Conn
	pktID     uint16
	recvNEL   uint16
	chanSeq   map[uint32]uint16
	recvFrags map[uint32][]byte
	fragTotal map[uint32]uint32
	pending   []XRNMSub
}

func dialTestClient(t *testing.T, addr string, expectedThumb string) *testPartyClient {
	t.Helper()
	udpAddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		t.Fatalf("resolve %s: %v", addr, err)
	}
	conn, err := dtls.Dial("udp", udpAddr, &dtls.Config{
		InsecureSkipVerify:   true,
		ExtendedMasterSecret: dtls.RequestExtendedMasterSecret,
		MTU:                  PartyDLTSMTU,
		VerifyPeerCertificate: func(rawCerts [][]byte, _ [][]*x509.Certificate) error {
			if len(rawCerts) == 0 {
				return errors.New("no server cert")
			}
			return VerifyServerDER(rawCerts[0], expectedThumb)
		},
	})
	if err != nil {
		t.Fatalf("dtls.Dial: %v", err)
	}
	return &testPartyClient{
		t:         t,
		conn:      conn,
		chanSeq:   make(map[uint32]uint16),
		recvFrags: make(map[uint32][]byte),
		fragTotal: make(map[uint32]uint32),
	}
}

func (tc *testPartyClient) close() {
	_ = tc.conn.Close()
}

func (tc *testPartyClient) handshake(netID, devInstanceID [16]byte, clientLinkID uint32) uint32 {
	tc.t.Helper()
	req := EncodeConnectRequest(ConnectRequest{
		ProtoMajor:      1,
		ProtoMinor:      5,
		RecvPoolSize:    100,
		NormalAckPeriod: 16,
		LazyAckPeriod:   200,
		ClientLinkID:    clientLinkID,
		ClientTimestamp: 1234,
		MaxSendChannels: 1024,
		DefEncSendChans: 2,
		LinkRequestPayload: EncodeDeviceInfoV5(DeviceInfoV5{
			NetworkID:                     netID,
			DeviceInstanceID:              devInstanceID,
			ProtoMajor:                    3,
			ProtoMinor:                    9,
			Platform:                      7,
			DirectPeerConnectivityOptions: 0x0F,
		}),
	})
	if _, err := tc.conn.Write(req); err != nil {
		tc.t.Fatalf("write CONNECTREQUEST: %v", err)
	}
	buf := make([]byte, 4096)
	_ = tc.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	n, err := tc.conn.Read(buf)
	if err != nil {
		tc.t.Fatalf("read CONNECTACCEPT: %v", err)
	}
	body, err := UnwrapXRNM(buf[:n])
	if err != nil {
		tc.t.Fatalf("unwrap CONNECTACCEPT: %v", err)
	}
	if body[0] != XRNMPktConnectAccept {
		tc.t.Fatalf("expected CONNECTACCEPT (0x02), got 0x%02x", body[0])
	}
	normalAck := binary.BigEndian.Uint16(body[5:7])
	if normalAck > 16 {
		tc.t.Fatalf("wNormalAckPeriod %d > 16 (Party.nro rejects)", normalAck)
	}
	serverLinkID := binary.BigEndian.Uint32(body[13:17])
	serverTS := binary.BigEndian.Uint32(body[21:25])
	combined := clientLinkID ^ serverLinkID
	tc.pktID = uint16(combined>>16) & 0x03FF
	tc.recvNEL = uint16(combined) & 0x03FF

	comp := EncodeConnectComplete(combined, serverTS)
	if _, err := tc.conn.Write(comp); err != nil {
		tc.t.Fatalf("write CONNECTCOMPLETE: %v", err)
	}
	return combined
}

func (tc *testPartyClient) sendSub(sub XRNMSub) {
	tc.t.Helper()
	if sub.Sequential {
		sub.Seq = tc.chanSeq[sub.ChannelID]
		tc.chanSeq[sub.ChannelID]++
		sub.HasSeq = true
	}
	pkt := EncodeDataPacket(1, tc.pktID, tc.recvNEL, sub)
	tc.pktID = (tc.pktID + 1) & 0x03FF
	if _, err := tc.conn.Write(pkt); err != nil {
		tc.t.Fatalf("write DATA: %v", err)
	}
}

func (tc *testPartyClient) sendFragmented(chID uint32, payload []byte) {
	tc.t.Helper()
	firstMax := XRNMMaxPayloadPerSub - 4
	first := make([]byte, 4+firstMax)
	binary.BigEndian.PutUint32(first[:4], uint32(len(payload)))
	copy(first[4:], payload[:firstMax])
	tc.sendSub(XRNMSub{
		SubType:    XRNMSubFragmentStart,
		Reliable:   true,
		Sequential: true,
		ChannelID:  chID,
		Payload:    first,
	})
	for off := firstMax; off < len(payload); off += XRNMMaxPayloadPerSub {
		end := off + XRNMMaxPayloadPerSub
		if end > len(payload) {
			end = len(payload)
		}
		tc.sendSub(XRNMSub{
			SubType:    XRNMSubData,
			Reliable:   true,
			Sequential: true,
			ChannelID:  chID,
			Payload:    payload[off:end],
		})
	}
}

func (tc *testPartyClient) nextSub(timeout time.Duration) XRNMSub {
	tc.t.Helper()
	if len(tc.pending) > 0 {
		s := tc.pending[0]
		tc.pending = tc.pending[1:]
		return s
	}
	deadline := time.Now().Add(timeout)
	buf := make([]byte, 4096)
	for {
		_ = tc.conn.SetReadDeadline(deadline)
		n, err := tc.conn.Read(buf)
		if err != nil {
			tc.t.Fatalf("nextSub read error: %v", err)
		}
		body, err := UnwrapXRNM(buf[:n])
		if err != nil {
			tc.t.Fatalf("unwrap: %v", err)
		}
		if body[0] == XRNMPktDack {
			continue
		}
		if body[0]&0x80 == 0 {
			continue
		}
		pkt, err := ParseDataPacket(body)
		if err != nil {
			tc.t.Fatalf("ParseDataPacket: %v", err)
		}
		if pkt.PktID == tc.recvNEL {
			tc.recvNEL = (tc.recvNEL + 1) & 0x03FF
			_, _ = tc.conn.Write(EncodeDack(tc.recvNEL))
		}
		for _, sub := range pkt.Subs {
			switch sub.SubType {
			case XRNMSubFragmentStart:
				total := binary.BigEndian.Uint32(sub.Payload[:4])
				tc.fragTotal[sub.ChannelID] = total
				tc.recvFrags[sub.ChannelID] = append([]byte(nil), sub.Payload[4:]...)
				if uint32(len(tc.recvFrags[sub.ChannelID])) >= total {
					sub.SubType = XRNMSubData
					sub.Payload = tc.recvFrags[sub.ChannelID][:total]
					delete(tc.recvFrags, sub.ChannelID)
					delete(tc.fragTotal, sub.ChannelID)
					tc.pending = append(tc.pending, sub)
				}
			case XRNMSubData:
				if total, ok := tc.fragTotal[sub.ChannelID]; ok {
					tc.recvFrags[sub.ChannelID] = append(tc.recvFrags[sub.ChannelID], sub.Payload...)
					if uint32(len(tc.recvFrags[sub.ChannelID])) >= total {
						sub.Payload = tc.recvFrags[sub.ChannelID][:total]
						delete(tc.recvFrags, sub.ChannelID)
						delete(tc.fragTotal, sub.ChannelID)
						tc.pending = append(tc.pending, sub)
					}
					continue
				}
				tc.pending = append(tc.pending, sub)
			default:
				tc.pending = append(tc.pending, sub)
			}
		}
		if len(tc.pending) > 0 {
			s := tc.pending[0]
			tc.pending = tc.pending[1:]
			return s
		}
	}
}

func TestRelayEndToEndTwoClients(t *testing.T) {
	relay, err := NewRelay(Config{
		ListenAddr: "127.0.0.1:0",
		PublicHost: "127.0.0.1",
		TokenVerifier: func(tok, uid string) error {
			if tok != "valid-tok-"+uid {
				return errors.New("bad token")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("NewRelay: %v", err)
	}
	defer relay.Close()

	partyID := "11223344-5566-7788-99aa-bbccddeeff00"
	cookie := CreationCookie{
		Version:                       4,
		MaxUsers:                      8,
		MaxDevices:                    8,
		MaxUsersPerDevice:             1,
		MaxDevicesPerUser:             1,
		MaxPublicEndpointsPerDevice:   4,
		MaxPrivateEndpointsPerDevice:  4,
		DirectPeerConnectivityOptions: 0x0F,
		MigrationPeriodSeconds:        60,
		InitialInvitation: InvitationConfig{
			Identifier:   "open-invite",
			Revocability: 1,
		},
	}
	netID, err := relay.RegisterNetwork(partyID, cookie)
	if err != nil {
		t.Fatalf("RegisterNetwork: %v", err)
	}

	// --- Client 1 (Host) connects ---
	c1 := dialTestClient(t, relay.Stats().ListenAddr, relay.Thumbprint())
	defer c1.close()
	var dev1 [16]byte
	dev1[0] = 0x11
	c1.handshake(netID, dev1, 0x10101010)

	// 1. Authenticate first (Cofa 3.9 state 3 -> 4): bad token -> 0x02 (does not
	// send NetworkInformation), then good token -> 0x01 followed by NetworkInformation
	// (0x20) and RemoteInvitationCreated (0x14), then reauth -> 0x08.
	c1.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("USER1", "open-invite", "wrong")})
	sub := c1.nextSub(3 * time.Second)
	if sub.ChannelID != XRNMChanAdmin || sub.Payload[0] != CofaR2CAuthenticationResponse || sub.Payload[1] != CofaAuthStatusInvalidToken {
		t.Fatalf("expected auth reject 0x02, got ch=%d payload=%x", sub.ChannelID, sub.Payload)
	}
	if !sub.HasSeq || sub.Seq != 1 {
		t.Fatalf("expected first reliable sequential sub wSeq=1, got hasSeq=%v seq=%d", sub.HasSeq, sub.Seq)
	}
	c1.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("USER1", "open-invite", "valid-tok-USER1")})
	sub = c1.nextSub(3 * time.Second)
	if sub.Payload[0] != CofaR2CAuthenticationResponse || sub.Payload[1] != CofaAuthStatusSucceeded || string(sub.Payload[2:]) != "USER1" {
		t.Fatalf("expected auth ok 0x01 for raw USER1, got %x", sub.Payload)
	}
	if !sub.HasSeq || sub.Seq != 2 {
		t.Fatalf("expected second reliable sequential sub wSeq=2, got hasSeq=%v seq=%d", sub.HasSeq, sub.Seq)
	}

	// 2. NetworkInformation (0x20) arrives right after first successful auth (state 4 -> 5).
	sub = c1.nextSub(3 * time.Second)
	if sub.ChannelID != XRNMChanAdmin || sub.Payload[0] != CofaR2CNetworkInformation {
		t.Fatalf("expected NetworkInformation, got ch=%d op=0x%02x", sub.ChannelID, sub.Payload[0])
	}
	if !sub.HasSeq || sub.Seq != 3 {
		t.Fatalf("expected third reliable sequential sub wSeq=3, got hasSeq=%v seq=%d", sub.HasSeq, sub.Seq)
	}
	if sub.Payload[15] != 0x00 {
		t.Fatalf("expected directPeer=0x00, got 0x%02x", sub.Payload[15])
	}
	if devIdx := binary.LittleEndian.Uint16(sub.Payload[16:18]); devIdx != 1 {
		t.Fatalf("expected localDeviceIndex=1, got %d", devIdx)
	}

	// 3. RemoteInvitationCreated (0x14) for initial invitation (wSeq=4).
	sub = c1.nextSub(3 * time.Second)
	if sub.Payload[0] != CofaR2CRemoteInvitationCreated {
		t.Fatalf("expected RemoteInvitationCreated, got 0x%02x", sub.Payload[0])
	}
	if !sub.HasSeq || sub.Seq != 4 {
		t.Fatalf("expected fourth reliable sequential sub wSeq=4, got hasSeq=%v seq=%d", sub.HasSeq, sub.Seq)
	}

	// Reauthentication returns 0x08 without re-sending NetworkInformation.
	c1.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("USER1", "open-invite", "valid-tok-USER1")})
	sub = c1.nextSub(3 * time.Second)
	if sub.Payload[0] != CofaR2CAuthenticationResponse || sub.Payload[1] != CofaAuthStatusReauthenticated {
		t.Fatalf("expected reauth 0x08, got %x", sub.Payload)
	}

	// 4. Client 1 creates public endpoint (deviceIndex=1, stride=4 => endpointId = 4).
	c1.sendSub(XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(0, 1, EncodeClientCreateEndpointV2(EndpointDomainPublic, "USER1", nil)),
	})

	// Test LINKPROBE echo.
	if _, err := c1.conn.Write(EncodeLinkProbe(true, c1.pktID, c1.recvNEL, 0xCAFEBABE)); err != nil {
		t.Fatalf("write LINKPROBE: %v", err)
	}
	probeBuf := make([]byte, 256)
	deadline := time.Now().Add(2 * time.Second)
	gotProbe := false
	for !gotProbe {
		_ = c1.conn.SetReadDeadline(deadline)
		n, err := c1.conn.Read(probeBuf)
		if err != nil {
			t.Fatalf("read LINKPROBE response: %v", err)
		}
		body, _ := UnwrapXRNM(probeBuf[:n])
		if body[0] == XRNMPktLinkProbe {
			p, err := ParseLinkProbe(body)
			if err != nil || p.IsRequest || p.ProbeID != 0xCAFEBABE {
				t.Fatalf("unexpected LINKPROBE response: %+v err=%v", p, err)
			}
			gotProbe = true
		} else if body[0]&0x80 != 0 {
			t.Fatalf("unexpected DATA packet to creator (must NOT echo CREATE_CHANNEL!)")
		}
	}

	// --- Client 2 (Joiner) connects & authenticates ---
	c2 := dialTestClient(t, relay.Stats().ListenAddr, relay.Thumbprint())
	var dev2 [16]byte
	dev2[0] = 0x22
	c2.handshake(netID, dev2, 0x20202020)

	c2.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("USER2", "open-invite", "valid-tok-USER2")})
	s := c2.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CAuthenticationResponse || s.Payload[1] != CofaAuthStatusSucceeded {
		t.Fatalf("c2 auth failed: %x", s.Payload)
	}

	// Client 2 receives: NetworkInformation (devIdx=2), RemoteInvitationCreated, RemoteDeviceJoinedV1 (devIdx=1), CREATE_CHANNEL (epID=4).
	s = c2.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CNetworkInformation || binary.LittleEndian.Uint16(s.Payload[16:18]) != 2 {
		t.Fatalf("c2 expected NetworkInformation devIdx=2, got %x", s.Payload)
	}
	s = c2.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteInvitationCreated {
		t.Fatalf("c2 expected RemoteInvitationCreated, got %x", s.Payload)
	}
	s = c2.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceJoinedV1 || binary.LittleEndian.Uint16(s.Payload[1:3]) != 1 {
		t.Fatalf("c2 expected RemoteDeviceJoinedV1(1), got %x", s.Payload)
	}
	s = c2.nextSub(3 * time.Second)
	if s.SubType != XRNMSubCreateChannel {
		t.Fatalf("c2 expected CREATE_CHANNEL for c1's endpoint, got subType=0x%02x", s.SubType)
	}
	cc, err := ParseCreateChannelSub(s.Payload)
	if err != nil {
		t.Fatalf("ParseCreateChannelSub: %v", err)
	}
	if cc.CreateCount != 0 {
		t.Fatalf("expected first CREATE_CHANNEL createCount=0, got %d", cc.CreateCount)
	}
	if cc.ChannelData[0] != 0x03 || cc.ChannelData[1] != EndpointDomainPublic || binary.LittleEndian.Uint16(cc.ChannelData[2:4]) != 4 {
		t.Fatalf("unexpected c1 endpoint metadata on c2: %x", cc.ChannelData)
	}
	c1OnC2Ch := s.ChannelID

	// Client 1 receives RemoteDeviceJoinedV1(2).
	s = c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceJoinedV1 || binary.LittleEndian.Uint16(s.Payload[1:3]) != 2 {
		t.Fatalf("c1 expected RemoteDeviceJoinedV1(2), got %x", s.Payload)
	}

	// Client 2 creates its own public endpoint (deviceIndex=2, stride=4 => endpointId = 8).
	c2.sendSub(XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(0, 1, EncodeClientCreateEndpointV2(EndpointDomainPublic, "USER2", nil)),
	})

	// Client 1 receives CREATE_CHANNEL for Client 2's endpointId = 8.
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubCreateChannel {
		t.Fatalf("c1 expected CREATE_CHANNEL for c2's endpoint, got 0x%02x", s.SubType)
	}
	cc, _ = ParseCreateChannelSub(s.Payload)
	if epID := binary.LittleEndian.Uint16(cc.ChannelData[2:4]); epID != 8 {
		t.Fatalf("expected c2 endpointId=8, got %d", epID)
	}
	c2OnC1Ch := s.ChannelID

	// Client 1 broadcasts V1 data -> Client 2 receives on c1OnC2Ch.
	c1.sendSub(XRNMSub{
		SubType:    XRNMSubData,
		Reliable:   true,
		Sequential: true,
		ChannelID:  3,
		Payload:    EncodeDataFromEndpointV1(true, nil, []byte("hello-grounded")),
	})
	s = c2.nextSub(3 * time.Second)
	if s.ChannelID != c1OnC2Ch || !bytes.Equal(s.Payload, EncodeDataFromEndpointV1(true, nil, []byte("hello-grounded"))) {
		t.Fatalf("c2 unexpected broadcast payload: ch=%d payload=%x", s.ChannelID, s.Payload)
	}

	// Client 2 registers ForwardConfig slot 5 -> [4] and sends V2 (0x85) -> Client 1 receives on c2OnC1Ch.
	cfgMsg := []byte{0x03, 5, 1, 0, 0, 0, 4, 0}
	c2.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: 3, Payload: cfgMsg})
	c2.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: false, Sequential: false, ChannelID: 3, Payload: append([]byte{0x80 | 5}, []byte("v2-reply")...)})
	s = c1.nextSub(3 * time.Second)
	wantV2 := EncodeDataFromEndpointV1(false, []uint16{4}, []byte("v2-reply"))
	if s.ChannelID != c2OnC1Ch || !bytes.Equal(s.Payload, wantV2) || s.Reliable || s.Sequential {
		t.Fatalf("c1 unexpected V2 delivery: ch=%d rel=%v seq=%v payload=%x", s.ChannelID, s.Reliable, s.Sequential, s.Payload)
	}

	// Client 1 sends a 3200-byte fragmented message -> Client 2 reassembles exact bytes.
	bigApp := bytes.Repeat([]byte{0xAB, 0xCD, 0xEF, 0x01}, 800)
	c1.sendFragmented(3, EncodeDataFromEndpointV1(false, []uint16{8}, bigApp))
	s = c2.nextSub(3 * time.Second)
	wantBig := EncodeDataFromEndpointV1(false, []uint16{8}, bigApp)
	if s.ChannelID != c1OnC2Ch || !bytes.Equal(s.Payload, wantBig) {
		t.Fatalf("c2 fragmented payload mismatch: got len=%d want len=%d", len(s.Payload), len(wantBig))
	}

	// Client 1 creates and revokes a dynamic invitation on Ch 2.
	var createInv []byte
	createInv = append(createInv, CofaC2RCreateInvitation)
	createInv = append(createInv, EncodePackedString("USER1")...)
	createInv = append(createInv, EncodeInvitationConfig(InvitationConfig{Identifier: "dyn-inv", Revocability: 1})...)
	c1.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanInvitation, Payload: createInv})
	s = c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CCreateInvitationResponse {
		t.Fatalf("c1 expected CreateInvitationResponse, got %x", s.Payload)
	}
	modelID := binary.LittleEndian.Uint32(s.Payload[1:5])
	s = c2.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteInvitationCreated || binary.LittleEndian.Uint32(s.Payload[1:5]) != modelID {
		t.Fatalf("c2 expected RemoteInvitationCreated(%d), got %x", modelID, s.Payload)
	}

	// Client 2 disconnects -> Client 1 receives TERMINATE_CHANNEL (with exact
	// RelUnseqCount matching CREATE_CHANNEL + reliable-unsequential subs) + RemoteDeviceLeft(2).
	c2.close()
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubTerminateChannel || s.ChannelID != c2OnC1Ch {
		t.Fatalf("c1 expected TERMINATE_CHANNEL on ch=%d, got sub=0x%02x ch=%d", c2OnC1Ch, s.SubType, s.ChannelID)
	}
	term, err := ParseTerminateChannelSub(s.Payload)
	if err != nil {
		t.Fatalf("ParseTerminateChannelSub: %v", err)
	}
	if term.RelUnseqCount != 1 {
		t.Fatalf("expected RelUnseqCount=1 (CREATE_CHANNEL), got %d", term.RelUnseqCount)
	}
	if !bytes.Equal(term.TerminateData, []byte{0x01, 0x03}) {
		t.Fatalf("expected terminate reason [01 03], got %x", term.TerminateData)
	}
	s = c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceLeft || binary.LittleEndian.Uint16(s.Payload[1:3]) != 2 {
		t.Fatalf("c1 expected RemoteDeviceLeft(2), got %x", s.Payload)
	}

	if relay.Stats().PacketsRelayed < 3 {
		t.Fatalf("expected >= 3 relayed packets, got %d", relay.Stats().PacketsRelayed)
	}
}

func TestRelayRejoinAndRelUnseqTerminateCount(t *testing.T) {
	relay, err := NewRelay(Config{
		ListenAddr: "127.0.0.1:0",
		PublicHost: "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("NewRelay: %v", err)
	}
	defer relay.Close()

	cookie := CreationCookie{
		Version:                      4,
		MaxUsers:                     4,
		MaxDevices:                   4,
		MaxUsersPerDevice:            1,
		MaxDevicesPerUser:            1,
		MaxPublicEndpointsPerDevice:  2,
		MaxPrivateEndpointsPerDevice: 0,
		InitialInvitation:            InvitationConfig{Identifier: "inv-ck", Revocability: 1},
	}
	netID, err := relay.RegisterNetwork("f50c79ed-8f63-bb42-9070-6fd153fb1f2d", cookie)
	if err != nil {
		t.Fatalf("RegisterNetwork: %v", err)
	}

	// Host joins as device 1 and creates endpoint 2 (stride 2 * dev 1 + 0).
	c1 := dialTestClient(t, relay.Stats().ListenAddr, relay.Thumbprint())
	defer c1.close()
	var dev1 [16]byte
	dev1[0] = 0x01
	c1.handshake(netID, dev1, 0x11111111)
	c1.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("HOST", "inv-ck", "tok")})
	_ = c1.nextSub(3 * time.Second) // AuthResponse
	netInfo1 := c1.nextSub(3 * time.Second)
	if binary.LittleEndian.Uint16(netInfo1.Payload[16:18]) != 1 {
		t.Fatalf("host expected devIdx=1, got %d", binary.LittleEndian.Uint16(netInfo1.Payload[16:18]))
	}
	_ = c1.nextSub(3 * time.Second) // RemoteInvitationCreated
	c1.sendSub(XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(0, 0, EncodeClientCreateEndpointV2(EndpointDomainPublic, "HOST", nil)),
	})

	// Joiner connects first time -> device 2, creates endpoint 4, sends 2 reliable-unsequential messages.
	c2 := dialTestClient(t, relay.Stats().ListenAddr, relay.Thumbprint())
	var dev2 [16]byte
	dev2[0] = 0x02
	c2.handshake(netID, dev2, 0x22222222)
	c2.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("JOIN", "inv-ck", "tok")})
	_ = c2.nextSub(3 * time.Second) // AuthResponse
	netInfo2 := c2.nextSub(3 * time.Second)
	if got := binary.LittleEndian.Uint16(netInfo2.Payload[16:18]); got != 2 {
		t.Fatalf("joiner first join expected devIdx=2, got %d", got)
	}
	_ = c2.nextSub(3 * time.Second) // RemoteInvitationCreated
	_ = c2.nextSub(3 * time.Second) // RemoteDeviceJoined(1)
	_ = c2.nextSub(3 * time.Second) // CREATE_CHANNEL for host ep=2

	// Host receives RemoteDeviceJoined(2).
	s := c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceJoinedV1 || binary.LittleEndian.Uint16(s.Payload[1:3]) != 2 {
		t.Fatalf("host expected RemoteDeviceJoined(2), got %x", s.Payload)
	}

	c2.sendSub(XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(0, 0, EncodeClientCreateEndpointV2(EndpointDomainPublic, "JOIN", nil)),
	})
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubCreateChannel {
		t.Fatalf("host expected CREATE_CHANNEL for joiner ep, got 0x%02x", s.SubType)
	}
	joinChOnHost := s.ChannelID

	// Send 2 reliable-unsequential messages from joiner -> host.
	for i := 0; i < 2; i++ {
		c2.sendSub(XRNMSub{
			SubType:    XRNMSubData,
			Reliable:   true,
			Sequential: false,
			ChannelID:  3,
			Payload:    EncodeDataFromEndpointV1(false, []uint16{2}, []byte{0xAA, byte(i)}),
		})
		s = c1.nextSub(3 * time.Second)
		if s.SubType != XRNMSubData || !s.Reliable || s.Sequential {
			t.Fatalf("host expected reliable-unsequential DATA, got %+v", s)
		}
	}

	// Joiner disconnects -> host must get TERMINATE_CHANNEL with RelUnseqCount = 1 (CREATE) + 2 (DATA) = 3.
	c2.close()
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubTerminateChannel || s.ChannelID != joinChOnHost {
		t.Fatalf("host expected TERMINATE_CHANNEL ch=%d, got sub=0x%02x ch=%d", joinChOnHost, s.SubType, s.ChannelID)
	}
	term, err := ParseTerminateChannelSub(s.Payload)
	if err != nil {
		t.Fatalf("ParseTerminateChannelSub: %v", err)
	}
	if term.RelUnseqCount != 3 {
		t.Fatalf("expected RelUnseqCount=3 (1 CREATE + 2 rel-unseq DATA), got %d", term.RelUnseqCount)
	}
	s = c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceLeft || binary.LittleEndian.Uint16(s.Payload[1:3]) != 2 {
		t.Fatalf("host expected RemoteDeviceLeft(2), got %x", s.Payload)
	}

	// Joiner reconnects immediately -> reuse-averse allocator must assign device 3 (not 2!).
	c2Rejoin := dialTestClient(t, relay.Stats().ListenAddr, relay.Thumbprint())
	defer c2Rejoin.close()
	c2Rejoin.handshake(netID, dev2, 0x33333333)
	c2Rejoin.sendSub(XRNMSub{SubType: XRNMSubData, Reliable: true, Sequential: true, ChannelID: XRNMChanAdmin, Payload: EncodeAuthRequest("JOIN", "inv-ck", "tok")})
	_ = c2Rejoin.nextSub(3 * time.Second) // AuthResponse
	netInfo3 := c2Rejoin.nextSub(3 * time.Second)
	if got := binary.LittleEndian.Uint16(netInfo3.Payload[16:18]); got != 3 {
		t.Fatalf("joiner rejoin expected reuse-averse devIdx=3, got %d", got)
	}
	_ = c2Rejoin.nextSub(3 * time.Second) // RemoteInvitationCreated
	_ = c2Rejoin.nextSub(3 * time.Second) // RemoteDeviceJoined(1)
	_ = c2Rejoin.nextSub(3 * time.Second) // CREATE_CHANNEL for host ep=2

	// Host receives RemoteDeviceJoined(3), not 2.
	s = c1.nextSub(3 * time.Second)
	if s.Payload[0] != CofaR2CRemoteDeviceJoinedV1 || binary.LittleEndian.Uint16(s.Payload[1:3]) != 3 {
		t.Fatalf("host expected RemoteDeviceJoined(3), got %x", s.Payload)
	}

	// Rejoined client creates endpoint 6 (3*2+0) and exchanges data cleanly with host.
	c2Rejoin.sendSub(XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(0, 0, EncodeClientCreateEndpointV2(EndpointDomainPublic, "JOIN", nil)),
	})
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubCreateChannel {
		t.Fatalf("host expected CREATE_CHANNEL on rejoin, got 0x%02x", s.SubType)
	}
	c2Rejoin.sendSub(XRNMSub{
		SubType:    XRNMSubData,
		Reliable:   true,
		Sequential: true,
		ChannelID:  3,
		Payload:    EncodeDataFromEndpointV1(false, []uint16{2}, []byte("rejoined-ok")),
	})
	s = c1.nextSub(3 * time.Second)
	if s.SubType != XRNMSubData || !bytes.Equal(s.Payload, EncodeDataFromEndpointV1(false, []uint16{2}, []byte("rejoined-ok"))) {
		t.Fatalf("host expected rejoined-ok payload, got %+v", s)
	}
}

func TestUnwrapXRNMUnencryptedDataPacket(t *testing.T) {
	sub := XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  3,
		Payload:    EncodeCreateChannelSub(1, 0, EncodeClientCreateEndpointV2(EndpointDomainPublic, "USER1", nil)),
	}
	dg := EncodeUnencryptedDataPacket(1, 42, 7, sub)
	if encLen := binary.BigEndian.Uint16(dg[0:2]); encLen != 4 {
		t.Fatalf("expected encryptedBodySize=4 for unencrypted DATA packet, got %d", encLen)
	}
	body, err := UnwrapXRNM(dg)
	if err != nil {
		t.Fatalf("UnwrapXRNM unencrypted DATA packet: %v", err)
	}
	pkt, err := ParseDataPacket(body)
	if err != nil {
		t.Fatalf("ParseDataPacket: %v", err)
	}
	if len(pkt.Subs) != 1 || pkt.Subs[0].SubType != XRNMSubCreateChannel {
		t.Fatalf("unexpected subs: %+v", pkt.Subs)
	}
	cc, err := ParseCreateChannelSub(pkt.Subs[0].Payload)
	if err != nil {
		t.Fatalf("ParseCreateChannelSub: %v", err)
	}
	if cc.ChannelType != 1 || cc.CreateCount != 0 {
		t.Fatalf("expected channelType=1 createCount=0, got %+v", cc)
	}
}

func TestCofaVersionNegotiation(t *testing.T) {
	if got := NegotiateCofaMinor(9); got != 9 {
		t.Fatalf("NegotiateCofaMinor(9) = %d, want 9", got)
	}
	if got := NegotiateCofaMinor(10); got != 10 {
		t.Fatalf("NegotiateCofaMinor(10) = %d, want 10", got)
	}
	if got := NegotiateCofaMinor(8); got != 9 {
		t.Fatalf("NegotiateCofaMinor(8) = %d, want 9", got)
	}
	if got := NegotiateCofaMinor(12); got != 10 {
		t.Fatalf("NegotiateCofaMinor(12) = %d, want 10", got)
	}

	relay, err := NewRelay(Config{ListenAddr: "127.0.0.1:0", PublicHost: "127.0.0.1"})
	if err != nil {
		t.Fatalf("NewRelay: %v", err)
	}
	defer relay.Close()

	devID, _ := ParseGUID("33333333-4444-5555-6666-777777777777")
	netID, err := relay.RegisterNetwork("a506772d-5a5b-f947-a73a-e2679892a561", CreationCookie{
		Version:                      4,
		MaxUsers:                     8,
		MaxDevices:                   8,
		MaxUsersPerDevice:            1,
		MaxDevicesPerUser:            1,
		MaxPublicEndpointsPerDevice:  1,
		MaxPrivateEndpointsPerDevice: 0,
	})
	if err != nil {
		t.Fatalf("RegisterNetwork: %v", err)
	}

	for _, wantMinor := range []uint8{9, 10} {
		tc := dialTestClient(t, relay.listener.Addr().String(), relay.Thumbprint())
		req := EncodeConnectRequest(ConnectRequest{
			ProtoMajor:      1,
			ProtoMinor:      5,
			RecvPoolSize:    100,
			NormalAckPeriod: 16,
			LazyAckPeriod:   200,
			ClientLinkID:    0x20000000 + uint32(wantMinor),
			ClientTimestamp: 1234,
			MaxSendChannels: 1024,
			DefEncSendChans: 2,
			LinkRequestPayload: EncodeDeviceInfoV5(DeviceInfoV5{
				NetworkID:        netID,
				DeviceInstanceID: devID,
				ProtoMajor:       3,
				ProtoMinor:       wantMinor,
				Platform:         4,
			}),
		})
		if _, err := tc.conn.Write(req); err != nil {
			tc.close()
			t.Fatalf("write CONNECTREQUEST minor=%d: %v", wantMinor, err)
		}
		buf := make([]byte, 2048)
		_ = tc.conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		n, err := tc.conn.Read(buf)
		tc.close()
		if err != nil {
			t.Fatalf("read CONNECTACCEPT minor=%d: %v", wantMinor, err)
		}
		body, err := UnwrapXRNM(buf[:n])
		if err != nil || len(body) < 37 || body[0] != XRNMPktConnectAccept {
			t.Fatalf("invalid CONNECTACCEPT minor=%d: err=%v len=%d", wantMinor, err, len(body))
		}
		// CONNECTACCEPT header is 32 bytes (29 + 1 flags + 2 encCh), followed by CofaRelayConnectionAcceptedMessageV2 (5 bytes).
		acceptPayload := body[32:]
		if len(acceptPayload) < 5 || acceptPayload[0] != 0x02 || acceptPayload[1] != 3 || acceptPayload[2] != wantMinor {
			t.Fatalf("minor=%d: got CofaRelayConnectionAcceptedV2=%x, want 02 03 %02x 00 00", wantMinor, acceptPayload, wantMinor)
		}
	}
}
