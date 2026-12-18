package privateimage

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"

	"hhc/asset-api/internal/assets"
)

func normalize(raw []byte, maxJPEG int) ([]byte, error) {
	mime := http.DetectContentType(raw)
	cfg, err := assets.ValidateStillImage(raw, mime, maxInput, 16_000_000)
	if err != nil {
		return nil, ErrRejected
	}
	decode := jpeg.Decode
	if mime == "image/png" {
		decode = png.Decode
	} else if !singleJPEG(raw) {
		return nil, ErrRejected
	}
	img, err := decode(bytes.NewReader(raw))
	if err != nil || img.Bounds().Dx() != cfg.Width || img.Bounds().Dy() != cfg.Height {
		return nil, ErrRejected
	}
	if mime == "image/png" {
		page := image.NewRGBA(img.Bounds())
		defer clear(page.Pix)
		draw.Draw(page, page.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(page, page.Bounds(), img, img.Bounds().Min, draw.Over)
		img = page
	}
	out := boundedJPEG{limit: min(maxJPEG, maxPreview)}
	if err = jpeg.Encode(&out, img, &jpeg.Options{Quality: 95}); err != nil {
		clear(out.data)
		return nil, ErrRejected
	}
	return out.data, nil
}

type boundedJPEG struct {
	data  []byte
	limit int
}

func (b *boundedJPEG) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > b.limit {
		return 0, io.ErrShortWrite
	}
	b.data = append(b.data, p...)
	return len(p), nil
}

// jpeg.Decode tolerates trailing bytes. Follow segment lengths through
// progressive scans so EOI bytes in metadata cannot terminate an image.
func singleJPEG(data []byte) bool {
	if !bytes.HasPrefix(data, []byte{0xff, 0xd8}) {
		return false
	}
	scanning := false
	for pos := 2; pos < len(data); {
		if scanning {
			n := bytes.IndexByte(data[pos:], 0xff)
			if n < 0 {
				return false
			}
			pos += n
		}
		if data[pos] != 0xff {
			return false
		}
		for pos < len(data) && data[pos] == 0xff {
			pos++
		}
		if pos >= len(data) {
			return false
		}
		marker := data[pos]
		pos++
		if marker == 0xd9 {
			return pos == len(data)
		}
		if marker == 0 || (marker >= 0xd0 && marker <= 0xd7) {
			if !scanning {
				return false
			}
			continue
		}
		if marker == 0xd8 || len(data)-pos < 2 {
			return false
		}
		size := int(binary.BigEndian.Uint16(data[pos:]))
		if size < 2 || size > len(data)-pos {
			return false
		}
		pos += size
		scanning = marker == 0xda
	}
	return false
}
