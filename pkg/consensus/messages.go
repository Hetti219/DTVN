package consensus

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"fmt"

	"github.com/Hetti219/DTVN/internal/crypto"
	pb "github.com/Hetti219/DTVN/proto"
	"google.golang.org/protobuf/proto"
)

// DeserializeValidatorMessage deserializes a ValidatorMessage from bytes
func DeserializeValidatorMessage(data []byte) (*pb.ValidatorMessage, error) {
	msg := &pb.ValidatorMessage{}
	if err := proto.Unmarshal(data, msg); err != nil {
		return nil, fmt.Errorf("failed to unmarshal ValidatorMessage: %w", err)
	}
	return msg, nil
}

// CanonicalSigningBytes returns the exact bytes covered by a message signature.
//
// The canonical form must be unambiguous: type, payload, timestamp and sender
// are all covered, so none of them can be altered in transit.
func CanonicalSigningBytes(msgType pb.ValidatorMessage_Type, payload []byte, timestamp int64, senderID string) []byte {
	h := sha256.New()

	var typeBuf [4]byte
	binary.BigEndian.PutUint32(typeBuf[:], uint32(msgType))
	h.Write(typeBuf[:])

	h.Write(payload)

	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(timestamp))
	h.Write(tsBuf[:])

	h.Write([]byte(senderID))

	return h.Sum(nil)
}

// SignMessage builds a signed ValidatorMessage envelope.
func SignMessage(id *crypto.Identity, msgType pb.ValidatorMessage_Type, payload []byte, timestamp int64) ([]byte, error) {
	if id == nil {
		return nil, fmt.Errorf("cannot sign message: nil identity")
	}

	msg := &pb.ValidatorMessage{
		Type:         msgType,
		Payload:      payload,
		Timestamp:    timestamp,
		SenderId:     id.NodeID,
		SenderPubkey: id.PublicKey,
	}

	sig := id.Sign(CanonicalSigningBytes(msgType, payload, timestamp, id.NodeID))
	msg.Signature = sig

	return proto.Marshal(msg)
}

// VerifyMessage deserializes and verifies a signed ValidatorMessage.
func VerifyMessage(data []byte) (*pb.ValidatorMessage, error) {
	msg, err := DeserializeValidatorMessage(data)
	if err != nil {
		return nil, err
	}

	if len(msg.SenderPubkey) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid sender public key length %d", len(msg.SenderPubkey))
	}
	if len(msg.Signature) != ed25519.SignatureSize {
		return nil, fmt.Errorf("invalid signature length %d", len(msg.Signature))
	}

	pub := ed25519.PublicKey(msg.SenderPubkey)
	canonical := CanonicalSigningBytes(msg.Type, msg.Payload, msg.Timestamp, msg.SenderId)

	if !ed25519.Verify(pub, canonical, msg.Signature) {
		return nil, fmt.Errorf("signature verification failed for sender %s", msg.SenderId)
	}

	return msg, nil
}

// SerializeValidatorMessage marshals an already-built ValidatorMessage.
func SerializeValidatorMessage(msg *pb.ValidatorMessage) ([]byte, error) {
	data, err := proto.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal ValidatorMessage: %w", err)
	}
	return data, nil
}

// operationToProto converts a string operation name to the protobuf TicketOperation enum.
// Using a switch avoids a map lookup into pb.TicketOperation_value on every serialization.
func operationToProto(op string) pb.TicketOperation {
	switch op {
	case "CONSUME":
		return pb.TicketOperation_CONSUME
	case "DISPUTE":
		return pb.TicketOperation_DISPUTE
	case "QUERY":
		return pb.TicketOperation_QUERY
	default:
		return pb.TicketOperation_VALIDATE
	}
}

