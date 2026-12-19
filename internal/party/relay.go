package party

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/dtls/v3"
)

const (
	// DefaultDTLSMinMTU matches Party.nro's fixed 1356-byte DTLS handshake MTU.
	PartyDLTSMTU = 1356

	maxFragmentSize    = 2 * 1024 * 1024 // 2 MiB safety cap for XRNM reassembly
	retransmitInterval = 200 * time.Millisecond
	retransmitTick     = 100 * time.Millisecond
	clientIdleTimeout  = 180 * time.Second
	networkIdleTTL     = 10 * time.Minute
)

// TokenVerifier validates a PlayFab EntityToken presented by a Party client
// inside Cofa AuthenticationRequest (0x11). Returning nil accepts the user.
type TokenVerifier func(entityToken, entityID string) error

// Stats reports live relay health metrics.
type Stats struct {
	ListenAddr     string `json:"listen_addr"`
	PublicHost     string `json:"public_host"`
	Port           int    `json:"port"`
	Thumbprint     string `json:"dtls_thumbprint"`
	ActiveNetworks int    `json:"active_networks"`
	ActiveClients  int    `json:"active_clients"`
	PacketsRelayed uint64 `json:"packets_relayed"`
}

// Relay implements a PlayFab Party (DTLS 1.2 + XRNM 1.5 + Cofa 3.9/3.10)
// relay server running in clean relay-only mode.
type Relay struct {
	mu            sync.RWMutex
	listener      net.Listener
	cert          tls.Certificate
	thumbprint    string
	listenAddr    string
	publicHost    string
	port          int
	tokenVerifier TokenVerifier
	networks      map[[16]byte]*partyNetwork
	activeClients atomic.Int64
	packetsMoved  atomic.Uint64
	closed        chan struct{}
	closeOnce     sync.Once
}

// Config configures a Party Relay instance.
type Config struct {
	ListenAddr    string
	PublicHost    string
	CertDir       string
	TokenVerifier TokenVerifier
}

// NewRelay starts a DTLS 1.2 UDP listener for PlayFab Party clients.
func NewRelay(cfg Config) (*Relay, error) {
	if cfg.ListenAddr == "" {
		cfg.ListenAddr = ":22653"
	}
	cert, thumb, err := LoadOrCreateCert(cfg.CertDir)
	if err != nil {
		return nil, fmt.Errorf("party cert: %w", err)
	}
	udpAddr, err := net.ResolveUDPAddr("udp", cfg.ListenAddr)
	if err != nil {
		return nil, fmt.Errorf("resolve party listen addr %q: %w", cfg.ListenAddr, err)
	}
	dtlsCfg := &dtls.Config{
		Certificates:         []tls.Certificate{cert},
		ClientAuth:           dtls.NoClientCert,
		ExtendedMasterSecret: dtls.RequestExtendedMasterSecret,
		MTU:                  PartyDLTSMTU,
		FlightInterval:       200 * time.Millisecond,
	}
	ln, err := dtls.Listen("udp", udpAddr, dtlsCfg)
	if err != nil {
		return nil, fmt.Errorf("dtls listen %s: %w", cfg.ListenAddr, err)
	}
	actualPort := 0
	if ua, ok := ln.Addr().(*net.UDPAddr); ok {
		actualPort = ua.Port
	}
	r := &Relay{
		listener:      ln,
		cert:          cert,
		thumbprint:    thumb,
		listenAddr:    ln.Addr().String(),
		publicHost:    cfg.PublicHost,
		port:          actualPort,
		tokenVerifier: cfg.TokenVerifier,
		networks:      make(map[[16]byte]*partyNetwork),
		closed:        make(chan struct{}),
	}
	go r.acceptLoop()
	go r.reapLoop()
	return r, nil
}

// Port returns the bound UDP port.
func (r *Relay) Port() int { return r.port }

// Thumbprint returns the 64-char uppercase hex SHA-256 of the DTLS server cert.
func (r *Relay) Thumbprint() string { return r.thumbprint }

// PublicHost returns the configured external hostname/IP for RequestParty responses.
func (r *Relay) PublicHost() string { return r.publicHost }

// Stats returns a point-in-time snapshot of relay state.
func (r *Relay) Stats() Stats {
	r.mu.RLock()
	netCount := len(r.networks)
	r.mu.RUnlock()
	return Stats{
		ListenAddr:     r.listenAddr,
		PublicHost:     r.publicHost,
		Port:           r.port,
		Thumbprint:     r.thumbprint,
		ActiveNetworks: netCount,
		ActiveClients:  int(r.activeClients.Load()),
		PacketsRelayed: r.packetsMoved.Load(),
	}
}

// NetworkSnapshot captures one active Party network and its currently
// authenticated entity IDs for server-side session accounting.
type NetworkSnapshot struct {
	NetworkID string
	TitleID   string
	EntityIDs []string
}

// RegisterNetwork pre-allocates network state from POST /Party/RequestParty.
func (r *Relay) RegisterNetwork(partyID string, cookie CreationCookie) ([16]byte, error) {
	return r.RegisterNetworkWithTitle(partyID, "", cookie)
}

// RegisterNetworkWithTitle pre-allocates network state tagged with its PlayFab TitleId.
func (r *Relay) RegisterNetworkWithTitle(partyID, titleID string, cookie CreationCookie) ([16]byte, error) {
	id, err := ParseGUID(partyID)
	if err != nil {
		return [16]byte{}, err
	}
	titleID = strings.ToUpper(strings.TrimSpace(titleID))
	r.mu.Lock()
	defer r.mu.Unlock()
	if existing, ok := r.networks[id]; ok {
		existing.mu.Lock()
		existing.lastActivity = time.Now()
		if existing.titleID == "" && titleID != "" {
			existing.titleID = titleID
		}
		existing.mu.Unlock()
		return id, nil
	}
	net := newPartyNetwork(id, cookie)
	net.titleID = titleID
	r.networks[id] = net
	return id, nil
}

