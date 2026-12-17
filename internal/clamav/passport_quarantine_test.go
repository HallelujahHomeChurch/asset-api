package clamav

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"image/png"
	"time"
)

// I0 only. Account supplies a fresh decision for each preview. No upload
// route, persistent key, storage grant or public derivative is created.
type imageGrant struct {
	subject, version, purpose string
	expires                   time.Time
	active, verified          bool
}
type sealedImage struct{ wrapped, data []byte }

func (g imageGrant) binding() []byte {
	b, _ := json.Marshal([3]string{g.subject, g.version, g.purpose})
	return b
}

func probeAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// The isolation boundary is a bounded in-memory PNG. The scanner receives the
// original stream before metadata is removed. The KEK stands in for a KMS.
func sealScan(ctx context.Context, scanner Scanner, kek []byte, g imageGrant, raw []byte) (*sealedImage, error) {
	if scanner == nil {
		return nil, errors.New("scanner required")
	}
	if len(raw) > 2<<20 {
		return nil, errors.New("size")
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(raw))
	if err != nil || int64(cfg.Width)*int64(cfg.Height) > 12_000_000 {
		return nil, errors.New("invalid image")
	}
	if name, err := scanner.Scan(ctx, bytes.NewReader(raw), int64(len(raw))); err != nil || name != "" {
		return nil, errors.New("scan rejected")
	}
	img, err := png.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var normalized bytes.Buffer
	defer func() { clear(normalized.Bytes()) }()
	if err = png.Encode(&normalized, img); err != nil {
		return nil, err
	}
	wrap, err := probeAEAD(kek)
	if err != nil {
		return nil, err
	}
	key := make([]byte, 32)
	defer clear(key)
	rand.Read(key)
	aead, err := probeAEAD(key)
	if err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	return &sealedImage{wrapped: wrap.Seal(nil, nil, key, g.binding()), data: aead.Seal(nil, nil, normalized.Bytes(), g.binding())}, nil
}

func (im *sealedImage) open(kek []byte, g imageGrant, now time.Time) ([]byte, error) {
	if !g.active || !g.verified || !now.Before(g.expires) || g.subject == "" || g.version == "" || g.purpose != "passport-check" {
		return nil, errors.New("denied")
	}
	wrap, err := probeAEAD(kek)
	if err != nil {
		return nil, err
	}
	key, err := wrap.Open(nil, nil, im.wrapped, g.binding())
	if err != nil {
		return nil, err
	}
	defer clear(key)
	aead, err := probeAEAD(key)
	if err != nil {
		return nil, err
	}
	return aead.Open(nil, nil, im.data, g.binding())
}
