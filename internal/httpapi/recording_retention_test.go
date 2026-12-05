package httpapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
)

type retentionStoreStub struct{ calls int }

func (s *retentionStoreStub) RecordingLifecycle(context.Context, []assets.RecordingLifecycleBinding, []assets.RecordingSourceLifecycleBinding, []string) (assets.RecordingLifecycleSnapshot, error) {
	s.calls++
	return assets.RecordingLifecycleSnapshot{}, nil
}

func (s *retentionStoreStub) GetRetentionPolicy(context.Context) (assets.RecordingRetentionPolicy, error) {
	s.calls++
	return assets.RecordingRetentionPolicy{RetentionDays: 30, Revision: 1}, nil
}
func (s *retentionStoreStub) PreviewRetentionPolicy(context.Context, int) (assets.RecordingRetentionPreview, error) {
	s.calls++
	return assets.RecordingRetentionPreview{}, nil
}
func (s *retentionStoreStub) UpdateRetentionPolicy(context.Context, assets.UpdateRecordingRetentionInput) (assets.RecordingRetentionPolicy, error) {
	s.calls++
	return assets.RecordingRetentionPolicy{}, nil
}

func TestRecordingRetentionOwnerAndHumanMutationBoundary(t *testing.T) {
	s := &retentionStoreStub{}
	h := New(nil, nil, map[string]bool{"hhc-web-api": true, "account-api": true}, true, "", CallerConfig{}, nil).
		WithRecordingPackages(assets.NewRecordingPackageService(&httpPackageRepo{}, httpPackageObjects{}, nil)).WithRecordingRetention(s).Routes()
	for _, tc := range []struct {
		method, path, caller, actor, body string
		status                            int
	}{
		{"POST", "/priv/recordings/lifecycle", "hhc-web-api", "", `{"items":[],"sourceItems":[{"recordingId":"recording-1","sourceId":"source-1"}]}`, 200},
		{"POST", "/priv/recordings/lifecycle", "account-api", "", `{"items":[],"sourceItems":[]}`, 403},
		{"GET", "/priv/recordings/retention-policy", "hhc-web-api", "", "", 200},
		{"GET", "/priv/recordings/retention-policy", "account-api", "", "", 403},
		{"POST", "/priv/recordings/retention-policy/preview", "hhc-web-api", "", `{"retentionDays":14}`, 403},
		{"PUT", "/priv/recordings/retention-policy", "hhc-web-api", "", `{"retentionDays":14}`, 403},
		{"POST", "/priv/recordings/retention-policy/preview", "hhc-web-api", "11111111-1111-4111-8111-111111111111", `{"retentionDays":14}`, 200},
	} {
		r := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		r.Header.Set("X-Internal-Caller-App-Id", tc.caller)
		r.Header.Set("X-HHC-Actor-ID", tc.actor)
		r.Header.Set("X-HHC-Request-ID", "retention-test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("%+v: %d %s", tc, w.Code, w.Body.String())
		}
	}
	if s.calls != 3 {
		t.Fatalf("unauthorized calls reached store: %d", s.calls)
	}
}

func (s *retentionStoreStub) SetRecordingRetention(context.Context, string, assets.SetRecordingRetentionInput) (assets.RecordingRetentionState, error) {
	s.calls++
	return assets.RecordingRetentionState{}, nil
}

func TestCMSRetentionServicePrincipal(t *testing.T) {
	s := &retentionStoreStub{}
	h := New(nil, nil, map[string]bool{"hhc-web-api": true}, true, "", CallerConfig{}, nil).WithRecordingPackages(assets.NewRecordingPackageService(&httpPackageRepo{}, httpPackageObjects{}, nil)).WithRecordingRetention(s).Routes()
	for _, tc := range []struct {
		actorType, actor string
		status           int
	}{{"user", "11111111-1111-4111-8111-111111111111", 200}, {"service", "11111111-1111-4111-8111-111111111111", 200}, {"service", "", 403}, {"", "11111111-1111-4111-8111-111111111111", 403}} {
		r := httptest.NewRequest("PUT", "/priv/recordings/recording-id/retention", strings.NewReader(`{"permanentRetention":true}`))
		r.Header.Set("X-Internal-Caller-App-Id", "hhc-web-api")
		r.Header.Set("X-HHC-Actor-Type", tc.actorType)
		r.Header.Set("X-HHC-Actor-ID", tc.actor)
		r.Header.Set("X-HHC-Request-ID", "cli-test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != tc.status {
			t.Fatalf("actor %s: %d %s", tc.actorType, w.Code, w.Body.String())
		}
	}
	for _, tc := range []struct{ caller, path string }{
		{"hhc-web-api", "/priv/recordings/retention-policy"},
		{"hhc-web-bulletin-worker", "/priv/recordings/recording-id/retention"},
	} {
		r := httptest.NewRequest("PUT", tc.path, strings.NewReader(`{"permanentRetention":true}`))
		r.Header.Set("X-Internal-Caller-App-Id", tc.caller)
		r.Header.Set("X-HHC-Actor-ID", "11111111-1111-4111-8111-111111111111")
		r.Header.Set("X-HHC-Actor-Type", "service")
		r.Header.Set("X-HHC-Request-ID", "cli-test")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 403 {
			t.Fatalf("unexpected mutation access %+v %d", tc, w.Code)
		}
	}

}

func TestLegacyLifecyclePreservesOtherRecordingsAndSkipsOverrideWrites(t *testing.T) {
	now := time.Now().UTC()
	snapshot := assets.RecordingLifecycleSnapshot{
		RecordingItems: []assets.RecordingRetentionState{{RecordingID: "hold"}},
		Items: []assets.RecordingPackageStatus{
			{PackageID: "finite", State: "ready", ReadyAt: &now, MediaExpiresAt: &now},
			{PackageID: "hold", State: "ready", PermanentRetention: true, ReadyAt: &now, RetentionVersion: 1},
			{PackageID: "reset", State: "ready", ReadyAt: &now, UploadedAt: &now, MediaExpiresAt: &now, RetentionVersion: 2},
		},
	}
	legacyLifecycle(&snapshot)
	if len(snapshot.RecordingItems) != 0 || len(snapshot.Items) != 3 || snapshot.Items[0].State != "ready" || snapshot.Items[0].MediaExpiresAt == nil {
		t.Fatal("lost legacy lifecycle bindings")
	}
	for i, id := range []string{"hold", "reset"} {
		p := snapshot.Items[i+1]
		if p.PackageID != id || p.State != "validating" || p.ReadyAt != nil || p.MediaExpiresAt != nil || p.UploadedAt != nil || p.RetentionVersion != 0 || p.PermanentRetention {
			t.Fatalf("unsafe legacy projection for %s: %+v", id, p)
		}
	}
}
