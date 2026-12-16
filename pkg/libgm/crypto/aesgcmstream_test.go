package crypto

import (
	"bytes"
	"crypto/rand"
	"io"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDecryptedSize(t *testing.T) {
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	helper, err := NewAESGCMHelper(key)
	require.NoError(t, err)
	chunk := outgoingRawChunkSize - helper.gcm.NonceSize() - helper.gcm.Overhead()
	for _, size := range []int{1, 100, chunk - 1, chunk, chunk + 1, 3*chunk + 17} {
		data := make([]byte, size)
		_, _ = rand.Read(data)
		encrypted, err := helper.EncryptData(data)
		require.NoError(t, err)
		stream := helper.DecryptStream(io.NopCloser(bytes.NewReader(encrypted)))
		decryptedSize, err := stream.DecryptedSize(int64(len(encrypted)))
		require.NoError(t, err)
		assert.EqualValues(t, size, decryptedSize, "size %d", size)
		decrypted, err := io.ReadAll(stream)
		require.NoError(t, err)
		assert.Equal(t, data, decrypted, "size %d", size)
	}
}
