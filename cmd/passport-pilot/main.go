// Command passport-pilot runs only the synthetic Account contract on loopback.
// It is never built into a service image or mounted in cmd/server.
package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"hhc/asset-api/internal/privateimage"
)

const (
	path      = "/priv/assets/passport-photo"
	checkPath = "/priv/account/v1/member-profile/passport-photo/check"
	maxImage  = 2 << 20
)

var (
	hex64    = regexp.MustCompile("^[0-9a-f]{64}$")
	encoding = base64.RawURLEncoding.Strict()
)

type pilot struct {
	origin, auth string
	client       *http.Client
	objects      memoryObjects
	scanner      fixtureScanner
	key          processKey
	worker       sync.Mutex
}

func validAddress(addr string) bool {
	ap, err := netip.ParseAddrPort(addr)
	return err == nil && ap.String() == addr && ap.Port() != 0 && ap.Addr().String() == "127.0.0.1"
}

func newPilot(origin, token, hashes string) (*pilot, error) {
	addr, ok := strings.CutPrefix(origin, "http://")
	if !ok || !validAddress(addr) || !hex64.MatchString(token) {
		return nil, privateimage.ErrDenied
	}
	scanner, err := fixtures(hashes)
	if err != nil {
		return nil, err
	}
	key, err := newKey()
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout:       2 * time.Second,
		Transport:     &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 8192, IdleConnTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &pilot{origin: origin, auth: "Bearer " + token, client: client, objects: memoryObjects{}, scanner: scanner, key: key}, nil
}

func main() {
	addr := os.Getenv("PASSPORT_PILOT_LISTEN")
	p, err := newPilot(os.Getenv("PASSPORT_PILOT_ACCOUNT_ORIGIN"), os.Getenv("PASSPORT_PILOT_TOKEN"), os.Getenv("PASSPORT_PILOT_IMAGE_SHA256"))
	if err != nil || !validAddress(addr) || p.origin == "http://"+addr || os.Getenv("CONTAINER_APP_REVISION") != "" {
		log.Fatal("invalid loopback pilot configuration")
	}
	server := http.Server{
		Addr: addr, Handler: p,
		ReadHeaderTimeout: 2 * time.Second, ReadTimeout: 6 * time.Second,
		WriteTimeout: 15 * time.Second, IdleTimeout: 10 * time.Second,
		MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0),
	}
	// A bounded run also drops orphaned ciphertext after interrupted trials.
	time.AfterFunc(30*time.Minute, func() { _ = server.Close() })
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal("pilot unavailable")
	}
}

func jsonOnly(h http.Header) bool {
	t, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return len(h.Values("Content-Type")) == 1 && err == nil && t == "application/json" && len(h.Values("Content-Encoding")) == 0
}

func (p *pilot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != "POST" || r.RequestURI != path {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(p.auth)) != 1 {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if !jsonOnly(r.Header) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	if !p.worker.TryLock() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer p.worker.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	body := http.MaxBytesReader(w, r.Body, int64(encoding.EncodedLen(maxImage)+512))
	result, err := p.execute(ctx, body)
	defer clear(result)
	switch {
	case errors.Is(err, privateimage.ErrRejected):
		w.WriteHeader(http.StatusUnprocessableEntity)
	case errors.Is(err, privateimage.ErrDenied):
		w.WriteHeader(http.StatusForbidden)
	case err != nil || ctx.Err() != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(result)
	}
}

// The two messages are flat. Decode exactly one object, rejecting duplicate,
// case-changed or extra keys even when their values would otherwise be ignored.
func readFields[T any](src io.Reader, allowed ...string) (map[string]T, error) {
	d := json.NewDecoder(src)
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, privateimage.ErrRejected
	}
	fields := map[string]T{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || !slices.Contains(allowed, name) {
			return nil, privateimage.ErrRejected
		}
		var v *T
		if _, dup := fields[name]; dup || d.Decode(&v) != nil || v == nil {
			return nil, privateimage.ErrRejected
		}
		fields[name] = *v
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil, privateimage.ErrRejected
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, privateimage.ErrRejected
	}
	return fields, nil
}

func parseID(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.Nil
	}
	return id
}

func (p *pilot) execute(ctx context.Context, src io.Reader) ([]byte, error) {
	fields, err := readFields[string](src, "subjectId", "version", "action", "grantId", "imageBase64")
	if err != nil {
		return nil, err
	}
	var ref privateimage.Ref
	ref.Subject = parseID(fields["subjectId"])
	ref.Version = parseID(fields["version"])
	if ref.Subject == uuid.Nil || ref.Version == uuid.Nil || parseID(fields["grantId"]) == uuid.Nil {
		return nil, privateimage.ErrRejected
	}
	action := privateimage.Action(fields["action"])
	image, sent := fields["imageBase64"]
	delete(fields, "imageBase64")
	if sent != (action == privateimage.Upload) {
		return nil, privateimage.ErrRejected
	}
	grant, err := json.Marshal(fields)
	if err != nil {
		return nil, privateimage.ErrRejected
	}
	defer clear(grant)
	vault, err := privateimage.New(p.objects, p.scanner, p.key, func(ctx context.Context, r privateimage.Ref, a privateimage.Action) (time.Time, error) {
		if r != ref || a != action {
			return time.Time{}, privateimage.ErrDenied
		}
		return p.check(ctx, grant)
	})
	if err != nil {
		return nil, err
	}
	switch action {
	case privateimage.Upload:
		if image == "" || len(image) > encoding.EncodedLen(maxImage) || strings.ContainsAny(image, "\r\n") {
			return nil, privateimage.ErrRejected
		}
		raw, err := encoding.DecodeString(image)
		defer clear(raw)
		if err != nil {
			return nil, privateimage.ErrRejected
		}
		return []byte("{}"), vault.StoreLimited(ctx, ref, bytes.NewReader(raw), maxImage)
	case privateimage.Delete:
		return []byte("{}"), vault.Remove(ctx, ref)
	case privateimage.View:
		jpeg, err := vault.Preview(ctx, ref)
		defer clear(jpeg)
		if err != nil {
			return nil, err
		}
		if len(jpeg) > maxImage {
			return nil, privateimage.ErrUnavailable
		}
		const prefix = `{"imageBase64":"`
		out := make([]byte, 0, len(prefix)+encoding.EncodedLen(len(jpeg))+2)
		out = encoding.AppendEncode(append(out, prefix...), jpeg)
		return append(out, '"', '}'), nil
	default:
		return nil, privateimage.ErrRejected
	}
}

func (p *pilot) check(ctx context.Context, grant []byte) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", p.origin+checkPath, bytes.NewReader(grant))
	if err != nil {
		return time.Time{}, privateimage.ErrDenied
	}
	req.Header.Set("Authorization", p.auth)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return time.Time{}, privateimage.ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return time.Time{}, privateimage.ErrUnavailable
	}
	if resp.StatusCode != 200 || !jsonOnly(resp.Header) {
		return time.Time{}, privateimage.ErrDenied
	}
	fields, err := readFields[int64](http.MaxBytesReader(nil, resp.Body, 256), "expiresAt")
	expires := fields["expiresAt"]
	now := time.Now()
	if err != nil || expires <= now.Unix() || expires > now.Add(5*time.Minute).Unix() {
		return time.Time{}, privateimage.ErrDenied
	}
	return time.Unix(expires, 0), nil
}
