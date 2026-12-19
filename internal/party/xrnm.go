package party

import (
	"encoding/binary"
	"errors"
	"fmt"
)

// XRNM 1.5 packet types (inside DTLS application data, Big-Endian).
const (
	XRNMPktConnectRequest  uint8 = 0x01
	XRNMPktConnectAccept   uint8 = 0x02
	XRNMPktConnectComplete uint8 = 0x03
	XRNMPktConnectDeny     uint8 = 0x04
	XRNMPktDisconnect      uint8 = 0x05
	XRNMPktDack            uint8 = 0x06
	XRNMPktLinkProbe       uint8 = 0x07
)

// XRNM sub-message types.
const (
	XRNMSubCreateChannel    uint8 = 0x01
	XRNMSubTerminateChannel uint8 = 0x02
	XRNMSubFragmentStart    uint8 = 0x03
	XRNMSubSyncPoint        uint8 = 0x04
	XRNMSubData             uint8 = 0x80
)

// XRNM default encrypted wire channel IDs established by handshake.
const (
	XRNMChanAdmin      uint32 = 1
	XRNMChanInvitation uint32 = 2
)

// XRNMMaxPayloadPerSub keeps a single DTLS application datagram safely inside
// Party.nro's fixed 1356-byte DTLS MTU after record/AEAD/XRNM overhead.
const XRNMMaxPayloadPerSub = 1100

// ConnectRequest is a parsed XRNM CONNECTREQUEST (0x01).
type ConnectRequest struct {
	ProtoMajor         uint8
	ProtoMinor         uint8
	RecvPoolSize       uint16
	NormalAckPeriod    uint16
	LazyAckPeriod      uint16
	ClientLinkID       uint32
	ClientTimestamp    uint32
	MaxSendChannels    uint32
	DefEncSendChans    uint16
	DefUnencSendChans  uint16
	LinkRequestPayload []byte
}

// ParseConnectRequest parses an XRNM CONNECTREQUEST body (starting at byte 2 = 0x01).
func ParseConnectRequest(body []byte) (ConnectRequest, error) {
	var r ConnectRequest
	if len(body) < 22 || body[0] != XRNMPktConnectRequest {
		return r, errors.New("invalid XRNM CONNECTREQUEST")
	}
	r.ProtoMajor = body[1]
	r.ProtoMinor = body[2]
	r.RecvPoolSize = binary.BigEndian.Uint16(body[3:5])
	r.NormalAckPeriod = binary.BigEndian.Uint16(body[5:7])
	r.LazyAckPeriod = binary.BigEndian.Uint16(body[7:9])
	r.ClientLinkID = binary.BigEndian.Uint32(body[9:13])
	r.ClientTimestamp = binary.BigEndian.Uint32(body[13:17])
	r.MaxSendChannels = binary.BigEndian.Uint32(body[17:21])
	flags := body[21]
	off := 22
	if flags&0x01 != 0 {
		if len(body) < off+2 {
			return r, errors.New("truncated CONNECTREQUEST enc channels")
		}
		r.DefEncSendChans = binary.BigEndian.Uint16(body[off : off+2])
		off += 2
	}
	if flags&0x02 != 0 {
		if len(body) < off+2 {
			return r, errors.New("truncated CONNECTREQUEST unenc channels")
		}
		r.DefUnencSendChans = binary.BigEndian.Uint16(body[off : off+2])
		off += 2
	}
	r.LinkRequestPayload = append([]byte(nil), body[off:]...)
	return r, nil
}