// SerializePrePrepare serializes a PrePrepareMsg to protobuf format
func SerializePrePrepare(msg *PrePrepareMsg) ([]byte, error) {
	// Convert Request to protobuf Request
	reqProto := &pb.Request{
		RequestId:  msg.Request.RequestID,
		TicketId:   msg.Request.TicketID,
		Operation:  operationToProto(msg.Request.Operation),
		TicketData: msg.Request.Data,
		Timestamp:  msg.Request.Timestamp,
		NodeId:     msg.Request.NodeID,
	}

	prePrepare := &pb.PrePrepare{
		View:     msg.View,
		Sequence: msg.Sequence,
		Digest:   []byte(msg.Digest),
		Request:  reqProto,
	}

	data, err := proto.Marshal(prePrepare)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal PrePrepare: %w", err)
	}

	return data, nil
}

// DeserializePrePrepare deserializes a PrePrepareMsg from protobuf format
func DeserializePrePrepare(data []byte) (*PrePrepareMsg, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("cannot deserialize PrePrepare: empty payload")
	}

	prePrepare := &pb.PrePrepare{}
	if err := proto.Unmarshal(data, prePrepare); err != nil {
		return nil, fmt.Errorf("failed to unmarshal PrePrepare: %w", err)
	}

	// Check that Request is not nil (required field for PrePrepare)
	if prePrepare.Request == nil {
		return nil, fmt.Errorf("invalid PrePrepare message: Request field is nil")
	}

	// Convert back to internal format
	req := &Request{
		RequestID: prePrepare.Request.RequestId,
		TicketID:  prePrepare.Request.TicketId,
		Operation: prePrepare.Request.Operation.String(),
		Data:      prePrepare.Request.TicketData,
		Timestamp: prePrepare.Request.Timestamp,
		NodeID:    prePrepare.Request.NodeId,
	}
	// Fall back to the legacy client_signature smuggling for messages written
	// before the node_id field existed.
	if req.NodeID == "" {
		req.NodeID = string(prePrepare.Request.ClientSignature)
	}

	return &PrePrepareMsg{
		View:     prePrepare.View,
		Sequence: prePrepare.Sequence,
		Digest:   string(prePrepare.Digest),
		Request:  req,
	}, nil
}

// SerializePrepare serializes a PrepareMsg to protobuf format
func SerializePrepare(msg *PrepareMsg) ([]byte, error) {
	prepare := &pb.Prepare{
		View:     msg.View,
		Sequence: msg.Sequence,
		Digest:   []byte(msg.Digest),
		NodeId:   msg.NodeID,
	}

	data, err := proto.Marshal(prepare)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Prepare: %w", err)
	}

	return data, nil
}

// DeserializePrepare deserializes a PrepareMsg from protobuf format
func DeserializePrepare(data []byte) (*PrepareMsg, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("cannot deserialize Prepare: empty payload")
	}

	prepare := &pb.Prepare{}
	if err := proto.Unmarshal(data, prepare); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Prepare: %w", err)
	}

	return &PrepareMsg{
		View:     prepare.View,
		Sequence: prepare.Sequence,
		Digest:   string(prepare.Digest),
		NodeID:   prepare.NodeId,
	}, nil
}

// SerializeCommit serializes a CommitMsg to protobuf format
func SerializeCommit(msg *CommitMsg) ([]byte, error) {
	commit := &pb.Commit{
		View:     msg.View,
		Sequence: msg.Sequence,
		Digest:   []byte(msg.Digest),
		NodeId:   msg.NodeID,
	}

	data, err := proto.Marshal(commit)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Commit: %w", err)
	}

	return data, nil
}

// DeserializeCommit deserializes a CommitMsg from protobuf format
func DeserializeCommit(data []byte) (*CommitMsg, error) {
	commit := &pb.Commit{}
	if err := proto.Unmarshal(data, commit); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Commit: %w", err)
	}

	return &CommitMsg{
		View:     commit.View,
		Sequence: commit.Sequence,
		Digest:   string(commit.Digest),
		NodeID:   commit.NodeId,
	}, nil
}

// SerializeRequest serializes a Request to protobuf format
func SerializeRequest(req *Request) ([]byte, error) {
	reqProto := &pb.Request{
		RequestId:  req.RequestID,
		TicketId:   req.TicketID,
		Operation:  operationToProto(req.Operation),
		TicketData: req.Data,
		Timestamp:  req.Timestamp,
		NodeId:     req.NodeID,
	}

	data, err := proto.Marshal(reqProto)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Request: %w", err)
	}

	return data, nil
}

