package assets

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"io"
	"io/fs"
	"strings"

	"hhc/asset-api/internal/presenterformat"
)

const (
	lineDeckMIME = "application/vnd.hhc.presenter+json"
	linePPTXMIME = "application/vnd.openxmlformats-officedocument.presentationml.presentation"
)

func validLineDeck(ctx context.Context, reader io.Reader, size int64) bool {
	return presenterformat.ValidatePortable(ctx, reader, size, validateDeckRaster, func(raw json.RawMessage) bool {
		var source struct {
			Version int    `json:"version"`
			SHA256  string `json:"sha256"`
			Base64  string `json:"base64"`
		}
		if json.Unmarshal(raw, &source) != nil || source.Version != 1 {
			return false
		}
		data, err := base64.StdEncoding.Strict().DecodeString(source.Base64)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(data)
		return hex.EncodeToString(sum[:]) == source.SHA256 && validLinePPTX(ctx, bytes.NewReader(data), int64(len(data)))
	}) == nil
}

// Apply Presenter's package limits before opening any compressed XML.
// Read only the manifest and presentation, never expand embedded media.
func validLinePPTX(ctx context.Context, content io.ReaderAt, size int64) bool {
	if content == nil || size <= 0 || size > 25<<20 {
		return false
	}
	reader, err := zip.NewReader(io.NewSectionReader(content, 0, size), size)
	if err != nil || len(reader.File) > 4000 {
		return false
	}
	seen := make(map[string]bool)
	var total, media uint64
	for _, part := range reader.File {
		name := strings.TrimSuffix(part.Name, "/")
		if ctx.Err() != nil || name == "." || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:\x00") || seen[name] ||
			strings.Contains(strings.ToLower(name), "vbaproject") || part.Flags&1 != 0 || (part.Method != zip.Store && part.Method != zip.Deflate) ||
			part.UncompressedSize64 > 32<<20 || part.Mode()&fs.ModeSymlink != 0 {
			return false
		}
		seen[name] = true
		total += part.UncompressedSize64
		if strings.HasPrefix(name, "ppt/media/") {
			media += part.UncompressedSize64
		}
		if total > 256<<20 || media > 192<<20 {
			return false
		}
	}
	manifest, err := reader.Open("[Content_Types].xml")
	if err != nil {
		return false
	}
	defer manifest.Close()
	mainType := false
	types := xml.Name{Space: "http://schemas.openxmlformats.org/package/2006/content-types", Local: "Types"}
	valid := validLineXML(ctx, manifest, types, func(node xml.StartElement) bool {
		var name, mime string
		for _, a := range node.Attr {
			switch a.Name.Local {
			case "PartName":
				name = a.Value
			case "ContentType":
				mime = strings.ToLower(a.Value)
			}
		}
		if strings.Contains(mime, "macroenabled") || strings.Contains(mime, "vba") {
			return false
		}
		if name == "/ppt/presentation.xml" {
			if mainType || mime != linePPTXMIME+".main+xml" || node.Name.Local != "Override" || node.Name.Space != types.Space {
				return false
			}
			mainType = true
		}
		return true
	})
	if !valid || !mainType {
		return false
	}
	part, err := reader.Open("ppt/presentation.xml")
	if err != nil {
		return false
	}
	defer part.Close()
	presentation := xml.Name{Space: "http://schemas.openxmlformats.org/presentationml/2006/main", Local: "presentation"}
	return validLineXML(ctx, part, presentation, nil)
}
