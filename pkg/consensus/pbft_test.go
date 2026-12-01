package consensus

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Hetti219/DTVN/internal/crypto"
	pb "github.com/Hetti219/DTVN/proto"
)

// MockBroadcaster implements MessageBroadcaster for testing
type MockBroadcaster struct {
	mu           sync.Mutex
	messages     [][]byte
	peers        int
	broadcastErr error
	sendToErr    error
}

func NewMockBroadcaster(peerCount int) *MockBroadcaster {
	return &MockBroadcaster{
		messages: make([][]byte, 0),
		peers:    peerCount,
	}
}

func (m *MockBroadcaster) Broadcast(ctx context.Context, data []byte) error {
	if m.broadcastErr != nil {
		return m.broadcastErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, data)
	return nil
}

func (m *MockBroadcaster) SendTo(ctx context.Context, nodeID string, data []byte) error {
	if m.sendToErr != nil {
		return m.sendToErr
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.messages = append(m.messages, data)
	return nil
}

func (m *MockBroadcaster) GetPeerCount() int {
	return m.peers
}

func (m *MockBroadcaster) GetMessageCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.messages)
}

func (m *MockBroadcaster) SetPeerCount(count int) {
	m.peers = count
}

// TestNewPBFTNode tests PBFT node creation
func TestNewPBFTNode(t *testing.T) {
	t.Run("CreatePrimaryNode", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:      "node0",
			TotalNodes:  3,
			IsPrimary:   true,
			ViewTimeout: 5 * time.Second,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		require.NotNil(t, node)
		defer node.Close()

		assert.Equal(t, "node0", node.nodeID)
		assert.True(t, node.isPrimary)
		assert.Equal(t, 3, node.totalNodes)
		assert.Equal(t, 0, node.f) // (3-1)/3 = 0
		assert.Equal(t, int64(0), node.view)
		assert.Equal(t, int64(0), node.sequence)
		assert.Equal(t, StateIdle, node.state)
	})

	t.Run("CreateReplicaNode", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.Equal(t, "node1", node.nodeID)
		assert.False(t, node.isPrimary)
	})

	t.Run("CalculateFCorrectly", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(8)

		testCases := []struct {
			totalNodes int
			expectedF  int
		}{
			{1, 0},  // (1-1)/3 = 0
			{3, 0},  // (3-1)/3 = 0
			{4, 1},  // (4-1)/3 = 1
			{7, 2},  // (7-1)/3 = 2
			{10, 3}, // (10-1)/3 = 3
		}

		for _, tc := range testCases {
			cfg := &Config{
				NodeID:     "test-node",
				TotalNodes: tc.totalNodes,
				IsPrimary:  false,
			}

			node, err := NewPBFTNode(ctx, cfg, broadcaster)
			require.NoError(t, err)
			assert.Equal(t, tc.expectedF, node.f, "Failed for totalNodes=%d", tc.totalNodes)
			node.Close()
		}
	})

	t.Run("DefaultViewTimeout", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
			// ViewTimeout not set
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.NotNil(t, node.viewTimer)
	})

	t.Run("CustomViewTimeout", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		customTimeout := 10 * time.Second
		cfg := &Config{
			NodeID:      "node0",
			TotalNodes:  3,
			IsPrimary:   true,
			ViewTimeout: customTimeout,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.NotNil(t, node.viewTimer)
	})
}

// TestProposeRequest tests request proposal
func TestProposeRequest(t *testing.T) {
	t.Run("PrimaryProposesRequest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2) // Sufficient for quorum with totalNodes=3

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Register a handler to capture the executed request.
		// After execution the requestLog entry is deleted (optimization), so
		// we verify execution via the handler callback instead.
		var executedReq *Request
		node.RegisterHandler(func(r *Request) error {
			executedReq = r
			return nil
		})

		node.Start()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		err = node.ProposeRequest(req)
		require.NoError(t, err)

		// Give time for async broadcast and execution
		time.Sleep(100 * time.Millisecond)

		// Verify sequence incremented
		assert.Equal(t, int64(1), node.GetSequence())

		// Verify the request was executed by the handler (requestLog is pruned after execution)
		require.NotNil(t, executedReq)
		assert.Equal(t, req.RequestID, executedReq.RequestID)
		assert.Equal(t, req.TicketID, executedReq.TicketID)
		assert.Equal(t, req.Operation, executedReq.Operation)
	})

	t.Run("ReplicaCannotPropose", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		err = node.ProposeRequest(req)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "only primary can propose")
	})

	t.Run("SingleNodeMode", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(0) // No peers

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 1,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		node.Start()

		handlerCalled := false
		node.RegisterHandler(func(req *Request) error {
			handlerCalled = true
			return nil
		})

		req := &Request{
			RequestID: "req-single",
			TicketID:  "ticket-single",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		err = node.ProposeRequest(req)
		require.NoError(t, err)

		// Give time for processing
		time.Sleep(100 * time.Millisecond)

		assert.True(t, handlerCalled)
	})

	t.Run("InsufficientPeersForQuorum", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(0) // No peers

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 4, // Needs 3 nodes for quorum
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req := &Request{
			RequestID: "req-fail",
			TicketID:  "ticket-fail",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		err = node.ProposeRequest(req)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "insufficient peers")
	})

	t.Run("MultipleSequentialProposals", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		node.Start()

		for i := 1; i <= 5; i++ {
			req := &Request{
				RequestID: "req-" + string(rune('0'+i)),
				TicketID:  "ticket-" + string(rune('0'+i)),
				Operation: "VALIDATE",
				Timestamp: time.Now().Unix(),
			}

			err := node.ProposeRequest(req)
			require.NoError(t, err)
			time.Sleep(50 * time.Millisecond)
		}

		assert.Equal(t, int64(5), node.GetSequence())
	})
}

