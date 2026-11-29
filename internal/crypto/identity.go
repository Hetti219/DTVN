package crypto

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// Identity is a node's consensus-signing identity.
//
// Unlike the libp2p host key (which is derived deterministically from
// DTVN_KEY_SEED so that peer IDs stay stable across restarts), this key is
// generated randomly on first use and persisted. It MUST NOT be derivable
// from a shared secret, otherwise any node could derive any other node's
// private key and forge consensus votes.
type Identity struct {
	NodeID     string             `json:"node_id"`
	PrivateKey ed25519.PrivateKey `json:"private_key"`
	PublicKey  ed25519.PublicKey  `json:"public_key"`
}

const identityFileName = "consensus_key.json"

// LoadOrCreateIdentity loads the node's consensus identity from dataDir,
// creating it on first use.
func LoadOrCreateIdentity(dataDir string) (*Identity, error) {
	path := filepath.Join(dataDir, identityFileName)

	data, err := os.ReadFile(path)
	if err == nil {
		var id Identity
		if err := json.Unmarshal(data, &id); err != nil {
			return nil, fmt.Errorf("failed to parse consensus identity: %w", err)
		}
		if len(id.PrivateKey) != ed25519.PrivateKeySize {
			return nil, fmt.Errorf("corrupt consensus identity: bad private key length %d", len(id.PrivateKey))
		}
		if len(id.PublicKey) != ed25519.PublicKeySize {
			return nil, fmt.Errorf("corrupt consensus identity: bad public key length %d", len(id.PublicKey))
		}
		return &id, nil
	}
	if !os.IsNotExist(err) {
		return nil, fmt.Errorf("failed to read consensus identity: %w", err)
	}

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("failed to generate consensus key: %w", err)
	}

	id := &Identity{PrivateKey: priv, PublicKey: pub}

	encoded, err := json.Marshal(id)
	if err != nil {
		return nil, fmt.Errorf("failed to encode consensus identity: %w", err)
	}

	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create data dir: %w", err)
	}
	if err := os.WriteFile(path, encoded, 0o600); err != nil {
		return nil, fmt.Errorf("failed to write consensus identity: %w", err)
	}

	return id, nil
}

// Sign signs message with the node's consensus private key.
func (i *Identity) Sign(message []byte) []byte {
	return ed25519.Sign(i.PrivateKey, message)
}

// Verify reports whether sig is a valid signature of message by this identity.
func (i *Identity) Verify(message []byte, sig []byte) bool {
	return ed25519.Verify(i.PublicKey, message, sig)
}

// PublicKeyHex returns the hex-encoded public key.
func (i *Identity) PublicKeyHex() string {
	return hex.EncodeToString(i.PublicKey)
}

// MarshalPublicKey returns the raw public key bytes.
func (i *Identity) MarshalPublicKey() ([]byte, error) {
	return i.PublicKey, nil
}

// PublicKeyFromHex parses a hex-encoded Ed25519 public key.
func PublicKeyFromHex(s string) (ed25519.PublicKey, error) {
	raw, err := hex.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("invalid public key hex: %w", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid public key size: expected %d, got %d", ed25519.PublicKeySize, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

// ClusterKeySeed returns the shared cluster seed used ONLY for deterministic
// libp2p host keys (stable peer IDs). Consensus signing keys MUST NOT be
// derived from this value — see Identity.
func ClusterKeySeed() string {
	if salt := os.Getenv("DTVN_KEY_SEED"); salt != "" {
		return salt
	}
	return "dtvn-validator-key-v1" // only for testing
}