// SnapshotNetworks returns a race-free snapshot of active Party networks and
// their currently authenticated entity IDs.
func (r *Relay) SnapshotNetworks() []NetworkSnapshot {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	nets := make([]*partyNetwork, 0, len(r.networks))
	for _, n := range r.networks {
		nets = append(nets, n)
	}
	r.mu.RUnlock()

	out := make([]NetworkSnapshot, 0, len(nets))
	for _, n := range nets {
		n.mu.Lock()
		if len(n.devices) == 0 {
			n.mu.Unlock()
			continue
		}
		seen := make(map[string]bool, len(n.devices))
		var ids []string
		for _, dev := range n.devices {
			for uid := range dev.authedUsers {
				if uid != "" && !seen[uid] {
					seen[uid] = true
					ids = append(ids, uid)
				}
			}
		}
		snap := NetworkSnapshot{
			NetworkID: FormatGUID(n.id),
			TitleID:   n.titleID,
			EntityIDs: ids,
		}
		n.mu.Unlock()
		if len(snap.EntityIDs) > 0 {
			out = append(out, snap)
		}
	}
	return out
}

// Close shuts down the DTLS listener and disconnects active peers.
func (r *Relay) Close() error {
	var err error
	r.closeOnce.Do(func() {
		close(r.closed)
		err = r.listener.Close()
		r.mu.Lock()
		nets := make([]*partyNetwork, 0, len(r.networks))
		for _, n := range r.networks {
			nets = append(nets, n)
		}
		r.networks = make(map[[16]byte]*partyNetwork)
		r.mu.Unlock()
		for _, n := range nets {
			n.closeAll()
		}
	})
	return err
}

func (r *Relay) getOrCreateNetwork(id [16]byte) *partyNetwork {
	r.mu.Lock()
	defer r.mu.Unlock()
	if n, ok := r.networks[id]; ok {
		n.mu.Lock()
		n.lastActivity = time.Now()
		n.mu.Unlock()
		return n
	}
	n := newPartyNetwork(id, DefaultCreationCookie())
	r.networks[id] = n
	return n
}

func (r *Relay) acceptLoop() {
	for {
		conn, err := r.listener.Accept()
		if err != nil {
			select {
			case <-r.closed:
				return
			default:
			}
			continue
		}
		go r.handleConn(conn)
	}
}

func (r *Relay) reapLoop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-r.closed:
			return
		case <-ticker.C:
			now := time.Now()
			r.mu.Lock()
			for id, n := range r.networks {
				n.mu.Lock()
				empty := len(n.devices) == 0 && now.Sub(n.lastActivity) > networkIdleTTL
				n.mu.Unlock()
				if empty {
					delete(r.networks, id)
				}
			}
			r.mu.Unlock()
		}
	}
}

func (r *Relay) handleConn(conn net.Conn) {
	r.activeClients.Add(1)
	defer r.activeClients.Add(-1)
	defer conn.Close()

	// Complete DTLS handshake with a bounded timeout so dead UDP probes do not leak goroutines.
	if dc, ok := conn.(*dtls.Conn); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := dc.HandshakeContext(ctx)
		cancel()
		if err != nil {
			return
		}
	}

	c := newPartyClient(r, conn)
	c.run()
}

// --- Network & Endpoint State ---

type epKey struct {
	domain uint8
	id     uint16
}

type partyEndpoint struct {
	id              uint16
	domain          uint8
	channelType     uint8 // XRNM channel type: 0=encrypted, 1=unencrypted
	ownerDeviceIdx  uint16
	creatorWireChID uint32
	creatorUserID   string
	customData      []byte
	forwardConfigs  [64][]uint16
}

type partyNetwork struct {
	mu              sync.Mutex
	id              [16]byte
	titleID         string
	cookie          CreationCookie
	devices         map[uint16]*partyClient
	nextDeviceIndex uint16
	endpoints       map[epKey]*partyEndpoint
	invitations     map[uint32]InvitationConfig
	nextInvModelID  uint32
	lastActivity    time.Time
}

func newPartyNetwork(id [16]byte, cookie CreationCookie) *partyNetwork {
	if cookie.MaxDevices == 0 {
		cookie = DefaultCreationCookie()
	}
	invs := make(map[uint32]InvitationConfig)
	if cookie.InitialInvitation.Identifier != "" {
		invs[1] = cookie.InitialInvitation
	}
	return &partyNetwork{
		id:              id,
		cookie:          cookie,
		devices:         make(map[uint16]*partyClient),
		nextDeviceIndex: 1,
		endpoints:       make(map[epKey]*partyEndpoint),
		invitations:     invs,
		nextInvModelID:  2,
		lastActivity:    time.Now(),
	}
}

func (n *partyNetwork) closeAll() {
	n.mu.Lock()
	clients := make([]*partyClient, 0, len(n.devices))
	for _, c := range n.devices {
		clients = append(clients, c)
	}
	n.devices = make(map[uint16]*partyClient)
	n.mu.Unlock()
	for _, c := range clients {
		c.close()
	}
}

// allocDeviceIndexLocked assigns a reuse-averse 1-based device index in
// 1..MaxDevices so a quickly reconnecting client does not collide with an
// asynchronously finishing RemoteDeviceTable teardown (0x101E) on peers.
func (n *partyNetwork) allocDeviceIndexLocked() (uint16, bool) {
	maxDev := n.cookie.MaxDevices
	if maxDev == 0 {
		maxDev = 32
	}
	start := n.nextDeviceIndex
	if start == 0 || start > maxDev {
		start = 1
	}
	for i := uint16(0); i < maxDev; i++ {
		idx := ((start - 1 + i) % maxDev) + 1
		if _, used := n.devices[idx]; !used {
			n.nextDeviceIndex = (idx % maxDev) + 1
			return idx, true
		}
	}
	return 0, false
}

func (n *partyNetwork) checkInvitationLocked(invID, userID string) bool {
	if len(n.invitations) == 0 {
		return true
	}
	for _, inv := range n.invitations {
		if inv.Identifier != invID {
			continue
		}
		if len(inv.EntityIDs) == 0 {
			return true
		}
		for _, allowed := range inv.EntityIDs {
			if strings.EqualFold(allowed, userID) {
				return true
			}
		}
		return false
	}
	return false
}

// --- Per-Client DTLS / XRNM / Cofa Session ---

type sentPkt struct {
	pktID    uint16
	raw      []byte
	sentAt   time.Time
	reliable bool
	retries  int
}

type fragState struct {
	active     bool
	total      uint32
	buf        []byte
	reliable   bool
	sequential bool
}