// TestMessageHandling tests message processing
func TestMessageHandling(t *testing.T) {
	t.Run("HandlePrePrepare", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		// Use TotalNodes=10 so quorum=7; state stays at PREPARE after one message
		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 10,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Production nodes pre-bind every node ID to its deterministic
		// transport peer at startup.
		node.BindNodePeer("node0", peer.ID("peer-A"))

		node.Start()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		digest := node.computeDigest(req)

		prePrepare := &PrePrepareMsg{
			View:     0,
			Sequence: 1,
			Digest:   digest,
			Request:  req,
			// In production HandleNetworkMessage fills this from the
			// verified envelope; direct unit-test calls set it explicitly.
			SenderID:   "node0",
			SenderPeer: "peer-A",
		}

		err = node.handlePrePrepare(prePrepare)
		require.NoError(t, err)

		// Verify state changed to PREPARE
		node.mu.RLock()
		state := node.state
		node.mu.RUnlock()
		assert.Equal(t, StatePrepare, state)
	})

	t.Run("HandlePrepare", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Seed requestLog so executeRequest succeeds if quorum is reached
		node.mu.Lock()
		node.requestLog[1] = &Request{
			RequestID: "test-request",
			TicketID:  "test-ticket",
			Operation: "VALIDATE",
		}
		node.mu.Unlock()

		node.BindNodePeer("node0", peer.ID("peer-A"))

		prepare := &PrepareMsg{
			View:       0,
			Sequence:   1,
			Digest:     "test-digest",
			NodeID:     "node0",
			SenderPeer: "peer-A",
		}

		err = node.HandlePrepare(prepare)
		require.NoError(t, err)

		// Verify prepare stored
		node.mu.RLock()
		storedPrepare := node.prepareLog[1]["node0"]
		node.mu.RUnlock()
		assert.NotNil(t, storedPrepare)
	})

	t.Run("HandleCommit", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Seed requestLog so executeRequest succeeds if quorum is reached
		node.mu.Lock()
		node.requestLog[1] = &Request{
			RequestID: "test-request",
			TicketID:  "test-ticket",
			Operation: "VALIDATE",
		}
		node.mu.Unlock()

		node.BindNodePeer("node0", peer.ID("peer-A"))

		commit := &CommitMsg{
			View:       0,
			Sequence:   1,
			Digest:     "test-digest",
			NodeID:     "node0",
			SenderPeer: "peer-A",
		}

		err = node.HandleCommit(commit)
		require.NoError(t, err)

		// Verify commit stored
		node.mu.RLock()
		storedCommit := node.commitLog[1]["node0"]
		node.mu.RUnlock()
		assert.NotNil(t, storedCommit)
	})

	t.Run("RejectMismatchedView", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Set node to view 1
		node.mu.Lock()
		node.view = 1
		node.mu.Unlock()

		// Try to handle message from view 0
		prepare := &PrepareMsg{
			View:     0,
			Sequence: 1,
			Digest:   "test-digest",
			NodeID:   "node0",
		}

		err = node.HandlePrepare(prepare)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "view mismatch")
	})

	t.Run("RejectInvalidDigest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
		}

		prePrepare := &PrePrepareMsg{
			View:     0,
			Sequence: 1,
			Digest:   "wrong-digest",
			Request:  req,
		}

		err = node.handlePrePrepare(prePrepare)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "digest mismatch")
	})
}

// TestPrepareQuorumRequiresMatchingDigest verifies that only votes whose
// digest matches the expected digest count toward quorum.
func TestPrepareQuorumRequiresMatchingDigest(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	// Three PREPAREs, but for two different digests.
	node.mu.Lock()
	node.prepareLog[1] = map[string]*PrepareMsg{
		"node1": {View: 0, Sequence: 1, Digest: "digest-a", NodeID: "node1"},
		"node2": {View: 0, Sequence: 1, Digest: "digest-a", NodeID: "node2"},
		"node3": {View: 0, Sequence: 1, Digest: "digest-b", NodeID: "node3"},
	}
	node.mu.Unlock()

	assert.False(t, node.checkPrepareQuorum(1, "digest-a"),
		"votes for a different digest must not count toward quorum")
}

func TestHandlePrePrepareRejectsNonPrimary(t *testing.T) {
	// View 0 with 4 nodes elects node0; anything else claiming to
	// propose must be rejected even with a valid digest.
	node := newAuthTestNode(t, "node0", 4, true)

	req := &Request{
		RequestID: "req-1", TicketID: "TICKET-001",
		Operation: "VALIDATE", Timestamp: 1,
	}
	digest := node.computeDigest(req)

	msg := &PrePrepareMsg{
		View: 0, Sequence: 1, Digest: digest, Request: req,
		SenderID: "node9", SenderPeer: "peer-Z",
	}

	err := node.handlePrePrepare(msg)
	assert.Error(t, err, "a non-primary must not be able to propose")
	assert.Contains(t, err.Error(), "node0")
}

