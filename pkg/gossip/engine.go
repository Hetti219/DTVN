package gossip

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"sync"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"google.golang.org/protobuf/proto"

	"github.com/Hetti219/DTVN/internal/metrics"
	pb "github.com/Hetti219/DTVN/proto"
)

const (
	// DefaultTTL is the default time-to-live for gossip messages
	DefaultTTL = 10
	// MessageCacheSize is the size of the message cache
	MessageCacheSize = 10000
	// BloomFilterFPRate is the false positive rate for bloom filters
	BloomFilterFPRate = 0.01
	// SentMessagesTTL is how long sent message IDs are retained before cleanup
	SentMessagesTTL = 10 * time.Minute
	// SentMessagesCleanupInterval is how often old sent message entries are evicted
	SentMessagesCleanupInterval = 2 * time.Minute
	// SentMessagesMaxSize is the hard cap on sent messages map entries.
	// If the map exceeds this after a cleanup pass, the oldest entries are evicted.
	SentMessagesMaxSize = 50000
)

// Message represents a gossip message
type Message struct {
	ID        string
	Payload   []byte
	TTL       int32
	SeenBy    []string
	Timestamp int64
}

// GossipEngine handles epidemic broadcast of messages
type GossipEngine struct {
	nodeID          string
	fanout          int
	cache           *MessageCache
	peers           PeerManager
	messageChan     chan *Message
	ctx             context.Context
	cancel          context.CancelFunc
	mu              sync.RWMutex
	handlers        []MessageHandler
	sentMessages    map[string]time.Time // msgID -> insertion time (bounded with periodic cleanup)
	receivedDigests map[string]time.Time // digest -> insertion time (bounded with periodic cleanup)
}

// MessageHandler is called when a new message is received
type MessageHandler func(*Message) error

// PeerManager interface for managing peers
type PeerManager interface {
	GetPeers() []peer.ID
	GetPeerCount() int
	SendMessage(ctx context.Context, peerID peer.ID, data []byte) error
}

// Config holds gossip engine configuration
type Config struct {
	NodeID string
	Fanout int // Number of peers to gossip to (default: sqrt(n))
}

// NewGossipEngine creates a new gossip engine
func NewGossipEngine(ctx context.Context, cfg *Config, peerMgr PeerManager) (*GossipEngine, error) {
	engineCtx, cancel := context.WithCancel(ctx)

	fanout := cfg.Fanout
	if fanout == 0 {
		// Default fanout is sqrt(n), start with 3
		fanout = 3
	}

	engine := &GossipEngine{
		nodeID:          cfg.NodeID,
		fanout:          fanout,
		cache:           NewMessageCache(MessageCacheSize),
		peers:           peerMgr,
		messageChan:     make(chan *Message, 1000),
		ctx:             engineCtx,
		cancel:          cancel,
		handlers:        make([]MessageHandler, 0),
		sentMessages:    make(map[string]time.Time),
		receivedDigests: make(map[string]time.Time),
	}

	return engine, nil
}

// Start begins the gossip engine
func (g *GossipEngine) Start() {
	// Start message processing goroutine
	go g.processMessages()

	// Start fanout adjuster
	go g.adjustFanout()

	// Start periodic cleanup of bounded maps
	go g.cleanupLoop()
}

// Publish publishes a new message to the network
func (g *GossipEngine) Publish(payload []byte) error {
	msg := &Message{
		ID:        generateMessageID(payload),
		Payload:   payload,
		TTL:       DefaultTTL,
		SeenBy:    []string{g.nodeID},
		Timestamp: time.Now().Unix(),
	}

	// Add to cache
	g.cache.Add(msg)
	metrics.GossipCacheSize.Set(float64(g.cache.Size()))

	// Add to sent messages
	g.mu.Lock()
	g.sentMessages[msg.ID] = time.Now()
	g.mu.Unlock()

	// Send to message channel
	select {
	case g.messageChan <- msg:
	case <-g.ctx.Done():
		return g.ctx.Err()
	}

	return nil
}

