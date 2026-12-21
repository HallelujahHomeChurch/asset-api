package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
)

type readyBatchRepo struct {
	assets.RecordingPackageRepository
	values map[string]assets.RecordingPackage
	err    error
	errAt  int
	calls  int
}

func (r *readyBatchRepo) Get(ctx context.Context, id string) (assets.RecordingPackage, error) {
	r.calls++
	if err := ctx.Err(); err != nil {
		return assets.RecordingPackage{}, err
	}
	if r.err != nil && (r.errAt == 0 || r.calls == r.errAt) {
		return assets.RecordingPackage{}, r.err
	}
	p, ok := r.values[id]
	if !ok {
		return p, assets.ErrNotFound
	}
	return p, nil
}

func (r *readyBatchRepo) GetReadyBatch(ctx context.Context, ids []string) (map[string]assets.RecordingPackage, error) {
	r.calls++
	result := make(map[string]assets.RecordingPackage)
	for i, id := range ids {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if r.err != nil && (r.errAt == 0 || i+1 == r.errAt) {
			return result, r.err
		}
		if p, ok := r.values[id]; ok {
			result[id] = p
		}
	}
	return result, nil
}

func readyBatchRequest(h http.Handler, body, caller string) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/priv/recording-packages/ready-batch", strings.NewReader(body))
	r.Header.Set("X-Internal-Caller-App-Id", caller)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestReadyBatchMatchesCanonicalReadyAndKeepsPrivateFieldsOut(t *testing.T) {
	now := time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)
	ready, expiry := now.Add(-time.Hour), now.Add(time.Hour)
	for _, count := range []int{1, 25, 100} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			repo := &readyBatchRepo{values: map[string]assets.RecordingPackage{}}
			var items []assets.RecordingLifecycleBinding
			for i := range count {
				id := fmt.Sprintf("package-%d", i)
				recording := fmt.Sprintf("recording-%d", i)
				items = append(items, assets.RecordingLifecycleBinding{PackageID: id, RecordingID: recording})
				repo.values[id] = assets.RecordingPackage{ID: id, SessionID: id, RecordingID: recording, OwnerService: "hhc-web-api", ActorID: "private-uploader", State: "ready", ReadyAt: &ready, UploadedAt: &ready, MediaExpiresAt: &expiry, RetentionRevision: 3, FinalPrefix: "private/final/", Inventory: assets.RecordingPackageInventory{Objects: []assets.RecordingPackageObject{{Path: "private-object"}}, Renditions: []assets.RecordingRendition{{Name: "720p", DurationSeconds: 42}}}}
			}
			svc := assets.NewRecordingPackageService(repo, httpPackageObjects{}, func() time.Time { return now })
			h := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(svc).Routes()
			body, _ := json.Marshal(map[string]any{"items": items})
			w := readyBatchRequest(h, string(body), "hhc-web-api")
			if w.Code != 200 || repo.calls != 1 || w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatalf("status=%d calls=%d body=%s", w.Code, repo.calls, w.Body.String())
			}
			var response struct {
				Items []struct {
					assets.RecordingLifecycleBinding
					Status  string                        `json:"status"`
					Package assets.RecordingPackageStatus `json:"package"`
				} `json:"items"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Items) != count {
				t.Fatalf("invalid response: %v", err)
			}
			for i, item := range response.Items {
				if item.RecordingLifecycleBinding != items[i] || item.Status != "ready" || item.Package.SessionID != items[i].PackageID || item.Package.UploadedAt == nil || item.Package.RetentionRevision != 3 || item.Package.Renditions[0].DurationSeconds != 42 {
					t.Fatalf("wrong ready projection: %+v", item)
				}
			}
			for _, private := range []string{"private-uploader", "private/final", "private-object", "inventory", "ownerService"} {
				if strings.Contains(w.Body.String(), private) {
					t.Fatalf("private field exposed: %s", private)
				}
			}
		})
	}
}

func TestReadyBatchValidatesBeforeAnyLookupAndFailsClosed(t *testing.T) {
	repo := &readyBatchRepo{}
	svc := assets.NewRecordingPackageService(repo, httpPackageObjects{}, time.Now)
	h := New(nil, nil, map[string]bool{"hhc-web-api": true, "account-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(svc).Routes()
	valid := `{"items":[{"recordingId":"r","packageId":"p"}]}`
	var oversized []assets.RecordingLifecycleBinding
	for i := range 101 {
		oversized = append(oversized, assets.RecordingLifecycleBinding{RecordingID: "r", PackageID: fmt.Sprint(i)})
	}
	large, _ := json.Marshal(map[string]any{"items": oversized})
	for _, body := range []string{`{}`, `{"items":[]}`, `{"items":[{"recordingId":"","packageId":"p"}]}`, `{"items":[{"recordingId":"r","packageId":"p"},{"recordingId":"r","packageId":"p"}]}`, `{"items":[{"recordingId":"r","packageId":"p","unknown":true}]}`, valid + `{}`, string(large), `{"items":[{"recordingId":"` + strings.Repeat("x", 33_000) + `","packageId":"p"}]}`} {
		w := readyBatchRequest(h, body, "hhc-web-api")
		if w.Code != 400 || repo.calls != 0 {
			t.Fatalf("validation status=%d lookups=%d", w.Code, repo.calls)
		}
	}
	for _, caller := range []string{"", "account-api"} {
		if w := readyBatchRequest(h, valid, caller); w.Code != 403 || repo.calls != 0 {
			t.Fatalf("caller admitted: %q %d", caller, w.Code)
		}
	}
	for _, err := range []error{errors.New("private store failure"), context.Canceled} {
		repo.err = err
		w := readyBatchRequest(h, valid, "hhc-web-api")
		if w.Code < 500 || strings.Contains(w.Body.String(), "private store failure") {
			t.Fatalf("store error swallowed/exposed: %d %s", w.Code, w.Body.String())
		}
	}
	repo.calls, repo.errAt = 0, 2
	now := time.Now()
	ready, expiry := now.Add(-time.Hour), now.Add(time.Hour)
	repo.values = map[string]assets.RecordingPackage{"p": {ID: "p", OwnerService: "hhc-web-api", RecordingID: "r", State: "ready", ReadyAt: &ready, MediaExpiresAt: &expiry, FinalPrefix: "final/"}}
	w := readyBatchRequest(h, `{"items":[{"recordingId":"r","packageId":"p"},{"recordingId":"r","packageId":"q"}]}`, "hhc-web-api")
	if w.Code < 500 || strings.Contains(w.Body.String(), `"items"`) || repo.calls != 1 {
		t.Fatalf("partial success leaked: %d %s", w.Code, w.Body.String())
	}
	repo.calls = 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := httptest.NewRequest("POST", "/priv/recording-packages/ready-batch", strings.NewReader(valid)).WithContext(ctx)
	r.Header.Set("X-Internal-Caller-App-Id", "hhc-web-api")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code < 500 || repo.calls != 0 {
		t.Fatalf("canceled batch continued: %d calls=%d", w.Code, repo.calls)
	}
	noService := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).Routes()
	if w := readyBatchRequest(noService, valid, "hhc-web-api"); w.Code != 503 {
		t.Fatalf("disabled route: %d", w.Code)
	}
}

func TestReadyBatchPreservesCanonicalPerItemDenialsAndCompositeBindings(t *testing.T) {
	now := time.Now().UTC()
	ready, expiry := now.Add(-time.Hour), now.Add(time.Hour)
	base := assets.RecordingPackage{ID: "p", SessionID: "p", RecordingID: "r", OwnerService: "hhc-web-api", State: "ready", ReadyAt: &ready, MediaExpiresAt: &expiry, FinalPrefix: "final/"}
	for _, test := range []struct {
		name   string
		mutate func(*assets.RecordingPackage)
	}{
		{"owner", func(p *assets.RecordingPackage) { p.OwnerService = "account-api" }},
		{"binding", func(p *assets.RecordingPackage) { p.RecordingID = "other" }},
		{"state", func(p *assets.RecordingPackage) { p.State = "freezing" }},
		{"readyAt", func(p *assets.RecordingPackage) { p.ReadyAt = nil }},
		{"finalPrefix", func(p *assets.RecordingPackage) { p.FinalPrefix = "" }},
		{"expiry", func(p *assets.RecordingPackage) { p.MediaExpiresAt = &now }},
	} {
		t.Run(test.name, func(t *testing.T) {
			p := base
			test.mutate(&p)
			repo := &readyBatchRepo{values: map[string]assets.RecordingPackage{"p": p}}
			h := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(assets.NewRecordingPackageService(repo, httpPackageObjects{}, func() time.Time { return now })).Routes()
			w := readyBatchRequest(h, `{"items":[{"recordingId":"r","packageId":"p"},{"recordingId":"other","packageId":"p"},{"recordingId":"r","packageId":"missing"}]}`, "hhc-web-api")
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"status":"forbidden"`) || !strings.Contains(w.Body.String(), `"status":"not_found"`) || repo.calls != 1 {
				t.Fatalf("denials: %d %s calls=%d", w.Code, w.Body.String(), repo.calls)
			}
		})
	}
}