func TestHandlePrePrepareAcceptsElectedPrimary(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	req := &Request{
		RequestID: "req-1", TicketID: "TICKET-001",
		Operation: "VALIDATE", Timestamp: 1,
	}
	digest := node.computeDigest(req)

	msg := &PrePrepareMsg{
		View: 0, Sequence: 1, Digest: digest, Request: req,
		SenderID: "node0", SenderPeer: "peer-A",
	}

	err := node.handlePrePrepare(msg)
	assert.NoError(t, err)
	node.mu.RLock()
	assert.Equal(t, StatePrepare, node.state)
	node.mu.RUnlock()
}

func TestSerializePrePreparePreservesNodeID(t *testing.T) {
	req := &Request{
		RequestID: "req-1", TicketID: "TICKET-001",
		Operation: "VALIDATE", Timestamp: 1, NodeID: "node2",
	}
	msg := &PrePrepareMsg{View: 0, Sequence: 1, Digest: "d", Request: req}

	data, err := SerializePrePrepare(msg)
	require.NoError(t, err)

	out, err := DeserializePrePrepare(data)
	require.NoError(t, err)

	assert.Equal(t, "node2", out.Request.NodeID,
		"originating node ID must survive the PRE-PREPARE round trip")
}

// TestQuorumChecks tests quorum verification
func TestQuorumChecks(t *testing.T) {
	t.Run("PrepareQuorumReached", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 4, // f=1, quorum=3
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Add 3 PREPARE messages
		node.mu.Lock()
		node.prepareLog[1] = make(map[string]*PrepareMsg)
		node.prepareLog[1]["node0"] = &PrepareMsg{NodeID: "node0", Digest: "test-digest"}
		node.prepareLog[1]["node1"] = &PrepareMsg{NodeID: "node1", Digest: "test-digest"}
		node.prepareLog[1]["node2"] = &PrepareMsg{NodeID: "node2", Digest: "test-digest"}
		node.mu.Unlock()

		hasQuorum := node.checkPrepareQuorum(1, "test-digest")
		assert.True(t, hasQuorum)
	})

	t.Run("PrepareQuorumNotReached", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 4, // f=1, quorum=3
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Add only 2 PREPARE messages
		node.mu.Lock()
		node.prepareLog[1] = make(map[string]*PrepareMsg)
		node.prepareLog[1]["node0"] = &PrepareMsg{NodeID: "node0", Digest: "test-digest"}
		node.prepareLog[1]["node1"] = &PrepareMsg{NodeID: "node1", Digest: "test-digest"}
		node.mu.Unlock()

		hasQuorum := node.checkPrepareQuorum(1, "test-digest")
		assert.False(t, hasQuorum)
	})

	t.Run("CommitQuorumReached", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 4, // f=1, quorum=3
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Add 3 COMMIT messages
		node.mu.Lock()
		node.commitLog[1] = make(map[string]*CommitMsg)
		node.commitLog[1]["node0"] = &CommitMsg{NodeID: "node0", Digest: "test-digest"}
		node.commitLog[1]["node1"] = &CommitMsg{NodeID: "node1", Digest: "test-digest"}
		node.commitLog[1]["node2"] = &CommitMsg{NodeID: "node2", Digest: "test-digest"}
		node.mu.Unlock()

		hasQuorum := node.checkCommitQuorum(1, "test-digest")
		assert.True(t, hasQuorum)
	})

	t.Run("SingleNodeQuorum", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(0)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 1, // f=0, quorum=1
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Single PREPARE message should be enough
		node.mu.Lock()
		node.prepareLog[1] = make(map[string]*PrepareMsg)
		node.prepareLog[1]["node0"] = &PrepareMsg{NodeID: "node0", Digest: "test-digest"}
		node.mu.Unlock()

		hasQuorum := node.checkPrepareQuorum(1, "test-digest")
		assert.True(t, hasQuorum)
	})
}

// TestHandlerRegistration tests consensus handler registration
func TestHandlerRegistration(t *testing.T) {
	t.Run("RegisterSingleHandler", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		handler := func(req *Request) error {
			return nil
		}

		node.RegisterHandler(handler)

		node.mu.RLock()
		handlerCount := len(node.handlers)
		node.mu.RUnlock()

		assert.Equal(t, 1, handlerCount)
	})

	t.Run("RegisterMultipleHandlers", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		for i := 0; i < 3; i++ {
			node.RegisterHandler(func(req *Request) error {
				return nil
			})
		}

		node.mu.RLock()
		handlerCount := len(node.handlers)
		node.mu.RUnlock()

		assert.Equal(t, 3, handlerCount)
	})
}

