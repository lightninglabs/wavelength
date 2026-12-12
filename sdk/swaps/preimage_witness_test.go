package swaps

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestDeserializeWitnessBoundsAllocations verifies that a serialized witness
// cannot claim more items, or longer items, than its remaining bytes.
func TestDeserializeWitnessBoundsAllocations(t *testing.T) {
	t.Parallel()

	encode := func(count, itemLen uint64, payload []byte) []byte {
		var buf bytes.Buffer
		require.NoError(t, wire.WriteVarInt(&buf, 0, count))
		require.NoError(t, wire.WriteVarInt(&buf, 0, itemLen))
		buf.Write(payload)

		return buf.Bytes()
	}

	_, err := deserializeWitness(encode(1<<40, 1, []byte{1}))
	require.ErrorContains(t, err, "witness count")

	_, err = deserializeWitness(encode(1, 1<<40, []byte{1}))
	require.ErrorContains(t, err, "item 0 length")

	items, err := deserializeWitness(encode(1, 2, []byte{7, 8}))
	require.NoError(t, err)
	require.Equal(t, [][]byte{{7, 8}}, items)
}
