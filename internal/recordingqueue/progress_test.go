package recordingqueue

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"hhc/asset-api/internal/derivativequeue"
)

func progressQueue() *testQueue {
	return &testQueue{message: derivativequeue.Message{Body: `{"type":"asset.recording.wake.v1","version":1,"lane":"live","generation":1,"token":"fixture"}`, PopReceipt: "new"}}
}

func TestLiveStalledClaimStopsRenewalWithoutHeartbeatFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, q := &liveRenewRecorder{}, progressQueue()
		release := make(chan struct{})
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
		defer cancel()
		start := time.Now()
		err := NewLiveJob(r, q, func(ctx context.Context, _ Event) error {
			_, _, stop := WatchLiveClaim(ctx, "validation")
			defer stop()
			<-release
			return nil
		}).Run(ctx)
		close(release)
		synctest.Wait()
		if err == nil || time.Since(start) > 110*time.Second || r.renewals > 19 || r.finished || q.acked {
			t.Fatal(err, time.Since(start), r.renewals, r.finished, q.acked)
		}
	})
}

func TestLiveClaimProgressIsIndependentAndIdleDoesNotExpire(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, q := &liveRenewRecorder{}, progressQueue()
		err := NewLiveJob(r, q, func(ctx context.Context, _ Event) error {
			time.Sleep(3 * time.Minute) // no admitted media
			slow, _, stop := WatchLiveClaim(ctx, "validation")
			other, advance, finish := WatchLiveClaim(ctx, "validation")

			time.Sleep(70 * time.Second)
			advance("publication")
			time.Sleep(21 * time.Second)
			if !errors.Is(context.Cause(slow), ErrLiveStalled) || other.Err() != nil {
				return errors.New("sibling masked the stall or was canceled")
			}
			stop()
			time.Sleep(20 * time.Second)
			if other.Err() != nil {
				return other.Err()
			}
			finish()
			time.Sleep(2 * time.Minute)
			return ctx.Err()
		}).Run(t.Context())
		if err != nil || !r.finished || !q.acked {
			t.Fatal(err, r.finished, q.acked)
		}
	})
}

func TestLiveAuxiliaryStallCannotBlockNextSegment(t *testing.T) {
	for _, cooperative := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			r, q := &liveRenewRecorder{}, progressQueue()
			release := make(chan struct{})
			start := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
			defer cancel()
			err := NewLiveJob(r, q, func(ctx context.Context, _ Event) error {
				_, err := RunLiveAuxiliary(ctx, func(work context.Context) bool {
					if cooperative {
						<-work.Done()
					} else {
						<-release
					}
					return true
				})
				return err
			}).Run(ctx)
			close(release)
			synctest.Wait()
			if err == nil || time.Since(start) > 110*time.Second || r.renewals > 19 {
				t.Fatal(err, time.Since(start), r.renewals)
			}
			if !cooperative && (q.acked || r.finished) {
				t.Fatal("settled while auxiliary media was still blocked")
			}
			if cooperative && !errors.Is(err, ErrLiveStalled) {
				t.Fatal("lost timeout cause", err)
			}
		})
	}
}

func TestLiveSegmentStallAfterStartup(t *testing.T) {
	for _, tc := range []struct {
		name        string
		seq, frames int
		want        time.Duration
	}{
		{"first", 0, 300, 90 * time.Second},
		{"ten-second", 1, 300, 30 * time.Second},
		{"long", 1, 900, 90 * time.Second},
		{"unknown", 5, 0, 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, q := &liveRenewRecorder{}, progressQueue()
				release := make(chan struct{})
				started := time.Now()
				err := NewLiveJob(r, q, func(ctx context.Context, _ Event) error {
					work, advance, stop := WatchLiveSegment(ctx, tc.seq, tc.frames)
					defer stop()
					advance("validation")
					time.Sleep(20 * time.Second)
					advance("validation") // repeating the same stage is not progress
					<-work.Done()
					if time.Since(started) != tc.want || !errors.Is(context.Cause(work), ErrLiveStalled) {
						t.Errorf("claim canceled at %s: %v", time.Since(started), context.Cause(work))
					}
					<-release
					return nil
				}).Run(t.Context())
				close(release)
				synctest.Wait()
				if err == nil || q.acked || r.finished || time.Since(started) != tc.want+15*time.Second {
					t.Fatal(err, time.Since(started), q.acked, r.finished)
				}
			})
		})
	}
}