// TestViewChange tests view change functionality
func TestViewChange(t *testing.T) {
	t.Run("ViewChangeFromIdle", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:      "node0",
			TotalNodes:  3,
			IsPrimary:   true,
			ViewTimeout: 100 * time.Millisecond,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Node is idle, view should not change
		initialView := node.GetView()

		// Manually trigger view change
		node.initiateViewChange()

		// View should remain the same because state is idle
		assert.Equal(t, initialView, node.GetView())
	})

	t.Run("ViewChangeFromPendingState", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Set node to non-idle state
		node.mu.Lock()
		node.state = StatePrepare
		node.mu.Unlock()

		initialView := node.GetView()

		// Trigger view change
		node.initiateViewChange()

		// View should increment
		assert.Equal(t, initialView+1, node.GetView())

		// State should reset to idle
		node.mu.RLock()
		state := node.state
		node.mu.RUnlock()
		assert.Equal(t, StateIdle, state)
	})

	t.Run("PrimaryRotation", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Initial primary
		assert.Equal(t, "node0", node.GetPrimary())

		// Set non-idle state and trigger view change
		node.mu.Lock()
		node.state = StatePrepare
		node.mu.Unlock()

		node.initiateViewChange()

		// Primary should rotate to node1
		assert.Equal(t, "node1", node.GetPrimary())
	})

	t.Run("ViewChangeFromIdleWithPendingRequest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:      "node1",
			TotalNodes:  3,
			IsPrimary:   false,
			ViewTimeout: 100 * time.Millisecond,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Node is idle but has a pending client request (primary might be dead)
		node.NotifyPendingRequest()

		initialView := node.GetView()

		// Trigger view change — should proceed because hasPendingClientRequest is true
		node.initiateViewChange()

		// View SHOULD change
		assert.Equal(t, initialView+1, node.GetView())

		// Flag should be cleared after view change
		node.mu.RLock()
		hasPending := node.hasPendingClientRequest
		node.mu.RUnlock()
		assert.False(t, hasPending)
	})

	t.Run("ViewChangeIdleNoPendingRequest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:      "node0",
			TotalNodes:  3,
			IsPrimary:   true,
			ViewTimeout: 100 * time.Millisecond,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		initialView := node.GetView()

		// No pending request, idle state — should NOT change view (regression test)
		node.initiateViewChange()

		assert.Equal(t, initialView, node.GetView())
	})

	t.Run("NotifyAndClearPendingRequest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// Initially no pending request
		node.mu.RLock()
		assert.False(t, node.hasPendingClientRequest)
		node.mu.RUnlock()

		// Notify
		node.NotifyPendingRequest()
		node.mu.RLock()
		assert.True(t, node.hasPendingClientRequest)
		node.mu.RUnlock()

		// Clear
		node.ClearPendingRequest()
		node.mu.RLock()
		assert.False(t, node.hasPendingClientRequest)
		node.mu.RUnlock()
	})

	t.Run("ClientRequestOnNonPrimaryTracksForViewChange", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node1",
			TotalNodes: 3,
			IsPrimary:  false,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()
		node.BindNodePeer("node2", peer.ID("peer-B"))
		node.Start()

		// Simulate receiving a CLIENT_REQUEST as non-primary
		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: time.Now().Unix(),
			NodeID:    "node2",
		}

		payload, err := SerializeRequest(req)
		require.NoError(t, err)

		forwarder, err := crypto.LoadOrCreateIdentity(t.TempDir())
		require.NoError(t, err)
		forwarder.NodeID = "node2"

		signed, err := SignMessage(forwarder, pb.ValidatorMessage_CLIENT_REQUEST, payload, 1)
		require.NoError(t, err)

		err = node.HandleNetworkMessage(pb.ValidatorMessage_CLIENT_REQUEST, signed, "peer-B")
		require.NoError(t, err)

		// Should have set pending request flag
		node.mu.RLock()
		hasPending := node.hasPendingClientRequest
		node.mu.RUnlock()
		assert.True(t, hasPending)
	})

	t.Run("ViewChangeTimerTriggersWithPendingRequest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:      "node1",
			TotalNodes:  4,
			IsPrimary:   false,
			ViewTimeout: 500 * time.Millisecond,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		node.Start()

		// Mark pending request
		node.NotifyPendingRequest()

		initialView := node.GetView()

		// Wait for view timer to fire (500ms + margin)
		time.Sleep(800 * time.Millisecond)

		// A lone node can only vote; it cannot advance without 2f+1 votes.
		node.mu.RLock()
		vote := node.viewChangeLog[initialView+1]["node1"]
		node.mu.RUnlock()
		assert.NotNil(t, vote, "the timeout must produce a VIEW_CHANGE vote")
		assert.Equal(t, initialView, node.GetView(),
			"the view must not advance until a quorum of nodes votes")
	})
}

// TestRepeatedPendingNotificationsDoNotRearmViewChange verifies that forwarded
// request retries cannot postpone the view timeout indefinitely.
func TestRepeatedPendingNotificationsDoNotRearmViewChange(t *testing.T) {
	node := newAuthTestNode(t, "node1", 4, false)

	node.NotifyPendingRequest() // arms the timer

	node.mu.Lock()
	node.hasPendingClientRequest = false
	node.viewChangeTarget = 1 // a vote is already in flight
	node.mu.Unlock()

	node.NotifyPendingRequest() // forwarder retry

	node.mu.RLock()
	pending := node.hasPendingClientRequest
	node.mu.RUnlock()
	assert.False(t, pending, "retries must not re-arm the timer during an in-flight view change")
}

// TestInitiateViewChangeWaitsForQuorum verifies that a node votes for the next
// view but does not unilaterally move to it: liveness requires 2f+1 votes.
func TestInitiateViewChangeWaitsForQuorum(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)
	node.NotifyPendingRequest()

	node.initiateViewChange()

	assert.Equal(t, int64(0), node.GetView(),
		"one node's timeout must not advance the view without a quorum")

	node.mu.RLock()
	vote := node.viewChangeLog[1]["node0"]
	target := node.viewChangeTarget
	node.mu.RUnlock()

	require.NotNil(t, vote, "the node must record its own VIEW_CHANGE vote")
	assert.Equal(t, int64(1), vote.NewView)
	assert.Equal(t, int64(1), target)
}