// ReceivePayload handles an inbound gossip payload from a peer. The payload is
// normally a serialized GossipMessage proto (produced by serializeMessage); a
// bare application payload is accepted as a fallback for direct callers and
// older senders.
func (g *GossipEngine) ReceivePayload(payload []byte, sender peer.ID) error {
	gm := &pb.GossipMessage{}
	if err := proto.Unmarshal(payload, gm); err != nil || (gm.MessageId == "" && len(gm.Payload) == 0) {
		return g.ReceiveMessage(&Message{
			ID:        generateMessageID(payload),
			Payload:   payload,
			TTL:       DefaultTTL,
			SeenBy:    []string{},
			Timestamp: time.Now().UnixNano(),
		})
	}

	msgID := gm.MessageId
	if msgID == "" {
		msgID = generateMessageID(gm.Payload)
	}
	ttl := gm.Ttl
	if ttl <= 0 {
		ttl = DefaultTTL
	}

	return g.ReceiveMessage(&Message{
		ID:        msgID,
		Payload:   gm.Payload,
		TTL:       ttl,
		SeenBy:    append([]string(nil), gm.SeenBy...),
		Timestamp: gm.Timestamp,
	})
}

// ReceiveMessage handles incoming gossip messages
func (g *GossipEngine) ReceiveMessage(msg *Message) error {
	// Check if we've seen this message
	if g.cache.Contains(msg.ID) {
		metrics.GossipCacheHits.Inc()
		return nil // Already processed
	}

	// Add to cache
	metrics.GossipCacheMisses.Inc()
	g.cache.Add(msg)
	metrics.GossipMessagesReceived.Inc()
	metrics.GossipCacheSize.Set(float64(g.cache.Size()))

	// Add ourselves to seen list
	msg.SeenBy = append(msg.SeenBy, g.nodeID)

	// Decrement TTL
	msg.TTL--

	// Call handlers
	g.mu.RLock()
	handlers := g.handlers
	g.mu.RUnlock()

	for _, handler := range handlers {
		if err := handler(msg); err != nil {
			fmt.Printf("Handler error: %v\n", err)
		}
	}

	// Propagate if TTL > 0
	if msg.TTL > 0 {
		select {
		case g.messageChan <- msg:
		case <-g.ctx.Done():
			return g.ctx.Err()
		}
	}

	return nil
}

// RegisterHandler registers a message handler
func (g *GossipEngine) RegisterHandler(handler MessageHandler) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.handlers = append(g.handlers, handler)
}

// processMessages processes messages from the queue
func (g *GossipEngine) processMessages() {
	for {
		select {
		case <-g.ctx.Done():
			return
		case msg := <-g.messageChan:
			g.disseminateMessage(msg)
		}
	}
}

// currentFanout returns the current fanout under lock.
func (g *GossipEngine) currentFanout() int {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.fanout
}

// setFanout sets the fanout under lock.
func (g *GossipEngine) setFanout(f int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.fanout = f
}

// disseminateMessage sends a message to random peers (push gossip)
func (g *GossipEngine) disseminateMessage(msg *Message) {
	peers := g.peers.GetPeers()
	if len(peers) == 0 {
		return
	}

	// Calculate fanout (min of configured fanout and available peers)
	fanout := g.currentFanout()
	if fanout > len(peers) {
		fanout = len(peers)
	}

	data, err := serializeMessage(msg)
	if err != nil {
		fmt.Printf("Failed to serialize gossip message %s: %v\n", msg.ID, err)
		return
	}

	// Select random peers
	selectedPeers := selectRandomPeers(peers, fanout)

	// Send to selected peers
	for _, peerID := range selectedPeers {
		go func(pid peer.ID) {
			ctx, cancel := context.WithTimeout(g.ctx, 5*time.Second)
			defer cancel()

			if err := g.peers.SendMessage(ctx, pid, data); err != nil {
				fmt.Printf("Failed to send message to peer %s: %v\n", pid, err)
				return
			}
			metrics.GossipMessagesSent.Inc()
		}(peerID)
	}
}

// adjustFanout dynamically adjusts fanout based on network size
func (g *GossipEngine) adjustFanout() {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
			peerCount := g.peers.GetPeerCount()
			// Fanout scales with the square root of the peer count.
			newFanout := int(math.Sqrt(float64(peerCount)))
			if newFanout < 3 {
				newFanout = 3 // Minimum fanout
			}
			if newFanout > 10 {
				newFanout = 10 // Maximum fanout
			}

			g.setFanout(newFanout)
		}
	}
}

