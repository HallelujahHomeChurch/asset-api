package privateimage

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"hhc/asset-api/internal/storage/local"
)

type testKeys struct {
	cipher.AEAD
	after func()
}

func (k *testKeys) Wrap(_ context.Context, data []byte) ([]byte, error) {
	return k.Seal(nil, nil, data, nil), nil
}
func (k *testKeys) Unwrap(_ context.Context, data []byte) ([]byte, error) {
	if k.after != nil {
		k.after()
	}
	return k.Open(nil, nil, data, nil)
}

type testScanner struct {
	original []byte
	infected bool
}

func (s *testScanner) Scan(_ context.Context, r io.Reader, n int64) (string, error) {
	data, err := io.ReadAll(r)
	if err != nil || int64(len(data)) != n || !bytes.Equal(data, s.original) {
		return "", errors.New("scanner did not receive original image")
	}
	if s.infected {
		return "test-detection", nil
	}
	return "", nil
}
func testInput(t *testing.T, format string) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 100, 200))
	var buf bytes.Buffer
	if format == "png" {
		if err := png.Encode(&buf, img); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	if err := jpeg.Encode(&buf, img, nil); err != nil {
		t.Fatal(err)
	}
	// Synthetic comment marked as location data. Re-encoding must discard it.
	comment := []byte("GPS-SYNTHETIC")
	head := []byte{255, 216, 255, 254, 0, byte(len(comment) + 2)}
	return append(append(head, comment...), buf.Bytes()[2:]...)
}

func TestPrivateImage(t *testing.T) {
	for _, format := range []string{"jpeg", "png"} {
		t.Run(format, func(t *testing.T) {
			ctx := t.Context()
			root := t.TempDir()
			blobs, err := local.New(root, "", uuid.NewString())
			if err != nil {
				t.Fatal(err)
			}
			key := make([]byte, 32)
			rand.Read(key)
			block, _ := aes.NewCipher(key)
			aead, _ := cipher.NewGCMWithRandomNonce(block)
			keys := &testKeys{AEAD: aead}
			src := testInput(t, format)
			scanner := &testScanner{original: src}
			ref := Ref{Subject: uuid.New(), Version: uuid.New()}
			authorized := true
			check := func(_ context.Context, r Ref, action Action) (time.Time, error) {
				if !authorized {
					return time.Time{}, ErrDenied
				}
				return time.Now().Add(time.Minute), nil
			}
			v, err := New(blobs, scanner, keys, check)
			if err != nil {
				t.Fatal(err)
			}
			scanner.infected = true
			if err = v.Store(ctx, ref, bytes.NewReader(src)); !errors.Is(err, ErrRejected) {
				t.Fatal(err)
			}
			if contents, _ := os.ReadDir(root); len(contents) != 0 {
				t.Fatal("stored before scan")
			}
			scanner.infected = false
			if err = v.Store(ctx, ref, bytes.NewReader(src)); err != nil {
				t.Fatal(err)
			}
			if err = v.Store(ctx, ref, bytes.NewReader(src)); err == nil {
				t.Fatal("replaced immutable object")
			}
			raw, err := os.ReadFile(filepath.Join(root, objectKey(ref)))
			if err != nil || bytes.Contains(raw, src) || bytes.Contains(raw, []byte("GPS-SYNTHETIC")) {
				t.Fatal("unencrypted storage", err)
			}
			got, err := v.Preview(ctx, ref)
			if err != nil || bytes.Contains(got, []byte("GPS-SYNTHETIC")) {
				t.Fatal("preview", err)
			}
			if _, err = jpeg.Decode(bytes.NewReader(got)); err != nil {
				t.Fatal(err)
			}
			// Even a misissued authorization cannot open another subject's ciphertext.
			other := ref
			other.Subject = uuid.New()
			if _, err = v.Preview(ctx, other); err == nil {
				t.Fatal("subject swap")
			}
			keys.after = func() { authorized = false }
			if data, err := v.Preview(ctx, ref); !errors.Is(err, ErrDenied) || len(data) != 0 {
				t.Fatal("revoked during read", err)
			}
			if err = v.Remove(ctx, ref); !errors.Is(err, ErrDenied) {
				t.Fatal("unauthorized delete")
			}
			authorized = true
			if err = v.Remove(ctx, ref); err != nil {
				t.Fatal(err)
			}
			if _, err = v.Preview(ctx, ref); err == nil {
				t.Fatal("deleted image")
			}
		})
	}
}

