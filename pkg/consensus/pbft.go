package consensus

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/internal/metrics"
	"github.com/Hetti219/DTVN/internal/types"
	pb "github.com/Hetti219/DTVN/proto"
	"github.com/libp2p/go-libp2p/core/peer"
)

// State represents the PBFT state
type State string

const (
	StateIdle       State = "IDLE"
	StatePrePrepare State = "PRE_PREPARE"
	StatePrepare    State = "PREPARE"
	StateCommit     State = "COMMIT"
	StateCommitted  State = "COMMITTED"
)

// checkpointInterval defines how many operations between checkpoints
const checkpointInterval int64 = 10

// broadcastTimeout is the timeout for PBFT message broadcasts.
// Extracted as a constant to avoid repeated allocations and ensure consistency.
const broadcastTimeout = 3 * time.Second

// PBFTNode represents a PBFT consensus node
type PBFTNode struct {
	nodeID               string
	view                 int64
	sequence             int64
	state                State
	f                    int // Maximum number of Byzantine nodes tolerated
	totalNodes           int
	isPrimary            bool
	prepareLog           map[int64]map[string]*PrepareMsg
	commitLog            map[int64]map[string]*CommitMsg
	requestLog           map[int64]*Request
	messageQueue         chan ConsensusMessage
	viewTimer            *time.Timer
	viewTimeout          time.Duration // Configurable view timeout for consensus
	ctx                  context.Context
	cancel               context.CancelFunc
	mu                   sync.RWMutex
	handlers             []ConsensusHandler
	broadcaster          MessageBroadcaster
	checkpoints          map[int64]*Checkpoint
	checkpointVotes      map[int64]map[string]*Checkpoint
	lastStableCheckpoint int64
	consensusRounds      int64
	viewChangeLog        map[int64]map[string]*ViewChangeMsg
	peerByNodeID         map[string]peer.ID
	knownNodeIDs         map[string]struct{}
	// viewChangeTarget is the view this node is currently voting for. It stays
	// non-zero until the vote succeeds or the request completes, so the timer
	// retries a lost VIEW_CHANGE instead of going quiet.
	viewChangeTarget int64

	// stateProvider encodes application state for checkpoint digests. It is
	// injected so the consensus layer does not depend on the state package.
	stateProvider   stateProvider
	stateProviderMu sync.RWMutex

	// Tracks whether this non-primary node has a pending client request
	// that the primary hasn't started consensus for. Enables view change
	// from IDLE state when the primary appears to be dead.
	hasPendingClientRequest bool

	// Callback mechanism for synchronous consensus waiting
	// Maps request ID to callback function
	requestCallbacks map[string]ConsensusCallback
	callbackMu       sync.Mutex

	// identity signs every outbound consensus message
	identity *crypto.Identity

	// byzantine lists test-only misbehaviours to inject when producing votes.
	byzantine map[string]struct{}

	// State replicator - called after consensus commits to ensure reliable state propagation
	// This provides reliable delivery beyond probabilistic gossip
	stateReplicator StateReplicator
}

// PrepareMsg represents a PREPARE message
type PrepareMsg struct {
	View     int64
	Sequence int64
	Digest   string
	NodeID   string
	// SenderPeer is the libp2p peer that delivered this vote. It is transport
	// metadata, never serialized: it binds the vote to the authenticated
	// transport peer that carried it.
	SenderPeer peer.ID
}

// GetView returns the view number
func (m *PrepareMsg) GetView() int64 {
	return m.View
}

// GetSequence returns the sequence number
func (m *PrepareMsg) GetSequence() int64 {
	return m.Sequence
}

// CommitMsg represents a COMMIT message
type CommitMsg struct {
	View     int64
	Sequence int64
	Digest   string
	NodeID   string
	// SenderPeer is the libp2p peer that delivered this vote. It is transport
	// metadata, never serialized: it binds the vote to the authenticated
	// transport peer that carried it.
	SenderPeer peer.ID
}

// GetView returns the view number
func (m *CommitMsg) GetView() int64 {
	return m.View
}

// GetSequence returns the sequence number
func (m *CommitMsg) GetSequence() int64 {
	return m.Sequence
}

// PrePrepareMsg represents a PRE-PREPARE message
type PrePrepareMsg struct {
	View     int64
	Sequence int64
	Digest   string
	Request  *Request
	// SenderID is the node ID the proposer claimed in the message envelope.
	// SenderPeer is the libp2p peer that delivered the proposal. Both are
	// transport metadata, never serialized.
	SenderID   string
	SenderPeer peer.ID
}

// GetView returns the view number
func (m *PrePrepareMsg) GetView() int64 {
	return m.View
}

// GetSequence returns the sequence number
func (m *PrePrepareMsg) GetSequence() int64 {
	return m.Sequence
}

// Request represents a client request
type Request struct {
	RequestID string
	TicketID  string
	Operation string
	Data      []byte
	Timestamp int64
	NodeID    string // Originating node ID, carried through consensus via the Request node_id field
}

// Checkpoint represents a state checkpoint
type Checkpoint struct {
	Sequence    int64
	StateDigest string
	NodeID      string
	Timestamp   int64
}

// ViewChangeMsg represents a VIEW_CHANGE message
type ViewChangeMsg struct {
	NewView int64
	NodeID  string
}

// NewViewMsg represents a NEW_VIEW message: the primary elected for a view
// announces it and carries the certificates it has prepared.
type NewViewMsg struct {
	NewView             int64
	NodeID              string
	PreparedCertificate []byte
}

// ConsensusMessage is the interface for all consensus messages
type ConsensusMessage interface {
	GetView() int64
	GetSequence() int64
}

// ConsensusHandler is called when consensus is reached
type ConsensusHandler func(*Request) error

// ConsensusCallback is called when consensus completes or fails for a specific request
// This enables synchronous API responses that wait for consensus
type ConsensusCallback func(success bool, err error)

// StateReplicator is called after consensus commits to ensure reliable state propagation
// to all peers. This provides guaranteed delivery beyond probabilistic gossip.
// The replicator receives the request that was committed and should broadcast the
// resulting state to all connected peers.
type StateReplicator func(req *Request) error

// stateProvider returns a canonical byte encoding of the current application
// state. It is injected so the consensus layer does not depend on the state
// package directly.
type stateProvider func() ([]byte, error)

// MessageBroadcaster interface for broadcasting messages
type MessageBroadcaster interface {
	Broadcast(ctx context.Context, data []byte) error
	SendTo(ctx context.Context, nodeID string, data []byte) error
	GetPeerCount() int
}

// Config holds PBFT configuration
type Config struct {
	NodeID      string
	TotalNodes  int
	IsPrimary   bool
	ViewTimeout time.Duration
	// Identity is the node's consensus signing identity. All outbound PBFT
	// messages are signed with it. If nil, an ephemeral identity is
	// generated (used by tests; production passes the persisted identity).
	Identity *crypto.Identity
	// Byzantine lists test-only misbehaviours to inject when this node
	// produces votes: "equivocate", "invalid-digest" and "fork".
	Byzantine []string
}

