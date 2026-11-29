package main

import (
	"testing"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/pkg/consensus"
	"github.com/Hetti219/DTVN/pkg/gossip"
	"github.com/Hetti219/DTVN/pkg/network"
	"github.com/Hetti219/DTVN/pkg/state"
	pb "github.com/Hetti219/DTVN/proto"
)

// TestValidatorUsesPersistedConsensusIdentity guards the wiring between the
// on-disk consensus key and PBFT: an ephemeral key generated inside
// NewPBFTNode would still make single-node consensus work, so the key must be
// checked explicitly.
func TestValidatorUsesPersistedConsensusIdentity(t *testing.T) {
	dir := t.TempDir()

	node, err := NewValidatorNode(&Config{
		NodeID:     "node0",
		DataDir:    dir,
		TotalNodes: 1,
		IsPrimary:  true,
	})
	require.NoError(t, err)
	defer func() { require.NoError(t, node.Stop()) }()

	persisted, err := crypto.LoadOrCreateIdentity(dir)
	require.NoError(t, err)

	assert.Equal(t, persisted.PublicKeyHex(), node.identity.PublicKeyHex(),
		"the validator must load the persisted consensus identity")
	assert.Equal(t, persisted.PublicKeyHex(), node.pbftNode.ConsensusPublicKeyHex(),
		"PBFT must sign with the persisted identity, not an ephemeral key")
	assert.Equal(t, persisted.PublicKeyHex(), node.GetNodeCryptoInfo()["consensus_pubkey"],
		"the API must expose the key that actually signs consensus messages")
}

// newTestValidatorNode builds a validator without starting its network
// listeners; Stop closes the libp2p host created by NewValidatorNode.
func newTestValidatorNode(t *testing.T, totalNodes int) *ValidatorNode {
	t.Helper()

	node, err := NewValidatorNode(&Config{
		NodeID:     "node0",
		DataDir:    t.TempDir(),
		TotalNodes: totalNodes,
		IsPrimary:  true,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, node.Stop()) })

	return node
}

// TestConsumeAndDisputeRequireConsensus verifies that consume and dispute
// cannot mutate state locally: with no quorum available, both must fail and
// leave the ticket untouched.
func TestConsumeAndDisputeRequireConsensus(t *testing.T) {
	node := newTestValidatorNode(t, 4)

	require.NoError(t, node.stateMachine.IssueTicket("TICKET-001", []byte("{}")))
	require.NoError(t, node.stateMachine.ValidateTicket("TICKET-001", "node0", nil))

	require.Error(t, node.ConsumeTicket("TICKET-001"))
	ticket, err := node.stateMachine.GetTicket("TICKET-001")
	require.NoError(t, err)
	assert.Equal(t, state.StateValidated, ticket.State,
		"consume must not apply without consensus")

	require.Error(t, node.DisputeTicket("TICKET-001"))
	ticket, err = node.stateMachine.GetTicket("TICKET-001")
	require.NoError(t, err)
	assert.Equal(t, state.StateValidated, ticket.State,
		"dispute must not apply without consensus")
}

// TestConsumeAndDisputeThroughConsensus exercises the full single-node
// proposal path for CONSUME and DISPUTE.
func TestConsumeAndDisputeThroughConsensus(t *testing.T) {
	node := newTestValidatorNode(t, 1)

	require.NoError(t, node.stateMachine.IssueTicket("TICKET-001", []byte("{}")))
	require.NoError(t, node.ValidateTicket("TICKET-001", nil))
	require.NoError(t, node.ConsumeTicket("TICKET-001"))

	ticket, err := node.stateMachine.GetTicket("TICKET-001")
	require.NoError(t, err)
	assert.Equal(t, state.StateConsumed, ticket.State)

	require.NoError(t, node.stateMachine.IssueTicket("TICKET-002", []byte("{}")))
	require.NoError(t, node.ValidateTicket("TICKET-002", nil))
	require.NoError(t, node.DisputeTicket("TICKET-002"))

	ticket, err = node.stateMachine.GetTicket("TICKET-002")
	require.NoError(t, err)
	assert.Equal(t, state.StateDisputed, ticket.State)
}