type partyClient struct {
	relay *Relay
	conn  net.Conn

	// Handshake & network identity (set during XRNM handshake).
	connected       bool
	initialSyncSent bool
	clientLinkID    uint32
	serverLinkID   uint32
	combinedLinkID uint32
	deviceInfo     DeviceInfoV5
	net            *partyNetwork
	deviceIndex    uint16

	// Endpoint rings matching Party.nro's deterministic allocator.
	pubRing  *EndpointRing
	privRing *EndpointRing

	// Authenticated users on this device (entityId -> true).
	authedUsers map[string]bool

	// Channel tables (guarded by net.mu when accessed across peers).
	inChannels      map[uint32]*partyEndpoint // client->relay wireChannelId -> endpoint
	remoteEpToOutCh map[epKey]uint32          // remote endpoint -> relay->client wireChannelId
	nextOutChID     uint32

	// Inbound XRNM state (readLoop goroutine only).
	recvNEL      uint16
	recvSeen     [1024]bool
	recvFrags    map[uint32]*fragState
	lastRecvTime time.Time

	// Outbound XRNM state (guarded by sendMu; wire writes serialized by writeMu).
	sendMu          sync.Mutex
	writeMu         sync.Mutex
	sendNextPktID   uint16
	outCreateCount  uint16
	outChanSeq      map[uint32]uint16
	outChanRelUnseq map[uint32]uint16
	outChanUnenc    map[uint32]bool
	unacked         map[uint16]*sentPkt
	sendNEL         uint16

	closed    chan struct{}
	closeOnce sync.Once
}

func newPartyClient(relay *Relay, conn net.Conn) *partyClient {
	return &partyClient{
		relay:           relay,
		conn:            conn,
		authedUsers:     make(map[string]bool),
		inChannels:      make(map[uint32]*partyEndpoint),
		remoteEpToOutCh: make(map[epKey]uint32),
		nextOutChID:     3, // 1 = Admin, 2 = Invitation
		recvFrags:       make(map[uint32]*fragState),
		outChanSeq:      make(map[uint32]uint16),
		outChanRelUnseq: make(map[uint32]uint16),
		outChanUnenc:    make(map[uint32]bool),
		unacked:         make(map[uint16]*sentPkt),
		lastRecvTime:    time.Now(),
		closed:          make(chan struct{}),
	}
}

func (c *partyClient) close() {
	c.closeOnce.Do(func() {
		close(c.closed)
		_ = c.conn.Close()
	})
}

func (c *partyClient) allocOutChannelLocked() uint32 {
	id := c.nextOutChID
	c.nextOutChID++
	return id
}

func (c *partyClient) run() {
	defer c.cleanup()

	go c.retransmitLoop()

	buf := make([]byte, 4096)
	for {
		_ = c.conn.SetReadDeadline(time.Now().Add(clientIdleTimeout))
		n, err := c.conn.Read(buf)
		if err != nil {
			if c.connected {
				log.Printf("[party] dev=%d read closed err=%v", c.deviceIndex, err)
			}
			return
		}
		if n < 3 {
			continue
		}
		c.lastRecvTime = time.Now()
		body, err := UnwrapXRNM(buf[:n])
		if err != nil {
			log.Printf("[party] dev=%d unwrap err=%v len=%d", c.deviceIndex, err, n)
			continue
		}
		c.handleXRNM(body)
	}
}

func (c *partyClient) writeRaw(raw []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.conn.SetWriteDeadline(time.Now().Add(2 * time.Second))
	_, err := c.conn.Write(raw)
	return err
}

func (c *partyClient) retransmitLoop() {
	ticker := time.NewTicker(retransmitTick)
	defer ticker.Stop()
	for {
		select {
		case <-c.closed:
			return
		case <-ticker.C:
			now := time.Now()
			c.sendMu.Lock()
			type resendItem struct {
				pktID uint16
				raw   []byte
			}
			var resend []resendItem
			nel := c.sendNEL
			for _, sp := range c.unacked {
				if !sp.reliable {
					continue
				}
				interval := retransmitInterval
				if sp.retries >= 6 {
					interval = time.Second
				} else if sp.retries >= 3 {
					interval = 2 * retransmitInterval
				}
				if now.Sub(sp.sentAt) >= interval {
					// Refresh piggybacked wNEL in bytes 4..5 and request an
					// immediate DACK (ackType=3) before retransmission.
					pkt := append([]byte(nil), sp.raw...)
					if len(pkt) >= 6 && pkt[2]&0x80 != 0 {
						pkt[2] |= 0x60
						pkt[4] = byte((nel >> 8) & 0x03)
						pkt[5] = byte(nel & 0xFF)
					}
					sp.sentAt = now
					sp.retries++
					if sp.retries == 10 {
						hdr := sp.raw
						if len(hdr) > 16 {
							hdr = hdr[:16]
						}
						log.Printf("[party] dev=%d unacked pkt=%d sendNEL=%d len=%d hdr=%x", c.deviceIndex, sp.pktID, nel, len(sp.raw), hdr)
					}
					resend = append(resend, resendItem{pktID: sp.pktID, raw: pkt})
				}
			}
			c.sendMu.Unlock()
			// Sort oldest pktID first using modular distance.
			for i := 1; i < len(resend); i++ {
				for j := i; j > 0 && seqDiff10(resend[j].pktID, resend[j-1].pktID) < 0; j-- {
					resend[j], resend[j-1] = resend[j-1], resend[j]
				}
			}
			for _, item := range resend {
				if err := c.writeRaw(item.raw); err != nil {
					log.Printf("[party] dev=%d retransmit write err=%v", c.deviceIndex, err)
					c.close()
					return
				}
			}
		}
	}
}

func (c *partyClient) cleanup() {
	c.close()
	netw := c.net
	if netw == nil || !c.connected {
		return
	}
	netw.mu.Lock()
	wasSynced := c.initialSyncSent
	delete(netw.devices, c.deviceIndex)
	netw.lastActivity = time.Now()

	// Gather endpoints owned by this departing device.
	var owned []*partyEndpoint
	for k, ep := range netw.endpoints {
		if ep.ownerDeviceIdx == c.deviceIndex {
			owned = append(owned, ep)
			delete(netw.endpoints, k)
		}
	}
	// Gather remaining synced peers and their outbound channels to terminate.
	type termOp struct {
		peer  *partyClient
		outCh uint32
	}
	var terms []termOp
	peers := make([]*partyClient, 0, len(netw.devices))
	for _, peer := range netw.devices {
		if !peer.initialSyncSent {
			continue
		}
		if wasSynced {
			peers = append(peers, peer)
		}
		for _, ep := range owned {
			k := epKey{domain: ep.domain, id: ep.id}
			if chID, ok := peer.remoteEpToOutCh[k]; ok {
				delete(peer.remoteEpToOutCh, k)
				terms = append(terms, termOp{peer: peer, outCh: chID})
			}
		}
	}
	netw.mu.Unlock()

	for _, op := range terms {
		op.peer.sendTerminateChannel(op.outCh, []byte{0x01, 0x03}) // reason 3 = device left
	}
	leftMsg := EncodeRemoteDeviceLeft(c.deviceIndex)
	for _, peer := range peers {
		peer.sendAdmin(leftMsg)
	}
}

