package network

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"

	internalcrypto "github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/internal/metrics"

	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/control"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/core/protocol"
	"github.com/libp2p/go-libp2p/p2p/security/noise"
	libp2ptls "github.com/libp2p/go-libp2p/p2p/security/tls"
	"github.com/multiformats/go-multiaddr"
)

// disconnectReasonBlockedPeer is the DisconnectReason reported when the gater
// rejects a peer. libp2p's control.DisconnectReason defines no named
// constants, so a local sentinel is used.
const disconnectReasonBlockedPeer = 1

// connectionGater blocks connections to peers in the blocked set.
//
// It implements libp2p's connmgr.ConnectionGater, which is consulted at dial,
// accept, handshake, and upgrade time. Blocking a peer therefore prevents new
// connections from forming; ClosePeer tears down existing ones.
type connectionGater struct {
	mu      sync.RWMutex
	blocked map[peer.ID]bool
}

func newConnectionGater() *connectionGater {
	return &connectionGater{blocked: make(map[peer.ID]bool)}
}

// Block blocks all connections to id.
func (g *connectionGater) Block(id peer.ID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.blocked[id] = true
}

// Unblock re-enables connections to id.
func (g *connectionGater) Unblock(id peer.ID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.blocked, id)
}

func (g *connectionGater) isBlocked(id peer.ID) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.blocked[id]
}

// InterceptPeerDial implements connmgr.ConnectionGater.
func (g *connectionGater) InterceptPeerDial(p peer.ID) bool { return !g.isBlocked(p) }

// InterceptAddrDial implements connmgr.ConnectionGater.
func (g *connectionGater) InterceptAddrDial(p peer.ID, _ multiaddr.Multiaddr) bool {
	return !g.isBlocked(p)
}

// InterceptAccept implements connmgr.ConnectionGater. The remote peer is not
// known yet, so it always accepts; later hooks enforce the block.
func (g *connectionGater) InterceptAccept(_ network.ConnMultiaddrs) bool { return true }

// InterceptSecured implements connmgr.ConnectionGater.
func (g *connectionGater) InterceptSecured(_ network.Direction, p peer.ID, _ network.ConnMultiaddrs) bool {
	return !g.isBlocked(p)
}

// InterceptUpgraded implements connmgr.ConnectionGater.
func (g *connectionGater) InterceptUpgraded(c network.Conn) (bool, control.DisconnectReason) {
	if g.isBlocked(c.RemotePeer()) {
		return false, control.DisconnectReason(disconnectReasonBlockedPeer)
	}
	return true, control.DisconnectReason(0)
}

const (
	// ProtocolID is the protocol identifier for validator communication
	ProtocolID = protocol.ID("/validator/1.0.0")

	// MaxConcurrentBroadcasts limits concurrent outgoing sends during broadcast
	// to prevent goroutine explosion under high broadcast rates.
	MaxConcurrentBroadcasts = 10
)

// P2PHost represents a libp2p host for validator nodes
type P2PHost struct {
	host     host.Host
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.RWMutex
	peers    map[peer.ID]*PeerConnection
	handlers map[string]MessageHandler
	router   *MessageRouter
	gater    *connectionGater
}

// PeerConnection represents a connection to a peer
type PeerConnection struct {
	ID            peer.ID
	Addrs         []multiaddr.Multiaddr
	Stream        network.Stream
	LastSeen      int64
	IsValidator   bool
	MessagesSent  int64
	MessagesRecvd int64
}

// MessageHandler is a function that handles incoming messages
type MessageHandler func(peer.ID, []byte) error

// Config holds the configuration for creating a P2P host
type Config struct {
	ListenPort    int
	PrivateKey    crypto.PrivKey
	BootstrapMode bool
	DataDir       string
	NodeID        string // Used for deterministic key generation
}

// GenerateDeterministicKey generates a deterministic Ed25519 private key from a node ID.
// This ensures that the same node ID always produces the same peer ID.

func GenerateDeterministicKey(nodeID string) (crypto.PrivKey, error) {

	// The libp2p host key is intentionally deterministic (stable peer IDs).
	// Consensus signing keys must never use this seed — see crypto.Identity.
	seed := sha256.Sum256([]byte(internalcrypto.ClusterKeySeed() + nodeID))

	// Generate Ed25519 key from the deterministic seed
	// Ed25519 keys are derived from a 32-byte seed
	privKey, _, err := crypto.GenerateEd25519Key(
		&deterministicReader{seed: seed[:]},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to generate deterministic key: %w", err)
	}

	return privKey, nil
}

