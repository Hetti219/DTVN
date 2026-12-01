package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/internal/metrics"
	"github.com/Hetti219/DTVN/pkg/api"
	"github.com/Hetti219/DTVN/pkg/consensus"
	"github.com/Hetti219/DTVN/pkg/gossip"
	"github.com/Hetti219/DTVN/pkg/network"
	"github.com/Hetti219/DTVN/pkg/state"
	"github.com/Hetti219/DTVN/pkg/storage"
	pb "github.com/Hetti219/DTVN/proto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/multiformats/go-multiaddr"
	"google.golang.org/protobuf/proto"
)

// Build metadata injected via -ldflags by GoReleaser.
var (
	Version = "dev"
	Commit  = "none"
	Date    = "unknown"
	BuiltBy = "unknown"
)

// VersionString returns the build version information.
func VersionString() string {
	return fmt.Sprintf("%s (commit %s, built %s by %s)", Version, Commit, Date, BuiltBy)
}

// jsonKeyNodeID is the JSON field name carrying the reporting node's id.
const jsonKeyNodeID = "node_id"

// parseByzantineBehaviours splits the comma-separated test flag.
func parseByzantineBehaviours(raw string) []string {
	if raw == "" {
		return nil
	}

	behaviours := make([]string, 0, 3)
	for _, behaviour := range strings.Split(raw, ",") {
		if trimmed := strings.TrimSpace(behaviour); trimmed != "" {
			behaviours = append(behaviours, trimmed)
		}
	}
	return behaviours
}

// protoToState maps protobuf State enum values to internal TicketState.
var protoToState = map[pb.State]state.TicketState{
	pb.State_ISSUED:    state.StateIssued,
	pb.State_PENDING:   state.StatePending,
	pb.State_VALIDATED: state.StateValidated,
	pb.State_CONSUMED:  state.StateConsumed,
	pb.State_DISPUTED:  state.StateDisputed,
}

// stateToProto maps internal TicketState values to protobuf State enum.
var stateToProto = map[state.TicketState]pb.State{
	state.StateIssued:    pb.State_ISSUED,
	state.StatePending:   pb.State_PENDING,
	state.StateValidated: pb.State_VALIDATED,
	state.StateConsumed:  pb.State_CONSUMED,
	state.StateDisputed:  pb.State_DISPUTED,
}

// ValidatorNode represents a complete validator node
type ValidatorNode struct {
	nodeID        string
	totalNodes    int
	p2pHost       *network.P2PHost
	discovery     *network.Discovery
	gossipEngine  *gossip.GossipEngine
	pbftNode      *consensus.PBFTNode
	stateMachine  *state.StateMachine
	stateNotifier *state.StateNotifier
	storage       *storage.Store
	identity      *crypto.Identity
	apiServer     *api.Server
	ctx           context.Context
	cancel        context.CancelFunc
}

// Config holds validator configuration
type Config struct {
	NodeID         string
	ListenPort     int
	APIPort        int
	DataDir        string
	BootstrapPeers []string
	IsBootstrap    bool
	IsPrimary      bool
	TotalNodes     int
	APIKey         string
	Byzantine      []string
	Debug          bool
	EnableCORS     bool
}