// DeserializeRequest deserializes a Request from protobuf format
func DeserializeRequest(data []byte) (*Request, error) {
	reqProto := &pb.Request{}
	if err := proto.Unmarshal(data, reqProto); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Request: %w", err)
	}

	out := &Request{
		RequestID: reqProto.RequestId,
		TicketID:  reqProto.TicketId,
		Operation: reqProto.Operation.String(),
		Data:      reqProto.TicketData,
		Timestamp: reqProto.Timestamp,
		NodeID:    reqProto.NodeId,
	}
	// Fall back to the legacy client_signature smuggling for messages written
	// before the node_id field existed.
	if out.NodeID == "" {
		out.NodeID = string(reqProto.ClientSignature)
	}
	return out, nil
}

// SerializeViewChange serializes a ViewChangeMsg to protobuf format
func SerializeViewChange(msg *ViewChangeMsg) ([]byte, error) {
	viewChange := &pb.ViewChange{
		NewView: msg.NewView,
		NodeId:  msg.NodeID,
	}

	data, err := proto.Marshal(viewChange)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal ViewChange: %w", err)
	}

	return data, nil
}

// DeserializeViewChange deserializes a ViewChangeMsg from protobuf format
func DeserializeViewChange(data []byte) (*ViewChangeMsg, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("cannot deserialize ViewChange: empty payload")
	}

	viewChange := &pb.ViewChange{}
	if err := proto.Unmarshal(data, viewChange); err != nil {
		return nil, fmt.Errorf("failed to unmarshal ViewChange: %w", err)
	}

	return &ViewChangeMsg{
		NewView: viewChange.NewView,
		NodeID:  viewChange.NodeId,
	}, nil
}

// SerializeNewView serializes a NewViewMsg to protobuf format.
func SerializeNewView(msg *NewViewMsg) ([]byte, error) {
	newView := &pb.NewView{
		NewView:             msg.NewView,
		NodeId:              msg.NodeID,
		PreparedCertificate: msg.PreparedCertificate,
	}

	data, err := proto.Marshal(newView)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal NewView: %w", err)
	}

	return data, nil
}

// DeserializeNewView deserializes a NewViewMsg from protobuf format.
func DeserializeNewView(data []byte) (*NewViewMsg, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("cannot deserialize NewView: empty payload")
	}

	newView := &pb.NewView{}
	if err := proto.Unmarshal(data, newView); err != nil {
		return nil, fmt.Errorf("failed to unmarshal NewView: %w", err)
	}

	return &NewViewMsg{
		NewView:             newView.NewView,
		NodeID:              newView.NodeId,
		PreparedCertificate: newView.PreparedCertificate,
	}, nil
}

// SerializeCheckpoint serializes a Checkpoint to protobuf format
func SerializeCheckpoint(ckpt *Checkpoint) ([]byte, error) {
	checkpoint := &pb.Checkpoint{
		Sequence:    ckpt.Sequence,
		StateDigest: []byte(ckpt.StateDigest),
		NodeId:      ckpt.NodeID,
		Timestamp:   ckpt.Timestamp,
	}

	data, err := proto.Marshal(checkpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal Checkpoint: %w", err)
	}

	return data, nil
}

// DeserializeCheckpoint deserializes a Checkpoint from protobuf format
func DeserializeCheckpoint(data []byte) (*Checkpoint, error) {
	if len(data) == 0 {
		return nil, fmt.Errorf("cannot deserialize Checkpoint: empty payload")
	}

	checkpoint := &pb.Checkpoint{}
	if err := proto.Unmarshal(data, checkpoint); err != nil {
		return nil, fmt.Errorf("failed to unmarshal Checkpoint: %w", err)
	}

	return &Checkpoint{
		Sequence:    checkpoint.Sequence,
		StateDigest: string(checkpoint.StateDigest),
		NodeID:      checkpoint.NodeId,
		Timestamp:   checkpoint.Timestamp,
	}, nil
}