// NewPBFTNode creates a new PBFT node
func NewPBFTNode(ctx context.Context, cfg *Config, broadcaster MessageBroadcaster) (*PBFTNode, error) {
	// Calculate f (max Byzantine nodes: f = (n-1)/3)
	f := (cfg.TotalNodes - 1) / 3

	nodeCtx, cancel := context.WithCancel(ctx)

	viewTimeout := cfg.ViewTimeout
	if viewTimeout == 0 {
		// Default to 15 seconds to allow sufficient time for PBFT three-phase commit across network latency.
		viewTimeout = 15 * time.Second
	}

	identity := cfg.Identity
	if identity == nil {
		kp, err := crypto.GenerateKeyPair()
		if err != nil {
			cancel()
			return nil, fmt.Errorf("failed to generate ephemeral consensus identity: %w", err)
		}
		identity = &crypto.Identity{
			NodeID:     cfg.NodeID,
			PrivateKey: kp.PrivateKey,
			PublicKey:  kp.PublicKey,
		}
	}

	node := &PBFTNode{
		nodeID:           cfg.NodeID,
		view:             0,
		sequence:         0,
		state:            StateIdle,
		f:                f,
		totalNodes:       cfg.TotalNodes,
		isPrimary:        cfg.IsPrimary,
		prepareLog:       make(map[int64]map[string]*PrepareMsg),
		commitLog:        make(map[int64]map[string]*CommitMsg),
		requestLog:       make(map[int64]*Request),
		messageQueue:     make(chan ConsensusMessage, 1000),
		viewTimer:        time.NewTimer(viewTimeout),
		viewTimeout:      viewTimeout, // Store for consistent timer resets
		ctx:              nodeCtx,
		cancel:           cancel,
		handlers:         make([]ConsensusHandler, 0),
		broadcaster:      broadcaster,
		checkpoints:      make(map[int64]*Checkpoint),
		checkpointVotes:  make(map[int64]map[string]*Checkpoint),
		viewChangeLog:    make(map[int64]map[string]*ViewChangeMsg),
		requestCallbacks: make(map[string]ConsensusCallback),
		peerByNodeID:     make(map[string]peer.ID),
		knownNodeIDs:     make(map[string]struct{}, cfg.TotalNodes),
		identity:         identity,
		byzantine:        make(map[string]struct{}, len(cfg.Byzantine)),
		stateProvider:    func() ([]byte, error) { return nil, nil },
	}

	for _, behaviour := range cfg.Byzantine {
		node.byzantine[behaviour] = struct{}{}
	}

	// The cluster roster is fixed: primary selection already assumes node IDs
	// node0..node(N-1). Votes from any other node ID must never count.
	for i := 0; i < cfg.TotalNodes; i++ {
		node.knownNodeIDs[fmt.Sprintf("node%d", i)] = struct{}{}
	}

	return node, nil
}

// BindNodePeer records the authenticated transport peer that speaks for
// nodeID. Production validators pre-bind every cluster node from its
// deterministic peer ID at startup; network messages claiming a node ID from
// any other peer are rejected.
func (n *PBFTNode) BindNodePeer(nodeID string, p peer.ID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.peerByNodeID[nodeID] = p
}

// ConsensusPublicKeyHex returns the hex-encoded public key used to sign
// consensus messages. It makes the actual signing identity observable to the
// API and to startup tests.
func (n *PBFTNode) ConsensusPublicKeyHex() string {
	return n.identity.PublicKeyHex()
}

// SetStateProvider installs the callback that encodes application state for
// checkpoint digests. Passing nil resets it to the empty encoding.
func (n *PBFTNode) SetStateProvider(p func() ([]byte, error)) {
	if p == nil {
		p = func() ([]byte, error) { return nil, nil }
	}
	n.stateProviderMu.Lock()
	defer n.stateProviderMu.Unlock()
	n.stateProvider = p
}

// computeStateDigest returns a digest over the current application state.
func (n *PBFTNode) computeStateDigest() (string, error) {
	n.stateProviderMu.RLock()
	provider := n.stateProvider
	n.stateProviderMu.RUnlock()

	if provider == nil {
		return "", fmt.Errorf("no state provider configured")
	}

	encoded, err := provider()
	if err != nil {
		return "", fmt.Errorf("failed to encode state: %w", err)
	}

	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

// Start begins the PBFT consensus process
func (n *PBFTNode) Start() {
	go n.processMessages()
	go n.monitorViewTimeout()
}

// ProposeRequest proposes a new request (only primary can call this)
func (n *PBFTNode) ProposeRequest(req *Request) error {
	n.mu.Lock()

	if !n.isPrimary {
		n.mu.Unlock()
		return fmt.Errorf("only primary can propose requests")
	}

	// Verify we can reach quorum with connected peers
	currentPeerCount := n.broadcaster.GetPeerCount()
	// Total active nodes = connected peers + self
	activeNodes := currentPeerCount + 1
	// Quorum requirement: 2f + 1 nodes must respond
	requiredQuorum := 2*n.f + 1

	// Special case: single node setup (totalNodes = 1)
	if n.totalNodes == 1 {
		// Single node can always reach quorum (itself)
		fmt.Printf("PBFT: Node %s proposing request for ticket %s (op: %s) [single-node mode]\n", n.nodeID, req.TicketID, req.Operation)
	} else {
		// Multi-node setup: check if we have enough peers
		if activeNodes < requiredQuorum {
			n.mu.Unlock()
			return fmt.Errorf("insufficient peers for consensus: have %d nodes (including self), need %d for quorum (connected peers: %d, expected: %d): %w",
				activeNodes, requiredQuorum, currentPeerCount, n.totalNodes-1,
				&types.ErrInsufficientQuorum{Required: requiredQuorum, Actual: activeNodes})
		}

		// Warn if we don't have all expected peers
		expectedPeers := n.totalNodes - 1
		if currentPeerCount < expectedPeers {
			fmt.Printf("PBFT: ⚠️  WARNING - Node %s proposing with only %d/%d peers connected (can reach quorum but not all nodes present)\n",
				n.nodeID, currentPeerCount, expectedPeers)
		}

		fmt.Printf("PBFT: Node %s proposing request for ticket %s (op: %s) [active nodes: %d/%d, quorum: %d]\n",
			n.nodeID, req.TicketID, req.Operation, activeNodes, n.totalNodes, requiredQuorum)
	}

	// Increment sequence number
	n.sequence++
	seq := n.sequence

	// Store request
	n.requestLog[seq] = req

	// Create digest
	digest := n.computeDigest(req)

	fmt.Printf("PBFT: Created PRE-PREPARE for seq %d, view %d\n", seq, n.view)

	// Create PRE-PREPARE message. The proposer stamps its own identity here;
	// remote proposers are stamped by HandleNetworkMessage from the verified
	// envelope instead.
	prePrepare := &PrePrepareMsg{
		View:     n.view,
		Sequence: seq,
		Digest:   digest,
		Request:  req,
		SenderID: n.nodeID,
	}

	// Unlock before serialization and broadcasting
	n.mu.Unlock()

	// Broadcast PRE-PREPARE using protobuf
	payload, err := SerializePrePrepare(prePrepare)
	if err != nil {
		fmt.Printf("Failed to serialize PRE-PREPARE: %v\n", err)
		return err
	}
	data, err := SignMessage(n.identity, pb.ValidatorMessage_PRE_PREPARE, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap PRE-PREPARE message: %v\n", err)
		return err
	}

	fmt.Printf("PBFT: Node %s broadcasting PRE-PREPARE for seq %d\n", n.nodeID, seq)
	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast PRE-PREPARE: %v\n", err)
		}
	}()

	// Process locally (handlePrePrepare will acquire its own lock)
	return n.handlePrePrepare(prePrepare)
}

