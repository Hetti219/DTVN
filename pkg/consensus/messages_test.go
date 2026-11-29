package consensus

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Hetti219/DTVN/internal/crypto"
	pb "github.com/Hetti219/DTVN/proto"
)

func TestSignAndVerifyRoundTrip(t *testing.T) {
	id, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	id.NodeID = "node0"

	payload := []byte("prepare-payload")
	data, err := SignMessage(id, pb.ValidatorMessage_PREPARE, payload, 1700000000)
	require.NoError(t, err)

	msg, err := VerifyMessage(data)
	require.NoError(t, err)

	assert.Equal(t, pb.ValidatorMessage_PREPARE, msg.Type)
	assert.Equal(t, payload, msg.Payload)
	assert.Equal(t, id.NodeID, msg.SenderId)
	assert.Equal(t, int64(1700000000), msg.Timestamp)
	assert.Len(t, msg.SenderPubkey, 32)
}

func TestVerifyMessageRejectsTamperedPayload(t *testing.T) {
	id, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	id.NodeID = "node0"

	data, err := SignMessage(id, pb.ValidatorMessage_PREPARE, []byte("original"), 1)
	require.NoError(t, err)

	msg, err := DeserializeValidatorMessage(data)
	require.NoError(t, err)

	msg.Payload = []byte("tampered")
	tampered, err := SerializeValidatorMessage(msg)
	require.NoError(t, err)

	_, err = VerifyMessage(tampered)
	assert.Error(t, err, "tampered payload must not verify")
}

func TestVerifyMessageRejectsWrongSigner(t *testing.T) {
	signer, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)
	signer.NodeID = "node0"

	other, err := crypto.LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	// Sign with `signer` but advertise `other`'s public key.
	data, err := SignMessage(signer, pb.ValidatorMessage_COMMIT, []byte("payload"), 1)
	require.NoError(t, err)

	msg, err := DeserializeValidatorMessage(data)
	require.NoError(t, err)

	msg.SenderPubkey = other.PublicKey
	forged, err := SerializeValidatorMessage(msg)
	require.NoError(t, err)

	_, err = VerifyMessage(forged)
	assert.Error(t, err, "signature must not verify under a substituted public key")
}

func TestVerifyMessageRejectsMissingSignature(t *testing.T) {
	_, err := VerifyMessage([]byte("not-a-protobuf"))
	assert.Error(t, err)
}
