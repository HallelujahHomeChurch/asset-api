package assets

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"hhc/asset-api/internal/telemetry"
)

func TestConfirmLostResponse(t *testing.T) {
	svc, repo, objects, now, c := captureTest(t)
	o := RecordingPackageObject{Path: "720p/seg-000000.m4s", SizeBytes: 10, SHA256: strings.Repeat("a", 64)}
	declareCapture(t, svc, c, []RecordingPackageObject{o})
	objects.sizes["recordings/packages/"+c.ID+"/staging/"+o.Path] = o.SizeBytes
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	key := "lost-response-key"
	before := len(repo.captures[c.ID].Receipts)
	var first RecordingCaptureReceipt
	handler := telemetry.Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted, err := svc.Confirm(r.Context(), c.ID, c.ActorID, key, []string{o.Path})
		if err != nil {
			t.Fatal(err)
		}
		first = accepted.Receipt
		// Simulate the downstream caller losing the response after the commit.
		w.WriteHeader(http.StatusBadGateway)
	}))
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/priv/recording-captures/"+c.ID+"/confirm", nil))
	*now = now.Add(time.Minute)
	svc.objects = confirmHookObjects{objects, func() (map[string]int64, error) { t.Fatal("replay reached LIST"); return nil, nil }}
	replay, err := svc.Confirm(t.Context(), c.ID, c.ActorID, key, []string{o.Path})
	if err != nil || replay.Receipt != first || len(repo.captures[c.ID].Receipts) != before+1 || len(repo.captures[c.ID].Objects) != 1 {
		t.Fatalf("unexpected replay: %v", err)
	}
	var log struct {
		Route  string                                   `json:"route_id"`
		Phases map[string]struct{ Count, Failures int } `json:"phase_totals"`
	}
	if err := json.Unmarshal(logs.Bytes(), &log); err != nil || log.Route != "capture_confirm" {
		t.Fatalf("confirm route=%q err=%v", log.Route, err)
	}
	for _, phase := range []string{"confirm_preflight", "confirm_list", "confirm_commit"} {
		value := log.Phases[phase]
		if value.Count != 1 || value.Failures != 0 {
			t.Fatalf("phase %s: %+v", phase, value)
		}
	}
	for _, secret := range []string{c.ID, c.ActorID, o.Path, key} {
		if strings.Contains(logs.String(), secret) {
			t.Fatal("diagnostic leaked a private value")
		}
	}
}
