package assets

import (
	"bytes"
	"context"
	"encoding/xml"
	"io"
	"regexp"
	"strings"
)

// Check the marker bits in MPEG-1/2 pack headers or a raw video sequence.
func validMPEGVideo(h []byte) bool {
	if len(h) < 12 || !bytes.HasPrefix(h, []byte{0, 0, 1}) {
		return false
	}
	switch h[3] {
	case 0xba:
		if h[4]&0xf1 == 0x21 {
			return h[6]&1 == 1 && h[8]&1 == 1 && h[9]&0x80 != 0 && h[11]&1 == 1
		}
		return len(h) >= 14 && h[4]&0xc4 == 0x44 && h[6]&4 == 4 && h[8]&4 == 4 && h[9]&1 == 1 && h[12]&3 == 3 && h[13]&0xf8 == 0xf8
	case 0xb3:
		width, height := int(h[4])<<4|int(h[5]>>4), int(h[5]&15)<<8|int(h[6])
		return width != 0 && height != 0 && h[7]>>4 != 0 && h[7]&15 >= 1 && h[7]&15 <= 8 && h[10]&0x20 != 0
	}
	return false
}

var localSVGPaint = regexp.MustCompile(`^url\(#[A-Za-z0-9_.:-]+\)$`)

// LINE originals are unscanned. Accept static vector graphics only, with no
// active elements, stylesheets, event handlers or external resource loading.
func staticSVGElement(node xml.StartElement) bool {
	if node.Name.Space != "" && node.Name.Space != "http://www.w3.org/2000/svg" {
		return false
	}
	switch node.Name.Local {
	case "svg", "title", "desc", "g", "path", "rect", "circle", "ellipse", "line", "polyline", "polygon",
		"text", "tspan", "defs", "linearGradient", "radialGradient", "stop", "clipPath", "mask", "pattern", "marker":
	default:
		return false
	}
	for _, a := range node.Attr {
		key, value := strings.ToLower(a.Name.Local), strings.ToLower(a.Value)
		if strings.HasPrefix(key, "on") || key == "href" || key == "src" || key == "base" || key == "style" ||
			strings.ContainsAny(value, "\\@") || strings.Contains(value, "/*") || strings.Contains(value, "javascript:") ||
			strings.Contains(value, "url") && !localSVGPaint.MatchString(value) {
			return false
		}
	}
	return true
}

func validLineXML(ctx context.Context, reader io.Reader, root xml.Name, allow func(xml.StartElement) bool) bool {
	decoder := xml.NewDecoder(&contextReader{ctx: ctx, reader: reader})
	depth, elements := 0, 0
	for {
		tok, err := decoder.Token()
		if err == io.EOF {
			return elements > 0 && depth == 0
		}
		if err != nil || ctx.Err() != nil {
			return false
		}
		switch node := tok.(type) {
		case xml.StartElement:
			if depth == 0 && (elements != 0 || node.Name.Local != root.Local || root.Space != "" && node.Name.Space != root.Space) {
				return false
			}
			depth++
			elements++
			if depth > 128 || elements > 100000 || len(node.Attr) > 1024 || allow != nil && !allow(node) {
				return false
			}
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(bytes.TrimPrefix(node, []byte("\xef\xbb\xbf")))) > 0 {
				return false
			}
		case xml.Directive:
			return false
		case xml.ProcInst:
			if node.Target != "xml" || elements != 0 {
				return false
			}
		}
	}
}