// TestViewChangeQuorumAdvances verifies the transition happens only once
// 2f+1 nodes vote for the same target view.
func TestViewChangeQuorumAdvances(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)
	node.NotifyPendingRequest()
	node.initiateViewChange() // own vote for view 1

	require.NoError(t, node.HandleViewChange(&ViewChangeMsg{NewView: 1, NodeID: "node1"}))
	assert.Equal(t, int64(0), node.GetView(), "two votes are not a quorum of 3")

	require.NoError(t, node.HandleViewChange(&ViewChangeMsg{NewView: 1, NodeID: "node2"}))
	assert.Equal(t, int64(1), node.GetView(), "3 matching votes must advance the view")
	assert.False(t, node.IsPrimary(), "node1 is the primary for view 1")

	node.mu.RLock()
	assert.Empty(t, node.prepareLog, "stale prepare votes must not survive a view change")
	assert.Empty(t, node.commitLog, "stale commit votes must not survive a view change")
	assert.Zero(t, node.viewChangeTarget)
	node.mu.RUnlock()
}

// TestViewChangeVotesConvergeAcrossNodes verifies that independent timeouts
// vote for the same target view and all nodes converge after exchanging votes.
func TestViewChangeVotesConvergeAcrossNodes(t *testing.T) {
	const totalNodes = 4
	nodes := make([]*PBFTNode, 3)
	for i := range nodes {
		nodes[i] = newAuthTestNode(t, fmt.Sprintf("node%d", i), totalNodes, i == 0)
		nodes[i].NotifyPendingRequest()
		nodes[i].initiateViewChange()
		assert.Equal(t, int64(0), nodes[i].GetView(),
			"no node may advance before a quorum of votes")
	}

	votes := []*ViewChangeMsg{
		{NewView: 1, NodeID: "node0"},
		{NewView: 1, NodeID: "node1"},
		{NewView: 1, NodeID: "node2"},
	}
	for _, n := range nodes {
		for _, v := range votes {
			require.NoError(t, n.HandleViewChange(v))
		}
		assert.Equal(t, int64(1), n.GetView(), "every node must converge on the same view")
	}
}

// TestHandleNewViewAdoptsPrimaryAnnouncedView verifies that the elected primary
// can announce a new view (carrying its prepared certificate) and lagging nodes
// adopt it.
func TestHandleNewViewAdoptsPrimaryAnnouncedView(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	nv := &NewViewMsg{
		NewView:             1,
		NodeID:              "node1",
		PreparedCertificate: []byte("5:digest\n"),
	}
	payload, err := SerializeNewView(nv)
	require.NoError(t, err)

	signed := signVote(t, "node1", pb.ValidatorMessage_NEW_VIEW, payload)
	require.NoError(t, node.HandleNetworkMessage(pb.ValidatorMessage_NEW_VIEW, signed, "peer-node1"))

	assert.Equal(t, int64(1), node.GetView())
	assert.False(t, node.IsPrimary())
}

// TestHandleNewViewRejectsNonPrimary verifies that a node cannot announce a
// new view on behalf of the primary.
func TestHandleNewViewRejectsNonPrimary(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	nv := &NewViewMsg{NewView: 1, NodeID: "node2"}
	payload, err := SerializeNewView(nv)
	require.NoError(t, err)

	signed := signVote(t, "node2", pb.ValidatorMessage_NEW_VIEW, payload)
	err = node.HandleNetworkMessage(pb.ValidatorMessage_NEW_VIEW, signed, "peer-node2")
	assert.Error(t, err, "only the primary elected for the new view may announce it")
	assert.Equal(t, int64(0), node.GetView())
}

// waitForEnvelopes waits until the decoded outbound messages satisfy ready.
func waitForEnvelopes(t *testing.T, broadcaster *MockBroadcaster, ready func([]*pb.ValidatorMessage) bool) []*pb.ValidatorMessage {
	t.Helper()

	var envelopes []*pb.ValidatorMessage
	require.Eventually(t, func() bool {
		broadcaster.mu.Lock()
		raw := append([][]byte(nil), broadcaster.messages...)
		broadcaster.mu.Unlock()

		decoded := make([]*pb.ValidatorMessage, 0, len(raw))
		for _, data := range raw {
			msg, err := DeserializeValidatorMessage(data)
			require.NoError(t, err)
			decoded = append(decoded, msg)
		}
		envelopes = decoded
		return ready(decoded)
	}, 2*time.Second, 10*time.Millisecond, "expected outbound consensus messages")

	return envelopes
}

// TestByzantineInvalidDigestEmitsBogusPrepare verifies that the test-only
// invalid-digest behaviour produces a vote for a digest nobody proposed.
func TestByzantineInvalidDigestEmitsBogusPrepare(t *testing.T) {
	identity, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	identity.NodeID = "node0"

	broadcaster := NewMockBroadcaster(0)
	node, err := NewPBFTNode(context.Background(), &Config{
		NodeID:     "node0",
		TotalNodes: 1,
		IsPrimary:  true,
		Identity:   identity,
		Byzantine:  []string{"invalid-digest"},
	}, broadcaster)
	require.NoError(t, err)
	defer node.Close()

	node.Start()
	require.NoError(t, node.ProposeRequest(&Request{
		RequestID: "req-1", TicketID: "ticket-1",
		Operation: "VALIDATE", Timestamp: time.Now().Unix(),
	}))

	envelopes := waitForEnvelopes(t, broadcaster, func(msgs []*pb.ValidatorMessage) bool {
		var hasPrePrepare, hasPrepare bool
		for _, msg := range msgs {
			switch msg.Type {
			case pb.ValidatorMessage_PRE_PREPARE:
				hasPrePrepare = true
			case pb.ValidatorMessage_PREPARE:
				hasPrepare = true
			}
		}
		return hasPrePrepare && hasPrepare
	})

	var prePrepareDigest, prepareDigest string
	for _, msg := range envelopes {
		switch msg.Type {
		case pb.ValidatorMessage_PRE_PREPARE:
			prePrepare, err := DeserializePrePrepare(msg.Payload)
			require.NoError(t, err)
			prePrepareDigest = prePrepare.Digest
		case pb.ValidatorMessage_PREPARE:
			prepare, err := DeserializePrepare(msg.Payload)
			require.NoError(t, err)
			prepareDigest = prepare.Digest
		}
	}

	require.NotEmpty(t, prePrepareDigest)
	require.NotEmpty(t, prepareDigest)
	assert.NotEqual(t, prePrepareDigest, prepareDigest,
		"the Byzantine node must not vote for the proposed digest")
	assert.Contains(t, prepareDigest, "byzantine")
}

