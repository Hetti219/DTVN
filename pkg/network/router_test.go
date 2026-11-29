package network

import (
	"errors"
	"sync"
	"testing"

	internalcrypto "github.com/Hetti219/DTVN/internal/crypto"
	"github.com/Hetti219/DTVN/pkg/consensus"
	pb "github.com/Hetti219/DTVN/proto"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// signTestMessage builds a signed ValidatorMessage envelope for router tests.
func signTestMessage(t *testing.T, msgType pb.ValidatorMessage_Type, payload []byte) []byte {
	t.Helper()

	id, err := internalcrypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	id.NodeID = "test-node"

	data, err := consensus.SignMessage(id, msgType, payload, 1)
	require.NoError(t, err)
	return data
}

// TestNewMessageRouter tests router creation
func TestNewMessageRouter(t *testing.T) {
	t.Run("CreateNewRouter", func(t *testing.T) {
		router := NewMessageRouter()
		assert.NotNil(t, router)
		assert.Nil(t, router.pbftHandler)
		assert.Nil(t, router.stateHandler)
		assert.Nil(t, router.stateSyncHandler)
	})
}

// TestRegisterHandlers tests handler registration
func TestRegisterHandlers(t *testing.T) {
	t.Run("RegisterPBFTHandler", func(t *testing.T) {
		router := NewMessageRouter()

		called := false
		handler := func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			called = true
			return nil
		}

		router.RegisterPBFTHandler(handler)
		assert.NotNil(t, router.pbftHandler)

		// Test handler
		require.NoError(t, router.pbftHandler(pb.ValidatorMessage_PREPARE, []byte("test"), peer.ID("peer-A")))
		assert.True(t, called)
	})

	t.Run("RegisterStateHandler", func(t *testing.T) {
		router := NewMessageRouter()

		called := false
		handler := func(update *pb.StateUpdate) error {
			called = true
			return nil
		}

		router.RegisterStateHandler(handler)
		assert.NotNil(t, router.stateHandler)

		// Test handler
		require.NoError(t, router.stateHandler(&pb.StateUpdate{}))
		assert.True(t, called)
	})

	t.Run("RegisterStateSyncHandler", func(t *testing.T) {
		router := NewMessageRouter()

		called := false
		var receivedSender peer.ID
		handler := func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			called = true
			receivedSender = sender
			return nil
		}

		router.RegisterStateSyncHandler(handler)
		assert.NotNil(t, router.stateSyncHandler)

		// Test handler
		require.NoError(t, router.stateSyncHandler(pb.ValidatorMessage_STATE_SYNC_REQUEST, []byte("test"), peer.ID("peer-A")))
		assert.True(t, called)
		assert.Equal(t, peer.ID("peer-A"), receivedSender)
	})

	t.Run("ReplaceHandlers", func(t *testing.T) {
		router := NewMessageRouter()

		handler1 := func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			return nil
		}
		handler2 := func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			return errors.New("handler2")
		}

		router.RegisterPBFTHandler(handler1)
		router.RegisterPBFTHandler(handler2) // Replace

		// Test that handler2 is active
		err := router.pbftHandler(pb.ValidatorMessage_PREPARE, []byte("test"), peer.ID("peer-A"))
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "handler2")
	})
}

// TestRouteMessage tests message routing
func TestRouteMessage(t *testing.T) {
	// Create a dummy peer ID for testing
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	t.Run("RoutePrePrepareMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)
		var receivedPayload []byte

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			receivedPayload = payload
			return nil
		})

		// Create message
		request := &pb.Request{
			RequestId: "test-request",
			Operation: pb.TicketOperation_VALIDATE,
		}
		payload, err := proto.Marshal(request)
		require.NoError(t, err)

		data := signTestMessage(t, pb.ValidatorMessage_PRE_PREPARE, payload)

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_PRE_PREPARE, receivedType)
		assert.Equal(t, data, receivedPayload)
	})

	t.Run("RoutePrepareMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		var receivedSender peer.ID

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			receivedSender = sender
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("prepare-payload"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_PREPARE, receivedType)
		assert.Equal(t, senderID, receivedSender)
	})

	t.Run("RouteCommitMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_COMMIT, []byte("commit-payload"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_COMMIT, receivedType)
	})

	t.Run("RouteStateUpdateMessage", func(t *testing.T) {
		router := NewMessageRouter()

		var receivedUpdate *pb.StateUpdate

		router.RegisterStateHandler(func(update *pb.StateUpdate) error {
			receivedUpdate = update
			return nil
		})

		stateUpdate := &pb.StateUpdate{
			NodeId: "test-node",
		}
		payload, err := proto.Marshal(stateUpdate)
		require.NoError(t, err)

		data := signTestMessage(t, pb.ValidatorMessage_STATE_UPDATE, payload)

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		require.NotNil(t, receivedUpdate)
		assert.Equal(t, "test-node", receivedUpdate.NodeId)
	})

	t.Run("RouteClientRequest", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_CLIENT_REQUEST, []byte("client-request"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_CLIENT_REQUEST, receivedType)
	})

	t.Run("RouteStateSyncRequest", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)
		var receivedSender peer.ID

		router.RegisterStateSyncHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			receivedSender = sender
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_STATE_SYNC_REQUEST, []byte("sync-request"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_STATE_SYNC_REQUEST, receivedType)
		assert.Equal(t, senderID, receivedSender)
	})

	t.Run("RouteStateSyncResponse", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterStateSyncHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_STATE_SYNC_RESPONSE, []byte("sync-response"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_STATE_SYNC_RESPONSE, receivedType)
	})
}