// DeterministicPeerID returns the libp2p peer ID that a node with the given
// node ID will use. Host keys are deterministic, so every node in the cluster
// can compute this mapping locally and bind a claimed node ID to the transport
// peer that is allowed to speak for it.
func DeterministicPeerID(nodeID string) (peer.ID, error) {
	key, err := GenerateDeterministicKey(nodeID)
	if err != nil {
		return "", err
	}
	return peer.IDFromPrivateKey(key)
}

// deterministicReader implements io.Reader using a fixed seed
type deterministicReader struct {
	seed []byte
	pos  int
}

func (r *deterministicReader) Read(p []byte) (n int, err error) {
	// Extend the seed if needed by hashing
	for len(r.seed)-r.pos < len(p) {
		hash := sha256.Sum256(r.seed)
		r.seed = append(r.seed, hash[:]...)
	}
	n = copy(p, r.seed[r.pos:])
	r.pos += n
	return n, nil
}

// NewP2PHost creates a new libp2p host with the specified configuration
func NewP2PHost(ctx context.Context, cfg *Config) (*P2PHost, error) {
	// Generate or load private key
	privKey := cfg.PrivateKey
	if privKey == nil {
		var err error
		// Use deterministic key generation if NodeID is provided
		if cfg.NodeID != "" {
			privKey, err = GenerateDeterministicKey(cfg.NodeID)
			if err != nil {
				return nil, fmt.Errorf("failed to generate deterministic key: %w", err)
			}
		} else {
			// Fallback to random key generation
			privKey, _, err = crypto.GenerateKeyPairWithReader(crypto.Ed25519, 2048, rand.Reader)
			if err != nil {
				return nil, fmt.Errorf("failed to generate key pair: %w", err)
			}
		}
	}

	// Create listen address
	listenAddr, err := multiaddr.NewMultiaddr(fmt.Sprintf("/ip4/0.0.0.0/tcp/%d", cfg.ListenPort))
	if err != nil {
		return nil, fmt.Errorf("failed to create listen address: %w", err)
	}

	gater := newConnectionGater()

	// Create libp2p host with options
	h, err := libp2p.New(
		libp2p.Identity(privKey),
		libp2p.ConnectionGater(gater),
		libp2p.ListenAddrs(listenAddr),
		// Enable multiple transports
		libp2p.DefaultTransports,
		// Enable multiplexing
		libp2p.DefaultMuxers,
		// Enable security with Noise and TLS
		libp2p.Security(noise.ID, noise.New),
		libp2p.Security(libp2ptls.ID, libp2ptls.New),
		// Enable NAT traversal
		libp2p.NATPortMap(),
		// Enable relay (can relay through other peers)
		libp2p.EnableRelay(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create libp2p host: %w", err)
	}

	hostCtx, cancel := context.WithCancel(ctx)

	p2pHost := &P2PHost{
		host:     h,
		ctx:      hostCtx,
		cancel:   cancel,
		peers:    make(map[peer.ID]*PeerConnection),
		handlers: make(map[string]MessageHandler),
		gater:    gater,
	}

	// Set up stream handler
	h.SetStreamHandler(ProtocolID, p2pHost.handleStream)

	// Set up network notification handler to track peer connections
	h.Network().Notify(&network.NotifyBundle{
		ConnectedF: func(n network.Network, conn network.Conn) {
			peerID := conn.RemotePeer()
			p2pHost.mu.Lock()
			if _, exists := p2pHost.peers[peerID]; !exists {
				p2pHost.peers[peerID] = &PeerConnection{
					ID:          peerID,
					Addrs:       []multiaddr.Multiaddr{conn.RemoteMultiaddr()},
					IsValidator: true,
				}
				fmt.Printf("P2P: ✅ Peer connected: %s\n", peerID)
			}
			p2pHost.mu.Unlock()
			metrics.PeerCount.Set(float64(p2pHost.GetPeerCount()))
		},
		DisconnectedF: func(n network.Network, conn network.Conn) {
			peerID := conn.RemotePeer()
			// Only remove if no other connections to this peer
			if len(n.ConnsToPeer(peerID)) == 0 {
				p2pHost.mu.Lock()
				delete(p2pHost.peers, peerID)
				p2pHost.mu.Unlock()
				fmt.Printf("P2P: ❌ Peer disconnected: %s\n", peerID)
			}
			metrics.PeerCount.Set(float64(p2pHost.GetPeerCount()))
		},
	})

	return p2pHost, nil
}

// ID returns the peer ID of this host
func (p *P2PHost) ID() peer.ID {
	return p.host.ID()
}

// Addrs returns the addresses of this host
func (p *P2PHost) Addrs() []multiaddr.Multiaddr {
	return p.host.Addrs()
}

// Host returns the underlying libp2p host
func (p *P2PHost) Host() host.Host {
	return p.host
}

// Connect establishes a connection to a peer
func (p *P2PHost) Connect(ctx context.Context, peerInfo peer.AddrInfo) error {
	if err := p.host.Connect(ctx, peerInfo); err != nil {
		return fmt.Errorf("failed to connect to peer %s: %w", peerInfo.ID, err)
	}

	p.mu.Lock()
	p.peers[peerInfo.ID] = &PeerConnection{
		ID:          peerInfo.ID,
		Addrs:       peerInfo.Addrs,
		IsValidator: true,
	}
	p.mu.Unlock()

	return nil
}

// SendMessage sends a message to a specific peer
func (p *P2PHost) SendMessage(ctx context.Context, peerID peer.ID, data []byte) error {
	stream, err := p.host.NewStream(ctx, peerID, ProtocolID)
	if err != nil {
		return fmt.Errorf("failed to create stream to peer %s: %w", peerID, err)
	}
	defer func() {
		if err := stream.Close(); err != nil {
			fmt.Printf("P2P: failed to close stream to peer %s: %v\n", peerID, err)
		}
	}()

	// Write message length prefix (4 bytes)
	msgLen := uint32(len(data)) // #nosec G115 -- slice length will not exceed uint32 bound
	lenBuf := make([]byte, 4)
	binary.BigEndian.PutUint32(lenBuf, msgLen)

	if _, err := stream.Write(lenBuf); err != nil {
		return fmt.Errorf("failed to write message length: %w", err)
	}

	// Write message data
	if _, err := stream.Write(data); err != nil {
		return fmt.Errorf("failed to write message data: %w", err)
	}

	metrics.NetworkMessagesSent.Inc()
	metrics.NetworkBytesTransmitted.Add(float64(len(data)))

	// Update stats
	p.mu.Lock()
	if peerConn, exists := p.peers[peerID]; exists {
		peerConn.MessagesSent++
	}
	p.mu.Unlock()

	return nil
}

// SendTo sends a message to a specific peer by node ID string
func (p *P2PHost) SendTo(ctx context.Context, nodeID string, data []byte) error {
	// Convert string nodeID to peer.ID
	peerID, err := peer.Decode(nodeID)
	if err != nil {
		return fmt.Errorf("failed to decode peer ID %s: %w", nodeID, err)
	}

	return p.SendMessage(ctx, peerID, data)
}

// Broadcast sends a message to all connected peers using a bounded worker pool
// to prevent goroutine explosion under high broadcast rates.
func (p *P2PHost) Broadcast(ctx context.Context, data []byte) error {
	p.mu.RLock()
	peers := make([]peer.ID, 0, len(p.peers))
	for peerID := range p.peers {
		peers = append(peers, peerID)
	}
	peerCount := len(peers)
	p.mu.RUnlock()

	// Log broadcast attempt
	fmt.Printf("P2P: Broadcasting message to %d peer(s)\n", peerCount)

	// Warn if no peers (important visibility for debugging)
	if peerCount == 0 {
		fmt.Printf("P2P: ⚠️  WARNING - Broadcasting to ZERO peers, message will not propagate!\n")
	}

	var wg sync.WaitGroup
	errChan := make(chan error, peerCount)
	var successCount atomic.Int64

	// Semaphore to limit concurrent sends
	sem := make(chan struct{}, MaxConcurrentBroadcasts)

	for _, peerID := range peers {
		wg.Add(1)
		go func(pid peer.ID) {
			defer wg.Done()
			sem <- struct{}{}        // Acquire
			defer func() { <-sem }() // Release

			if err := p.SendMessage(ctx, pid, data); err != nil {
				fmt.Printf("P2P: Failed to send to peer %s: %v\n", pid, err)
				errChan <- err
			} else {
				successCount.Add(1)
			}
		}(peerID)
	}

	wg.Wait()
	close(errChan)

	errs := make([]error, 0, peerCount)
	for err := range errChan {
		errs = append(errs, err)
	}

	// Log success summary
	if peerCount > 0 {
		fmt.Printf("P2P: ✅ Successfully broadcast to %d/%d peer(s)\n", successCount.Load(), peerCount)
	}

	return broadcastResult(int(successCount.Load()), peerCount, errs)
}

// broadcastResult converts per-peer send outcomes into the Broadcast return
// value. A partial failure is not a total failure: callers only need an error
// when no peer received the message.
func broadcastResult(successes, total int, errs []error) error {
	if len(errs) == 0 {
		return nil
	}

	joined := errors.Join(errs...)
	if successes == 0 {
		return fmt.Errorf("broadcast failed for all %d peer(s): %w", total, joined)
	}

	fmt.Printf("P2P: ⚠️  Broadcast partially failed (%d/%d succeeded): %v\n", successes, total, joined)
	return nil
}

// RegisterHandler registers a message handler for a specific message type
func (p *P2PHost) RegisterHandler(messageType string, handler MessageHandler) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.handlers[messageType] = handler
}

