package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
)

func fixture(t *testing.T) ([]byte, string) {
	t.Helper()
	var pngData bytes.Buffer
	if err := png.Encode(&pngData, image.NewRGBA(image.Rect(0, 0, 40, 80))); err != nil {
		t.Fatal(err)
	}
	return pngData.Bytes(), fmt.Sprintf("%x", sha256.Sum256(pngData.Bytes()))
}
func syntheticToken() string {
	var buf [32]byte
	rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func TestIsolation(t *testing.T) {
	token := syntheticToken()
	_, hash := fixture(t)
	for _, addr := range []string{"localhost:8123", ":8123", "0.0.0.0:80", "127.0.0.1:0", "127.0.0.1:80/test", "127.0.0.1:80@elsewhere", "127.0.0.1:80?"} {
		if validAddress(addr) {
			t.Fatalf("accepted %s", addr)
		}
		if _, err := newPilot("http://"+addr, token, hash); err == nil {
			t.Fatal("account accepted non-loopback or ambiguous origin")
		}
	}
	for _, pair := range [][2]string{{"", hash}, {strings.ToUpper(token), hash}, {token, ""}, {token, hash + ","}, {token, strings.Repeat(hash+",", 8) + hash}} {
		if _, err := newPilot("http://127.0.0.1:8123", pair[0], pair[1]); err == nil {
			t.Fatal("invalid admission")
		}
	}
}

func TestPrivatePilot(t *testing.T) {
	raw, hash := fixture(t)
	token := syntheticToken()
	grant := map[string]string{"subjectId": uuid.NewString(), "version": uuid.NewString(), "action": "upload", "grantId": uuid.NewString()}
	var calls, denyAt atomic.Int32
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		var got map[string]string
		if r.Method != "POST" || r.RequestURI != "/priv/account/v1/member-profile/passport-photo/check" || r.Header.Get("Authorization") != "Bearer "+token || json.NewDecoder(r.Body).Decode(&got) != nil || len(got) != 4 {
			t.Error("invalid grant callback")
			w.WriteHeader(403)
			return
		}
		for k, v := range grant {
			if got[k] != v {
				t.Error("changed grant")
				w.WriteHeader(403)
				return
			}
		}
		if n == denyAt.Load() {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"expiresAt":%d}`, time.Now().Add(time.Minute).Unix())
	}))
	defer account.Close()
	p, err := newPilot(account.URL, token, hash)
	if err != nil {
		t.Fatal(err)
	}
	call := func(body, auth string, want int) []byte {
		t.Helper()
		r := httptest.NewRequest("POST", "/priv/assets/passport-photo", strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+auth)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Cache-Control") != "private, no-store" || (want != 200 && w.Body.Len() != 0) {
			t.Fatalf("status %d want %d, bytes %d", w.Code, want, w.Body.Len())
		}
		return w.Body.Bytes()
	}
	request := func(data []byte) string {
		body := map[string]string{}
		for k, v := range grant {
			body[k] = v
		}
		if data != nil {
			body["imageBase64"] = base64.RawURLEncoding.EncodeToString(data)
		}
		out, _ := json.Marshal(body)
		return string(out)
	}
	upload := request(raw)
	call(upload, syntheticToken(), 403)
	for _, bad := range []string{request(nil), upload + "{}", strings.Replace(upload, "{", `{"action":"view",`, 1), strings.Replace(upload, "{", `{"actor":"member",`, 1), strings.Replace(upload, grant["version"], "invalid", 1), request(make([]byte, (2<<20)+1))} {
		call(bad, token, 422)
	}
	if calls.Load() != 0 {
		t.Fatal("admission failure made callback")
	}
	call(request(append(raw, 0)), token, 422)
	if calls.Swap(0) != 1 {
		t.Fatal("unexpected checks on failed scan")
	}
	denyAt.Store(2)
	call(upload, token, 403)
	denyAt.Store(0)
	calls.Store(0)
	if string(call(upload, token, 200)) != "{}" || calls.Load() != 3 {
		t.Fatal("missing write checks")
	}
	call(upload, token, 503)
	grant["action"] = "view"
	grant["grantId"] = uuid.NewString()
	call(request(raw), token, 422)
	calls.Store(0)
	denyAt.Store(3)
	call(request(nil), token, 403)
	denyAt.Store(0)
	var preview map[string]string
	if err = json.Unmarshal(call(request(nil), token, 200), &preview); err != nil || len(preview) != 1 {
		t.Fatal("unexpected response")
	}
	normalized, err := base64.RawURLEncoding.Strict().DecodeString(preview["imageBase64"])
	if err != nil {
		t.Fatal("bad encoding")
	}
	if _, err = jpeg.Decode(bytes.NewReader(normalized)); err != nil {
		t.Fatal("not jpeg")
	}
	if len(p.objects) != 1 {
		t.Fatal("unexpected object count")
	}
	for _, ciphertext := range p.objects {
		if bytes.Contains(ciphertext, raw) || bytes.Contains(ciphertext, normalized) {
			t.Fatal("plaintext retained")
		}
	}
	grant["action"] = "delete"
	grant["grantId"] = uuid.NewString()
	call(request(nil), token, 200)
	call(request(nil), token, 200)
	grant["action"] = "view"
	call(request(nil), token, 503)
	grant["action"] = "upload"
	call(request(raw), token, 503)
}

func TestUntrustedDecision(t *testing.T) {
	raw, hash := fixture(t)
	token := syntheticToken()
	var hits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer target.Close()
	future := time.Now().Add(time.Minute).Unix()
	for _, bad := range []string{"outage", "redirect", `{"expiresAt":1}`, fmt.Sprintf(`{"expiresAt":%d,"expiresAt":%d}`, 1, future), fmt.Sprintf(`{"expiresAt":%d}{}`, future), fmt.Sprintf(`{"expiresAt":%d}`, future+3600)} {
		account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if bad == "outage" {
				w.WriteHeader(503)
				return
			}
			if bad == "redirect" {
				http.Redirect(w, r, target.URL, 307)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, bad)
		}))
		p, err := newPilot(account.URL, token, hash)
		if err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"subjectId":"%s","version":"%s","action":"upload","grantId":"%s","imageBase64":"%s"}`, uuid.New(), uuid.New(), uuid.New(), base64.RawURLEncoding.EncodeToString(raw))
		req := httptest.NewRequest("POST", "/priv/assets/passport-photo", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		account.Close()
		if bad == "outage" && w.Code != 503 {
			t.Error("callback outage reported as denial")
		}
		if w.Code == 200 || hits.Load() != 0 || len(p.objects) > 0 {
			t.Fatal("accepted invalid decision or followed redirect")
		}
	}
}

func TestUnknownWriteRetiresOnlyExactVersion(t *testing.T) {
	raw, hash := fixture(t)
	token := syntheticToken()
	var checks atomic.Int32
	account := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The second upload loses its grant after the immutable write.
		if checks.Add(1) == 6 {
			w.WriteHeader(403)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"expiresAt":%d}`, time.Now().Add(time.Minute).Unix())
	}))
	defer account.Close()
	p, err := newPilot(account.URL, token, hash)
	if err != nil {
		t.Fatal(err)
	}
	subject, active, staged := uuid.NewString(), uuid.NewString(), uuid.NewString()
	request := func(version, action string, want int) {
		t.Helper()
		body := map[string]string{"subjectId": subject, "version": version, "action": action, "grantId": uuid.NewString()}
		if action == "upload" {
			body["imageBase64"] = base64.RawURLEncoding.EncodeToString(raw)
		}
		data, _ := json.Marshal(body)
		r := httptest.NewRequest("POST", "/priv/assets/passport-photo", bytes.NewReader(data))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d", w.Code, want)
		}
	}
	request(active, "upload", 200)
	request(staged, "upload", 403)
	if len(p.objects) != 2 {
		t.Fatal("did not exercise ambiguous write")
	}
	request(staged, "delete", 200)
	request(staged, "view", 503)
	request(active, "view", 200)
	request(staged, "upload", 503)
	late := uuid.NewString()
	request(late, "delete", 200)
	request(late, "upload", 503)
}

func TestAdmissionAndSingleWorker(t *testing.T) {
	_, hash := fixture(t)
	token := syntheticToken()
	p, err := newPilot("http://127.0.0.1:8123", token, hash)
	if err != nil {
		t.Fatal(err)
	}
	p.worker.Lock()
	defer p.worker.Unlock()
	for _, test := range []struct {
		method, path string
		duplicate    bool
		want         int
	}{
		{"GET", path, false, 404},
		{"POST", path + "?extra=1", false, 404},
		{"POST", "/assets", false, 404},
		{"POST", path, true, 403},
		{"POST", path, false, 503},
	} {
		r := httptest.NewRequest(test.method, test.path, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		if test.duplicate {
			r.Header.Add("Authorization", "Bearer "+token)
		}
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != test.want || w.Body.Len() != 0 {
			t.Fatalf("status %d expected %d", w.Code, test.want)
		}
	}
}