func TestReadyBatchUsesProductionInternalAdmission(t *testing.T) {
	repo := &readyBatchRepo{}
	h := New(nil, nil, map[string]bool{"hhc-web-api": true, "account-api": true}, false, "test-app-channel-token", CallerConfig{}, nil).WithRecordingPackages(assets.NewRecordingPackageService(repo, httpPackageObjects{}, time.Now)).Routes()
	for _, tc := range []struct {
		headers map[string]string
		status  int
	}{
		{map[string]string{"X-HHC-Caller-App-Id": "hhc-web-api"}, 200},
		{map[string]string{"Dapr-Caller-App-Id": "hhc-web-api", "dapr-api-token": "test-app-channel-token"}, 200},
		{map[string]string{"Dapr-Caller-App-Id": "hhc-web-api"}, 403},
		{map[string]string{"Dapr-Caller-App-Id": "hhc-web-api", "dapr-api-token": "wrong"}, 403},
		{map[string]string{"X-Internal-Caller-App-Id": "hhc-web-api"}, 403},
		{map[string]string{"X-MS-CLIENT-PRINCIPAL": "untrusted"}, 403},
		{map[string]string{"X-HHC-Caller-App-Id": "hhc-web-api", "Dapr-Caller-App-Id": "hhc-web-api"}, 403},
		{map[string]string{"X-HHC-Caller-App-Id": "account-api"}, 403},
	} {
		r := httptest.NewRequest("POST", "/priv/recording-packages/ready-batch", strings.NewReader(`{"items":[{"recordingId":"r","packageId":"p"}]}`))
		for name, value := range tc.headers {
			r.Header.Set(name, value)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("admission status=%d want=%d", w.Code, tc.status)
		}
	}
}