// TestByzantineEquivocateEmitsConflictingPrepares verifies that the test-only
// equivocate behaviour votes for two different digests.
func TestByzantineEquivocateEmitsConflictingPrepares(t *testing.T) {
	identity, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	identity.NodeID = "node0"

	broadcaster := NewMockBroadcaster(0)
	node, err := NewPBFTNode(context.Background(), &Config{
		NodeID:     "node0",
		TotalNodes: 1,
		IsPrimary:  true,
		Identity:   identity,
		Byzantine:  []string{"equivocate"},
	}, broadcaster)
	require.NoError(t, err)
	defer node.Close()

	node.Start()
	require.NoError(t, node.ProposeRequest(&Request{
		RequestID: "req-1", TicketID: "ticket-1",
		Operation: "VALIDATE", Timestamp: time.Now().Unix(),
	}))

	envelopes := waitForEnvelopes(t, broadcaster, func(msgs []*pb.ValidatorMessage) bool {
		prepares := 0
		for _, msg := range msgs {
			if msg.Type == pb.ValidatorMessage_PREPARE {
				prepares++
			}
		}
		return prepares >= 2
	})

	digests := map[string]struct{}{}
	for _, msg := range envelopes {
		if msg.Type != pb.ValidatorMessage_PREPARE {
			continue
		}
		prepare, err := DeserializePrepare(msg.Payload)
		require.NoError(t, err)
		digests[prepare.Digest] = struct{}{}
	}

	assert.GreaterOrEqual(t, len(digests), 2,
		"equivocation must emit PREPARE votes for at least two digests")
}

// TestGetters tests getter methods
func TestGetters(t *testing.T) {
	t.Run("GetView", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.Equal(t, int64(0), node.GetView())

		node.mu.Lock()
		node.view = 5
		node.mu.Unlock()

		assert.Equal(t, int64(5), node.GetView())
	})

	t.Run("GetSequence", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.Equal(t, int64(0), node.GetSequence())

		node.mu.Lock()
		node.sequence = 10
		node.mu.Unlock()

		assert.Equal(t, int64(10), node.GetSequence())
	})

	t.Run("IsPrimary", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		assert.True(t, node.IsPrimary())

		node.mu.Lock()
		node.isPrimary = false
		node.mu.Unlock()

		assert.False(t, node.IsPrimary())
	})

	t.Run("GetPrimary", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		// View 0 -> node0
		assert.Equal(t, "node0", node.GetPrimary())

		// View 1 -> node1
		node.mu.Lock()
		node.view = 1
		node.mu.Unlock()
		assert.Equal(t, "node1", node.GetPrimary())

		// View 2 -> node2
		node.mu.Lock()
		node.view = 2
		node.mu.Unlock()
		assert.Equal(t, "node2", node.GetPrimary())

		// View 3 -> node0 (wraps around)
		node.mu.Lock()
		node.view = 3
		node.mu.Unlock()
		assert.Equal(t, "node0", node.GetPrimary())
	})
}

// TestCheckpointDigestChangesWithState verifies that checkpoints commit to the
// application state, not merely to the sequence number.
func TestCheckpointDigestChangesWithState(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	d1, err := node.computeStateDigest()
	require.NoError(t, err)

	node.SetStateProvider(func() ([]byte, error) {
		return []byte("ticket-set-B"), nil
	})

	d2, err := node.computeStateDigest()
	require.NoError(t, err)

	assert.NotEqual(t, d1, d2,
		"checkpoint digest must depend on state, not just the sequence number")
}

// TestCreateCheckpointUsesStateDigest verifies createCheckpoint stores the
// digest produced by the injected state provider.
func TestCreateCheckpointUsesStateDigest(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	node.SetStateProvider(func() ([]byte, error) { return []byte("state-A"), nil })
	node.createCheckpoint(10)

	node.mu.RLock()
	ckptA := node.checkpoints[10]
	node.mu.RUnlock()
	require.NotNil(t, ckptA)

	node.SetStateProvider(func() ([]byte, error) { return []byte("state-B"), nil })
	node.createCheckpoint(20)

	node.mu.RLock()
	ckptB := node.checkpoints[20]
	node.mu.RUnlock()
	require.NotNil(t, ckptB)

	assert.NotEqual(t, ckptA.StateDigest, ckptB.StateDigest,
		"different application states must produce different checkpoint digests")
}

// TestDigestCoversRequestContent guards PBFT safety: replicas must not agree
// on a digest while executing different requests.
func TestDigestCoversRequestContent(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	base := &Request{
		RequestID: "req-1", TicketID: "ticket-1", Operation: "VALIDATE",
		Timestamp: 1, Data: []byte("seat-A"), NodeID: "node1",
	}
	otherData := *base
	otherData.Data = []byte("seat-B")
	otherOrigin := *base
	otherOrigin.NodeID = "node2"

	assert.NotEqual(t, node.computeDigest(base), node.computeDigest(&otherData),
		"ticket data must be covered by the consensus digest")
	assert.NotEqual(t, node.computeDigest(base), node.computeDigest(&otherOrigin),
		"originating node ID must be covered by the consensus digest")
}