// EncodeConnectRequest builds an XRNM CONNECTREQUEST datagram (used in tests).
func EncodeConnectRequest(req ConnectRequest) []byte {
	var body []byte
	body = append(body, XRNMPktConnectRequest, req.ProtoMajor, req.ProtoMinor)
	body = binary.BigEndian.AppendUint16(body, req.RecvPoolSize)
	body = binary.BigEndian.AppendUint16(body, req.NormalAckPeriod)
	body = binary.BigEndian.AppendUint16(body, req.LazyAckPeriod)
	body = binary.BigEndian.AppendUint32(body, req.ClientLinkID)
	body = binary.BigEndian.AppendUint32(body, req.ClientTimestamp)
	body = binary.BigEndian.AppendUint32(body, req.MaxSendChannels)
	flags := uint8(0)
	if req.DefEncSendChans > 0 {
		flags |= 0x01
	}
	if req.DefUnencSendChans > 0 {
		flags |= 0x02
	}
	body = append(body, flags)
	if req.DefEncSendChans > 0 {
		body = binary.BigEndian.AppendUint16(body, req.DefEncSendChans)
	}
	if req.DefUnencSendChans > 0 {
		body = binary.BigEndian.AppendUint16(body, req.DefUnencSendChans)
	}
	body = append(body, req.LinkRequestPayload...)
	return wrapXRNM(body)
}

// EncodeConnectAccept builds an XRNM CONNECTACCEPT (0x02) datagram satisfying
// every validation check in Party.nro (0x2be1e0):
//   - protoMajor=1, protoMinor=5
//   - 4 <= wRecvPoolSize <= 1608 (100)
//   - 0 <= wNormalAckPeriod <= 16 (16)
//   - 1 <= wLazyAckPeriod <= 60000 (200)
//   - wDefaultEncryptedRecvChannels = 2 (bit 0 set)
func EncodeConnectAccept(clientLinkID, serverLinkID, echoTS, serverTS, maxRecvCh uint32, acceptPayload []byte) []byte {
	if maxRecvCh == 0 || maxRecvCh > 1024 {
		maxRecvCh = 1024
	}
	var body []byte
	body = append(body, XRNMPktConnectAccept, 1, 5)
	body = binary.BigEndian.AppendUint16(body, 100) // wRecvPoolSize
	body = binary.BigEndian.AppendUint16(body, 16)  // wNormalAckPeriod (<= 16 required)
	body = binary.BigEndian.AppendUint16(body, 200) // wLazyAckPeriod
	body = binary.BigEndian.AppendUint32(body, clientLinkID)
	body = binary.BigEndian.AppendUint32(body, serverLinkID)
	body = binary.BigEndian.AppendUint32(body, echoTS)
	body = binary.BigEndian.AppendUint32(body, serverTS)
	body = binary.BigEndian.AppendUint32(body, maxRecvCh)
	body = append(body, 0x01)                     // bit 0: default encrypted recv channels follow; no reflected addr
	body = binary.BigEndian.AppendUint16(body, 2) // 2 default encrypted channels (1=Admin, 2=Invitation)
	body = append(body, acceptPayload...)
	return wrapXRNM(body)
}

// EncodeConnectComplete builds an XRNM CONNECTCOMPLETE (0x03) datagram (used in tests).
func EncodeConnectComplete(combinedLinkID, echoTS uint32) []byte {
	var body []byte
	body = append(body, XRNMPktConnectComplete)
	body = binary.BigEndian.AppendUint32(body, combinedLinkID)
	body = binary.BigEndian.AppendUint32(body, echoTS)
	body = append(body, 0x00) // addrType = none
	return wrapXRNM(body)
}

// EncodeConnectDeny builds an XRNM CONNECTDENY (0x04) datagram.
func EncodeConnectDeny(clientLinkID, denyHRESULT uint32, denyPayload []byte) []byte {
	var body []byte
	body = append(body, XRNMPktConnectDeny, 1, 5)
	body = binary.BigEndian.AppendUint32(body, clientLinkID)
	body = binary.BigEndian.AppendUint32(body, denyHRESULT)
	body = append(body, denyPayload...)
	return wrapXRNM(body)
}

