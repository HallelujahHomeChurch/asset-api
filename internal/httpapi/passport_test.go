package httpapi

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPassportRouteOptIn(t *testing.T) {
	h := New(nil, nil, map[string]bool{"account-api": true, "hhc-web-api": true}, false, "", CallerConfig{}, nil)
	call := func(routes http.Handler, caller string, want int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/priv/assets/passport-photo", nil)
		r.Header.Set("X-HHC-Caller-App-Id", caller)
		w := httptest.NewRecorder()
		routes.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("got %d want %d", w.Code, want)
		}
	}
	call(h.Routes(), "account-api", 405)
	routes := h.WithPassportPhotos(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })).Routes()
	call(routes, "account-api", 204)
	call(routes, "hhc-web-api", 403)
	call(routes, "", 403)
}
