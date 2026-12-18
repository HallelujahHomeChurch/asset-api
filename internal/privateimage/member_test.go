package privateimage

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	pseudorand "math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestWrappingKeyScope(t *testing.T) {
	ref := Ref{uuid.New(), uuid.New()}
	keys := memberKeys{make([]byte, 32), ref}
	rand.Read(keys.key)
	defer clear(keys.key)
	dek := make([]byte, 32)
	rand.Read(dek)
	defer clear(dek)
	first, err := keys.Wrap(t.Context(), dek)
	require.NoError(t, err)
	second, err := keys.Wrap(t.Context(), dek)
	require.NoError(t, err)
	require.False(t, bytes.Equal(first, second))
	for _, other := range []memberKeys{
		{keys.key, Ref{ref.Subject, uuid.New()}},
		{keys.key, Ref{uuid.New(), ref.Version}},
		{make([]byte, 32), ref},
	} {
		if p, err := other.Unwrap(t.Context(), first); err == nil || len(p) != 0 {
			t.Fatal("accepted mismatched wrapping context")
		}
	}
}

func TestMemberWireRejectsInvalidFields(t *testing.T) {
	exchange := Exchange{Check: func(context.Context, []byte) (time.Time, error) { t.Fatal("reached Account"); return time.Time{}, nil }}
	grant := fmt.Sprintf(`"subjectId":"%s","version":"%s","grantId":"%s"`, uuid.New(), uuid.New(), uuid.New())
	for _, rest := range []string{
		`"action":"upload","imageBase64":"Zg"`,
		`"action":"view"`,
		`"action":"view","wrappingKey":"Zg"`,
		`"action":"view","wrappingKey":"` + strings.Repeat("!", 43) + `"`,
		`"action":"delete","wrappingKey":""`,
		`"action":"delete","imageBase64":""`,
		`"action":"delete","action":"delete"`,
		`"action":"delete","grantId":"x"`,
		`"action":"delete","image":"x"`,
		`"action":"delete","actor":"x"`,
		`"action":"delete","ACTION":"delete"`,
		`"action":"delete","\u0067rantId":"x"`,
		`"action":"delete"}{`,
	} {
		_, err := exchange.member(t.Context(), []byte("{"+grant+","+rest+"}"))
		require.ErrorIs(t, err, ErrRejected)
	}
}

func TestMemberRejectsUnsupportedImages(t *testing.T) {
	jpeg := testInput(t, "jpeg")
	pngData := testInput(t, "png")
	progressive := bytes.Replace(jpeg, []byte{255, 192}, []byte{255, 194}, 1)
	var wide, sixteen bytes.Buffer
	require.NoError(t, png.Encode(&wide, image.NewRGBA(image.Rect(0, 0, 2401, 1))))
	require.NoError(t, png.Encode(&sixteen, image.NewRGBA64(image.Rect(0, 0, 1, 1))))
	v := &Vault{check: func(context.Context, Ref, Action) (time.Time, error) { return time.Now().Add(time.Minute), nil }}
	ref := Ref{uuid.New(), uuid.New()}
	for _, raw := range [][]byte{nil, []byte("%PDF-1.4"), []byte("GIF89a"), wide.Bytes(), sixteen.Bytes(), append(bytes.Clone(jpeg), jpeg...), progressive, jpeg[:len(jpeg)-1], append(bytes.Clone(pngData), pngData...), bytes.Replace(pngData, []byte("IDAT"), []byte("acTL"), 1)} {
		require.ErrorIs(t, v.storeMember(t.Context(), ref, raw), ErrRejected)
	}
	require.True(t, baselineJPEG(jpeg))
	clean, err := normalizeMember(jpeg)
	require.NoError(t, err)
	require.False(t, bytes.Contains(clean, []byte("GPS-SYNTHETIC")))
}

func BenchmarkMemberMaxPNG(b *testing.B) {
	var src bytes.Buffer
	page := image.NewNRGBA(image.Rect(0, 0, 2400, 2400))
	if err := png.Encode(&src, page); err != nil {
		b.Fatal(err)
	}
	if base64.RawURLEncoding.EncodedLen(src.Len()) > MaxBody {
		b.Fatal("invalid fixture")
	}
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		out, err := normalizeMember(src.Bytes())
		if err != nil {
			b.Fatal(err)
		}
		clear(out)
	}
}

func TestMemberDensePhotoStillFits(t *testing.T) {
	// A high-detail camera image can grow when recompressed at quality 95.
	page := image.NewGray(image.Rect(0, 0, 1900, 1900))
	_, _ = pseudorand.NewChaCha8([32]byte{1}).Read(page.Pix)
	var source bytes.Buffer
	require.NoError(t, jpeg.Encode(&source, page, &jpeg.Options{Quality: 40}))
	require.LessOrEqual(t, source.Len(), MaxPhoto)
	out, err := normalizeMember(source.Bytes())
	require.NoError(t, err)
	require.LessOrEqual(t, len(out), MaxPhoto)
	require.True(t, baselineJPEG(out))
}