func main() {
	// Parse command line flags
	nodeID := flag.String("id", "node0", "Node identifier")
	listenPort := flag.Int("port", 4001, "P2P listen port")
	apiPort := flag.Int("api-port", 8080, "API server port")
	dataDir := flag.String("data-dir", "./data", "Data directory")
	bootstrapPeers := flag.String("bootstrap", "", "Comma-separated list of bootstrap peers")
	isBootstrap := flag.Bool("bootstrap-node", false, "Run as bootstrap node")
	isPrimary := flag.Bool("primary", false, "Run as primary (leader) node")
	totalNodes := flag.Int("total-nodes", 4, "Total number of validator nodes")
	apiKey := flag.String("api-key", "", "API key for authentication (or set DTVN_API_KEY env var)")
	byzantine := flag.String("byzantine", "", "Comma-separated Byzantine behaviours for testing (equivocate,invalid-digest,fork)")
	debug := flag.Bool("debug", false, "Enable test-only debug API endpoints")
	enableCORS := flag.Bool("enable-cors", false, "Allow cross-origin requests to the API (wildcard origin)")
	showVersion := flag.Bool("version", false, "Print version information and exit")
	flag.Parse()

	if *showVersion {
		fmt.Println(VersionString())
		return
	}

	// Fall back to environment variable for API key
	if *apiKey == "" {
		*apiKey = os.Getenv("DTVN_API_KEY")
	}

	// Create configuration
	cfg := &Config{
		NodeID:      *nodeID,
		ListenPort:  *listenPort,
		APIPort:     *apiPort,
		DataDir:     *dataDir,
		IsBootstrap: *isBootstrap,
		IsPrimary:   *isPrimary,
		TotalNodes:  *totalNodes,
		APIKey:      *apiKey,
		Byzantine:   parseByzantineBehaviours(*byzantine),
		Debug:       *debug,
		EnableCORS:  *enableCORS,
	}

	// Parse bootstrap peers (comma-separated)
	if *bootstrapPeers != "" {
		// Split by comma to allow multiple bootstrap peers
		peers := strings.Split(*bootstrapPeers, ",")
		for _, p := range peers {
			trimmed := strings.TrimSpace(p)
			if trimmed != "" {
				cfg.BootstrapPeers = append(cfg.BootstrapPeers, trimmed)
			}
		}
	}

	// Create and start validator node
	node, err := NewValidatorNode(cfg)
	if err != nil {
		fmt.Printf("Failed to create validator node: %v\n", err)
		os.Exit(1)
	}

	if err := node.Start(); err != nil {
		fmt.Printf("Failed to start validator node: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("✅ Validator node %s started successfully\n", cfg.NodeID)
	fmt.Printf("P2P listening on port %d\n", cfg.ListenPort)
	fmt.Printf("API server on port %d\n", cfg.APIPort)

	// Print full multiaddr with peer ID for bootstrapping other nodes
	fmt.Println("\n📋 Node Multiaddresses (use these for -bootstrap flag):")
	for _, addr := range node.p2pHost.Addrs() {
		fmt.Printf("   %s/p2p/%s\n", addr, node.p2pHost.ID())
	}

	// Wait for interrupt signal
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	fmt.Println("\nShutting down validator node...")
	if err := node.Stop(); err != nil {
		fmt.Printf("Error during shutdown: %v\n", err)
	}
	fmt.Println("Validator node stopped")
}

// NewValidatorNode creates a new validator node
func NewValidatorNode(cfg *Config) (*ValidatorNode, error) {
	ctx, cancel := context.WithCancel(context.Background())

	// Create data directory if it doesn't exist
	if err := os.MkdirAll(cfg.DataDir, 0o750); err != nil {
		cancel()
		return nil, fmt.Errorf("failed to create data directory: %w", err)
	}

	// Initialize storage
	store, err := storage.NewStore(&storage.Config{
		Path:    fmt.Sprintf("%s/%s.db", cfg.DataDir, cfg.NodeID),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to initialize storage: %w", err)
	}

	// Load (or create) the per-node consensus signing identity. Unlike the
	// libp2p host key, this key is random per node and never derived from the
	// shared cluster seed, so no node can forge another node's votes.
	identity, err := crypto.LoadOrCreateIdentity(cfg.DataDir)
	if err != nil {
		cancel()
		return nil, fmt.Errorf("failed to load consensus identity: %w", err)
	}
	identity.NodeID = cfg.NodeID

	// Initialize P2P host with deterministic key based on node ID
	p2pHost, err := network.NewP2PHost(ctx, &network.Config{
		ListenPort:    cfg.ListenPort,
		BootstrapMode: cfg.IsBootstrap,
		DataDir:       cfg.DataDir,
		NodeID:        cfg.NodeID, // Enable deterministic peer ID
	})
	if err != nil {
		_ = store.Close()
		cancel()
		return nil, fmt.Errorf("failed to initialize P2P host: %w", err)
	}

	// Parse bootstrap peers
	var bootstrapPeers []peer.AddrInfo
	for _, peerAddr := range cfg.BootstrapPeers {
		if peerAddr == "" {
			continue
		}
		addr, err := multiaddr.NewMultiaddr(peerAddr)
		if err != nil {
			fmt.Printf("❌ Invalid bootstrap peer address %s: %v\n", peerAddr, err)
			continue
		}

		// Try to parse as full p2p multiaddr with peer ID
		peerInfo, err := peer.AddrInfoFromP2pAddr(addr)
		if err != nil {
			// If it fails, the address might be missing the peer ID component
			// Try to extract transport protocols and use peer discovery instead
			fmt.Printf("⚠️  Bootstrap address %s is missing peer ID component\n", peerAddr)
			fmt.Printf("    Attempting to connect using transport address only...\n")

			// Create a temporary AddrInfo with just the multiaddr, no peer ID
			// We'll discover the peer ID when we connect
			bootstrapPeers = append(bootstrapPeers, peer.AddrInfo{
				ID:    "", // Empty peer ID - will be resolved on connection
				Addrs: []multiaddr.Multiaddr{addr},
			})
			continue
		}

		fmt.Printf("✅ Parsed bootstrap peer: %s at %v\n", peerInfo.ID, peerInfo.Addrs)
		bootstrapPeers = append(bootstrapPeers, *peerInfo)
	}

	// Initialize discovery
	discovery, err := network.NewDiscovery(ctx, p2pHost.Host(), &network.DiscoveryConfig{
		BootstrapPeers: bootstrapPeers,
		IsBootstrap:    cfg.IsBootstrap,
	})
	if err != nil {
		_ = p2pHost.Close()
		_ = store.Close()
		cancel()
		return nil, fmt.Errorf("failed to initialize discovery: %w", err)
	}

	// Initialize gossip engine
	gossipEngine, err := gossip.NewGossipEngine(ctx, &gossip.Config{
		NodeID: cfg.NodeID,
		Fanout: 0, // Auto-calculate
	}, p2pHost)
	if err != nil {
		if cerr := discovery.Close(); cerr != nil {
			fmt.Printf("Validator: failed to close discovery: %v\n", cerr)
		}
		_ = p2pHost.Close()
		_ = store.Close()
		cancel()
		return nil, fmt.Errorf("failed to initialize gossip engine: %w", err)
	}

	// Initialize state machine and notifier
	stateMachine := state.NewStateMachine(cfg.NodeID)
	stateNotifier := state.NewStateNotifier()

	// Initialize PBFT consensus. The persisted identity signs every outbound
	// consensus message; it is never derived from the shared cluster seed.
	pbftNode, err := consensus.NewPBFTNode(ctx, &consensus.Config{
		NodeID:      cfg.NodeID,
		TotalNodes:  cfg.TotalNodes,
		IsPrimary:   cfg.IsPrimary,
		ViewTimeout: 15 * time.Second,
		Identity:    identity,
		Byzantine:   cfg.Byzantine,
	}, p2pHost)
	if err != nil {
		if cerr := discovery.Close(); cerr != nil {
			fmt.Printf("Validator: failed to close discovery: %v\n", cerr)
		}
		_ = p2pHost.Close()
		_ = store.Close()
		cancel()
		return nil, fmt.Errorf("failed to initialize PBFT: %w", err)
	}

	// Bind each cluster node ID to the deterministic transport peer it uses.
	// PBFT only counts votes delivered over the peer bound to the claimed node
	// ID, so a Byzantine node cannot vote on another node's behalf.
	for i := 0; i < cfg.TotalNodes; i++ {
		nodeID := fmt.Sprintf("node%d", i)
		peerID, err := network.DeterministicPeerID(nodeID)
		if err != nil {
			if cerr := discovery.Close(); cerr != nil {
				fmt.Printf("Validator: failed to close discovery: %v\n", cerr)
			}
			_ = p2pHost.Close()
			_ = store.Close()
			cancel()
			return nil, fmt.Errorf("failed to derive transport peer for %s: %w", nodeID, err)
		}
		pbftNode.BindNodePeer(nodeID, peerID)
	}

	// Checkpoint digests must commit to the application state, not the
	// sequence number. Encode the ticket set deterministically.
	pbftNode.SetStateProvider(func() ([]byte, error) {
		tickets := stateMachine.GetAllTickets()
		sort.Slice(tickets, func(i, j int) bool { return tickets[i].ID < tickets[j].ID })

		var buf bytes.Buffer
		for _, t := range tickets {
			fmt.Fprintf(&buf, "%s:%s\n", t.ID, t.State)
		}
		return buf.Bytes(), nil
	})

	// Register state notifier so waiters get event-driven notifications
	stateMachine.RegisterHandler(func(ticket *state.Ticket, oldState, newState state.TicketState) error {
		stateNotifier.Notify(ticket.ID, newState)
		return nil
	})

	node := &ValidatorNode{
		nodeID:        cfg.NodeID,
		totalNodes:    cfg.TotalNodes,
		p2pHost:       p2pHost,
		discovery:     discovery,
		gossipEngine:  gossipEngine,
		pbftNode:      pbftNode,
		stateMachine:  stateMachine,
		stateNotifier: stateNotifier,
		storage:       store,
		identity:      identity,
		ctx:           ctx,
		cancel:        cancel,
	}

	// Register the Prometheus collectors before the API can be scraped.
	metrics.RegisterMetrics()

	// Initialize API server
	apiServer, err := api.NewServer(ctx, &api.Config{
		Address:    "0.0.0.0",
		Port:       cfg.APIPort,
		EnableCORS: cfg.EnableCORS,
		APIKey:     cfg.APIKey,
		Debug:      cfg.Debug,
	}, node)
	if err != nil {
		if serr := node.Stop(); serr != nil {
			fmt.Printf("Validator: failed to stop node after API server init failure: %v\n", serr)
		}
		return nil, fmt.Errorf("failed to initialize API server: %w", err)
	}
	node.apiServer = apiServer

	// Set up handlers
	node.setupHandlers()

	// Set up peer connection callback for state synchronization
	node.setupPeerCallbacks()

	return node, nil
}

// Start starts all node components
func (n *ValidatorNode) Start() error {
	// Start discovery
	if err := n.discovery.Start(); err != nil {
		return fmt.Errorf("failed to start discovery: %w", err)
	}

	// Wait for initial peer connections (if multi-node setup)
	expectedPeers := n.totalNodes - 1 // All nodes except self
	if expectedPeers > 0 {
		fmt.Printf("\n⏳ Waiting for peer connections (expected %d peers)...\n", expectedPeers)

		// Wait up to 15 seconds, checking every second
		maxWaitTime := 15 * time.Second
		checkInterval := 1 * time.Second
		startTime := time.Now()

		for time.Since(startTime) < maxWaitTime {
			connectedPeers := n.p2pHost.GetPeerCount()

			if connectedPeers >= expectedPeers {
				fmt.Printf("✅ All peers connected (%d/%d) - ready to accept requests\n\n", connectedPeers, expectedPeers)
				break
			}

			// Log progress every 3 seconds
			elapsed := time.Since(startTime)
			if int(elapsed.Seconds())%3 == 0 && elapsed > 0 {
				fmt.Printf("   Connected to %d/%d peers (waiting %ds)...\n", connectedPeers, expectedPeers, int(elapsed.Seconds()))
			}

			time.Sleep(checkInterval)
		}

		// Final check
		finalPeerCount := n.p2pHost.GetPeerCount()
		if finalPeerCount == 0 {
			fmt.Printf("⚠️  WARNING: No peers connected after %ds!\n", int(maxWaitTime.Seconds()))
			fmt.Printf("⚠️  Node will start but consensus may fail until peers connect.\n")
			fmt.Printf("⚠️  Check:\n")
			fmt.Printf("     1. Other nodes are running\n")
			fmt.Printf("     2. Bootstrap address is correct (must include peer ID)\n")
			fmt.Printf("     3. Network connectivity between nodes\n\n")
		} else if finalPeerCount < expectedPeers {
			fmt.Printf("⚠️  WARNING: Only %d/%d peers connected after %ds\n", finalPeerCount, expectedPeers, int(maxWaitTime.Seconds()))
			fmt.Printf("⚠️  Continuing startup, but consensus requires at least %d nodes for quorum\n\n", 2*((expectedPeers+1)/3)+1)
		}
	} else {
		fmt.Printf("✅ Single-node mode - no peers expected\n\n")
	}

	// Load persisted tickets into state machine before starting network components
	n.loadTicketsFromStore()

	// Start gossip engine
	n.gossipEngine.Start()

	// Start PBFT
	n.pbftNode.Start()

	// Start API server
	if err := n.apiServer.Start(); err != nil {
		return fmt.Errorf("failed to start API server: %w", err)
	}

	// Start periodic anti-entropy mechanism for state synchronization
	go n.runAntiEntropy()

	// Immediately request state sync from a peer on startup to recover any state missed during downtime (e.g., after partition recovery)
	go func() {
		time.Sleep(1 * time.Second) // Brief delay to let connections settle
		n.performAntiEntropySync()
	}()

	return nil
}

// Stop stops all node components
func (n *ValidatorNode) Stop() error {
	n.cancel()

	// Stop API server
	if n.apiServer != nil {
		if err := n.apiServer.Close(); err != nil {
			fmt.Printf("Validator: failed to close API server: %v\n", err)
		}
	}

	// Stop PBFT
	if n.pbftNode != nil {
		_ = n.pbftNode.Close()
	}

	// Stop gossip engine
	if n.gossipEngine != nil {
		_ = n.gossipEngine.Close()
	}

	// Stop discovery
	if n.discovery != nil {
		if err := n.discovery.Close(); err != nil {
			fmt.Printf("Validator: failed to close discovery: %v\n", err)
		}
	}

	// Close P2P host
	if n.p2pHost != nil {
		_ = n.p2pHost.Close()
	}

	// Close storage
	if n.storage != nil {
		_ = n.storage.Close()
	}

	return nil
}

// runAntiEntropy runs periodic state synchronization with random peers
func (n *ValidatorNode) runAntiEntropy() {
	// Anti-entropy interval: sync with a random peer every 5 seconds
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	fmt.Printf("AntiEntropy: Started periodic state synchronization (interval: 5s)\n")

	for {
		select {
		case <-n.ctx.Done():
			fmt.Printf("AntiEntropy: Stopping periodic state synchronization\n")
			return
		case <-ticker.C:
			n.performAntiEntropySync()
		}
	}
}

// performAntiEntropySync performs a single anti-entropy synchronization round
func (n *ValidatorNode) performAntiEntropySync() {
	// Get connected peers
	peers := n.p2pHost.GetConnectedPeers()
	if len(peers) == 0 {
		return // No peers to sync with
	}

	// Pick a random peer for anti-entropy exchange
	selectedPeer := peers[rand.Intn(len(peers))] // #nosec G404 -- non-cryptographic random used for peer selection

	// Request state sync from the selected peer
	n.requestStateSync(selectedPeer.ID)
}

// setupHandlers sets up event handlers
func (n *ValidatorNode) setupHandlers() {
	// Create message router
	router := network.NewMessageRouter()

	// Register PBFT handler - routes network messages to consensus layer.
	// Votes are signature-verified at the router and bound to the
	// authenticated transport peer inside the consensus node.
	router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, data []byte, sender peer.ID) error {
		return n.pbftNode.HandleNetworkMessage(msgType, data, sender)
	})

	// Register state handler - enables state synchronization via gossip
	router.RegisterStateHandler(n.handleStateUpdate)

	// Gossip envelopes are relayed by peers, so the outer wrapper is unsigned;
	// the signed application payload inside is verified before use.
	router.RegisterGossipHandler(func(payload []byte, sender peer.ID) error {
		return n.gossipEngine.ReceivePayload(payload, sender)
	})

	// Set router on P2P host
	n.p2pHost.SetRouter(router)

	// Register state publisher - publishes updates via gossip
	n.stateMachine.RegisterPublisher(n.publishStateUpdate)

	// Register consensus handler
	n.pbftNode.RegisterHandler(n.handleConsensusRequest)

	// Register state replicator for reliable state propagation after consensus commits
	n.pbftNode.RegisterStateReplicator(n.replicateState)

	// Register state machine handler
	n.stateMachine.RegisterHandler(n.persistStateChange)

	// Register gossip handler. Gossip relays the application payload verbatim,
	// so the signed envelope inside is verified before the update is applied.
	n.gossipEngine.RegisterHandler(func(msg *gossip.Message) error {
		verified, err := consensus.VerifyMessage(msg.Payload)
		if err != nil {
			return fmt.Errorf("gossip: invalid payload signature: %w", err)
		}
		if verified.Type != pb.ValidatorMessage_STATE_UPDATE {
			return fmt.Errorf("gossip: unsupported payload type %v", verified.Type)
		}

		update := &pb.StateUpdate{}
		if err := proto.Unmarshal(verified.Payload, update); err != nil {
			return fmt.Errorf("gossip: failed to unmarshal state update: %w", err)
		}

		return n.handleStateUpdate(update)
	})

	// Register peer discovery callback
	n.discovery.OnPeerFound(func(peerInfo peer.AddrInfo) {
		fmt.Printf("Discovered new peer: %s\n", peerInfo.ID)
	})

	// Register handler for state synchronization messages. The token is bound
	// to the authenticated transport peer, so a peer cannot answer as another
	// node and inject state under its identity.
	router.RegisterStateSyncHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
		switch msgType {
		case pb.ValidatorMessage_STATE_SYNC_REQUEST:
			return n.handleStateSyncRequest(payload, sender)
		case pb.ValidatorMessage_STATE_SYNC_RESPONSE:
			return n.handleStateSyncResponse(payload, sender)
		default:
			return fmt.Errorf("unknown state sync message type: %v", msgType)
		}
	})
}