// --- XRNM Packet Dispatch ---

func (c *partyClient) handleXRNM(body []byte) {
	pktType := body[0]
	switch {
	case pktType == XRNMPktConnectRequest:
		c.handleConnectRequest(body)
	case pktType == XRNMPktConnectComplete:
		c.handleConnectComplete(body)
	case pktType == XRNMPktDisconnect:
		log.Printf("[party] dev=%d recv DISCONNECT", c.deviceIndex)
		c.close()
	case pktType == XRNMPktDack:
		if len(body) >= 4 {
			nel := uint16(body[2]&0x03)<<8 | uint16(body[3])
			c.processPeerAck(nel)
		}
	case pktType == XRNMPktLinkProbe:
		p, err := ParseLinkProbe(body)
		if err != nil {
			return
		}
		c.processPeerAck(p.NEL)
		if p.IsRequest {
			c.sendMu.Lock()
			ns := c.sendNextPktID
			nel := c.sendNEL
			c.sendMu.Unlock()
			resp := EncodeLinkProbe(false, ns, nel, p.ProbeID)
			_ = c.writeRaw(resp)
		}
	case pktType&0x80 != 0:
		if !c.connected {
			return
		}
		c.handleDataPacket(body)
	}
}

func (c *partyClient) handleConnectRequest(body []byte) {
	req, err := ParseConnectRequest(body)
	if err != nil {
		return
	}
	devInfo, err := DecodeDeviceInfoV5(req.LinkRequestPayload)
	if err != nil {
		log.Printf("[party] invalid DeviceInfoV5 from %s: %v", c.conn.RemoteAddr(), err)
		deny := EncodeConnectDeny(req.ClientLinkID, 0x807a1008, []byte{0x01, CofaMajorVersion, CofaMinorVersion})
		_ = c.writeRaw(deny)
		return
	}
	if c.serverLinkID == 0 {
		var rnd [4]byte
		_, _ = rand.Read(rnd[:])
		c.serverLinkID = binary.BigEndian.Uint32(rnd[:])
		if c.serverLinkID == 0 {
			c.serverLinkID = 0x50415254
		}
		c.clientLinkID = req.ClientLinkID
		c.combinedLinkID = c.clientLinkID ^ c.serverLinkID
		c.deviceInfo = devInfo
		// XRNM 1.5 SaveRemoteLinkId: seed 10-bit packet IDs from combinedLinkID.
		// Outgoing client sends starting at (combined >> 16) & 0x3FF and expects
		// relay packets starting at combined & 0x3FF.
		initRecv := uint16(c.combinedLinkID>>16) & 0x03FF
		initSend := uint16(c.combinedLinkID) & 0x03FF
		c.recvNEL = initRecv
		c.sendMu.Lock()
		c.sendNEL = initRecv
		c.sendNextPktID = initSend
		c.sendMu.Unlock()
	}
	maxCh := req.MaxSendChannels
	if maxCh == 0 || maxCh > 1024 {
		maxCh = 1024
	}
	serverTS := uint32(time.Now().UnixMilli())
	accept := EncodeConnectAccept(req.ClientLinkID, c.serverLinkID, req.ClientTimestamp, serverTS, maxCh, EncodeConnectAcceptedV2For(devInfo.ProtoMinor))
	_ = c.writeRaw(accept)
}

func (c *partyClient) handleConnectComplete(body []byte) {
	if c.connected || c.serverLinkID == 0 || len(body) < 9 {
		return
	}
	combined := binary.BigEndian.Uint32(body[1:5])
	if combined != c.combinedLinkID {
		return
	}

	netw := c.relay.getOrCreateNetwork(c.deviceInfo.NetworkID)
	netw.mu.Lock()
	devIdx, ok := netw.allocDeviceIndexLocked()
	if !ok {
		netw.mu.Unlock()
		deny := EncodeConnectDeny(c.clientLinkID, 0x807a1008, []byte{0x03})
		_ = c.writeRaw(deny)
		c.close()
		return
	}
	c.net = netw
	c.deviceIndex = devIdx
	c.connected = true
	c.pubRing = newEndpointRing(devIdx, netw.cookie.MaxPublicEndpointsPerDevice)
	c.privRing = newEndpointRing(devIdx, netw.cookie.MaxPrivateEndpointsPerDevice)

	netw.devices[devIdx] = c
	netw.lastActivity = time.Now()
	netw.mu.Unlock()

	log.Printf("[party] device %d joined network %s (cofa=%d.%d, %s)", devIdx, FormatGUID(c.deviceInfo.NetworkID), c.deviceInfo.ProtoMajor, c.deviceInfo.ProtoMinor, c.conn.RemoteAddr())
}