// HandlePrePrepare handles incoming PRE-PREPARE messages
func (n *PBFTNode) handlePrePrepare(msg *PrePrepareMsg) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	fmt.Printf("PBFT: Node %s received PRE-PREPARE for seq %d, view %d, ticket %s\n",
		n.nodeID, msg.Sequence, msg.View, msg.Request.TicketID)

	// Validate view
	if msg.View != n.view {
		return fmt.Errorf("view mismatch: expected %d, got %d: %w", n.view, msg.View,
			&types.ErrConsensusFailure{Sequence: msg.Sequence, Reason: "pre-prepare view mismatch"})
	}

	// Validate digest
	digest := n.computeDigest(msg.Request)
	if digest != msg.Digest {
		return fmt.Errorf("digest mismatch: %w",
			&types.ErrConsensusFailure{Sequence: msg.Sequence, Reason: "pre-prepare digest mismatch"})
	}

	// Only the elected primary for this view may propose. The SenderID comes
	// from the verified envelope (set by HandleNetworkMessage), so it cannot
	// be spoofed without the proposer's private key.
	// NOTE: the expected primary is computed inline because GetPrimary takes
	// a read lock and this function already holds the write lock.
	expectedPrimary := fmt.Sprintf("node%d", n.view%int64(n.totalNodes))
	if msg.SenderID != expectedPrimary {
		return fmt.Errorf("PRE-PREPARE from %s but primary for view %d is %s", msg.SenderID, n.view, expectedPrimary)
	}
	if err := n.recordVote(msg.SenderID, msg.SenderPeer); err != nil {
		return err
	}

	// Store request - this makes the request available for consensus execution.

	n.requestLog[msg.Sequence] = msg.Request

	// Reset view timer for this new consensus round.
	n.viewTimer.Reset(n.viewTimeout)

	// Update state
	n.state = StatePrepare

	fmt.Printf("PBFT: Node %s moving to PREPARE phase for seq %d\n", n.nodeID, msg.Sequence)

	// Send PREPARE message. A test-only Byzantine node may replace its vote
	// with a digest nobody proposed.
	prepareDigest := msg.Digest
	if n.hasBehaviour("invalid-digest") {
		prepareDigest = byzantineDigest("prepare", msg.Sequence)
	}
	prepare := &PrepareMsg{
		View:     msg.View,
		Sequence: msg.Sequence,
		Digest:   prepareDigest,
		NodeID:   n.nodeID,
	}

	// Initialize prepare log for this sequence
	if n.prepareLog[msg.Sequence] == nil {
		n.prepareLog[msg.Sequence] = make(map[string]*PrepareMsg)
	}
	n.prepareLog[msg.Sequence][n.nodeID] = prepare

	// Broadcast PREPARE using protobuf
	payload, err := SerializePrepare(prepare)
	if err != nil {
		fmt.Printf("Failed to serialize PREPARE: %v\n", err)
		return err
	}
	data, err := SignMessage(n.identity, pb.ValidatorMessage_PREPARE, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap PREPARE message: %v\n", err)
		return err
	}

	fmt.Printf("PBFT: Node %s broadcasting PREPARE for seq %d\n", n.nodeID, msg.Sequence)
	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast PREPARE: %v\n", err)
		}
	}()

	// Equivocation: also vote for a second, conflicting digest.
	if n.hasBehaviour("equivocate") {
		n.broadcastByzantinePrepare(msg.View, msg.Sequence, byzantineDigest("equivocate-prepare", msg.Sequence))
	}

	// Check if we already have prepare quorum (important for single-node case
	// and for catching PREPAREs that arrived before this PRE-PREPARE)
	if n.checkPrepareQuorum(msg.Sequence, msg.Digest) {
		return n.moveToCommitPhase(msg.Sequence, msg.Digest)
	}

	// Also check if COMMITs arrived early (before PRE-PREPARE) and we already have commit quorum.
	if n.checkCommitQuorum(msg.Sequence, msg.Digest) {
		return n.executeRequest(msg.Sequence)
	}

	return nil
}

// recordVote authenticates a vote against the transport peer that delivered
// it. It returns an error when the vote must not be counted.
//
// The caller must hold n.mu. Only node IDs in the configured roster may vote,
// and each of them must arrive over its pre-bound transport peer — no
// trust-on-first-use, which would let a Byzantine peer claim an unused node ID
// and mint extra voters.
func (n *PBFTNode) recordVote(nodeID string, sender peer.ID) error {
	if nodeID == "" {
		return fmt.Errorf("vote has no node ID")
	}
	if nodeID == n.nodeID {
		return nil // locally generated votes never cross the transport
	}
	if _, ok := n.knownNodeIDs[nodeID]; !ok {
		return fmt.Errorf("vote from unknown node %q", nodeID)
	}
	if sender == "" {
		return fmt.Errorf("vote from %s has no transport peer", nodeID)
	}
	expected, ok := n.peerByNodeID[nodeID]
	if !ok {
		return fmt.Errorf("no transport peer bound for %s", nodeID)
	}
	if expected != sender {
		return fmt.Errorf("vote from %s arrived via unexpected peer %s (expected %s)", nodeID, sender, expected)
	}
	return nil
}

// checkVoteSender is the ingress wrapper around recordVote for messages that
// arrive over the network. It takes the lock that consensus-loop callers
// already hold, and rejects anything claiming to be from this node — a remote
// message can never be a locally generated vote.
func (n *PBFTNode) checkVoteSender(nodeID string, sender peer.ID) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	if nodeID == n.nodeID {
		return fmt.Errorf("network message claims local node ID %s", nodeID)
	}
	return n.recordVote(nodeID, sender)
}

// HandlePrepare handles incoming PREPARE messages
func (n *PBFTNode) HandlePrepare(msg *PrepareMsg) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Validate view
	if msg.View != n.view {
		return fmt.Errorf("view mismatch: %w",
			&types.ErrConsensusFailure{Sequence: msg.Sequence, Reason: "prepare view mismatch"})
	}

	// The vote only counts when it arrives via the peer bound to the voter.
	if err := n.recordVote(msg.NodeID, msg.SenderPeer); err != nil {
		return err
	}

	// Store PREPARE message
	if n.prepareLog[msg.Sequence] == nil {
		n.prepareLog[msg.Sequence] = make(map[string]*PrepareMsg)
	}
	n.prepareLog[msg.Sequence][msg.NodeID] = msg

	// Calculate quorum requirement
	required := 2*n.f + 1
	if required < 1 {
		required = 1
	}
	current := len(n.prepareLog[msg.Sequence])

	fmt.Printf("PBFT: Node %s received PREPARE from %s for seq %d (progress: %d/%d)\n",
		n.nodeID, msg.NodeID, msg.Sequence, current, required)

	// Check if we have quorum (2f+1 PREPARE messages)
	if n.checkPrepareQuorum(msg.Sequence, msg.Digest) {
		// Only advance to COMMIT phase if PRE-PREPARE has been processed
		// (request exists in requestLog). If PREPAREs arrive before PRE-PREPARE
		// due to network reordering, we store them and the quorum check will
		// be re-triggered when handlePrePrepare runs.
		if _, hasRequest := n.requestLog[msg.Sequence]; hasRequest {
			return n.moveToCommitPhase(msg.Sequence, msg.Digest)
		}
		fmt.Printf("PBFT: Node %s has PREPARE quorum for seq %d but waiting for PRE-PREPARE (request not yet available)\n",
			n.nodeID, msg.Sequence)
	}

	return nil
}