// handleStateUpdate merges a state update received from a peer into the local
// state machine and persists the merged tickets.
func (n *ValidatorNode) handleStateUpdate(update *pb.StateUpdate) error {
	// Convert protobuf tickets to state.Ticket format
	tickets := make([]*state.Ticket, len(update.Tickets))
	for i, ts := range update.Tickets {
		ticketState := protoToState[ts.State]

		// Convert vector clock
		vc := state.NewVectorClock(n.nodeID)
		if ts.VectorClock != nil {
			for k, v := range ts.VectorClock.Clocks {
				vc.Update(k, v)
			}
		}

		tickets[i] = &state.Ticket{
			ID:          ts.TicketId,
			State:       ticketState,
			ValidatorID: ts.ValidatorId,
			Timestamp:   ts.LastUpdated,
			VectorClock: vc,
			Data:        ts.Metadata, // Use metadata field for data
			Metadata:    make(map[string]string),
		}
	}

	// Merge state from remote node (FIXES unused MergeState)
	if err := n.stateMachine.MergeState(tickets); err != nil {
		return err
	}
	// Persist merged tickets to BoltDB so state survives restarts
	for _, t := range tickets {
		n.persistTicket(t.ID)
	}
	return nil
}

// publishStateUpdate publishes a local state change to the gossip network.
func (n *ValidatorNode) publishStateUpdate(ticketID string, ticketState state.TicketState, validatorID string, timestamp int64) error {
	// Convert internal state to protobuf
	protoState := stateToProto[ticketState]

	// Create state update message
	update := &pb.StateUpdate{
		Tickets: []*pb.TicketState{{
			TicketId:    ticketID,
			State:       protoState,
			ValidatorId: validatorID,
			LastUpdated: timestamp,
		}},
		NodeId: n.nodeID,
	}

	// Serialize state update
	payload, err := proto.Marshal(update)
	if err != nil {
		return fmt.Errorf("failed to marshal state update: %w", err)
	}

	// Wrap in a signed ValidatorMessage envelope
	data, err := consensus.SignMessage(n.identity, pb.ValidatorMessage_STATE_UPDATE, payload, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("failed to sign state update: %w", err)
	}

	// Publish via gossip
	return n.gossipEngine.Publish(data)
}

