package assets

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"
)

func lineMediaUpload(t *testing.T, name, mime string, payload []byte) error {
	t.Helper()
	repo, blobs := newMemoryRepository(), newMemoryBlobStore()
	svc := NewService(repo, blobs, "", time.Now)
	size := int64(len(payload))
	input := CreateUploadInput{
		Namespace: "line.group.media-sync", OwnerService: LineHarnessCaller, OwnerType: "line_message", OwnerID: "opaque", Purpose: "original",
		OriginalFileName: name, ExpectedMIMEType: mime, MaxSizeBytes: size, UploadProfiles: UploadProfiles{LineSourceSecurityProfile, noProcessing},
		Source: &SourceReference{Ref: "source_opaque_123", Revision: "revision_opaque_123", PublishedAt: time.Now().UTC()},
	}
	created, err := svc.CreateUploadSession(t.Context(), input, "operation")
	if err != nil {
		return err
	}
	blobs.objects[created.Session.StagingObjectKey] = payload
	sum := sha256.Sum256(payload)
	asset, err := svc.CompleteUpload(t.Context(), created.Asset.ID, CompleteUploadInput{SizeBytes: size, ChecksumSHA256: hex.EncodeToString(sum[:]), MIMEType: mime})
	if err == nil && (!asset.IsLineSource() || asset.Visibility != VisibilityRestricted || asset.DetectedMIMEType != mime || asset.ScanStatus != ScanNotRequired || len(repo.scanRequests) != 0) {
		t.Fatal("completion lost source restrictions or media type")
	}
	return err
}

