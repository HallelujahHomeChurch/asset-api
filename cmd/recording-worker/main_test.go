package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"hhc/asset-api/internal/recordingqueue"
)

func TestDisabledHLSDoesNotStartLegacyProcessing(t *testing.T) {
	t.Setenv("ASSET_RECORDING_HLS_ENABLED", "false")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("ASSET_R2_ACCESS_KEY_ID", "")
	if err := run(context.Background()); err != nil {
		t.Fatalf("disabled worker accessed runtime dependencies: %v", err)
	}
}

func TestRecordingInvocationIncludesBootstrapWithoutShorteningMedia(t *testing.T) {
	for _, mode := range []string{"maintenance", "live", "processing", "preview", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			started := time.Now()
			ctx, cancel := recordingInvocationContext(context.Background(), mode)
			defer cancel()
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("bootstrap and idle operations have no invocation deadline")
			}
			remaining := deadline.Sub(started)
			if mode == "maintenance" {
				if remaining < 5*time.Minute || remaining >= 6*time.Minute {
					t.Fatalf("maintenance escaped its existing five-minute budget: %v", remaining)
				}
			} else if remaining <= 330*time.Minute || remaining >= 360*time.Minute {
				t.Fatalf("whole invocation must preserve 330m media plus drain below 360m platform limit: %v", remaining)
			}
			cancel()
			if ctx.Err() != context.Canceled {
				t.Fatal("worker-owned invocation context did not cancel")
			}
		})
	}
}

func TestRecordingInvocationNeverExtendsParentDeadline(t *testing.T) {
	parent, stop := context.WithTimeout(context.Background(), time.Second)
	defer stop()
	for _, mode := range []string{"maintenance", "live", "processing", "preview"} {
		ctx, cancel := recordingInvocationContext(parent, mode)
		parentDeadline, _ := parent.Deadline()
		deadline, _ := ctx.Deadline()
		if !deadline.Equal(parentDeadline) {
			t.Fatal("invocation extended the caller deadline")
		}
		stop()
		if ctx.Err() != context.Canceled {
			t.Fatal("invocation did not inherit shutdown cancellation")
		}
		cancel()
	}
}

func TestDrainLiveWaitsForIncomingFragments(t *testing.T) {
	calls := 0
	err := drainLiveValidation(context.Background(), time.Now().Add(time.Second), time.Millisecond, func(context.Context) (bool, error) { calls++; return calls == 2, nil }, func(context.Context) (bool, error) { return calls < 2, nil }, func(context.Context) bool { return false })
	if err != nil || calls != 3 {
		t.Fatalf("missed arriving segment: calls=%d err=%v", calls, err)
	}
}
func TestDrainLiveIdleAndCancellation(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(map[bool]string{false: "idle", true: "active"}[pending], func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			calls := 0
			err := drainLiveValidation(ctx, time.Now().Add(time.Second), time.Millisecond, func(context.Context) (bool, error) {
				calls++
				if pending {
					cancel()
				}
				return false, nil
			}, func(context.Context) (bool, error) { return pending, nil }, func(context.Context) bool { return false })
			if pending && !errors.Is(err, context.Canceled) || !pending && err != nil || calls != 1 {
				t.Fatalf("unexpected wait: %d %v", calls, err)
			}
		})
	}
}

func TestDrainLiveFinishesAuxiliaryWorkAfterInputStops(t *testing.T) {
	for _, media := range []bool{false, true} {
		t.Run(map[bool]string{false: "cover-before-input", true: "preview-after-final-fragment"}[media], func(t *testing.T) {
			mediaCalls, auxiliaryCalls, pendingCalls := 0, 0, 0
			err := drainLiveValidation(context.Background(), time.Now().Add(time.Second), time.Hour,
				func(context.Context) (bool, error) { mediaCalls++; return media && mediaCalls == 1, nil },
				func(context.Context) (bool, error) { pendingCalls++; return false, nil },
				func(context.Context) bool { auxiliaryCalls++; return auxiliaryCalls <= 3 })
			if err != nil || mediaCalls != 4 || auxiliaryCalls != 4 || pendingCalls != 1 {
				t.Fatalf("lost auxiliary work: media=%d auxiliary=%d pending=%d err=%v", mediaCalls, auxiliaryCalls, pendingCalls, err)
			}
		})
	}
}

func TestDrainLiveStandbyHonorsDeadline(t *testing.T) {
	started := time.Now()
	calls := 0
	err := drainLiveValidation(context.Background(), started.Add(20*time.Millisecond), time.Millisecond, func(context.Context) (bool, error) { calls++; return false, nil }, func(context.Context) (bool, error) { return true, nil }, func(context.Context) bool { return false })
	if err != nil || calls < 1 || time.Since(started) < 20*time.Millisecond || time.Since(started) > time.Second {
		t.Fatalf("standby escaped its bounded window: calls=%d elapsed=%s err=%v", calls, time.Since(started), err)
	}
}