// handleConsensusRequest applies a committed consensus request to the local
// state machine.
func (n *ValidatorNode) handleConsensusRequest(req *consensus.Request) error {
	// Use the originating node's ID from the request so all nodes store the same ValidatorID after consensus commits.
	validatorID := req.NodeID
	if validatorID == "" {
		validatorID = n.nodeID // fallback for older requests without NodeID
	}
	var err error
	switch req.Operation {
	case "VALIDATE":
		err = n.stateMachine.ValidateTicket(req.TicketID, validatorID, req.Data)
		if err == nil {
			metrics.TicketsValidated.Inc()
		}
	case "CONSUME":
		err = n.stateMachine.ConsumeTicket(req.TicketID, validatorID)
		if err == nil {
			metrics.TicketsConsumed.Inc()
		}
	case "DISPUTE":
		err = n.stateMachine.DisputeTicket(req.TicketID, validatorID)
		if err == nil {
			metrics.TicketsDisputed.Inc()
		}
	}
	if err != nil {
		// Idempotent errors (ticket already in target state) are non-fatal:
		// they occur during log replay or concurrent consensus rounds.
		if strings.Contains(err.Error(), "already validated") ||
			strings.Contains(err.Error(), "already consumed") ||
			strings.Contains(err.Error(), "already disputed") {
			fmt.Printf("Consensus handler: idempotent op %s for ticket %s (skipping): %v\n",
				req.Operation, req.TicketID, err)
		} else {
			return err
		}
	}
	// Persist ticket to BoltDB so state survives node restarts
	n.persistTicket(req.TicketID)
	return nil
}

// replicateState broadcasts a committed state change to all peers so the
// replication is reliable rather than probabilistic.
func (n *ValidatorNode) replicateState(req *consensus.Request) error {
	// Get the ticket state that was just committed
	ticket, err := n.stateMachine.GetTicket(req.TicketID)
	if err != nil {
		return fmt.Errorf("failed to get committed ticket state: %w", err)
	}

	// Convert to protobuf state (default to PENDING for unmapped states)
	protoState, ok := stateToProto[ticket.State]
	if !ok {
		protoState = pb.State_PENDING
	}

	// Convert vector clock to protobuf format for proper causality ordering on receiving nodes (ensures MergeState can correctly compare versions)
	var protoVC *pb.VectorClock
	if ticket.VectorClock != nil {
		protoVC = &pb.VectorClock{
			Clocks: ticket.VectorClock.GetAll(),
		}
	}

	// Create state update message with consensus confirmation.
	update := &pb.StateUpdate{
		Tickets: []*pb.TicketState{{
			TicketId:    ticket.ID,
			State:       protoState,
			ValidatorId: ticket.ValidatorID,
			LastUpdated: ticket.Timestamp,
			VectorClock: protoVC,
			Metadata:    ticket.Data,
		}},
		NodeId: n.nodeID,
	}

	// Serialize state update
	payload, err := proto.Marshal(update)
	if err != nil {
		return fmt.Errorf("failed to marshal state update: %w", err)
	}

	// Wrap in a signed ValidatorMessage envelope with STATE_UPDATE type
	data, err := consensus.SignMessage(n.identity, pb.ValidatorMessage_STATE_UPDATE, payload, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("failed to sign state update: %w", err)
	}

	// Broadcast directly to ALL peers (reliable delivery, not probabilistic gossip)
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()

	if err := n.p2pHost.Broadcast(ctx, data); err != nil {
		return fmt.Errorf("failed to broadcast state update: %w", err)
	}

	return nil
}

// persistStateChange stores a state change in BoltDB.
func (n *ValidatorNode) persistStateChange(ticket *state.Ticket, oldState, newState state.TicketState) error {
	// Persist to storage
	record := &storage.TicketRecord{
		ID:          ticket.ID,
		State:       string(ticket.State),
		Data:        ticket.Data,
		ValidatorID: ticket.ValidatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: ticket.VectorClock.GetAll(),
		Metadata:    ticket.Metadata,
	}
	return n.storage.SaveTicket(record)
}

// setupPeerCallbacks sets up callbacks for peer connection events
func (n *ValidatorNode) setupPeerCallbacks() {
	// Set up callback for when peers successfully connect
	n.discovery.OnPeerFound(func(peerInfo peer.AddrInfo) {
		// Check if peer is actually connected
		if n.p2pHost.Host().Network().Connectedness(peerInfo.ID) == 1 {
			fmt.Printf("✅ Peer connected: %s - requesting state synchronization\n", peerInfo.ID)
			go n.requestStateSync(peerInfo.ID)
		}
	})
}