// TestRouteMessageErrors tests error conditions
func TestRouteMessageErrors(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	t.Run("InvalidMessageData", func(t *testing.T) {
		router := NewMessageRouter()

		err := router.RouteMessage([]byte("invalid-protobuf-data"), senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to deserialize")
	})

	t.Run("PBFTHandlerNotRegistered", func(t *testing.T) {
		router := NewMessageRouter()

		data := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("test"))

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no PBFT handler registered")
	})

	t.Run("StateHandlerNotRegistered", func(t *testing.T) {
		router := NewMessageRouter()

		stateUpdate := &pb.StateUpdate{
			NodeId: "test",
		}
		payload, err := proto.Marshal(stateUpdate)
		require.NoError(t, err)

		data := signTestMessage(t, pb.ValidatorMessage_STATE_UPDATE, payload)

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no state handler registered")
	})

	t.Run("StateSyncHandlerNotRegistered", func(t *testing.T) {
		router := NewMessageRouter()

		data := signTestMessage(t, pb.ValidatorMessage_STATE_SYNC_REQUEST, []byte("test"))

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no state sync handler registered")
	})

	t.Run("HandlerReturnsError", func(t *testing.T) {
		router := NewMessageRouter()

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			return errors.New("handler error")
		})

		data := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("test"))

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "handler error")
	})

	t.Run("InvalidStateUpdatePayload", func(t *testing.T) {
		router := NewMessageRouter()

		router.RegisterStateHandler(func(update *pb.StateUpdate) error {
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_STATE_UPDATE, []byte("invalid-state-update"))

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "failed to unmarshal state update")
	})
}

// TestViewChangeCheckpointHeartbeatRouting tests that VIEW_CHANGE, CHECKPOINT,
// and HEARTBEAT messages are routed to the PBFT handler
func TestViewChangeCheckpointHeartbeatRouting(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	t.Run("ViewChangeMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_VIEW_CHANGE, []byte("view-change"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_VIEW_CHANGE, receivedType)
	})

	t.Run("NewViewMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_NEW_VIEW, []byte("new-view"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_NEW_VIEW, receivedType)
	})

	t.Run("CheckpointMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		data := signTestMessage(t, pb.ValidatorMessage_CHECKPOINT, []byte("checkpoint"))

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_CHECKPOINT, receivedType)
	})

	t.Run("HeartbeatMessage", func(t *testing.T) {
		router := NewMessageRouter()

		receivedType := pb.ValidatorMessage_Type(-1)

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			receivedType = msgType
			return nil
		})

		msg := &pb.ValidatorMessage{
			Type:    pb.ValidatorMessage_HEARTBEAT,
			Payload: []byte("heartbeat"),
		}
		data, err := proto.Marshal(msg)
		require.NoError(t, err)

		err = router.RouteMessage(data, senderID)
		require.NoError(t, err)
		assert.Equal(t, pb.ValidatorMessage_HEARTBEAT, receivedType)
	})

	t.Run("NoPBFTHandlerRegistered", func(t *testing.T) {
		router := NewMessageRouter()

		data := signTestMessage(t, pb.ValidatorMessage_VIEW_CHANGE, []byte("view-change"))

		err = router.RouteMessage(data, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "no PBFT handler registered")
	})
}