// EncodeDisconnect builds an XRNM DISCONNECT (0x05) datagram (7 bytes).
func EncodeDisconnect(combinedLinkID uint32) []byte {
	var body [5]byte
	body[0] = XRNMPktDisconnect
	binary.BigEndian.PutUint32(body[1:5], combinedLinkID)
	return wrapXRNM(body[:])
}

// EncodeDack builds an XRNM DACK (0x06) datagram acknowledging all packets < wNEL.
func EncodeDack(wNEL uint16) []byte {
	wNEL &= 0x03FF
	body := []byte{
		XRNMPktDack,
		0x00, // flags: no SACK
		byte((wNEL >> 8) & 0x03),
		byte(wNEL & 0xFF),
	}
	return wrapXRNM(body)
}

// LinkProbe is a parsed XRNM LINKPROBE (0x07).
type LinkProbe struct {
	IsRequest bool
	NSPktID   uint16
	NEL       uint16
	ProbeID   uint32
}

// ParseLinkProbe parses a LINKPROBE body (starting at byte 2 = 0x07).
func ParseLinkProbe(body []byte) (LinkProbe, error) {
	var p LinkProbe
	if len(body) < 9 || body[0] != XRNMPktLinkProbe {
		return p, errors.New("invalid XRNM LINKPROBE")
	}
	p.IsRequest = (body[1] & 0x80) != 0
	p.NSPktID = uint16(body[1]&0x03)<<8 | uint16(body[2])
	p.NEL = uint16(body[3]&0x03)<<8 | uint16(body[4])
	p.ProbeID = binary.BigEndian.Uint32(body[5:9])
	return p, nil
}

// EncodeLinkProbe builds an XRNM LINKPROBE (0x07) request or response.
func EncodeLinkProbe(isRequest bool, wNSPktID, wNEL uint16, probeID uint32) []byte {
	wNSPktID &= 0x03FF
	wNEL &= 0x03FF
	b1 := byte((wNSPktID >> 8) & 0x03)
	if isRequest {
		b1 |= 0x80
	}
	var body [9]byte
	body[0] = XRNMPktLinkProbe
	body[1] = b1
	body[2] = byte(wNSPktID & 0xFF)
	body[3] = byte((wNEL >> 8) & 0x03) // compressedNCD = 0
	body[4] = byte(wNEL & 0xFF)
	binary.BigEndian.PutUint32(body[5:9], probeID)
	return wrapXRNM(body[:])
}

// XRNMSub represents one sub-message inside an XRNM DATA packet.
type XRNMSub struct {
	SubType    uint8 // 0x80 for DATA, 0x01..0x04 for control
	Reliable   bool
	Sequential bool
	ChannelID  uint32
	HasSeq     bool
	Seq        uint16
	Payload    []byte
}

// XRNMDataPacket is a parsed XRNM DATA packet (byte 2 >= 0x80).
type XRNMDataPacket struct {
	AckType        uint8
	ProcessReceipt bool
	PktID          uint16
	NEL            uint16
	Subs           []XRNMSub
}

