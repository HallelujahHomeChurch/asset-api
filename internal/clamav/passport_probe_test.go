package clamav

import (
	"bytes"
	"crypto/rand"
	"image"
	"image/png"
	"testing"
	"time"
)

func TestPassportQuarantineProbe(t *testing.T) {
	var upload bytes.Buffer
	if err := png.Encode(&upload, image.NewRGBA(image.Rect(0, 0, 16, 16))); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	grant := imageGrant{subject: "dependent", version: "rev1", purpose: "passport-check", expires: now.Add(time.Minute), active: true, verified: true}
	kek := make([]byte, 32)
	rand.Read(kek)
	client, received := testClient(t, "stream: OK\x00")
	stored, err := sealScan(t.Context(), client, kek, grant, upload.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(<-received, upload.Bytes()) || bytes.Contains(stored.data, upload.Bytes()) {
		t.Fatal("scan must see plaintext and storage must not")
	}
	plain, err := stored.open(kek, grant, now)
	if err != nil || !bytes.Equal(plain, upload.Bytes()) {
		t.Fatal("authorized private preview failed")
	}
	for _, change := range []func(*imageGrant){
		func(g *imageGrant) { g.version = "rev2" }, func(g *imageGrant) { g.subject = "sibling" }, func(g *imageGrant) { g.purpose = "export" },
		func(g *imageGrant) { g.active = false }, func(g *imageGrant) { g.verified = false }, func(g *imageGrant) { g.expires = now },
	} {
		other := grant
		change(&other)
		if value, err := stored.open(kek, other, now); err == nil || value != nil {
			t.Fatal("unauthorized preview")
		}
	}
	for _, response := range []string{"stream: sample FOUND\x00", "stream: timeout ERROR\x00"} {
		scanner, _ := testClient(t, response)
		candidate, err := sealScan(t.Context(), scanner, kek, grant, upload.Bytes())
		if err == nil || candidate != nil {
			t.Fatal("failed scan promoted")
		}
	}
	if img, err := sealScan(t.Context(), nil, kek, grant, []byte("invalid")); err == nil || img != nil {
		t.Fatal("invalid image accepted")
	}
	if img, err := sealScan(t.Context(), nil, kek, grant, upload.Bytes()); err == nil || img != nil {
		t.Fatal("scanner unavailable")
	}
	stored.data[0] ^= 1
	if value, err := stored.open(kek, grant, now); err == nil || value != nil {
		t.Fatal("corrupt image returned")
	}
}