func TestReadyBatchNegotiatesRetentionWithoutBreakingLegacyCatalog(t *testing.T) {
	now := time.Now().UTC()
	oldUpload, recentUpload, expiry := now.AddDate(-2, 0, 0), now.Add(-time.Hour), now.Add(24*time.Hour)
	repo := &readyBatchRepo{values: make(map[string]assets.RecordingPackage)}
	var bindings []assets.RecordingLifecycleBinding
	for _, id := range []string{"standard", "permanent", "reset", "recent-reset"} {
		p := assets.RecordingPackage{ID: id, SessionID: id, RecordingID: id, OwnerService: "hhc-web-api", State: "ready", ReadyAt: &recentUpload, UploadedAt: &recentUpload, MediaExpiresAt: &expiry, FinalPrefix: "final/"}
		switch id {
		case "permanent":
			p.PermanentRetention, p.RetentionVersion, p.MediaExpiresAt = true, 1, nil
		case "reset":
			p.UploadedAt, p.RetentionVersion = &oldUpload, 2
		case "recent-reset":
			p.RetentionVersion = 2
		}
		repo.values[id] = p
		bindings = append(bindings, assets.RecordingLifecycleBinding{RecordingID: id, PackageID: id})
	}
	svc := assets.NewRecordingPackageService(repo, httpPackageObjects{}, func() time.Time { return now })
	h := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(svc).Routes()
	body, _ := json.Marshal(map[string]any{"items": bindings})
	for _, aware := range []bool{false, true} {
		req := httptest.NewRequest(http.MethodPost, "/priv/recording-packages/ready-batch", strings.NewReader(string(body)))
		req.Header.Set("X-Internal-Caller-App-Id", "hhc-web-api")
		if aware {
			req.Header.Set("X-HHC-Recording-Retention", "1")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		var response struct {
			Items []struct {
				Status  string
				Package map[string]any
			}
		}
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &response) != nil || len(response.Items) != len(bindings) {
			t.Fatalf("batch: %s", w.Body.String())
		}
		for i, item := range response.Items {
			id := bindings[i].PackageID
			if !aware {
				for _, key := range []string{"permanentRetention", "retentionVersion", "mediaCleaned"} {
					if _, found := item.Package[key]; found {
						t.Fatalf("unexpected legacy field %s", key)
					}
				}
				if id != "standard" {
					if item.Status != "not_found" || item.Package != nil {
						t.Fatalf("incompatible legacy item: %v", item)
					}
					continue
				}
			}
			if item.Status != "ready" || item.Package["packageId"] != id {
				t.Fatalf("missing ready %s", id)
			}
			if aware && id == "permanent" && (item.Package["permanentRetention"] != true || item.Package["retentionVersion"] != float64(1) || item.Package["mediaExpiresAt"] != nil) {
				t.Fatal("missing permanent evidence")
			}
			if aware && (id == "reset" || id == "recent-reset") && item.Package["retentionVersion"] != float64(2) {
				t.Fatal("missing reset evidence")
			}
		}
	}
}

func TestReadyBatchParity(t *testing.T) {
	now := time.Now().UTC()
	expires := now.Add(time.Hour)
	p := assets.RecordingPackage{ID: "p", SessionID: "p", OwnerService: "hhc-web-api", RecordingID: "r", State: "ready", ReadyAt: &now, FinalPrefix: "final/", MediaExpiresAt: &expires}
	repo := &readyBatchRepo{values: map[string]assets.RecordingPackage{"p": p}}
	svc := assets.NewRecordingPackageService(repo, nil, func() time.Time { return now })
	h := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(svc).Routes()
	w := readyBatchRequest(h, `{"items":[{"recordingId":"other","packageId":"p"},{"recordingId":"r","packageId":"missing"},{"recordingId":"r","packageId":"p"}]}`, "hhc-web-api")
	var result struct {
		Items []struct {
			Status  string
			Package *assets.RecordingPackageStatus
		}
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Items) != 3 || repo.calls != 1 {
		t.Fatalf("status=%d calls=%d body=%s", w.Code, repo.calls, w.Body)
	}
	for i, want := range []string{"forbidden", "not_found", "ready"} {
		item := result.Items[i]
		if item.Status != want || (item.Package != nil) != (i == 2) {
			t.Fatalf("unexpected item %d: %+v", i, item)
		}
	}
}