// SetRouter sets the message router for this host
func (p *P2PHost) SetRouter(router *MessageRouter) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.router = router
}

// handleStream handles incoming streams from peers
func (p *P2PHost) handleStream(stream network.Stream) {
	peerID := stream.Conn().RemotePeer()

	defer func() {
		if err := stream.Close(); err != nil {
			fmt.Printf("P2P: failed to close stream from peer %s: %v\n", peerID, err)
		}
	}()

	// corrupted message length parsing and subsequent message routing failures
	lenBuf := make([]byte, 4)
	if _, err := io.ReadFull(stream, lenBuf); err != nil {
		fmt.Printf("Error reading message length from peer %s: %v\n", peerID, err)
		return
	}

	msgLen := uint32(lenBuf[0])<<24 | uint32(lenBuf[1])<<16 | uint32(lenBuf[2])<<8 | uint32(lenBuf[3])

	// Sanity check message length to prevent memory exhaustion
	const maxMsgLen = 10 * 1024 * 1024 // 10MB max
	if msgLen > maxMsgLen {
		fmt.Printf("Error: message length %d exceeds maximum %d from peer %s\n", msgLen, maxMsgLen, peerID)
		return
	}

	// This is critical: partial reads cause message deserialization failures
	// which break PBFT consensus (PREPARE messages never reach the handler)
	data := make([]byte, msgLen)
	if _, err := io.ReadFull(stream, data); err != nil {
		fmt.Printf("Error reading message data from peer %s: %v\n", peerID, err)
		return
	}

	metrics.NetworkMessagesReceived.Inc()
	metrics.NetworkBytesTransmitted.Add(float64(len(data)))

	// Update stats
	p.mu.Lock()
	if peerConn, exists := p.peers[peerID]; exists {
		peerConn.MessagesRecvd++
	} else {
		p.peers[peerID] = &PeerConnection{
			ID:            peerID,
			MessagesRecvd: 1,
		}
	}
	p.mu.Unlock()

	// Route message through the router if available
	p.mu.RLock()
	router := p.router
	p.mu.RUnlock()

	if router != nil {
		// Use the new message router
		if err := router.RouteMessage(data, peerID); err != nil {
			fmt.Printf("Error routing message from peer %s: %v\n", peerID, err)
		}
	} else {
		// Fallback to legacy handlers if router not set
		p.mu.RLock()
		handlers := make(map[string]MessageHandler)
		for k, v := range p.handlers {
			handlers[k] = v
		}
		p.mu.RUnlock()

		for _, handler := range handlers {
			if err := handler(peerID, data); err != nil {
				fmt.Printf("Error handling message from peer %s: %v\n", peerID, err)
			}
		}
	}
}