// ParseDataPacket parses an XRNM DATA body (starting at byte 2 >= 0x80).
func ParseDataPacket(body []byte) (XRNMDataPacket, error) {
	var pkt XRNMDataPacket
	if len(body) < 4 || body[0]&0x80 == 0 {
		return pkt, errors.New("invalid XRNM DATA packet")
	}
	pkt.AckType = (body[0] >> 5) & 0x03
	pkt.ProcessReceipt = (body[0] & 0x10) != 0
	hasSack := (body[0] & 0x08) != 0
	hasGap := (body[0] & 0x04) != 0
	pkt.PktID = uint16(body[0]&0x03)<<8 | uint16(body[1])
	pkt.NEL = uint16(body[2]&0x03)<<8 | uint16(body[3])

	off := 4
	var err error
	if hasGap {
		off, err = skip7BitField(body, off)
		if err != nil {
			return pkt, fmt.Errorf("skip GAP: %w", err)
		}
	}
	if hasSack {
		off, err = skip7BitField(body, off)
		if err != nil {
			return pkt, fmt.Errorf("skip SACK: %w", err)
		}
	}

	// Track last seen sequence number per channel within this packet for the
	// XRNM sequential-omission optimization (when two sequential subs for the
	// same channel appear back-to-back in one DATA packet).
	lastSeqInPkt := map[uint32]uint16{}

	for off < len(body) {
		flags := body[off]
		off++
		isData := (flags & 0x80) != 0
		rel := (flags & 0x40) != 0
		seq := (flags & 0x20) != 0
		size16 := (flags & 0x10) != 0
		chID := uint32(flags & 0x0F)
		if chID == 0 {
			chID, off, err = readExtChannelID(body, off)
			if err != nil {
				return pkt, fmt.Errorf("ext channel id: %w", err)
			}
		}
		if chID == 0 {
			return pkt, errors.New("wire channel id 0 is invalid")
		}
		var wSeq uint16
		hasSeq := false
		if seq {
			if prev, ok := lastSeqInPkt[chID]; ok {
				// Sequential sub on same channel within same packet omits wSeq.
				wSeq = prev + 1
				hasSeq = true
				lastSeqInPkt[chID] = wSeq
			} else {
				if off+2 > len(body) {
					return pkt, errors.New("truncated sub-message wSeq")
				}
				wSeq = binary.BigEndian.Uint16(body[off : off+2])
				off += 2
				hasSeq = true
				lastSeqInPkt[chID] = wSeq
			}
		}

		var payloadLen int
		if size16 {
			if off+2 > len(body) {
				return pkt, errors.New("truncated sub-message 16-bit size")
			}
			payloadLen = int(binary.BigEndian.Uint16(body[off : off+2]))
			off += 2
		} else {
			if off+1 > len(body) {
				return pkt, errors.New("truncated sub-message 8-bit size")
			}
			compact := body[off]
			off++
			if compact == 0 {
				if isData {
					payloadLen = len(body) - off
				} else {
					payloadLen = len(body) - off - 1
				}
			} else {
				payloadLen = int(compact) * 2
			}
		}

		subType := XRNMSubData
		if !isData {
			if off+1 > len(body) {
				return pkt, errors.New("truncated control subType")
			}
			subType = body[off]
			off++
		}
		if payloadLen < 0 || off+payloadLen > len(body) {
			return pkt, fmt.Errorf("sub-message payload out of range (off=%d len=%d total=%d)", off, payloadLen, len(body))
		}
		payload := append([]byte(nil), body[off:off+payloadLen]...)
		off += payloadLen
		pkt.Subs = append(pkt.Subs, XRNMSub{
			SubType:    subType,
			Reliable:   rel,
			Sequential: seq,
			ChannelID:  chID,
			HasSeq:     hasSeq,
			Seq:        wSeq,
			Payload:    payload,
		})
	}
	return pkt, nil
}

// EncodeDataPacket builds an XRNM DATA datagram containing one or more sub-messages
// in the encrypted portion (encryptedBodySize = len(body)).
// Each sub-message uses an explicit 16-bit BE size and explicit wSeq (when
// sequential) so every packet is unambiguous to Party.nro's ParseHeader.
func EncodeDataPacket(ackType uint8, wPktID, wNEL uint16, subs ...XRNMSub) []byte {
	body := buildDataPacketBody(ackType, wPktID, wNEL, subs...)
	return wrapXRNM(body)
}

// EncodeUnencryptedDataPacket builds an XRNM DATA datagram whose 4-byte DATA
// header is in the encrypted portion (encryptedBodySize = 4) and whose
// sub-messages follow in the unencrypted portion (required by Party.nro for
// channelType=1 unencrypted endpoint channels).
func EncodeUnencryptedDataPacket(ackType uint8, wPktID, wNEL uint16, subs ...XRNMSub) []byte {
	body := buildDataPacketBody(ackType, wPktID, wNEL, subs...)
	return wrapXRNMWithEncLen(body, 4)
}

