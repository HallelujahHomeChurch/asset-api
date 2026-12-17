package privateimage

import (
	"bytes"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"hhc/asset-api/internal/assets"
)

func normalize(raw []byte) ([]byte, error) {
	mime := http.DetectContentType(raw)
	cfg, err := assets.ValidateStillImage(raw, mime, maxInput, 16_000_000)
	if err != nil {
		return nil, ErrRejected
	}
	decode := jpeg.Decode
	if mime == "image/png" {
		decode = png.Decode
	} else if !bytes.HasSuffix(raw, []byte{255, 217}) {
		return nil, ErrRejected
	}
	img, err := decode(bytes.NewReader(raw))
	if err != nil || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return nil, ErrRejected
	}
	var out boundedJPEG
	if err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 95}); err != nil {
		clear(out.data)
		return nil, ErrRejected
	}
	return out.data, nil
}

type boundedJPEG struct{ data []byte }

func (b *boundedJPEG) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > maxStored-maxWrapped-64 {
		return 0, io.ErrShortWrite
	}
	b.data = append(b.data, p...)
	return len(p), nil
}