// sendInitialNetworkSync delivers NetworkInformation (0x20), active invitations,
// existing synced peers, and their endpoints immediately after the client's
// first AuthenticationResponse (0x0d) transitions Party.nro from state 3 -> 4.
func (c *partyClient) sendInitialNetworkSync() {
	netw := c.net
	if netw == nil {
		return
	}
	netw.mu.Lock()
	if c.initialSyncSent {
		netw.mu.Unlock()
		return
	}
	c.initialSyncSent = true

	cookie := netw.cookie
	type invEntry struct {
		id  uint32
		inv InvitationConfig
	}
	invs := make([]invEntry, 0, len(netw.invitations))
	for mid, inv := range netw.invitations {
		invs = append(invs, invEntry{id: mid, inv: inv})
	}
	existingPeers := make([]*partyClient, 0, len(netw.devices))
	for _, peer := range netw.devices {
		if peer.deviceIndex == c.deviceIndex || !peer.initialSyncSent {
			continue
		}
		existingPeers = append(existingPeers, peer)
	}
	type epSnap struct {
		ep    *partyEndpoint
		outCh uint32
	}
	existingEps := make([]epSnap, 0, len(netw.endpoints))
	for _, ep := range netw.endpoints {
		if ep.ownerDeviceIdx == c.deviceIndex {
			continue
		}
		chID := c.allocOutChannelLocked()
		c.remoteEpToOutCh[epKey{domain: ep.domain, id: ep.id}] = chID
		existingEps = append(existingEps, epSnap{ep: ep, outCh: chID})
	}
	netw.lastActivity = time.Now()
	netw.mu.Unlock()

	log.Printf("[party] dev=%d sync peers=%d eps=%d", c.deviceIndex, len(existingPeers), len(existingEps))
	// 1. NetworkInformation (0x20) MUST be sent first (state 4 -> 5)!
	c.sendAdmin(EncodeNetworkInformation(cookie, c.deviceIndex))

	// 2. Active invitations (including initial invitation from SessionCookie).
	for _, ie := range invs {
		c.sendAdmin(EncodeRemoteInvitationCreated(ie.id, ie.inv))
	}

	// 3. Existing remote devices & their endpoints.
	for _, peer := range existingPeers {
		c.sendAdmin(EncodeRemoteDeviceJoinedV1(peer.deviceIndex, peer.deviceInfo.DeviceInstanceID, peer.deviceInfo.ProtoMajor, peer.deviceInfo.ProtoMinor))
	}
	for _, snap := range existingEps {
		meta := EncodeRelayCreateEndpointV2(snap.ep.domain, snap.ep.id, 1, snap.ep.creatorUserID, snap.ep.customData)
		c.sendCreateChannel(snap.outCh, snap.ep.channelType, meta)
	}

	// 4. Notify existing synced peers that this device joined.
	joinedMsg := EncodeRemoteDeviceJoinedV1(c.deviceIndex, c.deviceInfo.DeviceInstanceID, c.deviceInfo.ProtoMajor, c.deviceInfo.ProtoMinor)
	for _, peer := range existingPeers {
		peer.sendAdmin(joinedMsg)
	}
}

func (c *partyClient) handleDataPacket(body []byte) {
	pkt, err := ParseDataPacket(body)
	if err != nil {
		log.Printf("[party] dev=%d parse DATA err=%v hdr=%x len=%d", c.deviceIndex, err, body[:min(8, len(body))], len(body))
		return
	}
	c.processPeerAck(pkt.NEL)

	diff := seqDiff10(pkt.PktID, c.recvNEL)
	if diff < 0 {
		// Duplicate packet; send DACK so peer clears its retransmit queue.
		c.sendDack()
		return
	}
	if diff >= 512 {
		c.sendDack()
		return
	}
	alreadySeen := c.recvSeen[pkt.PktID]
	if !alreadySeen {
		c.recvSeen[pkt.PktID] = true
		for c.recvSeen[c.recvNEL] {
			c.recvSeen[c.recvNEL] = false
			c.recvNEL = (c.recvNEL + 1) & 0x03FF
		}
		// If peer indicated a GAP (skipped unreliable packet), advance recvNEL
		// past the hole so we never stall waiting for an un-retransmitted ID.
		if body[0]&0x04 != 0 && seqDiff10(pkt.PktID, c.recvNEL) >= 0 {
			for seqDiff10(pkt.PktID, c.recvNEL) >= 0 {
				c.recvSeen[c.recvNEL] = false
				c.recvNEL = (c.recvNEL + 1) & 0x03FF
			}
		}
		c.sendMu.Lock()
		c.sendNEL = c.recvNEL
		c.sendMu.Unlock()
	}

	// Always acknowledge promptly so Party.nro keeps its send window open.
	c.sendDack()

	if alreadySeen {
		return
	}

	for _, sub := range pkt.Subs {
		c.handleSubMessage(sub)
	}
}

func (c *partyClient) handleSubMessage(sub XRNMSub) {
	switch sub.SubType {
	case XRNMSubCreateChannel:
		c.handleClientCreateChannel(sub)
	case XRNMSubTerminateChannel:
		c.handleClientTerminateChannel(sub)
	case XRNMSubFragmentStart:
		if len(sub.Payload) < 4 {
			return
		}
		total := binary.BigEndian.Uint32(sub.Payload[:4])
		if total == 0 || total > maxFragmentSize {
			delete(c.recvFrags, sub.ChannelID)
			return
		}
		fs := &fragState{
			active:     true,
			total:      total,
			buf:        make([]byte, 0, total),
			reliable:   sub.Reliable,
			sequential: sub.Sequential,
		}
		fs.buf = append(fs.buf, sub.Payload[4:]...)
		if uint32(len(fs.buf)) >= fs.total {
			full := fs.buf[:fs.total]
			delete(c.recvFrags, sub.ChannelID)
			c.dispatchChannelPayload(sub.ChannelID, full, fs.reliable, fs.sequential)
		} else {
			c.recvFrags[sub.ChannelID] = fs
		}
	case XRNMSubSyncPoint:
		// Barrier satisfied by sequential processing.
	case XRNMSubData:
		if fs, ok := c.recvFrags[sub.ChannelID]; ok && fs.active {
			fs.buf = append(fs.buf, sub.Payload...)
			if uint32(len(fs.buf)) >= fs.total {
				full := fs.buf[:fs.total]
				delete(c.recvFrags, sub.ChannelID)
				c.dispatchChannelPayload(sub.ChannelID, full, fs.reliable, fs.sequential)
			}
			return
		}
		c.dispatchChannelPayload(sub.ChannelID, sub.Payload, sub.Reliable, sub.Sequential)
	}
}

// --- Cofa Channel Handlers ---

func (c *partyClient) dispatchChannelPayload(chID uint32, payload []byte, reliable, sequential bool) {
	if len(payload) == 0 {
		return
	}
	switch chID {
	case XRNMChanAdmin:
		c.handleAdminMessage(payload)
	case XRNMChanInvitation:
		c.handleInvitationMessage(payload)
	default:
		c.handleEndpointData(chID, payload, reliable, sequential)
	}
}