func buildDataPacketBody(ackType uint8, wPktID, wNEL uint16, subs ...XRNMSub) []byte {
	wPktID &= 0x03FF
	wNEL &= 0x03FF
	b0 := byte(0x80) | ((ackType & 0x03) << 5) | byte((wPktID>>8)&0x03)
	var body []byte
	body = append(body, b0, byte(wPktID&0xFF), byte((wNEL>>8)&0x03), byte(wNEL&0xFF))
	for _, s := range subs {
		var flags byte
		if s.SubType == XRNMSubData {
			flags |= 0x80
		}
		if s.Reliable {
			flags |= 0x40
		}
		if s.Sequential {
			flags |= 0x20
		}
		flags |= 0x10 // always emit 16-bit BE size for exact odd/even lengths
		if s.ChannelID >= 1 && s.ChannelID <= 15 {
			flags |= byte(s.ChannelID)
			body = append(body, flags)
		} else {
			body = append(body, flags)
			body = appendExtChannelID(body, s.ChannelID)
		}
		if s.Sequential {
			body = binary.BigEndian.AppendUint16(body, s.Seq)
		}
		body = binary.BigEndian.AppendUint16(body, uint16(len(s.Payload)))
		if s.SubType != XRNMSubData {
			body = append(body, s.SubType)
		}
		body = append(body, s.Payload...)
	}
	return body
}

// CreateChannelSub is the parsed body of XRNM CREATE_CHANNEL (subType 0x01).
type CreateChannelSub struct {
	ChannelType uint8
	CreateCount uint16
	ChannelData []byte
}

// ParseCreateChannelSub parses the body of subType 0x01.
func ParseCreateChannelSub(p []byte) (CreateChannelSub, error) {
	var c CreateChannelSub
	if len(p) < 7 {
		return c, errors.New("CREATE_CHANNEL payload too short")
	}
	hasSync := (p[0] & 0x80) != 0
	c.ChannelType = p[0] & 0x7F
	c.CreateCount = binary.BigEndian.Uint16(p[1:3])
	dataLen := int(binary.BigEndian.Uint32(p[3:7]))
	off := 7
	if hasSync {
		if len(p) < off+2 {
			return c, errors.New("CREATE_CHANNEL missing syncDep")
		}
		off += 2
	}
	if off+dataLen > len(p) {
		return c, errors.New("CREATE_CHANNEL data truncated")
	}
	c.ChannelData = append([]byte(nil), p[off:off+dataLen]...)
	return c, nil
}

// EncodeCreateChannelSub builds the body of XRNM CREATE_CHANNEL (subType 0x01).
func EncodeCreateChannelSub(channelType uint8, createCount uint16, channelData []byte) []byte {
	out := make([]byte, 7+len(channelData))
	out[0] = channelType & 0x7F
	binary.BigEndian.PutUint16(out[1:3], createCount)
	binary.BigEndian.PutUint32(out[3:7], uint32(len(channelData)))
	copy(out[7:], channelData)
	return out
}

// TerminateChannelSub is the parsed body of XRNM TERMINATE_CHANNEL (subType 0x02).
// RelUnseqCount is the exact number of reliable-unsequential sub-messages sent
// on the channel (including its initial CREATE_CHANNEL sub); Party.nro's
// IsPrematureTerminate stalls channel termination forever if this mismatches
// m_wCurrentRelUnseqCount.
type TerminateChannelSub struct {
	RelUnseqCount uint16
	TerminateData []byte
}

// ParseTerminateChannelSub parses the body of subType 0x02.
func ParseTerminateChannelSub(p []byte) (TerminateChannelSub, error) {
	var t TerminateChannelSub
	if len(p) < 6 {
		return t, errors.New("TERMINATE_CHANNEL payload too short")
	}
	t.RelUnseqCount = binary.BigEndian.Uint16(p[0:2])
	dataLen := int(binary.BigEndian.Uint32(p[2:6]))
	if 6+dataLen > len(p) {
		return t, errors.New("TERMINATE_CHANNEL data truncated")
	}
	t.TerminateData = append([]byte(nil), p[6:6+dataLen]...)
	return t, nil
}

