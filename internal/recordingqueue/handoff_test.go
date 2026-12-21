package recordingqueue

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"hhc/asset-api/internal/assets"
)

func TestLiveJobLogsOneTerminalOutcome(t *testing.T) {
	for _, tc := range []struct {
		cause, want string
		settled     bool
	}{
		{"success", "completed", true},
		{"signal", "shutdown", false},
		{"heartbeat", "lost", false},
		{"queue", "queue_failed", false},
		{"stall", "stalled", true},
		{"retry", "retry_handoff", true},
		{"conflict", "lost", true},
		{"mixed", "failed", true},
	} {
		t.Run(tc.cause, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var log bytes.Buffer
				logger := slog.Default()
				slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
				defer slog.SetDefault(logger)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r, q := &testRepo{}, progressQueue()
				if tc.cause == "heartbeat" {
					r.renewErr = errors.New("heartbeat failed")
				}
				if tc.cause == "queue" {
					q.renewErr = errors.New("visibility failed")
				}
				j := NewLiveJob(r, q, func(ctx context.Context, _ Event) (err error) {
					defer func() { ReportLiveHandoff(ctx, true, 2, 1, time.Second, err) }()
					switch tc.cause {
					case "success":
						return nil
					case "signal":
						cancel()
					case "stall":
						return ErrLiveStalled
					case "retry":
						return errors.Join(ErrLiveRetryHandoff, nil)
					case "conflict":
						return assets.ErrConflict
					case "mixed":
						return errors.Join(ErrLiveRetryHandoff, errors.New("sibling failed"))
					}
					<-ctx.Done()
					return ctx.Err()
				})
				j.renewEvery = 10 * time.Second
				err := j.Run(ctx)
				if (err == nil) != (tc.cause == "retry" || tc.cause == "success") || r.finished != tc.settled || q.acked != tc.settled {
					t.Errorf("err=%v finish=%v ack=%v", err, r.finished, q.acked)
				}
				if got := log.String(); strings.Count(got, "recording_live_handoff") != 1 || !strings.Contains(got, "outcome="+tc.want+" ") {
					t.Errorf("expected one %s, got %s", tc.want, got)
				}
			})
		})
	}
}

func TestLiveHandoffOutcome(t *testing.T) {
	for _, tc := range []struct {
		s    liveSummary
		want string
	}{
		{liveSummary{}, "busy"},
		{liveSummary{acquired: true}, "no_work"},
		{liveSummary{acquired: true, claims: 1}, "no_progress"},
		{liveSummary{acquired: true, claims: 1, published: 1}, "completed"},
	} {
		if got := tc.s.outcome(t.Context(), nil); got != tc.want {
			t.Fatalf("wake mistaken for completed work: got %s, want %s", got, tc.want)
		}
	}
}
