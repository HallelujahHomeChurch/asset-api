package recordingqueue

import (
	"context"
	"encoding/json"
	"errors"
	"hhc/asset-api/internal/derivativequeue"
	"io"
	"log/slog"
	"strings"
	"time"
)

type Event struct {
	Type       string `json:"type"`
	Version    int    `json:"version"`
	Lane       string `json:"lane"`
	Generation int64  `json:"generation"`
	Token      string `json:"token"`
}

func Decode(raw string) (Event, error) {
	var e Event
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&e); err != nil {
		return e, err
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return e, errors.New("trailing event payload")
	}
	if e.Type != "asset.recording.wake.v1" || e.Version != 1 || e.Generation < 1 || e.Token == "" || len(e.Token) > 128 || (e.Lane != "live" && e.Lane != "processing" && e.Lane != "preview") {
		return e, errors.New("invalid recording wake event")
	}
	return e, nil
}

type Repository interface {
	Begin(context.Context, Event) (bool, error)
	Renew(context.Context, Event) error
	Finish(context.Context, Event, bool) error
}
type Queue interface {
	Receive(context.Context, time.Duration) (derivativequeue.Message, bool, error)
	Renew(context.Context, derivativequeue.Message, time.Duration) (derivativequeue.Message, error)
	Ack(context.Context, derivativequeue.Message) error
	Poison(context.Context, derivativequeue.Message) error
}
type Job struct {
	repository Repository
	queue      Queue
	process    func(context.Context, Event) error
	liveLease  bool
	renewEvery time.Duration
	lane       string
}

func NewJob(r Repository, q Queue, lane string, p func(context.Context, string) error) *Job {
	return &Job{repository: r, queue: q, process: func(ctx context.Context, e Event) error { return p(ctx, e.Lane) }, renewEvery: 30 * time.Second, lane: lane}
}

func NewLiveJob(r Repository, q Queue, p func(context.Context, Event) error) *Job {
	return &Job{repository: r, queue: q, process: p, liveLease: true, renewEvery: 30 * time.Second, lane: "live"}
}

// Independently renew DB ownership even during a slow visibility extension.
// Join an in-flight heartbeat before Finish so no old timer races settlement.
func (j *Job) maintainOwner(ctx context.Context, event Event, stop <-chan struct{}) error {
	ticker := time.NewTicker(LiveHeartbeatInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stop:
			return nil
		case <-ticker.C:
			renew, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := j.repository.Renew(renew, event)
			cancel()
			if err != nil {
				return err
			}
		}
	}
}

func (j *Job) Run(ctx context.Context) (result error) {
	started := time.Now()
	claimed := false
	renewals := 0
	defer func() {
		slog.Info("recording_event_worker_exit", "lane", j.lane, "elapsed_ms", time.Since(started).Milliseconds(), "claims", boolCount(claimed), "renewals", renewals, "failed", result != nil)
	}()
	admissionCtx, admissionCancel := context.WithTimeout(ctx, 10*time.Second)
	defer admissionCancel()
	message, ok, err := j.queue.Receive(admissionCtx, 2*time.Minute)
	if err != nil || !ok {
		return err
	}
	event, err := Decode(message.Body)
	if err != nil || event.Lane != j.lane {
		return j.queue.Poison(admissionCtx, message)
	}
	active, err := j.repository.Begin(admissionCtx, event)
	if err != nil {
		return err
	}
	if !active {
		if event.Lane == "live" {
			slog.Info("recording_live_handoff", "outcome", "stale_event", "generation", event.Generation)
		}
		return j.queue.Ack(admissionCtx, message)
	}
	admissionCancel()
	claimed = true
	workCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var handoff bool
	if j.liveLease {
		report := make(chan liveSummary, 1)
		workCtx = context.WithValue(workCtx, liveSummaryKey{}, report)
		defer func() {
			var summary liveSummary
			select {
			case summary = <-report:
			default:
			}
			outcome := result
			if outcome == nil && handoff {
				outcome = ErrLiveRetryHandoff
			}
			summary.log(ctx, event.Generation, time.Since(started), outcome)
		}()
	}
	done := make(chan error, 1)
	go func() {
		if j.liveLease {
			// The heartbeat signals the queue loop immediately even if media is slow to drain.
			stop := make(chan struct{})
			heartbeat := make(chan struct{})
			go func() {
				defer close(heartbeat)
				if err := j.maintainOwner(workCtx, event, stop); err != nil {
					cancel(errors.Join(errLiveHeartbeat, err))
				}
			}()
			result := j.process(context.WithValue(workCtx, liveJobKey{}, cancel), event)
			close(stop)
			<-heartbeat
			done <- result
			return
		}
		done <- j.process(workCtx, event)
	}()
	timer := time.NewTicker(j.renewEvery)
	defer timer.Stop()
	for {
		select {
		case result := <-done:
			if err := context.Cause(workCtx); err != nil {
				return err
			}
			finishCtx, finishCancel := context.WithTimeout(ctx, 10*time.Second)
			defer finishCancel()
			if j.liveLease && retryHandoffOnly(result) {
				handoff = true
				result = nil
			}
			if err := j.repository.Finish(finishCtx, event, result == nil); err != nil {
				return err
			}
			if err := j.queue.Ack(finishCtx, message); err != nil {
				if j.liveLease {
					return errors.Join(errLiveQueue, err)
				}
				return err
			}
			return result
		case <-workCtx.Done():
			if j.liveLease {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					return errors.Join(errors.New("live worker drain timed out"), context.Cause(workCtx))
				}
			} else {
				<-done
			}
			return context.Cause(workCtx)
		case <-timer.C:
			renewCtx, stop := context.WithTimeout(workCtx, 10*time.Second)
			renewed, e := j.queue.Renew(renewCtx, message, 2*time.Minute)
			if e == nil {
				message = renewed
				renewals++
				if !j.liveLease {
					e = j.repository.Renew(renewCtx, event)
				}
			}
			stop()
			if e != nil {
				if j.liveLease {
					e = errors.Join(errLiveQueue, e)
				}
				cancel(e)
			}
		}
	}
}

func boolCount(v bool) int {
	if v {
		return 1
	}
	return 0
}