// requestStateSync requests state synchronization from a newly connected peer
func (n *ValidatorNode) requestStateSync(peerID peer.ID) {
	// Get current sequence number from PBFT
	currentSeq := n.pbftNode.GetSequence()

	fmt.Printf("StateSync: Requesting state from peer %s (current seq: %d)\n", peerID, currentSeq)

	// Create state sync request.
	request := &pb.StateSyncRequest{
		RequesterId:  n.p2pHost.ID().String(),
		LastSequence: currentSeq,
		Timestamp:    time.Now().Unix(),
	}

	// Serialize request
	payload, err := proto.Marshal(request)
	if err != nil {
		fmt.Printf("StateSync: Failed to marshal state sync request: %v\n", err)
		return
	}

	// Wrap in a signed ValidatorMessage envelope
	data, err := consensus.SignMessage(n.identity, pb.ValidatorMessage_STATE_SYNC_REQUEST, payload, time.Now().Unix())
	if err != nil {
		fmt.Printf("StateSync: Failed to sign ValidatorMessage: %v\n", err)
		return
	}

	// Send to specific peer
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()

	if err := n.p2pHost.SendTo(ctx, peerID.String(), data); err != nil {
		fmt.Printf("StateSync: Failed to send state sync request to %s: %v\n", peerID, err)
	} else {
		fmt.Printf("StateSync: Sent state sync request to %s\n", peerID)
	}
}

// handleStateSyncRequest handles incoming state sync requests from peers.
// The request must name the transport peer that delivered it as the requester.
func (n *ValidatorNode) handleStateSyncRequest(payload []byte, sender peer.ID) error {
	var request pb.StateSyncRequest
	if err := proto.Unmarshal(payload, &request); err != nil {
		return fmt.Errorf("failed to unmarshal state sync request: %w", err)
	}
	if request.RequesterId != sender.String() {
		return fmt.Errorf("state sync request claims requester %s but arrived from peer %s", request.RequesterId, sender)
	}

	fmt.Printf("StateSync: Received state sync request from %s (their seq: %d)\n",
		request.RequesterId, request.LastSequence)

	// Get current PBFT state
	currentSeq := n.pbftNode.GetSequence()
	currentView := n.pbftNode.GetView()

	// Get validated tickets from state machine
	validatedTickets := n.stateMachine.GetAllTickets()

	// Convert tickets to protobuf format
	pbTickets := make([]*pb.TicketState, 0, len(validatedTickets))
	consensusLog := make([]string, 0)

	for _, ticket := range validatedTickets {
		// Skip non-consensus states up front to avoid unnecessary map lookup
		if ticket.State == state.StateIssued || ticket.State == state.StatePending {
			continue
		}
		protoState, ok := stateToProto[ticket.State]
		if !ok {
			continue
		}
		if ticket.State == state.StateValidated {
			consensusLog = append(consensusLog, ticket.ID)
		}

		var protoVC *pb.VectorClock
		if ticket.VectorClock != nil {
			protoVC = &pb.VectorClock{Clocks: ticket.VectorClock.GetAll()}
		}

		pbTickets = append(pbTickets, &pb.TicketState{
			TicketId:    ticket.ID,
			State:       protoState,
			ValidatorId: ticket.ValidatorID,
			LastUpdated: ticket.Timestamp,
			VectorClock: protoVC,
			Metadata:    ticket.Data,
		})
	}

	// Create response
	response := &pb.StateSyncResponse{
		ResponderId:      n.nodeID,
		CurrentSequence:  currentSeq,
		CurrentView:      currentView,
		ValidatedTickets: pbTickets,
		ConsensusLog:     consensusLog,
		Timestamp:        time.Now().Unix(),
	}

	// Serialize response
	responsePayload, err := proto.Marshal(response)
	if err != nil {
		return fmt.Errorf("failed to marshal state sync response: %w", err)
	}

	// Wrap in a signed ValidatorMessage envelope
	data, err := consensus.SignMessage(n.identity, pb.ValidatorMessage_STATE_SYNC_RESPONSE, responsePayload, time.Now().Unix())
	if err != nil {
		return fmt.Errorf("failed to sign ValidatorMessage: %w", err)
	}

	// Send response back to requester
	ctx, cancel := context.WithTimeout(n.ctx, 5*time.Second)
	defer cancel()

	if err := n.p2pHost.SendTo(ctx, request.RequesterId, data); err != nil {
		return fmt.Errorf("failed to send state sync response: %w", err)
	}

	fmt.Printf("StateSync: Sent state sync response to %s (%d tickets, seq: %d)\n",
		request.RequesterId, len(pbTickets), currentSeq)

	return nil
}

// handleStateSyncResponse handles incoming state sync responses from peers.
// The responder ID must belong to the transport peer that delivered the
// response, otherwise the response could inject state as another node.
func (n *ValidatorNode) handleStateSyncResponse(payload []byte, sender peer.ID) error {
	var response pb.StateSyncResponse
	if err := proto.Unmarshal(payload, &response); err != nil {
		return fmt.Errorf("failed to unmarshal state sync response: %w", err)
	}

	expectedPeer, err := network.DeterministicPeerID(response.ResponderId)
	if err != nil {
		return fmt.Errorf("state sync response has invalid responder ID %q: %w", response.ResponderId, err)
	}
	if expectedPeer != sender {
		return fmt.Errorf("state sync response claims responder %s but arrived from peer %s", response.ResponderId, sender)
	}

	fmt.Printf("StateSync: Received state sync response from %s (seq: %d, view: %d, tickets: %d)\n",
		response.ResponderId, response.CurrentSequence, response.CurrentView, len(response.ValidatedTickets))

	currentSeq := n.pbftNode.GetSequence()

	// If peer has newer state, synchronize
	switch {
	case response.CurrentSequence > currentSeq:
		fmt.Printf("StateSync: ⚠️  Peer %s has newer state (peer seq: %d, our seq: %d)\n",
			response.ResponderId, response.CurrentSequence, currentSeq)

		// Apply every state the responder reported through MergeState. The
		// transition guard rejects illegal jumps, and vector clocks decide
		// whether a terminal state is newer than what we already have.
		tickets := make([]*state.Ticket, 0, len(response.ValidatedTickets))
		for _, pbTicket := range response.ValidatedTickets {
			ticketState, ok := protoToState[pbTicket.State]
			if !ok || ticketState == state.StateIssued || ticketState == state.StatePending {
				continue
			}

			vc := state.NewVectorClock(response.ResponderId)
			if pbTicket.VectorClock != nil {
				for nodeID, clock := range pbTicket.VectorClock.Clocks {
					vc.Update(nodeID, clock)
				}
			} else {
				vc.Update(response.ResponderId, 1)
			}

			tickets = append(tickets, &state.Ticket{
				ID:          pbTicket.TicketId,
				State:       ticketState,
				Data:        pbTicket.Metadata,
				ValidatorID: pbTicket.ValidatorId,
				Timestamp:   pbTicket.LastUpdated,
				VectorClock: vc,
				Metadata:    map[string]string{"synced": "true", "synced_from": response.ResponderId},
			})
		}

		if err := n.stateMachine.MergeState(tickets); err != nil {
			return fmt.Errorf("failed to merge synced state: %w", err)
		}
		for _, ticket := range tickets {
			n.persistTicket(ticket.ID)
		}

		fmt.Printf("StateSync: ✅ Merged %d tickets from peer %s\n", len(tickets), response.ResponderId)
	case response.CurrentSequence == currentSeq:
		fmt.Printf("StateSync: ✅ State is synchronized with peer %s (seq: %d)\n",
			response.ResponderId, currentSeq)
	default:
		fmt.Printf("StateSync: ℹ️  Our state is newer than peer %s (our seq: %d, peer seq: %d)\n",
			response.ResponderId, currentSeq, response.CurrentSequence)
	}

	return nil
}

