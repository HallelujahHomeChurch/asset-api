// Command passport-pilot runs only the synthetic Account contract on loopback.
// It is never built into a service image or mounted in cmd/server.
package main

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"hhc/asset-api/internal/privateimage"
)

const (
	path     = privateimage.PhotoPath
	maxImage = privateimage.MaxPhoto
)

var hex64 = regexp.MustCompile("^[0-9a-f]{64}$")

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
	if !privateimage.JSONOnly(r.Header) {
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
	body := http.MaxBytesReader(w, r.Body, privateimage.MaxBody)
	exchange := privateimage.Exchange{
		Objects: p.objects, Scanner: p.scanner, Keys: p.key,
		Check: func(ctx context.Context, grant []byte) (time.Time, error) {
			return privateimage.CheckAccount(ctx, p.client, p.origin, http.Header{"Authorization": {p.auth}}, grant)
		},
	}
	result, err := exchange.Execute(ctx, body)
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