// GetPeers returns a list of connected peers
func (p *P2PHost) GetPeers() []peer.ID {
	p.mu.RLock()
	defer p.mu.RUnlock()

	peers := make([]peer.ID, 0, len(p.peers))
	for peerID := range p.peers {
		peers = append(peers, peerID)
	}
	return peers
}

// GetConnectedPeers returns detailed information about connected peers
func (p *P2PHost) GetConnectedPeers() []peer.AddrInfo {
	p.mu.RLock()
	defer p.mu.RUnlock()

	peerInfos := make([]peer.AddrInfo, 0, len(p.peers))
	for peerID, peerConn := range p.peers {
		peerInfos = append(peerInfos, peer.AddrInfo{
			ID:    peerID,
			Addrs: peerConn.Addrs,
		})
	}
	return peerInfos
}

// BlockPeer blocks all connections to the given peer and tears down any
// existing connection.
func (p *P2PHost) BlockPeer(id peer.ID) {
	p.gater.Block(id)
	_ = p.host.Network().ClosePeer(id)
}

// UnblockPeer re-enables connections to the given peer.
func (p *P2PHost) UnblockPeer(id peer.ID) {
	p.gater.Unblock(id)
}

// GetPeerCount returns the number of connected peers
func (p *P2PHost) GetPeerCount() int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return len(p.peers)
}

// GetMessagesSent returns the total number of messages sent to peers.
func (p *P2PHost) GetMessagesSent() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var total int64
	for _, conn := range p.peers {
		total += conn.MessagesSent
	}
	return total
}

// GetMessagesReceived returns the total number of messages received from peers.
func (p *P2PHost) GetMessagesReceived() int64 {
	p.mu.RLock()
	defer p.mu.RUnlock()

	var total int64
	for _, conn := range p.peers {
		total += conn.MessagesRecvd
	}
	return total
}

// Close shuts down the host and all connections
func (p *P2PHost) Close() error {
	p.cancel()
	return p.host.Close()
}