// API interface implementation (for api.ValidatorInterface)

func (n *ValidatorNode) ValidateTicket(ticketID string, data []byte) error {
	// Check if ticket is already validated (early rejection to avoid consensus overhead).
	// Single GetTicket call replaces the previous HasTicket + GetTicket double lookup.
	if ticket, err := n.stateMachine.GetTicket(ticketID); err == nil && ticket != nil && ticket.State == state.StateValidated {
		return fmt.Errorf("ticket %s already validated", ticketID)
	}

	return n.submitOperation("VALIDATE", ticketID, data)
}

// submitOperation proposes a ticket operation through PBFT. The primary
// proposes directly; every other node forwards a signed CLIENT_REQUEST.
func (n *ValidatorNode) submitOperation(operation, ticketID string, data []byte) error {
	requestID := fmt.Sprintf("%s-%d-%s", n.nodeID, time.Now().UnixNano(), ticketID)
	req := &consensus.Request{
		RequestID: requestID,
		TicketID:  ticketID,
		Operation: operation,
		Data:      data,
		Timestamp: time.Now().Unix(),
		NodeID:    n.nodeID,
	}

	if n.pbftNode.IsPrimary() {
		return n.proposeAsPrimary(requestID, ticketID, operation, req)
	}

	return n.forwardRequest(ticketID, operation, req)
}

// operationTargetState maps a consensus operation to the state the forwarding
// node waits to observe after replication.
func operationTargetState(operation string) state.TicketState {
	switch operation {
	case "CONSUME":
		return state.StateConsumed
	case "DISPUTE":
		return state.StateDisputed
	default:
		return state.StateValidated
	}
}

// proposeAsPrimary proposes an operation to consensus and waits for the
// consensus outcome.
func (n *ValidatorNode) proposeAsPrimary(requestID, ticketID, operation string, req *consensus.Request) error {
	fmt.Printf("Node %s: ✅ Received %s request for ticket %s (I am primary)\n", n.nodeID, operation, ticketID)

	if err := n.checkPrimaryPeerConnectivity(); err != nil {
		return err
	}

	// Create result channel for synchronous waiting
	resultChan := make(chan error, 1)

	// Register callback to be notified when consensus completes
	n.pbftNode.RegisterCallback(requestID, func(success bool, err error) {
		resultChan <- consensusCallbackError(success, err, ticketID)
	})

	// Propose the request (non-blocking, consensus runs asynchronously)
	if err := n.pbftNode.ProposeRequest(req); err != nil {
		// Proposal failed, no need to wait for callback
		return err
	}

	// Wait for consensus to complete or timeout
	consensusTimeout := 20 * time.Second
	select {
	case err := <-resultChan:
		if err != nil {
			return fmt.Errorf("consensus failed: %w", err)
		}
		fmt.Printf("Node %s: ✅ Consensus completed successfully for ticket %s\n", n.nodeID, ticketID)
		return nil
	case <-time.After(consensusTimeout):
		return fmt.Errorf("consensus timeout: %s for ticket %s did not complete within %v", operation, ticketID, consensusTimeout)
	case <-n.ctx.Done():
		return fmt.Errorf("node shutting down")
	}
}

// checkPrimaryPeerConnectivity verifies that enough peers are connected for the
// primary to reach a quorum.
func (n *ValidatorNode) checkPrimaryPeerConnectivity() error {
	// Check peer connectivity for multi-node setup.
	peerCount := n.p2pHost.GetPeerCount()
	f := (n.totalNodes - 1) / 3 // max Byzantine faults
	minPeers := 2 * f           // minimum peers needed (quorum = 2f+1, minus self)

	if n.totalNodes > 1 && peerCount < minPeers {
		return fmt.Errorf("not enough peers for consensus: have %d, need at least %d (quorum requires %d of %d nodes)", peerCount, minPeers, 2*f+1, n.totalNodes)
	}
	if peerCount < n.totalNodes-1 {
		fmt.Printf("Node %s: ⚠️  WARNING - only %d/%d peers connected (minimum %d for consensus)\n", n.nodeID, peerCount, n.totalNodes-1, minPeers)
	}
	return nil
}

// consensusCallbackError converts a consensus callback outcome into the error
// the waiting caller observes. A nil error means consensus succeeded.
func consensusCallbackError(success bool, err error, ticketID string) error {
	if success {
		return nil
	}
	if err != nil {
		return err
	}
	return fmt.Errorf("consensus failed for ticket %s", ticketID)
}

// forwardRequest forwards an operation to the primary and waits for the
// committed state to be replicated back to this node.
func (n *ValidatorNode) forwardRequest(ticketID, operation string, req *consensus.Request) error {
	primary := n.pbftNode.GetPrimary()
	fmt.Printf("Node %s: 📤 Forwarding %s request for ticket %s to primary %s\n", n.nodeID, operation, ticketID, primary)

	// Wait for peers to connect (with retry)
	peerCount, err := n.waitForPeers(primary)
	if err != nil {
		return err
	}

	fmt.Printf("Node %s: ✅ Connected to %d peer(s), forwarding request\n", n.nodeID, peerCount)

	msgData, err := n.broadcastClientRequest(req)
	if err != nil {
		return err
	}

	return n.awaitReplicatedState(ticketID, operation, msgData, peerCount)
}

// waitForPeers waits until at least one peer is connected, retrying a few
// times to give peer discovery a chance to complete.
func (n *ValidatorNode) waitForPeers(primary string) (int, error) {
	maxRetries := 5
	retryDelay := 1 * time.Second
	var peerCount int

	for i := 0; i < maxRetries; i++ {
		peerCount = n.p2pHost.GetPeerCount()
		if peerCount > 0 {
			break
		}

		if i == 0 {
			fmt.Printf("Node %s: ⏳ Waiting for peer connections (attempt %d/%d)...\n", n.nodeID, i+1, maxRetries)
		} else {
			fmt.Printf("Node %s: ⏳ Retrying... (attempt %d/%d)\n", n.nodeID, i+1, maxRetries)
		}

		select {
		case <-time.After(retryDelay):
			continue
		case <-n.ctx.Done():
			return 0, fmt.Errorf("node shutting down")
		}
	}

	if peerCount == 0 {
		return 0, fmt.Errorf("no peers connected after %d attempts, cannot forward request to primary %s. Please wait for peer discovery to complete", maxRetries, primary)
	}

	return peerCount, nil
}