func (c *partyClient) handleAdminMessage(payload []byte) {
	switch payload[0] {
	case CofaC2RAuthenticationRequest:
		req, err := DecodeAuthRequest(payload)
		if err != nil {
			log.Printf("[party] dev=%d decode AuthReq err=%v len=%d", c.deviceIndex, err, len(payload))
			return
		}
		status := CofaAuthStatusSucceeded
		if c.relay.tokenVerifier != nil {
			if err := c.relay.tokenVerifier(req.EntityToken, req.UserID); err != nil {
				log.Printf("[party] auth rejected for user %q: %v", req.UserID, err)
				c.sendAdmin(EncodeAuthResponse(CofaAuthStatusInvalidToken, req.UserID))
				return
			}
		}
		c.net.mu.Lock()
		inviteOK := c.net.checkInvitationLocked(req.InvitationID, req.UserID)
		if inviteOK {
			if c.authedUsers[req.UserID] {
				status = CofaAuthStatusReauthenticated
			} else {
				c.authedUsers[req.UserID] = true
			}
		}
		c.net.mu.Unlock()
		if !inviteOK {
			log.Printf("[party] invalid invitation %q for user %q", req.InvitationID, req.UserID)
			c.sendAdmin(EncodeAuthResponse(CofaAuthStatusInvalidInvite, req.UserID))
			return
		}
		c.sendAdmin(EncodeAuthResponse(status, req.UserID))
		if !c.initialSyncSent {
			c.sendInitialNetworkSync()
		}

	case CofaC2RDeauthenticateUser:
		uid, _, err := DecodePackedString(payload[1:])
		if err == nil {
			c.net.mu.Lock()
			delete(c.authedUsers, uid)
			c.net.mu.Unlock()
		}

	case CofaC2RNoMoreTrafficToRemoteEndpoint,
		CofaC2RMigrationDeprecationComplete,
		CofaC2RRelayCommand,
		CofaC2RReadyForDirectPeer,
		CofaC2RDirectPeerComplete,
		CofaC2RDirectLinkDisconnected,
		CofaC2RReportDirectPeerConnectivity,
		CofaC2RLocalAddressChanged:
		// Accepted and ignored in relay-only mode.
	}
}

func (c *partyClient) handleInvitationMessage(payload []byte) {
	switch payload[0] {
	case CofaC2RCreateInvitation:
		_, rest, err := DecodePackedString(payload[1:]) // creatorUserId
		if err != nil {
			return
		}
		inv, _, err := DecodeInvitationConfig(rest)
		if err != nil {
			return
		}
		c.net.mu.Lock()
		modelID := c.net.nextInvModelID
		c.net.nextInvModelID++
		c.net.invitations[modelID] = inv
		peers := c.otherPeersLocked()
		c.net.mu.Unlock()

		c.sendAdmin(EncodeCreateInvitationResponse(modelID, 0))
		createdMsg := EncodeRemoteInvitationCreated(modelID, inv)
		for _, peer := range peers {
			peer.sendAdmin(createdMsg)
		}

	case CofaC2RRevokeInvitation:
		if len(payload) < 5 {
			return
		}
		modelID := binary.LittleEndian.Uint32(payload[1:5])
		c.net.mu.Lock()
		delete(c.net.invitations, modelID)
		peers := c.otherPeersLocked()
		c.net.mu.Unlock()

		c.sendAdmin(EncodeRevokeInvitationResponse(modelID, 0))
		revokedMsg := EncodeRemoteInvitationRevoked(modelID)
		for _, peer := range peers {
			peer.sendAdmin(revokedMsg)
		}
	}
}

func (c *partyClient) handleClientCreateChannel(sub XRNMSub) {
	cc, err := ParseCreateChannelSub(sub.Payload)
	if err != nil {
		return
	}
	req, err := DecodeClientCreateEndpoint(cc.ChannelData)
	if err != nil {
		log.Printf("[party] invalid CreateEndpoint from device %d: %v", c.deviceIndex, err)
		return
	}

	var ring *EndpointRing
	switch req.Domain {
	case EndpointDomainPublic:
		ring = c.pubRing
	case EndpointDomainPrivate:
		ring = c.privRing
	default:
		return
	}
	epID, ok := ring.Alloc()
	if !ok {
		log.Printf("[party] endpoint ring exhausted on device %d domain %d", c.deviceIndex, req.Domain)
		return
	}

	ep := &partyEndpoint{
		id:              epID,
		domain:          req.Domain,
		channelType:     cc.ChannelType,
		ownerDeviceIdx:  c.deviceIndex,
		creatorWireChID: sub.ChannelID,
		creatorUserID:   req.CreatorUserID,
		customData:      req.CustomData,
	}

	type notifyOp struct {
		peer  *partyClient
		outCh uint32
	}
	c.net.mu.Lock()
	c.inChannels[sub.ChannelID] = ep
	c.net.endpoints[epKey{domain: ep.domain, id: ep.id}] = ep
	var ops []notifyOp
	for _, peer := range c.net.devices {
		// CRITICAL: Never echo CREATE_CHANNEL back to the creating device or to
		// an unauthenticated peer that has not received NetworkInformation yet.
		if peer.deviceIndex == c.deviceIndex || !peer.initialSyncSent {
			continue
		}
		outCh := peer.allocOutChannelLocked()
		peer.remoteEpToOutCh[epKey{domain: ep.domain, id: ep.id}] = outCh
		ops = append(ops, notifyOp{peer: peer, outCh: outCh})
	}
	c.net.mu.Unlock()

	log.Printf("[party] dev=%d create ep=%d domain=%d chType=%d inCh=%d notify=%d", c.deviceIndex, ep.id, ep.domain, ep.channelType, sub.ChannelID, len(ops))
	meta := EncodeRelayCreateEndpointV2(ep.domain, ep.id, 1, ep.creatorUserID, ep.customData)
	for _, op := range ops {
		op.peer.sendCreateChannel(op.outCh, ep.channelType, meta)
	}
}

func (c *partyClient) handleClientTerminateChannel(sub XRNMSub) {
	type termOp struct {
		peer  *partyClient
		outCh uint32
	}
	c.net.mu.Lock()
	ep, ok := c.inChannels[sub.ChannelID]
	if !ok {
		c.net.mu.Unlock()
		return
	}
	delete(c.inChannels, sub.ChannelID)
	k := epKey{domain: ep.domain, id: ep.id}
	delete(c.net.endpoints, k)
	if ep.domain == EndpointDomainPublic {
		c.pubRing.Free(ep.id)
	} else {
		c.privRing.Free(ep.id)
	}
	var ops []termOp
	for _, peer := range c.net.devices {
		if chID, exists := peer.remoteEpToOutCh[k]; exists {
			delete(peer.remoteEpToOutCh, k)
			ops = append(ops, termOp{peer: peer, outCh: chID})
		}
	}
	c.net.mu.Unlock()

	c.sendAdmin(EncodeNoNewRemoteDevicesWillSee(ep.domain, ep.id))
	c.sendAdmin(EncodeNoMoreTrafficToEndpoint(ep.domain, ep.id))
	for _, op := range ops {
		op.peer.sendTerminateChannel(op.outCh, []byte{0x01, 0x01})
	}
}