// HandleCommit handles incoming COMMIT messages
func (n *PBFTNode) HandleCommit(msg *CommitMsg) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	// Validate view
	if msg.View != n.view {
		return fmt.Errorf("view mismatch: %w",
			&types.ErrConsensusFailure{Sequence: msg.Sequence, Reason: "commit view mismatch"})
	}

	// The vote only counts when it arrives via the peer bound to the voter.
	if err := n.recordVote(msg.NodeID, msg.SenderPeer); err != nil {
		return err
	}

	// Store COMMIT message
	if n.commitLog[msg.Sequence] == nil {
		n.commitLog[msg.Sequence] = make(map[string]*CommitMsg)
	}
	n.commitLog[msg.Sequence][msg.NodeID] = msg

	// Calculate quorum requirement
	required := 2*n.f + 1
	if required < 1 {
		required = 1
	}
	current := len(n.commitLog[msg.Sequence])

	fmt.Printf("PBFT: Node %s received COMMIT from %s for seq %d (progress: %d/%d)\n",
		n.nodeID, msg.NodeID, msg.Sequence, current, required)

	// Check if we have quorum (2f+1 COMMIT messages)
	if n.checkCommitQuorum(msg.Sequence, msg.Digest) {
		// Only execute if PRE-PREPARE has been processed (request exists).
		if _, hasRequest := n.requestLog[msg.Sequence]; hasRequest {
			return n.executeRequest(msg.Sequence)
		}
		fmt.Printf("PBFT: Node %s has COMMIT quorum for seq %d but waiting for PRE-PREPARE (request not yet available)\n",
			n.nodeID, msg.Sequence)
	}

	return nil
}

// checkQuorum checks if the number of votes meets the 2f+1 quorum requirement.
// Only votes whose digest matches the expected digest are counted.
func (n *PBFTNode) checkQuorum(phase string, sequence int64, digest string, voteCount int) bool {
	required := 2*n.f + 1
	// Ensure at least 1 is required even for single node
	if required < 1 {
		required = 1
	}
	hasQuorum := voteCount >= required
	if hasQuorum {
		fmt.Printf("PBFT: %s quorum reached for seq %d (%d/%d messages, digest %s)\n",
			phase, sequence, voteCount, required, digest)
	}
	return hasQuorum
}

// checkPrepareQuorum checks if we have enough matching PREPARE messages.
func (n *PBFTNode) checkPrepareQuorum(sequence int64, digest string) bool {
	count := 0
	for _, m := range n.prepareLog[sequence] {
		if m.Digest == digest {
			count++
		}
	}
	return n.checkQuorum("Prepare", sequence, digest, count)
}

// checkCommitQuorum checks if we have enough matching COMMIT messages.
func (n *PBFTNode) checkCommitQuorum(sequence int64, digest string) bool {
	count := 0
	for _, m := range n.commitLog[sequence] {
		if m.Digest == digest {
			count++
		}
	}
	return n.checkQuorum("Commit", sequence, digest, count)
}

// moveToCommitPhase moves to the commit phase
func (n *PBFTNode) moveToCommitPhase(sequence int64, digest string) error {
	n.state = StateCommit

	fmt.Printf("PBFT: Node %s moving to COMMIT phase for seq %d\n", n.nodeID, sequence)

	// Send COMMIT message. A test-only Byzantine node may commit a digest
	// nobody prepared (invalid-digest) or a conflicting value (fork).
	commitDigest := digest
	if n.hasBehaviour("invalid-digest") || n.hasBehaviour("fork") {
		commitDigest = byzantineDigest("commit", sequence)
	}
	commit := &CommitMsg{
		View:     n.view,
		Sequence: sequence,
		Digest:   commitDigest,
		NodeID:   n.nodeID,
	}

	// Initialize commit log for this sequence
	if n.commitLog[sequence] == nil {
		n.commitLog[sequence] = make(map[string]*CommitMsg)
	}
	n.commitLog[sequence][n.nodeID] = commit

	// Broadcast COMMIT using protobuf
	payload, err := SerializeCommit(commit)
	if err != nil {
		fmt.Printf("Failed to serialize COMMIT: %v\n", err)
		return err
	}
	data, err := SignMessage(n.identity, pb.ValidatorMessage_COMMIT, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap COMMIT message: %v\n", err)
		return err
	}

	fmt.Printf("PBFT: Node %s broadcasting COMMIT for seq %d\n", n.nodeID, sequence)
	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast COMMIT: %v\n", err)
		}
	}()

	// Equivocation: also commit a conflicting digest.
	if n.hasBehaviour("equivocate") {
		n.broadcastByzantineCommit(n.view, sequence, byzantineDigest("equivocate-commit", sequence))
	}

	// Check if we already have quorum (important for single-node case)
	if n.checkCommitQuorum(sequence, digest) {
		return n.executeRequest(sequence)
	}

	return nil
}

// executeRequest executes a request after consensus is reached
func (n *PBFTNode) executeRequest(sequence int64) error {
	metrics.ConsensusRoundsTotal.Inc()

	req, exists := n.requestLog[sequence]
	if !exists {
		metrics.ConsensusFailureTotal.Inc()
		return fmt.Errorf("request not found for sequence %d: %w", sequence,
			&types.ErrConsensusFailure{Sequence: sequence, Reason: "request missing from log"})
	}

	fmt.Printf("PBFT: ✅ Consensus reached for seq %d, executing request for ticket %s\n", sequence, req.TicketID)

	n.state = StateCommitted

	// Call registered handlers
	var handlerErr error
	for _, handler := range n.handlers {
		if err := handler(req); err != nil {
			fmt.Printf("PBFT: Handler error: %v\n", err)
			handlerErr = err
			break
		}
	}

	// Invoke callback for this request (notifies waiting API call)
	if handlerErr != nil {
		metrics.ConsensusFailureTotal.Inc()
		n.invokeCallback(req.RequestID, false, handlerErr)
		return handlerErr
	}

	fmt.Printf("PBFT: ✅ Request executed successfully for ticket %s\n", req.TicketID)
	metrics.ConsensusSuccessTotal.Inc()
	n.consensusRounds++

	// Call state replicator to ensure reliable state propagation to all peers
	if n.stateReplicator != nil {
		if err := n.stateReplicator(req); err != nil {
			// Log the error but don't fail - state was applied locally and gossip will eventually propagate it via anti-entropy
			fmt.Printf("PBFT: Warning - State replication failed (will retry via anti-entropy): %v\n", err)
		} else {
			fmt.Printf("PBFT: ✅ State replicated to all peers for ticket %s\n", req.TicketID)
		}
	}

	// Invoke callback with success
	n.invokeCallback(req.RequestID, true, nil)

	// Reset to idle; any in-flight view change is no longer needed.
	n.state = StateIdle
	n.hasPendingClientRequest = false
	n.viewChangeTarget = 0

	// Reset view timer
	n.viewTimer.Reset(n.viewTimeout)

	// Request has been committed and executed — remove from log immediately.
	// Checkpoint GC handles prepareLog/commitLog; requestLog can be pruned now.
	delete(n.requestLog, sequence)

	// Create checkpoint at interval to enable log garbage collection
	if sequence%checkpointInterval == 0 {
		n.createCheckpoint(sequence)
	}

	return nil
}