// TestGossipHandlerAppliesSignedStateUpdates verifies that the gossip receive
// path verifies the inner signed envelope and applies state, and that an
// unsigned payload is ignored.
func TestGossipHandlerAppliesSignedStateUpdates(t *testing.T) {
	node := newTestValidatorNode(t, 1)

	stateUpdate := &pb.StateUpdate{
		Tickets: []*pb.TicketState{{
			TicketId:    "TICKET-999",
			State:       pb.State_VALIDATED,
			ValidatorId: "node0",
			LastUpdated: time.Now().Unix(),
		}},
		NodeId: "node0",
	}
	payload, err := proto.Marshal(stateUpdate)
	require.NoError(t, err)
	signed, err := consensus.SignMessage(node.identity, pb.ValidatorMessage_STATE_UPDATE, payload, time.Now().Unix())
	require.NoError(t, err)

	require.NoError(t, node.gossipEngine.ReceiveMessage(&gossip.Message{
		ID: "gossip-valid", Payload: signed, TTL: 5, Timestamp: time.Now().Unix(),
	}))

	ticket, err := node.stateMachine.GetTicket("TICKET-999")
	require.NoError(t, err)
	assert.Equal(t, state.StateValidated, ticket.State)

	// An unsigned payload must not be applied.
	forgedUpdate := &pb.StateUpdate{
		Tickets: []*pb.TicketState{{
			TicketId:    "TICKET-FORGED",
			State:       pb.State_VALIDATED,
			ValidatorId: "node0",
			LastUpdated: time.Now().Unix(),
		}},
		NodeId: "node0",
	}
	forgedPayload, err := proto.Marshal(forgedUpdate)
	require.NoError(t, err)
	forged, err := proto.Marshal(&pb.ValidatorMessage{
		Type:    pb.ValidatorMessage_STATE_UPDATE,
		Payload: forgedPayload,
	})
	require.NoError(t, err)
	require.NoError(t, node.gossipEngine.ReceiveMessage(&gossip.Message{
		ID: "gossip-forged", Payload: forged, TTL: 5, Timestamp: time.Now().Unix(),
	}))
	assert.False(t, node.stateMachine.HasTicket("TICKET-FORGED"), "unsigned gossip must not mutate state")
}

// TestStateSyncAppliesTerminalStates verifies that a state-sync response can
// advance an existing VALIDATED ticket to CONSUMED.
func TestStateSyncAppliesTerminalStates(t *testing.T) {
	node := newTestValidatorNode(t, 1)

	require.NoError(t, node.stateMachine.IssueTicket("TICKET-001", []byte("{}")))
	require.NoError(t, node.stateMachine.ValidateTicket("TICKET-001", "node0", nil))

	payload := terminalStateResponse(t, "TICKET-001", pb.State_CONSUMED)
	require.NoError(t, node.handleStateSyncResponse(payload, mustPeerID(t, "node0")))

	ticket, err := node.stateMachine.GetTicket("TICKET-001")
	require.NoError(t, err)
	assert.Equal(t, state.StateConsumed, ticket.State,
		"state sync must propagate CONSUMED to an already-validated ticket")
}

// TestStateSyncNormalisesIllegalRemoteState verifies that an unknown ticket
// arriving straight in a terminal state is normalised by the transition guard.
func TestStateSyncNormalisesIllegalRemoteState(t *testing.T) {
	node := newTestValidatorNode(t, 1)

	payload := terminalStateResponse(t, "TICKET-999", pb.State_CONSUMED)
	require.NoError(t, node.handleStateSyncResponse(payload, mustPeerID(t, "node0")))

	ticket, err := node.stateMachine.GetTicket("TICKET-999")
	require.NoError(t, err)
	assert.Equal(t, state.StateIssued, ticket.State,
		"a fresh peer must not be able to inject a ticket straight into CONSUMED")
}

// terminalStateResponse builds a state-sync response carrying one terminal
// ticket state with a clock that is newer than a locally validated ticket.
func terminalStateResponse(t *testing.T, ticketID string, ticketState pb.State) []byte {
	t.Helper()

	response := &pb.StateSyncResponse{
		ResponderId:     "node0",
		CurrentSequence: 1,
		ValidatedTickets: []*pb.TicketState{{
			TicketId:    ticketID,
			State:       ticketState,
			ValidatorId: "node1",
			LastUpdated: time.Now().Unix() + 100,
			VectorClock: &pb.VectorClock{Clocks: map[string]uint64{"node0": 2}},
		}},
		Timestamp: time.Now().Unix(),
	}
	payload, err := proto.Marshal(response)
	require.NoError(t, err)
	return payload
}

func mustPeerID(t *testing.T, nodeID string) peer.ID {
	t.Helper()

	p, err := network.DeterministicPeerID(nodeID)
	require.NoError(t, err)
	return p
}

// TestStateSyncRequestBindsRequesterPeer verifies that a sync request only
// counts when it arrives over the peer it names as the requester.
func TestStateSyncRequestBindsRequesterPeer(t *testing.T) {
	node := newTestValidatorNode(t, 2)

	req := &pb.StateSyncRequest{
		RequesterId:  node.p2pHost.ID().String(),
		LastSequence: 0,
		Timestamp:    1,
	}
	payload, err := proto.Marshal(req)
	require.NoError(t, err)

	err = node.handleStateSyncRequest(payload, peer.ID("peer-other"))
	assert.Error(t, err, "a state sync request must come from the peer it names as requester")
}

// TestStateSyncResponseBindsResponderPeer verifies that a sync response cannot
// claim another node's identity — otherwise it could inject state as that node.
func TestStateSyncResponseBindsResponderPeer(t *testing.T) {
	node := newTestValidatorNode(t, 2)

	response := &pb.StateSyncResponse{
		ResponderId:     "node1",
		CurrentSequence: 0,
		CurrentView:     0,
		Timestamp:       1,
	}
	payload, err := proto.Marshal(response)
	require.NoError(t, err)

	err = node.handleStateSyncResponse(payload, peer.ID("peer-other"))
	assert.Error(t, err, "a state sync response must come from the peer bound to its responder ID")

	bound, err := network.DeterministicPeerID("node1")
	require.NoError(t, err)
	assert.NoError(t, node.handleStateSyncResponse(payload, bound))
}