// TestMultipleMessageRouting tests routing multiple messages
func TestMultipleMessageRouting(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	t.Run("RouteMultipleMessages", func(t *testing.T) {
		router := NewMessageRouter()

		pbftCount := 0
		stateCount := 0

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			pbftCount++
			return nil
		})

		router.RegisterStateHandler(func(update *pb.StateUpdate) error {
			stateCount++
			return nil
		})

		// Send PBFT messages
		for i := 0; i < 5; i++ {
			data := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("test"))
			require.NoError(t, router.RouteMessage(data, senderID))
		}

		// Send state messages
		for i := 0; i < 3; i++ {
			stateUpdate := &pb.StateUpdate{NodeId: "test"}
			payload, err := proto.Marshal(stateUpdate)
			require.NoError(t, err)

			data := signTestMessage(t, pb.ValidatorMessage_STATE_UPDATE, payload)
			require.NoError(t, router.RouteMessage(data, senderID))
		}

		assert.Equal(t, 5, pbftCount)
		assert.Equal(t, 3, stateCount)
	})
}

// TestConcurrentRouting tests thread safety
func TestConcurrentRouting(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	t.Run("ConcurrentMessageRouting", func(t *testing.T) {
		router := NewMessageRouter()

		count := 0
		var mu sync.Mutex

		router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
			mu.Lock()
			count++
			mu.Unlock()
			return nil
		})

		done := make(chan bool)
		for i := 0; i < 10; i++ {
			signed := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("test"))
			go func() {
				assert.NoError(t, router.RouteMessage(signed, senderID))
				done <- true
			}()
		}

		for i := 0; i < 10; i++ {
			<-done
		}

		mu.Lock()
		finalCount := count
		mu.Unlock()

		assert.Equal(t, 10, finalCount)
	})
}

// TestRouteGossipMessage verifies that GOSSIP envelopes reach the gossip
// handler. The outer envelope is intentionally unsigned: relays cannot re-sign
// the origin's message, so authenticity is carried by the signed payload
// inside the GossipMessage (verified by the application handler).
func TestRouteGossipMessage(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	router := NewMessageRouter()

	var gotPayload []byte
	var gotSender peer.ID
	router.RegisterGossipHandler(func(payload []byte, sender peer.ID) error {
		gotPayload = payload
		gotSender = sender
		return nil
	})

	gossipPayload := []byte("gossip-payload")
	data, err := proto.Marshal(&pb.ValidatorMessage{
		Type:    pb.ValidatorMessage_GOSSIP,
		Payload: gossipPayload,
	})
	require.NoError(t, err)

	err = router.RouteMessage(data, senderID)
	require.NoError(t, err)
	assert.Equal(t, gossipPayload, gotPayload)
	assert.Equal(t, senderID, gotSender)
}

// TestRouteGossipWithoutHandler verifies the routing error when the
// application forgot to register a gossip handler.
func TestRouteGossipWithoutHandler(t *testing.T) {
	router := NewMessageRouter()

	data, err := proto.Marshal(&pb.ValidatorMessage{
		Type:    pb.ValidatorMessage_GOSSIP,
		Payload: []byte("gossip-payload"),
	})
	require.NoError(t, err)

	err = router.RouteMessage(data, peer.ID("peer-A"))
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "no gossip handler registered")
}

// TestRouteMessageRejectsBadSignature verifies that votes without a valid
// signature never reach a handler.
func TestRouteMessageRejectsBadSignature(t *testing.T) {
	_, pub, err := crypto.GenerateKeyPair(crypto.Ed25519, 2048)
	require.NoError(t, err)
	senderID, err := peer.IDFromPublicKey(pub)
	require.NoError(t, err)

	router := NewMessageRouter()
	router.RegisterPBFTHandler(func(msgType pb.ValidatorMessage_Type, payload []byte, sender peer.ID) error {
		return nil
	})

	t.Run("UnsignedVoteRejected", func(t *testing.T) {
		prepare, err := consensus.SerializePrepare(&consensus.PrepareMsg{
			View: 0, Sequence: 1, Digest: "abc", NodeID: "node1",
		})
		require.NoError(t, err)

		err = router.RouteMessage(prepare, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid signed message")
	})

	t.Run("TamperedVoteRejected", func(t *testing.T) {
		signed := signTestMessage(t, pb.ValidatorMessage_PREPARE, []byte("original"))

		msg, err := consensus.DeserializeValidatorMessage(signed)
		require.NoError(t, err)

		msg.Payload = []byte("tampered")
		tampered, err := consensus.SerializeValidatorMessage(msg)
		require.NoError(t, err)

		err = router.RouteMessage(tampered, senderID)
		assert.Error(t, err)
		assert.Contains(t, err.Error(), "invalid signed message")
	})
}