// RegisterHandler registers a consensus handler
func (n *PBFTNode) RegisterHandler(handler ConsensusHandler) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.handlers = append(n.handlers, handler)
}

// RegisterCallback registers a callback for a specific request that will be called when consensus completes (success or failure).
func (n *PBFTNode) RegisterCallback(requestID string, callback ConsensusCallback) {
	n.callbackMu.Lock()
	defer n.callbackMu.Unlock()
	n.requestCallbacks[requestID] = callback
}

// RegisterStateReplicator registers a callback that is invoked after consensus commits to ensure reliable state propagation to all peers.
func (n *PBFTNode) RegisterStateReplicator(replicator StateReplicator) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stateReplicator = replicator
}

// invokeCallback calls and removes the callback for a request
func (n *PBFTNode) invokeCallback(requestID string, success bool, err error) {
	n.callbackMu.Lock()
	callback, exists := n.requestCallbacks[requestID]
	if exists {
		delete(n.requestCallbacks, requestID)
	}
	n.callbackMu.Unlock()

	if exists && callback != nil {
		// Call the callback asynchronously to avoid blocking consensus
		go callback(success, err)
	}
}

// failPendingCallbacks fails all pending callbacks (e.g., on view change)
func (n *PBFTNode) failPendingCallbacks(reason string) {
	n.callbackMu.Lock()
	callbacks := make(map[string]ConsensusCallback)
	for k, v := range n.requestCallbacks {
		callbacks[k] = v
	}
	n.requestCallbacks = make(map[string]ConsensusCallback)
	n.callbackMu.Unlock()

	// Invoke all callbacks with failure
	for requestID, callback := range callbacks {
		if callback != nil {
			go callback(false, fmt.Errorf("consensus failed: %s (request: %s)", reason, requestID))
		}
	}
}

// processMessages processes incoming consensus messages
func (n *PBFTNode) processMessages() {
	fmt.Printf("PBFT: Node %s processMessages goroutine started\n", n.nodeID)
	for {
		select {
		case <-n.ctx.Done():
			fmt.Printf("PBFT: Node %s processMessages goroutine stopping (context cancelled)\n", n.nodeID)
			return
		case msg := <-n.messageQueue:
			// Process based on message type
			switch m := msg.(type) {
			case *PrePrepareMsg:
				fmt.Printf("PBFT: Node %s processing PRE_PREPARE from queue for seq %d\n", n.nodeID, m.Sequence)
				if err := n.handlePrePrepare(m); err != nil {
					fmt.Printf("Error handling PRE-PREPARE: %v\n", err)
				}
			case *PrepareMsg:
				fmt.Printf("PBFT: Node %s processing PREPARE from queue (from %s for seq %d)\n", n.nodeID, m.NodeID, m.Sequence)
				if err := n.HandlePrepare(m); err != nil {
					fmt.Printf("Error handling PREPARE: %v\n", err)
				}
			case *CommitMsg:
				fmt.Printf("PBFT: Node %s processing COMMIT from queue (from %s for seq %d)\n", n.nodeID, m.NodeID, m.Sequence)
				if err := n.HandleCommit(m); err != nil {
					fmt.Printf("Error handling COMMIT: %v\n", err)
				}
			default:
				fmt.Printf("Unknown message type: %T\n", m)
			}
		}
	}
}

// monitorViewTimeout monitors for view timeout and initiates view change
func (n *PBFTNode) monitorViewTimeout() {
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-n.viewTimer.C:
			n.initiateViewChange()
		}
	}
}

// initiateViewChange votes for the next view. It deliberately does NOT advance
// n.view: every node derives the same target from its current view, and the
// transition happens only once 2f+1 nodes have voted for it. Advancing
// immediately would make each node ignore everyone else's votes, so no quorum
// would ever accumulate.
func (n *PBFTNode) initiateViewChange() {
	n.mu.Lock()

	// Only trigger view change if there's a pending consensus operation,
	// a pending client request waiting for the primary to act, or an
	// in-flight view change that still needs votes.
	if n.state == StateIdle && !n.hasPendingClientRequest && n.viewChangeTarget == 0 {
		n.viewTimer.Reset(n.viewTimeout)
		n.mu.Unlock()
		return
	}

	// Clear the pending request flag - the vote handles it now.
	n.hasPendingClientRequest = false

	target := n.view + 1
	n.viewChangeTarget = target

	fmt.Printf("Node %s: View timeout while in state %s, voting for view %d\n",
		n.nodeID, n.state, target)

	if n.viewChangeLog[target] == nil {
		n.viewChangeLog[target] = make(map[string]*ViewChangeMsg)
	}
	n.viewChangeLog[target][n.nodeID] = &ViewChangeMsg{
		NewView: target,
		NodeID:  n.nodeID,
	}

	n.viewTimer.Reset(n.viewTimeout)

	advanced, cert := n.advanceViewIfQuorum(target)
	becamePrimary := advanced && n.isPrimary
	n.mu.Unlock()

	n.broadcastViewChange(target)

	if advanced {
		n.failPendingCallbacks(fmt.Sprintf("view changed to %d", target))
		if becamePrimary {
			n.broadcastNewView(target, cert)
		}
	}
}

// advanceViewIfQuorum moves this node to target once 2f+1 VIEW_CHANGE votes
// for that view are recorded. The caller must hold n.mu. It returns the
// prepared certificate captured from the old view and whether the node moved.
func (n *PBFTNode) advanceViewIfQuorum(target int64) (bool, []byte) {
	if target <= n.view {
		return false, nil
	}

	required := 2*n.f + 1
	if required < 1 {
		required = 1
	}
	if len(n.viewChangeLog[target]) < required {
		return false, nil
	}

	// Capture what this node has prepared before the logs are cleared.
	cert := n.encodePreparedCertificate()

	fmt.Printf("PBFT: Node %s has VIEW_CHANGE quorum for view %d, transitioning\n",
		n.nodeID, target)

	n.view = target
	primaryIndex := n.view % int64(n.totalNodes)
	expectedPrimaryID := fmt.Sprintf("node%d", primaryIndex)
	n.isPrimary = n.nodeID == expectedPrimaryID
	n.viewChangeTarget = 0

	// Old-view votes must never count in the new view.
	n.state = StateIdle
	n.hasPendingClientRequest = false
	n.requestLog = make(map[int64]*Request)
	n.prepareLog = make(map[int64]map[string]*PrepareMsg)
	n.commitLog = make(map[int64]map[string]*CommitMsg)
	n.viewTimer.Reset(n.viewTimeout)

	for v := range n.viewChangeLog {
		if v <= n.view {
			delete(n.viewChangeLog, v)
		}
	}

	fmt.Printf("PBFT: Node %s transitioned to view %d, primary: %s, isPrimary: %v\n",
		n.nodeID, n.view, expectedPrimaryID, n.isPrimary)

	return true, cert
}

// encodePreparedCertificate records the sequences this node had prepared in
// the old view. It is carried in NEW_VIEW so the new primary can see which
// digests were already voted for.
func (n *PBFTNode) encodePreparedCertificate() []byte {
	seqs := make([]int64, 0, len(n.prepareLog))
	for seq, votes := range n.prepareLog {
		if _, ok := votes[n.nodeID]; ok {
			seqs = append(seqs, seq)
		}
	}
	sort.Slice(seqs, func(i, j int) bool { return seqs[i] < seqs[j] })

	var b strings.Builder
	for _, seq := range seqs {
		fmt.Fprintf(&b, "%d:%s\n", seq, n.prepareLog[seq][n.nodeID].Digest)
	}
	return []byte(b.String())
}

