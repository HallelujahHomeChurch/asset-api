package r2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws/retry"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"hhc/asset-api/internal/telemetry"
)

const fixturePolicy = `{"recordingId":"11111111-1111-4111-8111-111111111111","epoch":1,"rangeRevision":1,"startSequence":0,"endSequenceExclusive":null,"revoked":false,"memberState":"live"}`

func TestAuthorityReadDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		stage, state string
		cancel       bool
	}{
		{"get", "deadline", false}, {"body", "deadline", false}, {"get", "canceled", true}, {"validate", "active", false},
	} {
		t.Run(tc.stage+"_"+tc.state, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			defer slog.SetDefault(prev)
			var sends atomic.Int32
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				sends.Add(1)
				if tc.cancel {
					cancel()
				}
				switch tc.stage {
				case "validate":
					io.WriteString(w, "invalid-private-fixture")
					return
				case "body":
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			store := packageListStore(server)
			id := strings.Repeat("b", 32)
			request := httptest.NewRequestWithContext(ctx, "POST", "/priv/recording-captures/"+id+"/grant", nil)
			request.Header.Set("X-HHC-Request-ID", strings.Repeat("c", 32))
			telemetry.Server(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if _, err := store.ReadBroadcastRange(r.Context(), id); err == nil {
					t.Error("expected failure")
				}
				w.WriteHeader(503)
			})).ServeHTTP(httptest.NewRecorder(), request)
			for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
				var e map[string]any
				if err := json.Unmarshal([]byte(line), &e); err != nil {
					t.Fatal(err)
				}
				if e["msg"] != "broadcast_authority_read" {
					continue
				}
				if e["route_id"] != "recording_live_grant" || e["request_id"] != strings.Repeat("c", 32) || e["context_state"] != tc.state || e["stage"] != tc.stage || e["sends"] != float64(sends.Load()) || sends.Load() != 1 {
					t.Fatalf("unexpected event %s", line)
				}
				if !strings.Contains(line, `"headers_or_error_ms"`) || strings.Contains(line, id) || strings.Contains(line, "invalid-private-fixture") {
					t.Fatalf("unsafe/incomplete event %s", line)
				}
				return
			}
			t.Fatal("no authority diagnostic")
		})
	}
}

func TestAuthorityStaleConnection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		secondStall bool
		budget      time.Duration
		want        int32
	}{
		{"recover", false, 10 * time.Second, 2},
		{"exhausted", true, 10 * time.Second, 2},
		{"insufficient_parent", false, 3 * time.Second, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			addresses := make(chan string, 5)
			server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.ProtoMajor != 2 {
					t.Error("expected multiplexed transport")
				}
				addresses <- r.RemoteAddr
				n := calls.Add(1)
				if n == 2 || n > 2 && tc.secondStall {
					<-r.Context().Done()
					return
				}
				io.WriteString(w, fixturePolicy)
			}))
			server.EnableHTTP2 = true
			server.StartTLS()
			defer server.Close()
			store := packageListStore(server)
			opts := store.client.Options()
			opts.HTTPClient = awshttp.NewBuildableClient().WithTransportOptions(func(tr *http.Transport) {
				tr.TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				tr.ForceAttemptHTTP2 = true
			})
			store.client = s3.New(opts)
			id := strings.Repeat("a", 32)
			if _, err := store.ReadBroadcastRange(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			warm := <-addresses
			parent, cancel := context.WithTimeout(t.Context(), tc.budget)
			defer cancel()
			started := time.Now()
			raw, err := store.ReadBroadcastRange(parent, id)
			elapsed := time.Since(started)
			if elapsed > 5*time.Second || calls.Load() != 1+tc.want || <-addresses != warm {
				t.Fatalf("elapsed=%s attempts=%d", elapsed, calls.Load()-1)
			}
			if tc.want == 2 && <-addresses == warm {
				t.Fatal("retry reused the stalled connection")
			}
			if tc.secondStall || tc.want == 1 {
				if !errors.Is(err, context.DeadlineExceeded) || raw != nil {
					t.Fatalf("expected deadline, got %v", err)
				}
			} else if err != nil || string(raw) != fixturePolicy {
				t.Fatalf("expected recovery, got %v", err)
			}
		})
	}
}

func TestAuthorityDeniedNeverRetries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"denied", 403, "<Error><Code>AccessDenied</Code></Error>"},
		{"missing", 404, "<Error><Code>NoSuchKey</Code></Error>"},
		{"unavailable", 503, "<Error><Code>ServiceUnavailable</Code></Error>"},
		{"corrupt", 200, "invalid"},
		{"revoked", 200, strings.Replace(fixturePolicy, `"revoked":false`, `"revoked":true`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer server.Close()
			store := retryingAuthorityStore(server)
			raw, err := store.ReadBroadcastRange(t.Context(), strings.Repeat("b", 32))
			if calls.Load() != 1 {
				t.Fatalf("sent %d attempts", calls.Load())
			}
			if tc.name == "revoked" {
				if err != nil || string(raw) != tc.body {
					t.Fatal("revoked evidence must reach the caller unchanged")
				}
			} else if err == nil || raw != nil {
				t.Fatal("failed response accepted")
			}
		})
	}
}

func retryingAuthorityStore(server *httptest.Server) *Store {
	store := packageListStore(server)
	opts := store.client.Options()
	opts.RetryMaxAttempts = 4
	opts.Retryer = retry.NewStandard(func(o *retry.StandardOptions) { o.MaxAttempts = 4; o.MaxBackoff = time.Millisecond })
	store.client = s3.New(opts)
	return store
}

func TestAuthorityTransportRetryBound(t *testing.T) {
	for _, mode := range []string{"fresh", "reused"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/warm" {
					return
				}
				calls.Add(1)
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				conn.Close()
			}))
			defer server.Close()
			if mode == "reused" {
				// net/http may replay a GET once itself after a reused socket closes.
				resp, err := server.Client().Get(server.URL + "/warm")
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
			}
			_, err := retryingAuthorityStore(server).ReadBroadcastRange(t.Context(), strings.Repeat("b", 32))
			if err == nil || calls.Load() != 2 {
				t.Fatalf("sends=%d error=%v", calls.Load(), err)
			}
		})
	}
}

func TestAuthorityReadReportsTransportRetry(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(prev)
	var sends atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if sends.Add(1) == 1 {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Error(err)
				return
			}
			conn.Close()
			return
		}
		// Exercise a slow successful logical read, including both wire attempts.
		time.Sleep(time.Second)
		io.WriteString(w, fixturePolicy)
	}))
	defer server.Close()
	store := retryingAuthorityStore(server)
	_, err := store.ReadBroadcastRange(t.Context(), strings.Repeat("a", 32))
	if err != nil || sends.Load() != 2 {
		t.Fatalf("sends=%d err=%v", sends.Load(), err)
	}
	var event struct {
		Sends    int
		Attempts map[string]struct {
			Status    int
			FirstByte int64 `json:"first_byte_ms"`
		}
	}
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &event); err != nil {
		t.Fatal(err)
	}
	if event.Sends != 2 || event.Attempts["1"].Status != 0 || event.Attempts["2"].Status != 200 || event.Attempts["2"].FirstByte < 900 {
		t.Fatalf("attempts %+v", event)
	}
}
