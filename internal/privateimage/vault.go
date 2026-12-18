// Package privateimage handles the bytes of a single immutable private image.
// It never creates ordinary file grants, upload URLs, or derivative jobs.
package privateimage

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/google/uuid"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/clamav"
)

type Ref struct{ Subject, Version uuid.UUID }
type Action string

const (
	Upload     Action = "upload"
	View       Action = "view"
	Delete     Action = "delete"
	maxInput          = 8 << 20
	maxStored         = 16 << 20
	maxWrapped        = 4096
	maxPreview        = maxStored - maxWrapped - 64
)

var (
	ErrDenied      = errors.New("private image access denied")
	ErrRejected    = errors.New("private image rejected")
	ErrUnavailable = errors.New("private image unavailable")
)

// Authority is scoped to one authenticated actor and purpose. Account checks
// the subject, current or staged version, action, MFA and activity grant on
// every call. It must reserve the version before upload and retire access
// before requesting deletion. Never reuse a version after deletion.
type Authority func(context.Context, Ref, Action) (time.Time, error)
type Objects interface {
	PutOnce(context.Context, string, io.Reader, int64, string) (assets.BlobProperties, error)
	Open(context.Context, string, assets.ByteRange, string) (assets.BlobDownload, error)
	Delete(context.Context, string) error
}

// Keys wraps a DEK for one immutable version. Account controls access to the
// version key and holds its durable envelope under a non-exportable key.
type Keys interface {
	Wrap(context.Context, []byte) ([]byte, error)
	Unwrap(context.Context, []byte) ([]byte, error)
}
type Vault struct {
	objects Objects
	scanner clamav.Scanner
	keys    Keys
	check   Authority
}

func New(o Objects, s clamav.Scanner, k Keys, a Authority) (*Vault, error) {
	if o == nil || s == nil || k == nil || a == nil {
		return nil, ErrUnavailable
	}
	return &Vault{o, s, k, a}, nil
}
func (v *Vault) authorize(ctx context.Context, r Ref, a Action) error {
	if r.Subject == uuid.Nil || r.Version == uuid.Nil || ctx.Err() != nil {
		return ErrDenied
	}
	expires, err := v.check(ctx, r, a)
	if errors.Is(err, ErrUnavailable) {
		return ErrUnavailable
	}
	if err != nil || !time.Now().Before(expires) || ctx.Err() != nil {
		return ErrDenied
	}
	return nil
}
func (r Ref) binding() []byte {
	return []byte("private-passport-image/v1/" + r.Subject.String() + "/" + r.Version.String())
}
func objectKey(r Ref) string { return fmt.Sprintf("private-images/v1/%x", sha256.Sum256(r.binding())) }
func imageCipher(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, ErrUnavailable
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, ErrUnavailable
	}
	return cipher.NewGCMWithRandomNonce(block)
}

// Store runs on an isolated worker. A successful return only makes this
// version eligible for activation by Account. Failed or ambiguous writes must
// be reconciled by their reserved version before the staging deadline.
func (v *Vault) Store(ctx context.Context, r Ref, src io.Reader) error {
	return v.StoreLimited(ctx, r, src, maxPreview)
}

// StoreLimited imposes a tighter ceiling on the normalized preview before
// key wrapping or object creation. The original input bound still applies.
func (v *Vault) StoreLimited(ctx context.Context, r Ref, src io.Reader, maxJPEG int) error {
	if err := v.authorize(ctx, r, Upload); err != nil {
		return err
	}
	if src == nil || maxJPEG <= 0 {
		return ErrRejected
	}
	raw, err := io.ReadAll(io.LimitReader(src, maxInput+1))
	defer clear(raw)
	if err != nil || len(raw) == 0 || len(raw) > maxInput {
		return ErrRejected
	}
	name, err := v.scanner.Scan(ctx, bytes.NewReader(raw), int64(len(raw)))
	if name != "" || errors.Is(err, clamav.ErrInfected) {
		return ErrRejected
	}
	if err != nil || ctx.Err() != nil {
		return ErrUnavailable
	}
	jpegData, err := normalize(raw, maxJPEG)
	if err != nil {
		return err
	}
	defer clear(jpegData)
	return v.seal(ctx, r, jpegData)
}

// Only normalized JPEGs reach the encrypted object store.
func (v *Vault) seal(ctx context.Context, r Ref, jpegData []byte) error {
	if ctx.Err() != nil {
		return ErrUnavailable
	}
	key := make([]byte, 32)
	defer clear(key)
	rand.Read(key)
	aead, err := imageCipher(key)
	if err != nil {
		return err
	}
	wrapped, err := v.keys.Wrap(ctx, key)
	if err != nil || len(wrapped) < 32 || len(wrapped) > maxWrapped {
		return ErrUnavailable
	}
	// Version, wrapped-key length, key envelope, then nonce and sealed JPEG.
	header := binary.BigEndian.AppendUint16([]byte{1}, uint16(len(wrapped)))
	header = append(header, wrapped...)
	data := aead.Seal(header, nil, jpegData, append(r.binding(), header...))
	if len(data) > maxStored {
		return ErrRejected
	}
	if err = v.authorize(ctx, r, Upload); err != nil {
		return err
	}
	props, err := v.objects.PutOnce(ctx, objectKey(r), bytes.NewReader(data), int64(len(data)), "application/octet-stream")
	if err != nil || props.Size != int64(len(data)) {
		return ErrUnavailable
	}
	return v.authorize(ctx, r, Upload)
}

// Preview returns one normalized JPEG for an immediate private response.
// The caller must clear the returned buffer and must never cache its contents.
func (v *Vault) Preview(ctx context.Context, r Ref) ([]byte, error) {
	if err := v.authorize(ctx, r, View); err != nil {
		return nil, err
	}
	d, err := v.objects.Open(ctx, objectKey(r), assets.ByteRange{}, "")
	if err != nil || d.Body == nil {
		return nil, ErrUnavailable
	}
	defer d.Body.Close()
	if d.Size < 3 || d.Size > maxStored {
		return nil, ErrUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(d.Body, d.Size+1))
	if err != nil || int64(len(data)) != d.Size || data[0] != 1 {
		return nil, ErrUnavailable
	}
	n := int(binary.BigEndian.Uint16(data[1:3]))
	if n < 32 || n > maxWrapped || 3+n >= len(data) {
		return nil, ErrUnavailable
	}
	if err = v.authorize(ctx, r, View); err != nil {
		return nil, err
	}
	key, err := v.keys.Unwrap(ctx, data[3:3+n])
	defer clear(key)
	if err != nil {
		return nil, ErrUnavailable
	}
	aead, err := imageCipher(key)
	if err != nil {
		return nil, ErrUnavailable
	}
	plain, err := aead.Open(nil, nil, data[3+n:], append(r.binding(), data[:3+n]...))
	if err != nil {
		return nil, ErrUnavailable
	}
	if err = v.authorize(ctx, r, View); err != nil {
		clear(plain)
		return nil, err
	}
	return plain, nil
}
func (v *Vault) Remove(ctx context.Context, r Ref) error {
	if err := v.authorize(ctx, r, Delete); err != nil {
		return err
	}
	if err := v.objects.Delete(ctx, objectKey(r)); err != nil {
		return ErrUnavailable
	}
	return nil
}
