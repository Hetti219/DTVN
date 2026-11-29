package main

import (
	"testing"

	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/pkg/network"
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