// broadcastClientRequest serializes the consensus request and broadcasts it to
// all peers; the primary picks it up.
func (n *ValidatorNode) broadcastClientRequest(req *consensus.Request) ([]byte, error) {
	// Serialize the request
	payload, err := consensus.SerializeRequest(req)
	if err != nil {
		return nil, fmt.Errorf("failed to serialize request: %w", err)
	}

	// Wrap in a signed ValidatorMessage envelope with CLIENT_REQUEST type
	msgData, err := consensus.SignMessage(n.identity, pb.ValidatorMessage_CLIENT_REQUEST, payload, time.Now().UnixNano())
	if err != nil {
		return nil, fmt.Errorf("failed to sign client request: %w", err)
	}

	// Broadcast to all peers (primary will pick it up)
	broadcastCtx, broadcastCancel := context.WithTimeout(n.ctx, 3*time.Second)
	if err := n.p2pHost.Broadcast(broadcastCtx, msgData); err != nil {
		broadcastCancel()
		return nil, fmt.Errorf("failed to forward request to primary: %w", err)
	}
	broadcastCancel()

	return msgData, nil
}

// awaitReplicatedState waits for the committed operation to be replicated to
// this node.
func (n *ValidatorNode) awaitReplicatedState(ticketID, operation string, msgData []byte, peerCount int) error {
	expectedState := operationTargetState(operation)
	fmt.Printf("Node %s: 📤 Successfully forwarded %s request for ticket %s to %d peers, waiting for consensus...\n",
		n.nodeID, operation, ticketID, peerCount)

	// Arm the PBFT view change timer for dead primary detection.
	n.pbftNode.NotifyPendingRequest()

	// Subscribe for state change notifications instead of polling.
	stateCh := n.stateNotifier.Subscribe(ticketID)
	defer n.stateNotifier.Unsubscribe(ticketID, stateCh)

	// Check if the ticket already reached the target state before we subscribed
	// (race window).
	if ticket, err := n.stateMachine.GetTicket(ticketID); err == nil && ticket != nil && ticket.State == expectedState {
		fmt.Printf("Node %s: ✅ Ticket %s confirmed %s via consensus replication\n", n.nodeID, ticketID, expectedState)
		n.pbftNode.ClearPendingRequest()
		return nil
	}

	// Wait for consensus to replicate the ticket to this node.
	consensusTimeout := 40 * time.Second
	deadline := time.After(consensusTimeout)
	retryInterval := 5 * time.Second
	retryTicker := time.NewTicker(retryInterval)
	defer retryTicker.Stop()

	for {
		select {
		case <-deadline:
			return fmt.Errorf("consensus timeout: %s for ticket %s did not complete within %v", operation, ticketID, consensusTimeout)
		case <-n.ctx.Done():
			return fmt.Errorf("node shutting down")
		case <-retryTicker.C:
			// Re-broadcast in case primary rejected or message was lost
			retryCtx, retryCancel := context.WithTimeout(n.ctx, 3*time.Second)
			if err := n.p2pHost.Broadcast(retryCtx, msgData); err == nil {
				fmt.Printf("Node %s: 🔄 Re-broadcast CLIENT_REQUEST for ticket %s\n", n.nodeID, ticketID)
			}
			retryCancel()
		case newState := <-stateCh:
			if newState == expectedState {
				fmt.Printf("Node %s: ✅ Ticket %s confirmed %s via consensus replication\n", n.nodeID, ticketID, expectedState)
				n.pbftNode.ClearPendingRequest()
				return nil
			}
		}
	}
}

func (n *ValidatorNode) ConsumeTicket(ticketID string) error {
	ticket, err := n.stateMachine.GetTicket(ticketID)
	if err != nil {
		return err
	}
	if ticket.State != state.StateValidated {
		return fmt.Errorf("ticket %s is not validated (current state: %s)", ticketID, ticket.State)
	}
	return n.submitOperation("CONSUME", ticketID, nil)
}

func (n *ValidatorNode) DisputeTicket(ticketID string) error {
	ticket, err := n.stateMachine.GetTicket(ticketID)
	if err != nil {
		return err
	}
	if ticket.State != state.StateValidated {
		return fmt.Errorf("cannot dispute ticket %s in state %s: only a VALIDATED ticket can be disputed",
			ticketID, ticket.State)
	}
	return n.submitOperation("DISPUTE", ticketID, nil)
}

func (n *ValidatorNode) GetTicket(ticketID string) (interface{}, error) {
	return n.stateMachine.GetTicket(ticketID)
}

func (n *ValidatorNode) GetAllTickets() ([]interface{}, error) {
	tickets := n.stateMachine.GetAllTickets()
	result := make([]interface{}, len(tickets))
	for i, t := range tickets {
		result[i] = t
	}
	return result, nil
}

func (n *ValidatorNode) GetStats() map[string]interface{} {
	return map[string]interface{}{
		jsonKeyNodeID:       n.nodeID,
		"peer_count":        n.p2pHost.GetPeerCount(),
		"is_primary":        n.pbftNode.IsPrimary(),
		"current_view":      n.pbftNode.GetView(),
		"sequence":          n.pbftNode.GetSequence(),
		"cache_size":        n.gossipEngine.GetCacheSize(),
		"storage_stats":     n.storage.GetStats(),
		"total_tickets":     len(n.stateMachine.GetAllTickets()),
		"consensus_rounds":  n.pbftNode.GetConsensusRounds(),
		"messages_sent":     n.p2pHost.GetMessagesSent(),
		"messages_received": n.p2pHost.GetMessagesReceived(),
	}
}

// BlockPeer blocks all connections to the given transport peer (test only).
func (n *ValidatorNode) BlockPeer(peerID string) error {
	id, err := peer.Decode(peerID)
	if err != nil {
		return fmt.Errorf("invalid peer ID %q: %w", peerID, err)
	}
	n.p2pHost.BlockPeer(id)
	return nil
}

// UnblockPeer re-enables connections to the given transport peer (test only).
func (n *ValidatorNode) UnblockPeer(peerID string) error {
	id, err := peer.Decode(peerID)
	if err != nil {
		return fmt.Errorf("invalid peer ID %q: %w", peerID, err)
	}
	n.p2pHost.UnblockPeer(id)
	return nil
}

func (n *ValidatorNode) GetPeers() ([]api.PeerInfo, error) {
	// Get connected peers from P2P host
	peers := n.p2pHost.GetConnectedPeers()

	// Convert to API format
	peerInfos := make([]api.PeerInfo, 0, len(peers))
	for _, p := range peers {
		addrs := make([]string, len(p.Addrs))
		for i, addr := range p.Addrs {
			addrs[i] = addr.String()
		}

		peerInfos = append(peerInfos, api.PeerInfo{
			ID:    p.ID.String(),
			Addrs: addrs,
		})
	}

	return peerInfos, nil
}

func (n *ValidatorNode) GetConfig() (interface{}, error) {
	return map[string]interface{}{
		jsonKeyNodeID:  n.nodeID,
		"total_nodes":  n.totalNodes,
		"is_primary":   n.pbftNode.IsPrimary(),
		"current_view": n.pbftNode.GetView(),
	}, nil
}

