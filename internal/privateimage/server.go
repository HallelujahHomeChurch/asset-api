package privateimage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"regexp"
	"sync"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/config"
	"hhc/asset-api/internal/storage/azure"
)

// A retired version remains occupied by a zero-byte object. Azure's atomic
// If-None-Match on PutOnce then fences even a delayed upload after cleanup.
type versionStore struct {
	writableObjects
}
type writableObjects interface {
	Objects
	Put(context.Context, string, io.Reader, int64, string) (assets.BlobProperties, error)
}

func (s versionStore) Delete(ctx context.Context, key string) error {
	props, err := s.Put(ctx, key, bytes.NewReader(nil), 0, "application/octet-stream")
	if err != nil || props.Size != 0 {
		return ErrUnavailable
	}
	return nil
}

const accountOrigin = "https://account-api.internal.gentleriver-81abd7bc.eastasia.azurecontainerapps.io"

var blobOrigin = regexp.MustCompile(`^https://[a-z0-9]{3,24}\.blob\.core\.windows\.net$`)

type photoHandler struct {
	worker   sync.Mutex
	token    string
	exchange Exchange
}

// NewHandler accepts only the deployed Azure store. It has no local-storage,
// alternate caller, fixture scanner, pilot bearer or process-key fallback.
func NewHandler(cfg config.Config, store *azure.Store) (http.Handler, error) {
	account := cfg.SourceAccess
	if store == nil || cfg.AllowDevCallerHeader || !cfg.AllowedCallers["account-api"] || cfg.StorageBackend != "azure" || !blobOrigin.MatchString(cfg.AzureAccountURL) || cfg.AzureContainer != "assets" || account == nil || !account.Valid() || account.AccountOrigin != accountOrigin {
		return nil, ErrUnavailable
	}
	client := &http.Client{Timeout: 2 * time.Second,
		Transport:     &http.Transport{DisableCompression: true, MaxResponseHeaderBytes: 8192, IdleConnTimeout: 10 * time.Second},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &photoHandler{token: account.AccountToken, exchange: Exchange{
		Objects: versionStore{store},
		Check:   accountCheck(client, account.AccountOrigin, account.AccountToken),
	}}, nil
}

func accountCheck(client *http.Client, origin, token string) func(context.Context, []byte) (time.Time, error) {
	headers := make(http.Header)
	headers.Set("X-HHC-Account-Service-Caller", "asset-api")
	headers.Set("X-HHC-Account-Service-Token", token)
	return func(ctx context.Context, grant []byte) (time.Time, error) {
		return CheckAccount(ctx, client, origin, headers, grant)
	}
}

func (h *photoHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if r.Method != "POST" || r.RequestURI != PhotoPath {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sig := r.Header.Values("X-HHC-Passport-MAC")
	if len(sig) != 1 || len(sig[0]) != 64 || len(r.Header.Values("X-HHC-Caller-App-Id")) != 1 || r.Header.Get("X-HHC-Caller-App-Id") != "account-api" {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	for _, name := range []string{"Authorization", "Dapr-Caller-App-Id", "Dapr-Api-Token", "X-Internal-Caller-App-Id"} {
		if len(r.Header.Values(name)) != 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
	}
	if !JSONOnly(r.Header) || r.ContentLength > MaxBody {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	if !h.worker.TryLock() {
		w.WriteHeader(http.StatusServiceUnavailable)
		return
	}
	defer h.worker.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	_ = rc.SetWriteDeadline(deadline)
	// One allocation, including the overflow byte, so the request buffer
	// containing the temporary wrapping key can be fully cleared.
	limit := int64(MaxBody)
	if r.ContentLength >= 0 {
		limit = r.ContentLength
	}
	body := make([]byte, limit+1)
	n, err := io.ReadFull(r.Body, body)
	defer clear(body)
	if !errors.Is(err, io.ErrUnexpectedEOF) || n == 0 || (r.ContentLength >= 0 && int64(n) != r.ContentLength) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		return
	}
	body = body[:n]
	mac := hmac.New(sha256.New, []byte(h.token))
	mac.Write([]byte("passport-photo/v1\n"))
	mac.Write(body)
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(sig[0])) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	result, err := h.exchange.member(ctx, body)
	defer clear(result)
	switch {
	case errors.Is(err, ErrRejected):
		w.WriteHeader(http.StatusUnprocessableEntity)
	case errors.Is(err, ErrDenied):
		w.WriteHeader(http.StatusForbidden)
	case err != nil || ctx.Err() != nil:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(result)
	}
}