func TestPrivateImageInvalidStructure(t *testing.T) {
	src := testInput(t, "jpeg")
	// An uploader must normalize orientation before removing EXIF.
	payload := []byte{'E', 'x', 'i', 'f', 0, 0, 'I', 'I', 42, 0, 8, 0, 0, 0, 1, 0, 0x12, 1, 3, 0, 1, 0, 0, 0, 6, 0, 0, 0, 0, 0, 0, 0}
	rotated := append(append([]byte{255, 216, 255, 225, 0, byte(len(payload) + 2)}, payload...), src[2:]...)
	for _, raw := range [][]byte{rotated, append(testInput(t, "png"), 1), []byte("invalid"), src[:len(src)-100]} {
		if _, err := normalize(raw, maxPreview); !errors.Is(err, ErrRejected) {
			t.Fatal("unsafe image accepted")
		}
	}
}

func TestImageGrantAndIntegrity(t *testing.T) {
	root := t.TempDir()
	objects, err := local.New(root, "", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	k := make([]byte, 32)
	rand.Read(k)
	block, _ := aes.NewCipher(k)
	wrap, _ := cipher.NewGCMWithRandomNonce(block)
	keys := &testKeys{AEAD: wrap}
	raw := testInput(t, "jpeg")
	scanner := &testScanner{original: raw}
	until := time.Now().Add(-time.Minute)
	allow := func(context.Context, Ref, Action) (time.Time, error) { return until, nil }
	if _, err := New(objects, nil, keys, allow); err == nil {
		t.Fatal("scanner missing")
	}
	vault, err := New(objects, scanner, keys, allow)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	ref := Ref{Subject: uuid.New(), Version: uuid.New()}
	if err = vault.Store(ctx, ref, bytes.NewReader(raw)); !errors.Is(err, ErrDenied) {
		t.Fatal("expired upload grant")
	}
	until = time.Now().Add(time.Minute)
	if err = vault.Store(ctx, ref, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, objectKey(ref))
	cipherData, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	next := ref
	next.Version = uuid.New()
	if err = vault.Store(ctx, next, bytes.NewReader(raw)); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(root, objectKey(next)), cipherData, 0600); err != nil {
		t.Fatal(err)
	}
	if data, err := vault.Preview(ctx, next); len(data) > 0 || !errors.Is(err, ErrUnavailable) {
		t.Fatal("version swap")
	}
	for _, i := range []int{0, 1, 3, len(cipherData) - 1} {
		modified := bytes.Clone(cipherData)
		modified[i] ^= 1
		if err = os.WriteFile(path, modified, 0600); err != nil {
			t.Fatal(err)
		}
		if data, err := vault.Preview(ctx, ref); len(data) > 0 || !errors.Is(err, ErrUnavailable) {
			t.Fatalf("accepted corruption at %d", i)
		}
	}
}

func TestSingleJPEG(t *testing.T) {
	src := testInput(t, "jpeg")
	if _, err := normalize(append(bytes.Clone(src), src...), maxPreview); !errors.Is(err, ErrRejected) {
		t.Fatal("accepted a second JPEG")
	}
	// An apparent end marker inside a length-delimited comment is data.
	withComment := append([]byte{255, 216, 255, 254, 0, 4, 255, 217}, src[2:]...)
	if _, err := normalize(withComment, maxPreview); err != nil {
		t.Fatal(err)
	}
}
func TestTransparentDocument(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 64, 64))
	for y := 16; y < 48; y++ {
		for x := 16; x < 48; x++ {
			img.SetNRGBA(x, y, color.NRGBA{A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	raw, err := normalize(buf.Bytes(), maxPreview)
	if err != nil {
		t.Fatal(err)
	}
	got, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	paper, _, _, _ := got.At(5, 5).RGBA()
	ink, _, _, _ := got.At(32, 32).RGBA()
	if paper < 0xf000 || ink > 0x1000 {
		t.Fatal("lost foreground/background contrast")
	}
}

func TestStoreLimitedRejectsExpandedJPEG(t *testing.T) {
	blobs, err := local.New(t.TempDir(), "", uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	src := testInput(t, "png")
	scanner := &testScanner{original: src}
	checks := 0
	v, err := New(blobs, scanner, &testKeys{}, func(context.Context, Ref, Action) (time.Time, error) {
		checks++
		return time.Now().Add(time.Minute), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// A small PNG can become a much larger JPEG. Never stage the latter.
	err = v.StoreLimited(t.Context(), Ref{uuid.New(), uuid.New()}, bytes.NewReader(src), len(src))
	if !errors.Is(err, ErrRejected) || checks != 1 {
		t.Fatal("expected rejection before key wrap and staging")
	}
}