func linePPTX(t *testing.T, extra string) []byte {
	t.Helper()
	parts := map[string]string{
		"[Content_Types].xml": `<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types">
<Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>
<Override PartName="/ppt/slides/slide1.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.slide+xml"/>
<Override PartName="/ppt/presentation.xml" ContentType="application/vnd.openxmlformats-officedocument.presentationml.presentation.main+xml"/></Types>`,
		"ppt/presentation.xml":            `<p:presentation xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main" xmlns:r="http://schemas.openxmlformats.org/officeDocument/2006/relationships"><p:sldIdLst><p:sldId id="256" r:id="rId1"/></p:sldIdLst></p:presentation>`,
		"ppt/_rels/presentation.xml.rels": `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/slide" Target="slides/slide1.xml"/></Relationships>`,
		"ppt/slides/slide1.xml":           `<p:sld xmlns:p="http://schemas.openxmlformats.org/presentationml/2006/main"><p:cSld><p:spTree/></p:cSld></p:sld>`,
		"_rels/.rels":                     `<Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="rId1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="ppt/presentation.xml"/></Relationships>`,
	}
	if extra != "" {
		parts[extra] = "extra"
	}
	var buf bytes.Buffer
	w := zip.NewWriter(&buf)
	for name, body := range parts {
		part, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.WriteString(part, body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// The fixture lists Electron-supported extensions from Presenter's
// src/renderer/src/lib/media-capabilities.ts at eebf2bac.
func TestLinePresenterMedia(t *testing.T) {
	data, err := os.ReadFile("testdata/presenter-media.json")
	if err != nil {
		t.Fatal(err)
	}
	var formats map[string]string
	if err = json.Unmarshal(data, &formats); err != nil || len(formats) != 25 {
		t.Fatal("invalid Presenter media fixture", err)
	}
	samples := map[string][]byte{}
	for _, sample := range canonicalMediaSamples(t) {
		samples[sample.mime] = sample.payload
	}
	samples["video/mpeg"] = []byte("\x00\x00\x01\xba\x21\x00\x01\x00\x01\xa1\x9b\x7d\x00\x00\x01\xbb")
	samples["image/svg+xml"] = []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><path d="M0 0L1 1" fill="#123"/></svg>`)
	samples[formats["pptx"]] = linePPTX(t, "")
	samples[formats["lpdeck"]], err = os.ReadFile("../presenterformat/testdata/portable-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for ext, mime := range formats {
		t.Run(ext, func(t *testing.T) {
			maxBytes := int64(200 << 20)
			if strings.HasPrefix(mime, "image/") {
				maxBytes = 10 << 20
			}
			if strings.HasPrefix(mime, "application/") {
				maxBytes = 25 << 20
			}
			for _, ns := range []string{"line.group.file", "line.group.media-sync"} {
				p, ok := UploadPolicy(ns, UploadProfiles{LineSourceSecurityProfile, noProcessing})
				if !ok || !p.AllowsMIME(mime) || !p.AllowsSize(mime, maxBytes) || p.AllowsSize(mime, maxBytes+1) {
					t.Fatalf("policy %s: %s", ns, mime)
				}
			}
			name := "test." + strings.ToUpper(ext)
			if err := lineMediaUpload(t, name, mime, samples[mime]); err != nil {
				t.Fatal(err)
			}
			if err := lineMediaUpload(t, name, mime, []byte("not media")); !errors.Is(err, ErrInvalidUpload) {
				t.Fatal("spoof", err)
			}
			if err := lineMediaUpload(t, "test.exe", mime, samples[mime]); !errors.Is(err, ErrInvalidInput) {
				t.Fatal("extension mismatch", err)
			}
		})
	}
}

func TestLineSourceFormatBoundaries(t *testing.T) {
	for _, ns := range []string{PersonalNamespace, "line.group.file", "line.group.media-sync"} {
		p, _ := PolicyFor(ns)
		if p.AllowsMIME("image/svg+xml") || p.AllowsMIME("video/mpeg") {
			t.Fatalf("expanded legacy policy %s", ns)
		}
	}
	if _, err := ValidateMedia(t.Context(), "a.m4v", "video/mp4", bmff("isom"), nil, 20); !errors.Is(err, ErrInvalidUpload) {
		t.Fatal("legacy m4v", err)
	}
	for _, body := range []string{
		"<svg>", "<html/>", "<svg/><svg/>", "<svg/>extra", "<!DOCTYPE svg><svg/>",
		`<?xml-stylesheet href="https://example.org"?><svg/>`, `<svg onload="alert(1)"/>`, "<svg><foreignObject/></svg>",
		`<svg><use href="https://example.org"/></svg>`, `<svg><animate attributeName="href"/></svg>`,
		`<svg><path fill="url(https://example.org)"/></svg>`, `<svg><style>@import "https://example.org";</style></svg>`,
		`<svg><path style="fill:u\72l(https://example.org)"/></svg>`,
		"<svg>" + strings.Repeat(" ", 600) + "<script/></svg>",
		strings.Repeat("<svg>", 129) + strings.Repeat("</svg>", 129),
	} {
		if err := lineMediaUpload(t, "a.svg", "image/svg+xml", []byte(body)); !errors.Is(err, ErrInvalidUpload) {
			t.Fatalf("SVG accepted %q: %v", body, err)
		}
	}
	for _, payload := range [][]byte{linePPTX(t, "ppt/vbaProject.bin"), linePPTX(t, "../x"), testZIP(t, "[Content_Types].xml", "ppt/presentation.xml")} {
		if err := lineMediaUpload(t, "a.pptx", "application/vnd.openxmlformats-officedocument.presentationml.presentation", payload); !errors.Is(err, ErrInvalidUpload) {
			t.Fatal("unsafe PPTX", err)
		}
	}
	for _, payload := range []string{"\x00\x00\x01\xba", "\x00\x00\x01\xbaabcdefghijklmnop", "\x00\x00\x01\xb3" + strings.Repeat("\x00", 12)} {
		if err := lineMediaUpload(t, "a.mpg", "video/mpeg", []byte(payload)); !errors.Is(err, ErrInvalidUpload) {
			t.Fatal("invalid MPEG", err)
		}
	}
}

func TestLineSourcePortableDeck(t *testing.T) {
	const mime = "application/vnd.hhc.presenter+json"
	pptx := linePPTX(t, "")
	fixture, err := os.ReadFile("../presenterformat/testdata/portable-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, version := range []int{2, 3} {
		var doc map[string]any
		if err := json.Unmarshal(fixture, &doc); err != nil {
			t.Fatal(err)
		}
		doc["schemaVersion"] = version
		doc["pptxSource"] = map[string]any{"version": 1, "sha256": fmt.Sprintf("%x", sha256.Sum256(pptx)), "base64": base64.StdEncoding.EncodeToString(pptx)}
		data, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		body := string(data)
		if err := lineMediaUpload(t, "deck.lpdeck", mime, []byte(body)); err != nil {
			t.Fatal(err)
		}
		if err := ValidatePersonalDeck(context.Background(), strings.NewReader(body)); !errors.Is(err, ErrInvalidUpload) {
			t.Fatal("personal deck version changed", err)
		}
		for _, bad := range []string{"{}", body + "{}", strings.Replace(body, `"sha256":"`, `"sha256":"0`, 1), strings.Replace(body, `"slideOrder":["slide"]`, `"slideOrder":["missing"]`, 1)} {
			if err := lineMediaUpload(t, "deck.lpdeck", mime, []byte(bad)); !errors.Is(err, ErrInvalidUpload) {
				t.Fatal("invalid deck", err)
			}
		}
	}
}

func TestLineDocumentReadsAreBoundedAndCancelable(t *testing.T) {
	for name, sample := range map[string]struct {
		mime    string
		payload []byte
	}{
		"a.svg":    {"image/svg+xml", []byte(`<svg><rect fill="url(#gradient)"/></svg>`)},
		"a.pptx":   {linePPTXMIME, linePPTX(t, "")},
		"a.lpdeck": {lineDeckMIME, []byte(`{"name":"Deck","id":"id","width":1,"height":1,"slideOrder":[],"slides":{}}`)},
	} {
		t.Run(name, func(t *testing.T) {
			size := int64(len(sample.payload))
			limited := &boundedReaderAt{value: append(bytes.Clone(sample.payload), []byte("garbage")...), maxEnd: size}
			if _, err := validateMedia(t.Context(), name, sample.mime, nil, limited, size, true); err != nil || limited.exceeded {
				t.Fatal("bounded read", err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			interrupted := &cancelingReaderAt{value: sample.payload, cancel: cancel}
			if _, err := validateMedia(ctx, name, sample.mime, nil, interrupted, size, true); !errors.Is(err, context.Canceled) {
				t.Fatal("canceled read", err)
			}
		})
	}
}