// TestComputeDigest tests digest computation
func TestComputeDigest(t *testing.T) {
	t.Run("SameRequestSameDigest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: 12345,
		}

		digest1 := node.computeDigest(req)
		digest2 := node.computeDigest(req)

		assert.Equal(t, digest1, digest2)
	})

	t.Run("DifferentRequestDifferentDigest", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req1 := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: 12345,
		}

		req2 := &Request{
			RequestID: "req-002",
			TicketID:  "ticket-002",
			Operation: "VALIDATE",
			Timestamp: 12345,
		}

		digest1 := node.computeDigest(req1)
		digest2 := node.computeDigest(req2)

		assert.NotEqual(t, digest1, digest2)
	})

	t.Run("DigestIsHex", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		req := &Request{
			RequestID: "req-001",
			TicketID:  "ticket-001",
			Operation: "VALIDATE",
			Timestamp: 12345,
		}

		digest := node.computeDigest(req)

		// Should be 64 hex characters (SHA256)
		assert.Len(t, digest, 64)
	})
}

// TestNodeClose tests node shutdown
func TestNodeClose(t *testing.T) {
	t.Run("CloseNode", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)

		err = node.Close()
		assert.NoError(t, err)

		// Context should be cancelled
		select {
		case <-node.ctx.Done():
			// Success
		case <-time.After(100 * time.Millisecond):
			t.Error("Context was not cancelled on Close()")
		}
	})
}

// TestConcurrentOperations tests thread safety
func TestConcurrentOperations(t *testing.T) {
	t.Run("ConcurrentHandlerRegistration", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		done := make(chan bool)
		for i := 0; i < 10; i++ {
			go func() {
				node.RegisterHandler(func(req *Request) error {
					return nil
				})
				done <- true
			}()
		}

		for i := 0; i < 10; i++ {
			<-done
		}

		node.mu.RLock()
		count := len(node.handlers)
		node.mu.RUnlock()

		assert.Equal(t, 10, count)
	})

	t.Run("ConcurrentGetters", func(t *testing.T) {
		ctx := context.Background()
		broadcaster := NewMockBroadcaster(2)

		cfg := &Config{
			NodeID:     "node0",
			TotalNodes: 3,
			IsPrimary:  true,
		}

		node, err := NewPBFTNode(ctx, cfg, broadcaster)
		require.NoError(t, err)
		defer node.Close()

		done := make(chan bool)
		for i := 0; i < 20; i++ {
			go func() {
				_ = node.GetView()
				_ = node.GetSequence()
				_ = node.IsPrimary()
				_ = node.GetPrimary()
				done <- true
			}()
		}

		for i := 0; i < 20; i++ {
			<-done
		}
	})
}

// newAuthTestNode builds a PBFT node for authentication tests.
func newAuthTestNode(t *testing.T, nodeID string, totalNodes int, isPrimary bool) *PBFTNode {
	t.Helper()

	node, err := NewPBFTNode(context.Background(), &Config{
		NodeID:      nodeID,
		TotalNodes:  totalNodes,
		IsPrimary:   isPrimary,
		ViewTimeout: 15 * time.Second,
	}, NewMockBroadcaster(2))
	require.NoError(t, err)
	t.Cleanup(func() { node.Close() })

	return node
}

func TestHandleNetworkMessageRejectsUnsignedVote(t *testing.T) {
	node := newAuthTestNode(t, "node0", 4, true)

	prepare := &PrepareMsg{View: 0, Sequence: 1, Digest: "abc", NodeID: "node1"}

	payload, err := SerializePrepare(prepare)
	require.NoError(t, err)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_PREPARE, payload, "peer-A")
	assert.Error(t, err, "an unsigned vote must be rejected")
}

func TestHandleNetworkMessageRejectsVoteFromWrongPeer(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	prepare := &PrepareMsg{View: 0, Sequence: 1, Digest: "abc", NodeID: "node1"}
	payload, err := SerializePrepare(prepare)
	require.NoError(t, err)

	signed := signVote(t, "node1", pb.ValidatorMessage_PREPARE, payload)

	// A validly-signed vote delivered from a DIFFERENT peer must be rejected.
	err = node.HandleNetworkMessage(pb.ValidatorMessage_PREPARE, signed, "peer-node2")
	assert.Error(t, err, "vote signed by node1 but delivered from node2's peer must be rejected")

	// The same vote delivered via the bound peer is accepted for queueing.
	err = node.HandleNetworkMessage(pb.ValidatorMessage_PREPARE, signed, "peer-node1")
	assert.NoError(t, err)
}

func TestHandleNetworkMessageRejectsVoteFromUnknownNode(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	// node9 is not part of the configured cluster. Accepting it (as
	// trust-on-first-use did) would let a single Byzantine peer mint extra
	// voters and reach quorum alone.
	prepare := &PrepareMsg{View: 0, Sequence: 1, Digest: "abc", NodeID: "node9"}
	payload, err := SerializePrepare(prepare)
	require.NoError(t, err)

	signed := signVote(t, "node9", pb.ValidatorMessage_PREPARE, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_PREPARE, signed, "peer-node9")
	assert.Error(t, err, "votes from node IDs outside the configured roster must be rejected")
	assert.Contains(t, err.Error(), "unknown node")
}