// broadcastViewChange signs and broadcasts this node's vote for view.
func (n *PBFTNode) broadcastViewChange(view int64) {
	payload, err := SerializeViewChange(&ViewChangeMsg{
		NewView: view,
		NodeID:  n.nodeID,
	})
	if err != nil {
		fmt.Printf("Failed to serialize VIEW_CHANGE: %v\n", err)
		return
	}

	data, err := SignMessage(n.identity, pb.ValidatorMessage_VIEW_CHANGE, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap VIEW_CHANGE message: %v\n", err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast VIEW_CHANGE: %v\n", err)
		}
	}()
}

// broadcastNewView announces a view transition to the rest of the cluster.
func (n *PBFTNode) broadcastNewView(view int64, cert []byte) {
	payload, err := SerializeNewView(&NewViewMsg{
		NewView:             view,
		NodeID:              n.nodeID,
		PreparedCertificate: cert,
	})
	if err != nil {
		fmt.Printf("Failed to serialize NEW_VIEW: %v\n", err)
		return
	}

	data, err := SignMessage(n.identity, pb.ValidatorMessage_NEW_VIEW, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap NEW_VIEW message: %v\n", err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast NEW_VIEW: %v\n", err)
		}
	}()
}

// hasBehaviour reports whether a test-only Byzantine misbehaviour is enabled.
func (n *PBFTNode) hasBehaviour(name string) bool {
	_, ok := n.byzantine[name]
	return ok
}

// byzantineDigest returns a deterministic bogus digest for a phase/sequence.
func byzantineDigest(phase string, sequence int64) string {
	return fmt.Sprintf("byzantine-%s-%d", phase, sequence)
}

// broadcastByzantinePrepare emits an extra conflicting PREPARE vote.
func (n *PBFTNode) broadcastByzantinePrepare(view, sequence int64, digest string) {
	payload, err := SerializePrepare(&PrepareMsg{
		View:     view,
		Sequence: sequence,
		Digest:   digest,
		NodeID:   n.nodeID,
	})
	if err != nil {
		fmt.Printf("Failed to serialize Byzantine PREPARE: %v\n", err)
		return
	}
	n.broadcastSigned(pb.ValidatorMessage_PREPARE, payload, "Byzantine PREPARE")
}

// broadcastByzantineCommit emits an extra conflicting COMMIT vote.
func (n *PBFTNode) broadcastByzantineCommit(view, sequence int64, digest string) {
	payload, err := SerializeCommit(&CommitMsg{
		View:     view,
		Sequence: sequence,
		Digest:   digest,
		NodeID:   n.nodeID,
	})
	if err != nil {
		fmt.Printf("Failed to serialize Byzantine COMMIT: %v\n", err)
		return
	}
	n.broadcastSigned(pb.ValidatorMessage_COMMIT, payload, "Byzantine COMMIT")
}

// broadcastSigned signs and broadcasts an already-serialized vote.
func (n *PBFTNode) broadcastSigned(msgType pb.ValidatorMessage_Type, payload []byte, what string) {
	data, err := SignMessage(n.identity, msgType, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap %s: %v\n", what, err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast %s: %v\n", what, err)
		}
	}()
}

// HandleViewChange handles incoming VIEW_CHANGE messages from other nodes.
// When 2f+1 nodes agree on a new view, this node transitions to that view.
func (n *PBFTNode) HandleViewChange(msg *ViewChangeMsg) error {
	n.mu.Lock()

	fmt.Printf("PBFT: Node %s received VIEW_CHANGE from %s for new view %d (current view: %d)\n",
		n.nodeID, msg.NodeID, msg.NewView, n.view)

	// Ignore view changes for views we've already passed
	if msg.NewView <= n.view {
		n.mu.Unlock()
		return nil
	}

	// Store the view change vote
	if n.viewChangeLog[msg.NewView] == nil {
		n.viewChangeLog[msg.NewView] = make(map[string]*ViewChangeMsg)
	}
	n.viewChangeLog[msg.NewView][msg.NodeID] = msg

	required := 2*n.f + 1
	if required < 1 {
		required = 1
	}
	fmt.Printf("PBFT: Node %s VIEW_CHANGE progress for view %d: %d/%d\n",
		n.nodeID, msg.NewView, len(n.viewChangeLog[msg.NewView]), required)

	advanced, cert := n.advanceViewIfQuorum(msg.NewView)
	becamePrimary := advanced && n.isPrimary
	n.mu.Unlock()

	if !advanced {
		return nil
	}

	// Fail pending callbacks outside the lock — old-view consensus won't complete.
	n.failPendingCallbacks(fmt.Sprintf("view changed to %d", msg.NewView))
	if becamePrimary {
		n.broadcastNewView(msg.NewView, cert)
	}

	return nil
}

// HandleNewView adopts a view announced by the primary elected for it. The
// announcement is authenticated at the network boundary (signed envelope bound
// to the primary's transport peer); lagging nodes use it to catch up without
// replaying the whole VIEW_CHANGE round.
func (n *PBFTNode) HandleNewView(msg *NewViewMsg) error {
	n.mu.Lock()

	if msg.NewView <= n.view {
		n.mu.Unlock()
		return nil
	}

	expectedPrimary := fmt.Sprintf("node%d", msg.NewView%int64(n.totalNodes))
	if msg.NodeID != expectedPrimary {
		n.mu.Unlock()
		return fmt.Errorf("NEW_VIEW for view %d from %s but primary is %s",
			msg.NewView, msg.NodeID, expectedPrimary)
	}

	fmt.Printf("PBFT: Node %s adopting view %d announced by primary %s (%d certificate bytes)\n",
		n.nodeID, msg.NewView, msg.NodeID, len(msg.PreparedCertificate))

	n.view = msg.NewView
	n.isPrimary = n.nodeID == expectedPrimary
	n.viewChangeTarget = 0

	n.state = StateIdle
	n.hasPendingClientRequest = false
	n.requestLog = make(map[int64]*Request)
	n.prepareLog = make(map[int64]map[string]*PrepareMsg)
	n.commitLog = make(map[int64]map[string]*CommitMsg)
	n.viewTimer.Reset(n.viewTimeout)

	for v := range n.viewChangeLog {
		if v <= n.view {
			delete(n.viewChangeLog, v)
		}
	}

	n.mu.Unlock()

	n.failPendingCallbacks(fmt.Sprintf("new view %d", msg.NewView))
	return nil
}