func TestLiveOwnerBridgesCronBoundariesWithoutCancellingClaims(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		next := start.Add(10 * time.Second)
		claims := 0
		deadline := start.Add(liveWorkerWindow)
		err := drainLiveValidation(context.Background(), deadline, 5*time.Second, func(context.Context) (bool, error) {
			if claims == 17 || time.Now().Before(next) {
				return false, nil
			}
			if wait := time.Since(next); wait > 5*time.Second {
				t.Fatalf("fragment waited %s across cron boundary", wait)
			}
			time.Sleep(8 * time.Second)
			claims++
			next = next.Add(10 * time.Second)
			return true, nil
		}, func(context.Context) (bool, error) { return time.Since(start) < 3*time.Minute, nil }, func(context.Context) bool { return false })
		if err != nil || claims != 17 {
			t.Fatalf("continuous service: claims=%d err=%v", claims, err)
		}
		t.Logf("simulated live interval=%s claims=%d processing=%s", time.Since(start), claims, time.Duration(claims)*8*time.Second)
	})
}

// A background validation holds slot 1 throughout; optional media must reuse
// slot 2 between live fragments instead of waiting for the live session to end.
func TestLiveOwnerServicesOptionalMediaBetweenFragments(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		next := start
		fragments, images := 0, 0
		err := drainLiveValidation(context.Background(), start.Add(time.Minute), time.Second,
			func(context.Context) (bool, error) {
				if fragments == 3 || time.Now().Before(next) {
					return false, nil
				}
				time.Sleep(5 * time.Second)
				fragments++
				next = next.Add(10 * time.Second)
				return true, nil
			}, func(context.Context) (bool, error) { return time.Since(start) < 30*time.Second, nil },
			func(context.Context) bool {
				if images == fragments {
					return false
				}
				if fragments == 0 {
					t.Fatal("optional media ran before live verification")
				}
				time.Sleep(time.Second)
				images++
				return true
			})
		if err != nil || fragments != 3 || images != 3 {
			t.Fatalf("live=%d images=%d err=%v", fragments, images, err)
		}
	})
}

func TestObserveCleanupPreservesFailureAndCancellation(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	failure := errors.Join(context.DeadlineExceeded, errors.New("private-provider-error"))
	calls := 0
	if got := observeCleanup(ctx, "packages", func() error { calls++; return failure }); got != failure || calls != 1 {
		t.Fatal("cleanup result or invocation changed")
	}
	if strings.Contains(logs.String(), "private-provider-error") {
		t.Fatal("raw error logged")
	}
	for _, want := range []string{`"phase":"packages"`, `"failed":true`, `"deadline_exceeded":true`, `"context_expired":true`} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("missing %s", want)
		}
	}
}

func TestLivePollRefillsBeforeSlowClaimReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := newLiveClaims()
		ctx := context.Background()
		release := make(chan struct{})
		var started int
		claim := func(context.Context) (func() error, error) {
			if started == 3 {
				return nil, nil
			}
			started++
			slow := started == 1
			return func() error {
				if slow {
					<-release
				}
				return nil
			}, nil
		}
		for started < 3 {
			if _, err := pool.poll(ctx, claim, time.Second); err != nil {
				t.Fatal(err)
			}
		}
		close(release)
		if err := pool.join(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOnlyProcessSignalMakesCancellationACleanExit(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	if !workerExitFailed(ctx, context.Canceled) || workerExitFailed(ctx, nil) {
		t.Fatal("internal cancellation or clean exit misclassified")
	}
	cancel()
	if workerExitFailed(ctx, context.Canceled) || !workerExitFailed(ctx, errors.New("worker failure")) {
		t.Fatal("signal or unrelated failure misclassified")
	}
}

func TestLivePollDrainsHandoffBeforeRefill(t *testing.T) {
	for _, results := range [][]error{{nil, recordingqueue.ErrLiveRetryHandoff}, {recordingqueue.ErrLiveRetryHandoff}} {
		pool := newLiveClaims()
		for _, result := range results {
			pool.active++
			pool.completed <- result
		}
		claims := 0
		_, err := pool.poll(t.Context(), func(context.Context) (func() error, error) {
			claims++
			return nil, nil
		}, time.Second)
		if !errors.Is(err, recordingqueue.ErrLiveRetryHandoff) || claims != 0 {
			t.Errorf("admitted %d jobs despite queued handoff, err=%v", claims, err)
		}
	}
}
