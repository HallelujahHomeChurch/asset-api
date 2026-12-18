package main

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"strings"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/clamav"
	"hhc/asset-api/internal/privateimage"
)

// No file, provider, or worker credentials. The wrapper is pinned to the
// lifetime of this synthetic process. Restarting also drops all ciphertext.
type processKey struct{ aead cipher.AEAD }

func newKey() (processKey, error) {
	var key [32]byte
	defer clear(key[:])
	rand.Read(key[:])
	block, err := aes.NewCipher(key[:])
	if err != nil {
		return processKey{}, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	return processKey{aead}, err
}
func (k processKey) Wrap(_ context.Context, data []byte) ([]byte, error) {
	return k.aead.Seal(nil, nil, data, nil), nil
}
func (k processKey) Unwrap(_ context.Context, data []byte) ([]byte, error) {
	return k.aead.Open(nil, nil, data, nil)
}

// The substitute accepts only predeclared synthetic inputs. It never
// represents a virus scan or a clean verdict to any production service.
type fixtureScanner map[string]bool

func fixtures(list string) (fixtureScanner, error) {
	hashes := strings.Split(list, ",")
	if len(hashes) > 8 {
		return nil, privateimage.ErrRejected
	}
	s := fixtureScanner{}
	for _, h := range hashes {
		if !hex64.MatchString(h) {
			return nil, privateimage.ErrRejected
		}
		s[h] = true
	}
	return s, nil
}
func (s fixtureScanner) Scan(ctx context.Context, src io.Reader, size int64) (string, error) {
	h := sha256.New()
	n, err := io.Copy(h, src)
	if err != nil || n != size || ctx.Err() != nil {
		return "", privateimage.ErrUnavailable
	}
	if !s[hex.EncodeToString(h.Sum(nil))] {
		return "outside-synthetic-fixtures", clamav.ErrInfected
	}
	return "", nil
}

// The pilot serializes requests. Keep nil tombstones so late writes never
// restore a version that was removed, even when delete arrived first.
type memoryObjects map[string][]byte

const maxVersions = 32

func (m memoryObjects) PutOnce(ctx context.Context, key string, r io.Reader, n int64, _ string) (assets.BlobProperties, error) {
	if _, exists := m[key]; exists || len(m) >= maxVersions || n <= 0 || n > maxImage+8192 {
		return assets.BlobProperties{}, privateimage.ErrUnavailable
	}
	b, err := io.ReadAll(io.LimitReader(r, n+1))
	if err != nil || int64(len(b)) != n || ctx.Err() != nil {
		return assets.BlobProperties{}, privateimage.ErrUnavailable
	}
	m[key] = b
	return assets.BlobProperties{Size: n}, nil
}
func (m memoryObjects) Open(ctx context.Context, key string, _ assets.ByteRange, _ string) (assets.BlobDownload, error) {
	b := m[key]
	if b == nil || ctx.Err() != nil {
		return assets.BlobDownload{}, privateimage.ErrUnavailable
	}
	return assets.BlobDownload{Body: io.NopCloser(bytes.NewReader(b)), Size: int64(len(b))}, nil
}
func (m memoryObjects) Delete(ctx context.Context, key string) error {
	if ctx.Err() != nil {
		return privateimage.ErrUnavailable
	}
	// If full, unknown versions already cannot be written.
	if _, exists := m[key]; exists || len(m) < maxVersions {
		clear(m[key])
		m[key] = nil
	}
	return nil
}