// HandleCheckpoint handles incoming CHECKPOINT messages from other nodes.
func (n *PBFTNode) HandleCheckpoint(ckpt *Checkpoint) error {
	n.mu.Lock()
	defer n.mu.Unlock()

	fmt.Printf("PBFT: Node %s received CHECKPOINT from %s for seq %d\n",
		n.nodeID, ckpt.NodeID, ckpt.Sequence)

	// Ignore checkpoints at or below our last stable checkpoint
	if ckpt.Sequence <= n.lastStableCheckpoint {
		return nil
	}

	// Store checkpoint vote
	if n.checkpointVotes[ckpt.Sequence] == nil {
		n.checkpointVotes[ckpt.Sequence] = make(map[string]*Checkpoint)
	}
	n.checkpointVotes[ckpt.Sequence][ckpt.NodeID] = ckpt

	// Check for stable checkpoint (2f+1 matching checkpoints)
	required := 2*n.f + 1
	if required < 1 {
		required = 1
	}
	votes := n.checkpointVotes[ckpt.Sequence]

	if len(votes) < required {
		return nil
	}

	// Count votes per digest to verify agreement
	digests := make(map[string]int)
	for _, v := range votes {
		digests[v.StateDigest]++
	}

	// Establish stable checkpoint if any digest has quorum
	for digest, count := range digests {
		if count < required {
			continue
		}

		fmt.Printf("PBFT: Node %s stable checkpoint at seq %d (digest: %s)\n",
			n.nodeID, ckpt.Sequence, digest)

		n.lastStableCheckpoint = ckpt.Sequence
		n.garbageCollect(ckpt.Sequence)

		// Clean up old checkpoint votes
		for seq := range n.checkpointVotes {
			if seq <= ckpt.Sequence {
				delete(n.checkpointVotes, seq)
			}
		}
		break
	}

	return nil
}

// createCheckpoint creates and broadcasts a checkpoint at the given sequence.
func (n *PBFTNode) createCheckpoint(sequence int64) {
	stateDigest, err := n.computeStateDigest()
	if err != nil {
		fmt.Printf("Failed to compute checkpoint state digest at seq %d: %v\n", sequence, err)
		return
	}

	ckpt := &Checkpoint{
		Sequence:    sequence,
		StateDigest: stateDigest,
		NodeID:      n.nodeID,
		Timestamp:   time.Now().UnixNano(),
	}

	// Store own checkpoint
	n.checkpoints[sequence] = ckpt

	// Add own vote for checkpoint quorum
	if n.checkpointVotes[sequence] == nil {
		n.checkpointVotes[sequence] = make(map[string]*Checkpoint)
	}
	n.checkpointVotes[sequence][n.nodeID] = ckpt

	fmt.Printf("PBFT: Node %s created checkpoint at seq %d\n", n.nodeID, sequence)

	// Broadcast checkpoint (goroutine because caller holds the lock)
	payload, err := SerializeCheckpoint(ckpt)
	if err != nil {
		fmt.Printf("Failed to serialize CHECKPOINT: %v\n", err)
		return
	}
	data, err := SignMessage(n.identity, pb.ValidatorMessage_CHECKPOINT, payload, time.Now().UnixNano())
	if err != nil {
		fmt.Printf("Failed to wrap CHECKPOINT message: %v\n", err)
		return
	}

	go func() {
		ctx, cancel := context.WithTimeout(n.ctx, broadcastTimeout)
		defer cancel()
		if err := n.broadcaster.Broadcast(ctx, data); err != nil {
			fmt.Printf("Failed to broadcast CHECKPOINT: %v\n", err)
		}
	}()
}

// garbageCollect removes old consensus log entries up to the stable checkpoint.
func (n *PBFTNode) garbageCollect(upToSequence int64) {
	for seq := range n.requestLog {
		if seq <= upToSequence {
			delete(n.requestLog, seq)
		}
	}
	for seq := range n.prepareLog {
		if seq <= upToSequence {
			delete(n.prepareLog, seq)
		}
	}
	for seq := range n.commitLog {
		if seq <= upToSequence {
			delete(n.commitLog, seq)
		}
	}
	for seq := range n.checkpoints {
		if seq < upToSequence {
			delete(n.checkpoints, seq)
		}
	}

	fmt.Printf("PBFT: Node %s garbage collected logs up to seq %d\n", n.nodeID, upToSequence)
}

// GetView returns the current view
func (n *PBFTNode) GetView() int64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.view
}

// GetSequence returns the current sequence number
func (n *PBFTNode) GetSequence() int64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.sequence
}

// GetConsensusRounds returns the number of requests this node has committed.
func (n *PBFTNode) GetConsensusRounds() int64 {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.consensusRounds
}

// IsPrimary returns whether this node is the primary
func (n *PBFTNode) IsPrimary() bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	return n.isPrimary
}

// GetPrimary returns the node ID of the current primary
func (n *PBFTNode) GetPrimary() string {
	n.mu.RLock()
	defer n.mu.RUnlock()

	// Primary is determined by view number mod total nodes
	primaryIndex := n.view % int64(n.totalNodes)

	// Map index to node ID (simplified: assume node0, node1, etc.)
	return fmt.Sprintf("node%d", primaryIndex)
}

// NotifyPendingRequest marks that a client request has been forwarded to the
// primary but no consensus has started.
//
// Repeated notifications for the same request must not re-arm the view timer:
// forwarders retry every few seconds, and resetting on every retry would
// postpone the timeout forever, starving the view change.
func (n *PBFTNode) NotifyPendingRequest() {
	n.mu.Lock()
	defer n.mu.Unlock()

	if n.hasPendingClientRequest || n.viewChangeTarget != 0 {
		return
	}
	n.hasPendingClientRequest = true
	n.viewTimer.Reset(n.viewTimeout)
}

// ClearPendingRequest clears the pending client request flag, called when the request completes successfully or after a view change.
func (n *PBFTNode) ClearPendingRequest() {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.hasPendingClientRequest = false
	n.viewChangeTarget = 0
}

// networkMessageTypeNames maps a PBFT message type to its human readable name.
var networkMessageTypeNames = map[int32]string{
	0:  "PRE_PREPARE",
	1:  "PREPARE",
	2:  "COMMIT",
	3:  "VIEW_CHANGE",
	4:  "CHECKPOINT",
	6:  "HEARTBEAT",
	7:  "CLIENT_REQUEST",
	10: "NEW_VIEW",
}

// networkMessageTypeName returns the human readable name of a PBFT message type.
func networkMessageTypeName(msgType int32) string {
	if name, ok := networkMessageTypeNames[msgType]; ok {
		return name
	}
	return fmt.Sprintf("UNKNOWN(%d)", msgType)
}