func (c *partyClient) handleEndpointData(chID uint32, payload []byte, reliable, sequential bool) {
	c.net.mu.Lock()
	ep, ok := c.inChannels[chID]
	if !ok {
		c.net.mu.Unlock()
		return
	}

	hdr := payload[0]
	if n := c.relay.packetsMoved.Load(); n < 20 {
		log.Printf("[party] dev=%d ep=%d ch=%d hdr=0x%02x len=%d rel=%v seq=%v", c.deviceIndex, ep.id, chID, hdr, len(payload), reliable, sequential)
	}
	switch {
	case hdr == 0x03: // EndpointForwardConfigurationAssignment
		if len(payload) < 6 {
			c.net.mu.Unlock()
			return
		}
		cfgIdx := payload[1]
		targetCount := int(binary.LittleEndian.Uint16(payload[2:4]))
		if cfgIdx >= 64 || len(payload) < 6+2*targetCount {
			c.net.mu.Unlock()
			return
		}
		targets := make([]uint16, targetCount)
		for i := 0; i < targetCount; i++ {
			targets[i] = binary.LittleEndian.Uint16(payload[6+2*i : 8+2*i])
		}
		ep.forwardConfigs[cfgIdx] = targets
		c.net.mu.Unlock()
		return

	case hdr == 0x01: // DataFromEndpointV1
		if len(payload) < 3 {
			c.net.mu.Unlock()
			return
		}
		targetCount := binary.LittleEndian.Uint16(payload[1:3])
		if targetCount == 0xFFFF {
			c.forwardBroadcastLocked(ep, payload[3:], reliable, sequential)
			return
		}
		nTargets := int(targetCount)
		if len(payload) < 3+2*nTargets {
			c.net.mu.Unlock()
			return
		}
		targets := make([]uint16, nTargets)
		for i := 0; i < nTargets; i++ {
			targets[i] = binary.LittleEndian.Uint16(payload[3+2*i : 5+2*i])
		}
		c.forwardTargetedLocked(ep, targets, payload[3+2*nTargets:], reliable, sequential)
		return

	case hdr >= 0x80 && hdr <= 0xBF: // DataFromEndpointV2 (cached forward config)
		cfgIdx := hdr & 0x3F
		targets := ep.forwardConfigs[cfgIdx]
		if len(targets) == 0 {
			c.net.mu.Unlock()
			return
		}
		c.forwardTargetedLocked(ep, targets, payload[1:], reliable, sequential)
		return

	default:
		c.net.mu.Unlock()
	}
}

func (c *partyClient) forwardBroadcastLocked(src *partyEndpoint, appData []byte, reliable, sequential bool) {
	type fwdOp struct {
		peer  *partyClient
		outCh uint32
	}
	srcKey := epKey{domain: src.domain, id: src.id}
	var ops []fwdOp
	for _, peer := range c.net.devices {
		if peer.deviceIndex == c.deviceIndex {
			continue
		}
		if outCh, ok := peer.remoteEpToOutCh[srcKey]; ok {
			ops = append(ops, fwdOp{peer: peer, outCh: outCh})
		}
	}
	c.net.mu.Unlock()

	if len(ops) == 0 {
		return
	}
	framed := EncodeDataFromEndpointV1(true, nil, appData)
	for _, op := range ops {
		op.peer.sendChannelData(op.outCh, framed, reliable, sequential)
		c.relay.packetsMoved.Add(1)
	}
}

func (c *partyClient) forwardTargetedLocked(src *partyEndpoint, targets []uint16, appData []byte, reliable, sequential bool) {
	stride := c.net.cookie.MaxPublicEndpointsPerDevice
	if src.domain == EndpointDomainPrivate {
		stride = c.net.cookie.MaxPrivateEndpointsPerDevice
	}
	if stride == 0 {
		stride = 32
	}
	byDevice := make(map[uint16][]uint16)
	for _, tid := range targets {
		devIdx := tid / stride
		if devIdx == 0 || devIdx == c.deviceIndex {
			continue
		}
		byDevice[devIdx] = append(byDevice[devIdx], tid)
	}
	type fwdOp struct {
		peer    *partyClient
		outCh   uint32
		targets []uint16
	}
	srcKey := epKey{domain: src.domain, id: src.id}
	var ops []fwdOp
	for devIdx, localTargets := range byDevice {
		peer, ok := c.net.devices[devIdx]
		if !ok {
			continue
		}
		outCh, ok := peer.remoteEpToOutCh[srcKey]
		if !ok {
			continue
		}
		ops = append(ops, fwdOp{peer: peer, outCh: outCh, targets: localTargets})
	}
	c.net.mu.Unlock()

	if n := c.relay.packetsMoved.Load(); n < 20 {
		log.Printf("[party] dev=%d fwd targeted ep=%d targets=%v ops=%d stride=%d", c.deviceIndex, src.id, targets, len(ops), stride)
	}
	for _, op := range ops {
		framed := EncodeDataFromEndpointV1(false, op.targets, appData)
		op.peer.sendChannelData(op.outCh, framed, reliable, sequential)
		c.relay.packetsMoved.Add(1)
	}
}

func (c *partyClient) otherPeersLocked() []*partyClient {
	peers := make([]*partyClient, 0, len(c.net.devices))
	for _, peer := range c.net.devices {
		if peer.deviceIndex != c.deviceIndex && peer.initialSyncSent {
			peers = append(peers, peer)
		}
	}
	return peers
}

// --- Outbound XRNM Helpers ---

func (c *partyClient) processPeerAck(peerNEL uint16) {
	c.sendMu.Lock()
	for id := range c.unacked {
		if seqDiff10(id, peerNEL) < 0 {
			delete(c.unacked, id)
		}
	}
	c.sendMu.Unlock()
}

func (c *partyClient) sendDack() {
	c.sendMu.Lock()
	nel := c.sendNEL
	c.sendMu.Unlock()
	_ = c.writeRaw(EncodeDack(nel))
}

func (c *partyClient) sendAdmin(payload []byte) {
	c.sendChannelData(XRNMChanAdmin, payload, true, true)
}

