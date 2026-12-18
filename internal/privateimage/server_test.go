package privateimage

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"hhc/asset-api/internal/config"
	"hhc/asset-api/internal/storage/azure"
	"hhc/asset-api/internal/storage/local"
)

func TestPhotoServiceAdmission(t *testing.T) {
	cfg := config.Config{StorageBackend: "azure", AzureAccountURL: "https://synthetic.blob.core.windows.net", AzureContainer: "assets", AllowedCallers: map[string]bool{"account-api": true},
		SourceAccess: &config.SourceAccess{GateOrigin: "https://synthetic.invalid", GateToken: strings.Repeat("c", 64), AccountOrigin: accountOrigin, AccountToken: strings.Repeat("b", 64)}}
	store := &azure.Store{}
	_, err := NewHandler(cfg, store)
	require.NoError(t, err)
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.SourceAccess = nil },
		func(c *config.Config) { c.AllowedCallers = nil },
		func(c *config.Config) { c.AllowDevCallerHeader = true },
		func(c *config.Config) { c.StorageBackend = "local" },
		func(c *config.Config) { c.AzureAccountURL = "http://localhost" },
		func(c *config.Config) { c.AzureContainer = "public" },
		func(c *config.Config) {
			a := *c.SourceAccess
			a.AccountOrigin = "https://account-api.internal.other.eastasia.azurecontainerapps.io"
			c.SourceAccess = &a
		},
	} {
		c := cfg
		change(&c)
		_, err := NewHandler(c, store)
		require.Error(t, err)
	}
}

func TestPrivatePhotoFlow(t *testing.T) {
	token := strings.Repeat("c", 64)
	grant := map[string]string{"subjectId": uuid.NewString(), "version": uuid.NewString(), "action": "upload", "grantId": uuid.NewString()}
	ref := Ref{Subject: uuid.MustParse(grant["subjectId"]), Version: uuid.MustParse(grant["version"])}
	checks := 0
	denyAt := 0
	client := &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
		checks++
		require.Equal(t, accountOrigin+checkPath, r.URL.String())
		require.Equal(t, "POST", r.Method)
		require.Equal(t, "asset-api", r.Header.Get("X-HHC-Account-Service-Caller"))
		require.True(t, r.Header.Get("X-HHC-Account-Service-Token") == token)
		require.Empty(t, r.Header.Get("X-HHC-Passport-MAC"))
		require.Empty(t, r.Header.Get("Authorization"))
		var got map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		require.True(t, maps.Equal(grant, got))
		status := 200
		if denyAt == checks {
			status = 403
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"expiresAt":%d}`, time.Now().Add(time.Minute).Unix())))}, nil
	})}
	raw := testInput(t, "png")
	store, err := local.New(t.TempDir(), "", uuid.NewString())
	require.NoError(t, err)
	kek := make([]byte, 32)
	rand.Read(kek)
	defer clear(kek)
	h := &photoHandler{token: token, exchange: Exchange{Objects: versionStore{store}, Check: accountCheck(client, accountOrigin, token)}}
	call := func(want int, tweak func(r *http.Request)) []byte {
		t.Helper()
		body := map[string]string{}
		for key, val := range grant {
			body[key] = val
		}
		if grant["action"] == "upload" {
			body["imageBase64"] = base64.RawURLEncoding.EncodeToString(raw)
		}
		if grant["action"] != "delete" {
			body["wrappingKey"] = base64.RawURLEncoding.EncodeToString(kek)
		}
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("POST", PhotoPath, bytes.NewReader(data))
		mac := hmac.New(sha256.New, []byte(token))
		mac.Write(append([]byte("passport-photo/v1\n"), data...))
		req.Header.Set("X-HHC-Passport-MAC", hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-HHC-Caller-App-Id", "account-api")
		if tweak != nil {
			tweak(req)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, want, w.Code)
		require.Equal(t, "private, no-store", w.Header().Get("Cache-Control"))
		if want != 200 {
			require.Empty(t, w.Body.Bytes())
		}
		return w.Body.Bytes()
	}
	for _, tweak := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del("X-HHC-Passport-MAC") },
		func(r *http.Request) { r.Header.Add("X-HHC-Passport-MAC", r.Header.Get("X-HHC-Passport-MAC")) },
		func(r *http.Request) {
			r.Header.Set("X-HHC-Passport-MAC", strings.ToUpper(r.Header.Get("X-HHC-Passport-MAC")))
		},
		func(r *http.Request) { r.Header.Set("X-HHC-Caller-App-Id", "hhc-web-api") },
		func(r *http.Request) { r.Header.Set("Dapr-Caller-App-Id", "account-api") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer fixture") },
		func(r *http.Request) {
			r.ContentLength++
			r.Body = io.NopCloser(io.MultiReader(r.Body, strings.NewReader(" ")))
		},
	} {
		call(403, tweak)
	}
	call(404, func(r *http.Request) { r.RequestURI += "?x=1" })
	h.worker.Lock()
	call(503, nil)
	h.worker.Unlock()
	require.Zero(t, checks)
	require.Equal(t, "{}", string(call(200, nil)))
	require.Equal(t, 3, checks)
	grant["action"] = "view"
	grant["grantId"] = uuid.NewString()
	denyAt = 6
	call(403, nil)
	require.Contains(t, string(call(200, nil)), "imageBase64")
	require.Equal(t, 9, checks)
	grant["action"] = "delete"
	grant["grantId"] = uuid.NewString()
	call(200, nil)
	call(200, nil)
	require.Equal(t, 11, checks)
	props, err := store.Inspect(context.Background(), objectKey(ref), "", 0)
	require.NoError(t, err)
	require.Zero(t, props.Size)
	grant["action"] = "upload"
	call(503, nil)
	grant["action"] = "view"
	call(503, nil)
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