func TestHandleNetworkMessageRejectsMismatchedVoteSender(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	// The envelope is signed as node2 (delivered over node2's peer) but the
	// payload claims to be node1's vote.
	prepare := &PrepareMsg{View: 0, Sequence: 1, Digest: "abc", NodeID: "node1"}
	payload, err := SerializePrepare(prepare)
	require.NoError(t, err)

	signed := signVote(t, "node2", pb.ValidatorMessage_PREPARE, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_PREPARE, signed, "peer-node2")
	assert.Error(t, err, "envelope sender and payload voter must agree")
}

func TestHandleNetworkMessageRejectsViewChangeFromWrongPeer(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	vc := &ViewChangeMsg{NewView: 1, NodeID: "node1"}
	payload, err := SerializeViewChange(vc)
	require.NoError(t, err)

	signed := signVote(t, "node1", pb.ValidatorMessage_VIEW_CHANGE, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_VIEW_CHANGE, signed, "peer-node2")
	assert.Error(t, err, "view-change vote from node1 must not be accepted over node2's peer")
}

func TestHandleNetworkMessageAcceptsViewChangeFromBoundPeer(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	vc := &ViewChangeMsg{NewView: 1, NodeID: "node1"}
	payload, err := SerializeViewChange(vc)
	require.NoError(t, err)

	signed := signVote(t, "node1", pb.ValidatorMessage_VIEW_CHANGE, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_VIEW_CHANGE, signed, "peer-node1")
	assert.NoError(t, err)

	node.mu.RLock()
	stored := node.viewChangeLog[1]["node1"]
	node.mu.RUnlock()
	assert.NotNil(t, stored, "the authenticated view-change vote must be counted")
}

func TestHandleNetworkMessageRejectsCheckpointFromWrongPeer(t *testing.T) {
	node := newBoundAuthTestNode(t, "node0", 4, true)

	ckpt := &Checkpoint{Sequence: 10, StateDigest: "digest", NodeID: "node1", Timestamp: 1}
	payload, err := SerializeCheckpoint(ckpt)
	require.NoError(t, err)

	signed := signVote(t, "node1", pb.ValidatorMessage_CHECKPOINT, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_CHECKPOINT, signed, "peer-node2")
	assert.Error(t, err, "checkpoint vote from node1 must not be accepted over node2's peer")
}

func TestHandleNetworkMessageRejectsClientRequestNodeIDSpoof(t *testing.T) {
	node := newBoundAuthTestNode(t, "node1", 4, false)

	// node2 forwards a request but claims node3 originated it.
	req := &Request{
		RequestID: "req-1", TicketID: "TICKET-001",
		Operation: "VALIDATE", Timestamp: 1, NodeID: "node3",
	}
	payload, err := SerializeRequest(req)
	require.NoError(t, err)

	signed := signVote(t, "node2", pb.ValidatorMessage_CLIENT_REQUEST, payload)

	err = node.HandleNetworkMessage(pb.ValidatorMessage_CLIENT_REQUEST, signed, "peer-node2")
	assert.Error(t, err, "a forwarder must not attribute a request to another node")
}

func TestOutboundVotesUseConfiguredIdentity(t *testing.T) {
	identity, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	identity.NodeID = "node0"

	broadcaster := NewMockBroadcaster(0)
	node, err := NewPBFTNode(context.Background(), &Config{
		NodeID:     "node0",
		TotalNodes: 1,
		IsPrimary:  true,
		Identity:   identity,
	}, broadcaster)
	require.NoError(t, err)
	defer node.Close()

	node.Start()
	require.NoError(t, node.ProposeRequest(&Request{
		RequestID: "req-1", TicketID: "ticket-1",
		Operation: "VALIDATE", Timestamp: time.Now().Unix(),
	}))

	// Wait for the asynchronous broadcasts to reach the mock.
	require.Eventually(t, func() bool {
		broadcaster.mu.Lock()
		defer broadcaster.mu.Unlock()
		return len(broadcaster.messages) > 0
	}, time.Second, 10*time.Millisecond, "the primary must broadcast signed consensus messages")

	broadcaster.mu.Lock()
	messages := append([][]byte(nil), broadcaster.messages...)
	broadcaster.mu.Unlock()
	for _, data := range messages {
		msg, err := VerifyMessage(data)
		require.NoError(t, err, "every outbound consensus message must be signed")
		assert.Equal(t, "node0", msg.SenderId)
		assert.True(t, bytes.Equal(identity.PublicKey, msg.SenderPubkey),
			"outbound messages must be signed with the configured identity")
	}
}

// newBoundAuthTestNode builds an authentication-test node with the same
// node-ID → transport-peer bindings a production node derives at startup.
func newBoundAuthTestNode(t *testing.T, nodeID string, totalNodes int, isPrimary bool) *PBFTNode {
	t.Helper()

	node := newAuthTestNode(t, nodeID, totalNodes, isPrimary)
	for i := 0; i < totalNodes; i++ {
		id := fmt.Sprintf("node%d", i)
		node.BindNodePeer(id, peer.ID("peer-"+id))
	}
	return node
}

// signVote builds a signed consensus envelope claiming the given node ID.
func signVote(t *testing.T, nodeID string, msgType pb.ValidatorMessage_Type, payload []byte) []byte {
	t.Helper()

	id, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	id.NodeID = nodeID

	data, err := SignMessage(id, msgType, payload, 1)
	require.NoError(t, err)
	return data
}
