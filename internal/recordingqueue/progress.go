package recordingqueue

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

type liveJobKey struct{}

var ErrLiveStalled = errors.New("live claim stopped advancing")

// Allow more than a one-minute first-segment freeze. Subsequent stages
// retain their own shorter I/O budgets. A heartbeat is never progress.
const liveStageLimit = 90 * time.Second

// WatchLiveClaim scopes the clock to one admitted operation in event mode.
// The caller reports stage transitions serially and must stop the clock on
// return. An idle worker or a sibling claim has no effect on this clock.
func WatchLiveClaim(parent context.Context, stage string) (context.Context, func(string), func()) {
	abortJob, ok := parent.Value(liveJobKey{}).(context.CancelCauseFunc)
	if !ok {
		return parent, func(string) {}, func() {}
	}
	ctx, cancel := context.WithCancelCause(parent)
	transitions := make(chan string)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		timer := time.NewTimer(liveStageLimit)
		defer timer.Stop()
		for {
			select {
			case <-parent.Done():
				return
			case <-done:
				return
			case next := <-transitions:
				if next != stage {
					stage = next
					timer.Reset(liveStageLimit)
				}
			case <-timer.C:
				slog.Warn("recording_live_stalled", "stage", stage)
				cancel(ErrLiveStalled)
				// Give cooperative media time to unwind without canceling its sibling.
				// A stuck process must stop renewing the wake even if pool.join blocks.
				select {
				case <-parent.Done():
				case <-done:
				case <-time.After(5 * time.Second):
					abortJob(ErrLiveStalled)
				}
				return
			}
		}
	}()
	advance := func(next string) {
		select {
		case transitions <- next:
		case <-ctx.Done():
		}
	}
	stop := func() {
		close(done)
		<-stopped
		cancel(nil)
	}
	return ctx, advance, stop
}

// RunLiveAuxiliary bounds the synchronous cover/preview pass between
// polls. An optional media error normally only logs a warning, but a stalled
// pass must return its cause to the job even if the callback swallows it.
func RunLiveAuxiliary(ctx context.Context, run func(context.Context) bool) (bool, error) {
	work, _, stop := WatchLiveClaim(ctx, "auxiliary")
	defer stop()
	processed := run(work)
	if errors.Is(context.Cause(work), ErrLiveStalled) {
		return false, ErrLiveStalled
	}
	return processed, nil
}