func (n *ValidatorNode) GetConsensusLogs() ([]interface{}, error) {
	logs, err := n.storage.GetConsensusLogs()
	if err != nil {
		return nil, err
	}
	result := make([]interface{}, len(logs))
	for i, l := range logs {
		result[i] = l
	}
	return result, nil
}

func (n *ValidatorNode) GetNodeCryptoInfo() map[string]interface{} {
	peerID := n.p2pHost.ID()

	// Extract the public key from the peer ID
	pubKey, err := peerID.ExtractPublicKey()
	publicKeyHex := ""
	keyAlgorithm := "Ed25519"
	if err == nil && pubKey != nil {
		raw, err := pubKey.Raw()
		if err == nil {
			publicKeyHex = fmt.Sprintf("%x", raw)
		}
	}

	// Collect listen addresses
	addrs := n.p2pHost.Addrs()
	addrStrs := make([]string, len(addrs))
	for i, a := range addrs {
		addrStrs[i] = a.String()
	}

	return map[string]interface{}{
		jsonKeyNodeID:        n.nodeID,
		"peer_id":            peerID.String(),
		"public_key":         publicKeyHex,
		"key_algorithm":      keyAlgorithm,
		"transport_security": []string{"noise", "tls-1.3"},
		"listen_addresses":   addrStrs,
		"consensus_pubkey":   n.pbftNode.ConsensusPublicKeyHex(),
	}
}

func (n *ValidatorNode) GetStorageEntries() map[string]interface{} {
	// Ticket counts by state
	allTickets := n.stateMachine.GetAllTickets()
	stateCounts := map[string]int{
		"ISSUED": 0, "VALIDATED": 0, "CONSUMED": 0, "DISPUTED": 0,
	}
	for _, t := range allTickets {
		stateCounts[string(t.State)]++
	}

	// Consensus log count
	consensusLogs, err := n.storage.GetConsensusLogs()
	if err != nil {
		fmt.Printf("Validator: failed to get consensus logs: %v\n", err)
	}
	consensusLogCount := 0
	if consensusLogs != nil {
		consensusLogCount = len(consensusLogs)
	}

	// Latest checkpoint
	var latestCheckpoint interface{}
	cp, err := n.storage.GetLatestCheckpoint()
	if err == nil {
		latestCheckpoint = cp
	}

	return map[string]interface{}{
		jsonKeyNodeID:         n.nodeID,
		"total_tickets":       len(allTickets),
		"ticket_states":       stateCounts,
		"consensus_log_count": consensusLogCount,
		"latest_checkpoint":   latestCheckpoint,
		"db_stats":            n.storage.GetStats(),
	}
}

// persistTicket saves a ticket's current state to BoltDB for crash recovery.
func (n *ValidatorNode) persistTicket(ticketID string) {
	ticket, err := n.stateMachine.GetTicket(ticketID)
	if err != nil {
		fmt.Printf("Node %s: ⚠️  Failed to get ticket %s for persistence: %v\n", n.nodeID, ticketID, err)
		return
	}

	var vc map[string]uint64
	if ticket.VectorClock != nil {
		vc = ticket.VectorClock.GetAll()
	}

	record := &storage.TicketRecord{
		ID:          ticket.ID,
		State:       string(ticket.State),
		Data:        ticket.Data,
		ValidatorID: ticket.ValidatorID,
		Timestamp:   ticket.Timestamp,
		VectorClock: vc,
		Metadata:    ticket.Metadata,
	}

	if err := n.storage.SaveTicket(record); err != nil {
		fmt.Printf("Node %s: ⚠️  Failed to persist ticket %s: %v\n", n.nodeID, ticketID, err)
	} else {
		fmt.Printf("Node %s: 💾 Persisted ticket %s (state: %s)\n", n.nodeID, ticketID, ticket.State)
	}
}

// loadTicketsFromStore loads all persisted tickets into the state machine on startup.
func (n *ValidatorNode) loadTicketsFromStore() {
	records, err := n.storage.GetAllTickets()
	if err != nil {
		fmt.Printf("Node %s: ⚠️  Failed to load tickets from store: %v\n", n.nodeID, err)
		return
	}

	if len(records) == 0 {
		return
	}

	tickets := make([]*state.Ticket, len(records))
	for i, rec := range records {
		vc := state.NewVectorClock(n.nodeID)
		for k, v := range rec.VectorClock {
			vc.Update(k, v)
		}

		tickets[i] = &state.Ticket{
			ID:          rec.ID,
			State:       state.TicketState(rec.State),
			Data:        rec.Data,
			ValidatorID: rec.ValidatorID,
			Timestamp:   rec.Timestamp,
			VectorClock: vc,
			Metadata:    rec.Metadata,
		}
	}

	if err := n.stateMachine.RestoreState(tickets); err != nil {
		fmt.Printf("Node %s: ⚠️  Failed to restore stored tickets: %v\n", n.nodeID, err)
		return
	}

	fmt.Printf("Node %s: ✅ Loaded %d tickets from persistent store\n", n.nodeID, len(records))
}

// SeedTickets generates and loads 500 deterministic dummy "purchased" tickets
// into the node's state machine and persists them to BoltDB.
func (n *ValidatorNode) SeedTickets() (int, error) {
	sections := []string{"VIP", "Floor", "Balcony", "General"}
	prices := []string{"150.00", "85.00", "65.00", "40.00"}

	tickets := make([]*state.Ticket, 0, 500)
	for i := 1; i <= 500; i++ {
		ticketID := fmt.Sprintf("TICKET-%03d", i)
		sectionIdx := (i - 1) % len(sections)
		seatRow := string(rune('A' + ((i-1)/10)%26))
		seatNum := (i-1)%10 + 1
		seat := fmt.Sprintf("%s%d", seatRow, seatNum)

		data := fmt.Sprintf(`{"event":"Summer Music Festival 2026","venue":"Grand Arena","section":%q,"seat":%q,"price":%q,"buyer":"buyer_%03d@email.com"}`,
			sections[sectionIdx], seat, prices[sectionIdx], i)

		tickets = append(tickets, &state.Ticket{
			ID:        ticketID,
			State:     state.StateIssued,
			Data:      []byte(data),
			Timestamp: time.Now().Unix(),
			Metadata:  map[string]string{"source": "seed"},
		})
	}

	seeded, err := n.stateMachine.SeedTickets(tickets)
	if err != nil {
		return 0, fmt.Errorf("failed to seed tickets: %w", err)
	}

	// Persist all seeded tickets to BoltDB
	for _, t := range tickets {
		record := &storage.TicketRecord{
			ID:          t.ID,
			State:       string(state.StateIssued),
			Data:        t.Data,
			ValidatorID: "",
			Timestamp:   t.Timestamp,
			Metadata:    t.Metadata,
		}
		if err := n.storage.SaveTicket(record); err != nil {
			fmt.Printf("Node %s: ⚠️  Failed to persist seeded ticket %s: %v\n", n.nodeID, t.ID, err)
		}
	}

	fmt.Printf("Node %s: 🎫 Seeded %d tickets (500 total requested, %d already existed)\n", n.nodeID, seeded, 500-seeded)
	return seeded, nil
}