func (c *partyClient) sendCreateChannel(chID uint32, channelType uint8, channelData []byte) {
	c.sendMu.Lock()
	createCount := c.outCreateCount
	c.outCreateCount++
	if channelType != 0 {
		c.outChanUnenc[chID] = true
	}
	// Party.nro increments CXrnmRecvChannel.m_wCurrentRelUnseqCount for every
	// reliable-unsequential sub delivered on the channel, including CREATE_CHANNEL.
	c.outChanRelUnseq[chID]++
	sub := XRNMSub{
		SubType:    XRNMSubCreateChannel,
		Reliable:   true,
		Sequential: false,
		ChannelID:  chID,
		Payload:    EncodeCreateChannelSub(channelType, createCount, channelData),
	}
	raw := c.buildOutboundPacketLocked(sub)
	err := c.writeRaw(raw)
	c.sendMu.Unlock()
	if err != nil {
		log.Printf("[party] dev=%d createCh write err=%v", c.deviceIndex, err)
	}
}

func (c *partyClient) sendTerminateChannel(chID uint32, termData []byte) {
	c.sendMu.Lock()
	c.outChanSeq[chID]++
	seq := c.outChanSeq[chID]
	relUnseq := c.outChanRelUnseq[chID]
	sub := XRNMSub{
		SubType:    XRNMSubTerminateChannel,
		Reliable:   true,
		Sequential: true,
		ChannelID:  chID,
		HasSeq:     true,
		Seq:        seq,
		Payload:    EncodeTerminateChannelSub(relUnseq, termData),
	}
	raw := c.buildOutboundPacketLocked(sub)
	delete(c.outChanRelUnseq, chID)
	delete(c.outChanSeq, chID)
	delete(c.outChanUnenc, chID)
	err := c.writeRaw(raw)
	c.sendMu.Unlock()
	if err != nil {
		log.Printf("[party] dev=%d termCh write err=%v", c.deviceIndex, err)
	}
}

func (c *partyClient) sendChannelData(chID uint32, payload []byte, reliable, sequential bool) {
	if len(payload) <= XRNMMaxPayloadPerSub {
		c.sendMu.Lock()
		var seq uint16
		if sequential {
			// XRNM 1.5 CXrnmRecvChannel initializes m_wLastRelSeqCount = 0 and
			// expects (m_wLastRelSeqCount + 1) for reliable sequential subs
			// (1, 2, 3, ...), and m_wLastRelSeqCount without incrementing for
			// unreliable sequential subs.
			if reliable {
				c.outChanSeq[chID]++
			}
			seq = c.outChanSeq[chID]
		} else if reliable {
			c.outChanRelUnseq[chID]++
		}
		sub := XRNMSub{
			SubType:    XRNMSubData,
			Reliable:   reliable,
			Sequential: sequential,
			ChannelID:  chID,
			HasSeq:     sequential,
			Seq:        seq,
			Payload:    payload,
		}
		raw := c.buildOutboundPacketLocked(sub)
		err := c.writeRaw(raw)
		c.sendMu.Unlock()
		if err != nil {
			log.Printf("[party] dev=%d data write err=%v", c.deviceIndex, err)
		}
		return
	}

	// Fragment large payload with FRAGMENT_START (0x03) + continuation DATA (0x80)
	// subs, all reliable + sequential on this channel.
	c.sendMu.Lock()
	total := uint32(len(payload))
	firstMax := XRNMMaxPayloadPerSub - 4
	firstChunk := make([]byte, 4+firstMax)
	binary.BigEndian.PutUint32(firstChunk[:4], total)
	copy(firstChunk[4:], payload[:firstMax])

	c.outChanSeq[chID]++
	seq := c.outChanSeq[chID]
	packets := [][]byte{c.buildOutboundPacketLocked(XRNMSub{
		SubType:    XRNMSubFragmentStart,
		Reliable:   true,
		Sequential: true,
		ChannelID:  chID,
		HasSeq:     true,
		Seq:        seq,
		Payload:    firstChunk,
	})}

	for off := firstMax; off < len(payload); off += XRNMMaxPayloadPerSub {
		end := off + XRNMMaxPayloadPerSub
		if end > len(payload) {
			end = len(payload)
		}
		c.outChanSeq[chID]++
		seq = c.outChanSeq[chID]
		packets = append(packets, c.buildOutboundPacketLocked(XRNMSub{
			SubType:    XRNMSubData,
			Reliable:   true,
			Sequential: true,
			ChannelID:  chID,
			HasSeq:     true,
			Seq:        seq,
			Payload:    payload[off:end],
		}))
	}
	for _, pkt := range packets {
		if err := c.writeRaw(pkt); err != nil {
			log.Printf("[party] dev=%d frag write err=%v", c.deviceIndex, err)
			break
		}
	}
	c.sendMu.Unlock()
}

func (c *partyClient) buildOutboundPacketLocked(sub XRNMSub) []byte {
	pktID := c.sendNextPktID
	c.sendNextPktID = (c.sendNextPktID + 1) & 0x03FF
	// XRNM 1.5 GenerateAck: 0=none, 1=lazy (wLazyAckPeriod), 2=normal
	// (wNormalAckPeriod <= 16ms), 3=immediate DACK.
	ackType := uint8(0)
	if sub.Reliable {
		if sub.SubType == XRNMSubCreateChannel || sub.SubType == XRNMSubTerminateChannel ||
			sub.ChannelID == XRNMChanAdmin || sub.ChannelID == XRNMChanInvitation {
			ackType = 3
		} else {
			ackType = 2
		}
	}
	var raw []byte
	if c.outChanUnenc[sub.ChannelID] {
		raw = EncodeUnencryptedDataPacket(ackType, pktID, c.sendNEL, sub)
	} else {
		raw = EncodeDataPacket(ackType, pktID, c.sendNEL, sub)
	}
	if sub.Reliable {
		c.unacked[pktID] = &sentPkt{
			pktID:    pktID,
			raw:      raw,
			sentAt:   time.Now(),
			reliable: true,
		}
	}
	return raw
}

// VerifyServerDER validates that a DER X.509 certificate is self-signed
// (Issuer == Subject DER) and matches the expected 64-char SHA-256 hex thumbprint.
func VerifyServerDER(der []byte, expectedThumb string) error {
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return err
	}
	if string(leaf.RawIssuer) != string(leaf.RawSubject) {
		return errors.New("certificate issuer != subject")
	}
	sum := sha256.Sum256(der)
	got := strings.ToUpper(hex.EncodeToString(sum[:]))
	if !strings.EqualFold(got, strings.TrimSpace(expectedThumb)) {
		return fmt.Errorf("thumbprint mismatch: got %s want %s", got, expectedThumb)
	}
	return nil
}
