package recordingqueue

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"hhc/asset-api/internal/assets"
)

var (
	errLiveHeartbeat = errors.New("live owner heartbeat failed")
	errLiveQueue     = errors.New("live queue operation failed")
)

type liveSummaryKey struct{}
type liveSummary struct {
	acquired  bool
	claims    int
	published int64
}

// The event Job owns the final outcome, including failures after media drains.
// A buffered report also lets a late worker exit after a watchdog timeout.
func ReportLiveHandoff(ctx context.Context, acquired bool, claims int, published int64, elapsed time.Duration, err error) {
	s := liveSummary{acquired, claims, published}
	if report, ok := ctx.Value(liveSummaryKey{}).(chan liveSummary); ok {
		report <- s
		return
	}
	s.log(ctx, 0, elapsed, err)
}

func (s liveSummary) log(ctx context.Context, generation int64, elapsed time.Duration, err error) {
	slog.Info("recording_live_handoff", "outcome", s.outcome(ctx, err), "generation", generation, "elapsed_ms", elapsed.Milliseconds(), "claims", s.claims, "published_count", s.published)
}

func (s liveSummary) outcome(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, ErrLiveStalled):
		return "stalled"
	case errors.Is(err, errLiveHeartbeat), errors.Is(err, assets.ErrConflict):
		return "lost"
	case errors.Is(err, context.Canceled) && ctx.Err() == context.Canceled:
		return "shutdown"
	case errors.Is(err, errLiveQueue):
		return "queue_failed"
	case retryHandoffOnly(err):
		return "retry_handoff"
	case err != nil:
		return "failed"
	case !s.acquired:
		return "busy"
	case s.claims == 0:
		return "no_work"
	case s.published == 0:
		return "no_progress"
	default:
		return "completed"
	}
}

// The pool joins errors from all active slots. Never turn a sibling's
// independent failure into a successful handoff.
func retryHandoffOnly(err error) bool {
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		causes := joined.Unwrap()
		for _, cause := range causes {
			if !retryHandoffOnly(cause) {
				return false
			}
		}
		return len(causes) > 0
	}
	return err == ErrLiveRetryHandoff
}