// HandleNetworkMessage processes incoming PBFT messages from the network layer.
// The data must be a signed ValidatorMessage envelope; the signature is
// verified before anything is dispatched, and the delivering transport peer
// is recorded on vote messages so the vote can be bound to the peer that
// carried it.
func (n *PBFTNode) HandleNetworkMessage(msgType pb.ValidatorMessage_Type, data []byte, sender peer.ID) error {
	// Map message type to name for logging
	msgTypeName := networkMessageTypeName(int32(msgType))

	fmt.Printf("PBFT: Node %s HandleNetworkMessage called with type %s (payload size: %d bytes)\n",
		n.nodeID, msgTypeName, len(data))

	// Authenticate the envelope before dispatching anything.
	verified, err := VerifyMessage(data)
	if err != nil {
		return fmt.Errorf("PBFT: Node %s rejecting %s message from peer %s: %w", n.nodeID, msgTypeName, sender, err)
	}
	if verified.Type != msgType {
		return fmt.Errorf("message type mismatch: envelope says %v, dispatch says %v", verified.Type, msgType)
	}
	payload := verified.Payload

	// Message types that are not consumed by the consensus loop are handled
	// directly by their dedicated handlers.
	switch msgType {
	case pb.ValidatorMessage_VIEW_CHANGE:
		viewChangeMsg, err := DeserializeViewChange(payload)
		if err != nil {
			return fmt.Errorf("failed to deserialize view change: %w", err)
		}
		if viewChangeMsg.NodeID != verified.SenderId {
			return fmt.Errorf("VIEW_CHANGE claims %s but was signed by %s", viewChangeMsg.NodeID, verified.SenderId)
		}
		if err := n.checkVoteSender(verified.SenderId, sender); err != nil {
			return fmt.Errorf("rejecting VIEW_CHANGE from peer %s: %w", sender, err)
		}
		return n.HandleViewChange(viewChangeMsg)
	case pb.ValidatorMessage_NEW_VIEW:
		newViewMsg, err := DeserializeNewView(payload)
		if err != nil {
			return fmt.Errorf("failed to deserialize new view: %w", err)
		}
		if newViewMsg.NodeID != verified.SenderId {
			return fmt.Errorf("NEW_VIEW claims %s but was signed by %s", newViewMsg.NodeID, verified.SenderId)
		}
		if err := n.checkVoteSender(verified.SenderId, sender); err != nil {
			return fmt.Errorf("rejecting NEW_VIEW from peer %s: %w", sender, err)
		}
		return n.HandleNewView(newViewMsg)
	case pb.ValidatorMessage_CHECKPOINT:
		ckpt, err := DeserializeCheckpoint(payload)
		if err != nil {
			return fmt.Errorf("failed to deserialize checkpoint: %w", err)
		}
		if ckpt.NodeID != verified.SenderId {
			return fmt.Errorf("CHECKPOINT claims %s but was signed by %s", ckpt.NodeID, verified.SenderId)
		}
		if err := n.checkVoteSender(verified.SenderId, sender); err != nil {
			return fmt.Errorf("rejecting CHECKPOINT from peer %s: %w", sender, err)
		}
		return n.HandleCheckpoint(ckpt)
	case pb.ValidatorMessage_HEARTBEAT:
		fmt.Printf("PBFT: Node %s received HEARTBEAT (payload size: %d bytes)\n", n.nodeID, len(payload))
		return nil
	case pb.ValidatorMessage_CLIENT_REQUEST:
		return n.handleClientRequest(payload, verified.SenderId, sender)
	}

	// Deserialize the message types that are queued for the consensus loop.
	msg, err := n.deserializeQueuedMessage(int32(msgType), payload)
	if err != nil {
		return err
	}
	if msg == nil {
		return fmt.Errorf("unsupported PBFT message type: %v", msgType)
	}

	// Bind the vote to the authenticated transport peer that delivered it.
	// The proposer's claimed node ID travels alongside for the primary check.
	// The binding is enforced here at ingress (so the sender learns of a
	// rejection immediately) and again when the vote is counted, since the
	// mapping may have changed while the message waited in the queue.
	switch m := msg.(type) {
	case *PrePrepareMsg:
		m.SenderPeer = sender
		m.SenderID = verified.SenderId
		if err := n.checkVoteSender(m.SenderID, sender); err != nil {
			return err
		}
	case *PrepareMsg:
		m.SenderPeer = sender
		if m.NodeID != verified.SenderId {
			return fmt.Errorf("PREPARE claims voter %s but was signed by %s", m.NodeID, verified.SenderId)
		}
		if err := n.checkVoteSender(m.NodeID, sender); err != nil {
			return err
		}
	case *CommitMsg:
		m.SenderPeer = sender
		if m.NodeID != verified.SenderId {
			return fmt.Errorf("COMMIT claims voter %s but was signed by %s", m.NodeID, verified.SenderId)
		}
		if err := n.checkVoteSender(m.NodeID, sender); err != nil {
			return err
		}
	}

	// Inject into message queue
	select {
	case n.messageQueue <- msg:
		fmt.Printf("PBFT: Node %s successfully queued %s message for processing\n", n.nodeID, msgTypeName)
		return nil
	case <-n.ctx.Done():
		return n.ctx.Err()
	default:
		fmt.Printf("PBFT: Node %s message queue FULL, dropping %s message!\n", n.nodeID, msgTypeName)
		return fmt.Errorf("message queue full, dropping message")
	}
}

// deserializeQueuedMessage deserializes the message types that are handed to
// the consensus loop. It returns a nil message for unsupported types.
func (n *PBFTNode) deserializeQueuedMessage(msgType int32, payload []byte) (ConsensusMessage, error) {
	switch msgType {
	case 0: // PRE_PREPARE
		prePrepare, err := DeserializePrePrepare(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to deserialize pre-prepare: %w", err)
		}
		fmt.Printf("PBFT: Node %s deserialized PRE_PREPARE for seq %d, view %d\n",
			n.nodeID, prePrepare.Sequence, prePrepare.View)
		return prePrepare, nil
	case 1: // PREPARE
		prepare, err := DeserializePrepare(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to deserialize prepare: %w", err)
		}
		fmt.Printf("PBFT: Node %s deserialized PREPARE from %s for seq %d, view %d\n",
			n.nodeID, prepare.NodeID, prepare.Sequence, prepare.View)
		return prepare, nil
	case 2: // COMMIT
		commit, err := DeserializeCommit(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to deserialize commit: %w", err)
		}
		fmt.Printf("PBFT: Node %s deserialized COMMIT from %s for seq %d, view %d\n",
			n.nodeID, commit.NodeID, commit.Sequence, commit.View)
		return commit, nil
	default:
		return nil, nil
	}
}

// handleClientRequest handles a client request forwarded by a non-primary node.
// The request's originating node ID must match the authenticated envelope
// sender, so a forwarder cannot attribute an operation to another node.
func (n *PBFTNode) handleClientRequest(payload []byte, senderNodeID string, senderPeer peer.ID) error {
	req, err := DeserializeRequest(payload)
	if err != nil {
		return fmt.Errorf("failed to deserialize client request: %w", err)
	}

	if req.NodeID == "" {
		req.NodeID = senderNodeID
	}
	if req.NodeID != senderNodeID {
		return fmt.Errorf("client request claims originator %s but was signed by %s", req.NodeID, senderNodeID)
	}
	if err := n.checkVoteSender(senderNodeID, senderPeer); err != nil {
		return fmt.Errorf("rejecting CLIENT_REQUEST from peer %s: %w", senderPeer, err)
	}

	if !n.IsPrimary() {
		// Non-primary: track the request so the view timer can trigger a
		// view change if the primary never starts consensus (dead primary).
		fmt.Printf("PBFT: Non-primary %s received CLIENT_REQUEST for ticket %s, tracking for view change\n",
			n.nodeID, req.TicketID)
		n.NotifyPendingRequest()
		return nil
	}

	fmt.Printf("PBFT: Primary %s received forwarded client request for ticket %s\n", n.nodeID, req.TicketID)

	// Propose the request through consensus
	return n.ProposeRequest(req)
}

// Close shuts down the PBFT node
func (n *PBFTNode) Close() error {
	n.cancel()
	return nil
}

// Helper functions

// computeDigest computes the digest of a request. Every field is covered —
// including the ticket data and originating node ID — so replicas cannot agree
// on a digest while executing different requests. Fields are length-prefixed
// to keep the encoding unambiguous.
func (n *PBFTNode) computeDigest(req *Request) string {
	h := sha256.New()

	var lenBuf [4]byte
	for _, field := range []string{req.RequestID, req.TicketID, req.Operation, req.NodeID} {
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(field)))
		h.Write(lenBuf[:])
		h.Write([]byte(field))
	}

	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(req.Timestamp))
	h.Write(tsBuf[:])

	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(req.Data)))
	h.Write(lenBuf[:])
	h.Write(req.Data)

	return hex.EncodeToString(h.Sum(nil))
}