// EncodeTerminateChannelSub builds the body of XRNM TERMINATE_CHANNEL (subType 0x02).
func EncodeTerminateChannelSub(relUnseqCount uint16, terminateData []byte) []byte {
	out := make([]byte, 6+len(terminateData))
	binary.BigEndian.PutUint16(out[0:2], relUnseqCount)
	binary.BigEndian.PutUint32(out[2:6], uint32(len(terminateData)))
	copy(out[6:], terminateData)
	return out
}

// UnwrapXRNM strips and verifies the 2-byte BE encryptedBodySize header.
// For control packets (byte 2 < 0x80), encryptedBodySize must equal the entire
// remaining body. For DATA packets (byte 2 >= 0x80), XRNM 1.5 allows
// unencrypted sub-messages to follow the encrypted portion (4 <= encSize <= len-2).
func UnwrapXRNM(datagram []byte) ([]byte, error) {
	if len(datagram) < 3 {
		return nil, errors.New("XRNM datagram too short")
	}
	encLen := int(binary.BigEndian.Uint16(datagram[0:2]))
	bodyLen := len(datagram) - 2
	if datagram[2]&0x80 != 0 {
		if encLen < 4 || encLen > bodyLen {
			return nil, fmt.Errorf("XRNM DATA encrypted size out of range: enc=%d body=%d", encLen, bodyLen)
		}
		return datagram[2:], nil
	}
	if encLen != bodyLen {
		return nil, fmt.Errorf("XRNM body size mismatch: header=%d actual=%d", encLen, bodyLen)
	}
	return datagram[2:], nil
}

func wrapXRNM(body []byte) []byte {
	return wrapXRNMWithEncLen(body, len(body))
}

func wrapXRNMWithEncLen(body []byte, encLen int) []byte {
	out := make([]byte, 2+len(body))
	binary.BigEndian.PutUint16(out[0:2], uint16(encLen))
	copy(out[2:], body)
	return out
}

func skip7BitField(b []byte, off int) (int, error) {
	for off < len(b) {
		v := b[off]
		off++
		if v&0x80 != 0 {
			return off, nil
		}
	}
	return off, errors.New("unterminated 7-bit field")
}

func readExtChannelID(b []byte, off int) (uint32, int, error) {
	if off >= len(b) {
		return 0, off, errors.New("truncated ext channel id")
	}
	first := b[off]
	if first&0x80 == 0 {
		return uint32(first), off + 1, nil
	}
	if first&0x40 == 0 {
		if off+2 > len(b) {
			return 0, off, errors.New("truncated 2-byte ext channel id")
		}
		v := binary.BigEndian.Uint16(b[off:off+2]) & 0x3FFF
		return uint32(v), off + 2, nil
	}
	if off+4 > len(b) {
		return 0, off, errors.New("truncated 4-byte ext channel id")
	}
	v := binary.BigEndian.Uint32(b[off:off+4]) & 0x3FFFFFFF
	return v, off + 4, nil
}

func appendExtChannelID(dst []byte, id uint32) []byte {
	switch {
	case id <= 127:
		return append(dst, byte(id))
	case id <= 16383:
		return binary.BigEndian.AppendUint16(dst, 0x8000|uint16(id))
	default:
		return binary.BigEndian.AppendUint32(dst, 0xC0000000|(id&0x3FFFFFFF))
	}
}

// seqDiff10 returns the signed modular difference (a - b) in 10-bit space (-512..+511).
func seqDiff10(a, b uint16) int {
	d := int((a - b) & 0x03FF)
	if d >= 512 {
		d -= 1024
	}
	return d
}
