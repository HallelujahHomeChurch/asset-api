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
	return normalizeWithLimit(raw, maxJPEG, 8192, 95)
}
func normalizeMember(raw []byte) ([]byte, error) {
	return normalizeWithLimit(raw, MaxPhoto, 2400, 90, 75, 60)
}
func normalizeWithLimit(raw []byte, maxJPEG, edge int, qualities ...int) ([]byte, error) {
	mime := http.DetectContentType(raw)
	cfg, err := assets.ValidateStillImage(raw, mime, maxInput, 16_000_000)
	if err != nil || cfg.Width > edge || cfg.Height > edge {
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
	defer clearPixels(img)
	if mime == "image/png" {
		page := image.NewRGBA(img.Bounds())
		defer clear(page.Pix)
		draw.Draw(page, page.Bounds(), image.White, image.Point{}, draw.Src)
		draw.Draw(page, page.Bounds(), img, img.Bounds().Min, draw.Over)
		img = page
	}
	out := boundedJPEG{limit: min(maxJPEG, maxPreview)}
	// A detailed input can grow during recompression. Retry only a size
	// overflow, with the same pixels and the same bounded output buffer.
	if len(qualities) > 1 {
		out.data = make([]byte, 0, out.limit)
	}
	for _, quality := range qualities {
		if err = jpeg.Encode(&out, img, &jpeg.Options{Quality: quality}); err == nil {
			return out.data, nil
		}
		clear(out.data)
		if err != io.ErrShortWrite {
			break
		}
		out.data = out.data[:0]
	}
	return nil, ErrRejected
}

func clearPixels(img image.Image) {
	switch v := img.(type) {
	case *image.RGBA:
		clear(v.Pix)
	case *image.NRGBA:
		clear(v.Pix)
	case *image.Gray:
		clear(v.Pix)
	case *image.Paletted:
		clear(v.Pix)
		clear(v.Palette)
	case *image.YCbCr:
		clear(v.Y)
		clear(v.Cb)
		clear(v.Cr)
	}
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
func singleJPEG(data []byte) bool   { return checkJPEG(data, false) }
func baselineJPEG(data []byte) bool { return checkJPEG(data, true) }
func checkJPEG(data []byte, baselineOnly bool) bool {
	frames, scans := 0, 0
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
			return pos == len(data) && (!baselineOnly || frames == 1 && scans == 1)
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
		if baselineOnly {
			switch marker {
			case 0xc0:
				frames++
				if frames != 1 || size < 8 || (data[pos+7] != 1 && data[pos+7] != 3) {
					return false
				}
			case 0xda:
				scans++
				if frames != 1 || scans != 1 {
					return false
				}
			case 0xc4, 0xdb, 0xdd, 0xfe:
			default:
				if marker < 0xe0 || marker > 0xef {
					return false
				}
			}
		}
		pos += size
		scanning = marker == 0xda
	}
	return false
}