// cleanupLoop periodically evicts expired entries from sentMessages and receivedDigests
// to prevent unbounded memory growth.
func (g *GossipEngine) cleanupLoop() {
	ticker := time.NewTicker(SentMessagesCleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-g.ctx.Done():
			return
		case <-ticker.C:
			g.cleanupExpiredEntries()
		}
	}
}

// cleanupExpiredEntries removes entries older than SentMessagesTTL from both maps.
// If a map still exceeds SentMessagesMaxSize after TTL eviction, the oldest entries
// are dropped until the map is within bounds.
func (g *GossipEngine) cleanupExpiredEntries() {
	g.mu.Lock()
	defer g.mu.Unlock()

	cutoff := time.Now().Add(-SentMessagesTTL)

	// Evict expired sentMessages
	for id, ts := range g.sentMessages {
		if ts.Before(cutoff) {
			delete(g.sentMessages, id)
		}
	}

	// Hard cap: if still over limit, drop oldest entries
	if len(g.sentMessages) > SentMessagesMaxSize {
		// Find the oldest entries to remove
		excess := len(g.sentMessages) - SentMessagesMaxSize
		type entry struct {
			id string
			ts time.Time
		}
		oldest := make([]entry, 0, excess)
		for id, ts := range g.sentMessages {
			if len(oldest) < excess {
				oldest = append(oldest, entry{id, ts})
			} else {
				// Replace the newest in oldest[] if this entry is older
				maxIdx := 0
				for i := 1; i < len(oldest); i++ {
					if oldest[i].ts.After(oldest[maxIdx].ts) {
						maxIdx = i
					}
				}
				if ts.Before(oldest[maxIdx].ts) {
					oldest[maxIdx] = entry{id, ts}
				}
			}
		}
		for _, e := range oldest {
			delete(g.sentMessages, e.id)
		}
	}

	// Evict expired receivedDigests
	for id, ts := range g.receivedDigests {
		if ts.Before(cutoff) {
			delete(g.receivedDigests, id)
		}
	}
}

// GetCacheSize returns the current cache size
func (g *GossipEngine) GetCacheSize() int {
	return g.cache.Size()
}

// Close shuts down the gossip engine
func (g *GossipEngine) Close() error {
	g.cancel()
	return nil
}

// Helper functions

// generateMessageID generates a unique ID for a message
func generateMessageID(payload []byte) string {
	hash := sha256.Sum256(payload)
	return hex.EncodeToString(hash[:])
}

// selectRandomPeers selects n random peers from the list using a partial
// Fisher-Yates shuffle. Only shuffles n positions instead of the full slice,
// reducing work from O(len(peers)) to O(n).
func selectRandomPeers(peers []peer.ID, n int) []peer.ID {
	if n >= len(peers) {
		return peers
	}

	// Copy to avoid mutating the caller's slice
	shuffled := make([]peer.ID, len(peers))
	copy(shuffled, peers)

	// Partial Fisher-Yates: only shuffle the first n positions
	for i := 0; i < n; i++ {
		j := i + rand.Intn(len(shuffled)-i) // #nosec G404 -- non-cryptographic random used for Fisher-Yates shuffle
		shuffled[i], shuffled[j] = shuffled[j], shuffled[i]
	}

	return shuffled[:n]
}

// serializeMessage wraps a gossip message in a GOSSIP ValidatorMessage.
//
// The outer envelope is deliberately unsigned: a relaying node cannot re-sign
// the origin's message, so authenticity lives in the application payload
// inside the GossipMessage (e.g. a signed STATE_UPDATE), which the receiving
// handler verifies before applying it.
func serializeMessage(msg *Message) ([]byte, error) {
	gm := &pb.GossipMessage{
		MessageId: msg.ID,
		Payload:   msg.Payload,
		Ttl:       msg.TTL,
		SeenBy:    msg.SeenBy,
		Timestamp: msg.Timestamp,
	}

	gossipPayload, err := proto.Marshal(gm)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal GossipMessage: %w", err)
	}

	envelope, err := proto.Marshal(&pb.ValidatorMessage{
		Type:    pb.ValidatorMessage_GOSSIP,
		Payload: gossipPayload,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to marshal ValidatorMessage: %w", err)
	}

	return envelope, nil
}
