package crypto

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadOrCreateIdentityIsStableAcrossCalls(t *testing.T) {
	dir := t.TempDir()

	id1, err := LoadOrCreateIdentity(dir)
	require.NoError(t, err)

	id2, err := LoadOrCreateIdentity(dir)
	require.NoError(t, err)

	assert.Equal(t, id1.PublicKeyHex(), id2.PublicKeyHex(),
		"identity must be stable across restarts")
}

func TestLoadOrCreateIdentityIsUniquePerNode(t *testing.T) {
	dirA := t.TempDir()
	dirB := t.TempDir()

	idA, err := LoadOrCreateIdentity(dirA)
	require.NoError(t, err)

	idB, err := LoadOrCreateIdentity(dirB)
	require.NoError(t, err)

	assert.NotEqual(t, idA.PublicKeyHex(), idB.PublicKeyHex(),
		"two nodes must not share a signing key")
}

func TestIdentitySignVerify(t *testing.T) {
	id, err := LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	msg := []byte("PREPARE view=0 seq=1 digest=abc")
	sig := id.Sign(msg)

	assert.True(t, id.Verify(msg, sig))

	other, err := LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	assert.False(t, other.Verify(msg, sig),
		"a different node's key must not verify the signature")
}

func TestIdentityKeyFilePermissions(t *testing.T) {
	dir := t.TempDir()

	_, err := LoadOrCreateIdentity(dir)
	require.NoError(t, err)

	info, err := os.Stat(filepath.Join(dir, "consensus_key.json"))
	require.NoError(t, err)

	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm(),
		"consensus private key must not be world- or group-readable")
}

func TestPublicKeyFromHexRoundTrip(t *testing.T) {
	id, err := LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	pub, err := PublicKeyFromHex(id.PublicKeyHex())
	require.NoError(t, err)

	assert.Equal(t, id.PublicKey, pub)
}

func TestIdentityIsNotDerivedFromSharedSeed(t *testing.T) {
	// Two nodes with different data dirs must never share a key even when
	// DTVN_KEY_SEED is identical — otherwise any node could forge another's
	// consensus votes.
	t.Setenv("DTVN_KEY_SEED", "a-shared-cluster-seed")

	a, err := LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	b, err := LoadOrCreateIdentity(t.TempDir())
	require.NoError(t, err)

	assert.NotEqual(t, a.PublicKeyHex(), b.PublicKeyHex(),
		"consensus keys must not be derivable from the shared cluster seed")
}
