package postgres

import (
	"context"
	"database/sql"
	"errors"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/migrations"
	"hhc/asset-api/internal/recordingqueue"
	"sync"
	"testing"
	"time"
)

func TestRecordingEventIdleAndAdmissionFence(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	s := NewRecordingEventStore(db, true)
	if _, ok, err := s.ClaimDispatch(ctx); err != nil || ok {
		t.Fatalf("idle dispatched: %v %v", ok, err)
	}
	// Isolate admission from media readiness; real predicate coverage is separate.
	s.ready = func(context.Context, string) (bool, error) { return true, nil }
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	first, ok, err := s.ClaimDispatch(ctx)
	if err != nil || !ok {
		t.Fatalf("first %v %v", ok, err)
	}
	second, ok, err := s.ClaimDispatch(ctx)
	if err != nil || !ok || first.Lane == second.Lane {
		t.Fatalf("second %v %v", ok, err)
	}
	if _, ok, err = s.ClaimDispatch(ctx); err != nil || ok {
		t.Fatalf("third admitted: %v %v", ok, err)
	}
	if ok, err = s.Begin(ctx, first); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err = s.Begin(ctx, first); err != nil || ok {
		t.Fatal("duplicate began", ok, err)
	}
	forged := first
	forged.Generation++
	if err = s.Renew(ctx, forged); err == nil {
		t.Fatal("wrong generation renewed")
	}
	if _, err = db.Exec(`UPDATE recording_event_wakes SET generation=generation+1 WHERE lane=$1`, first.Lane); err != nil {
		t.Fatal(err)
	}
	if err = s.Finish(ctx, first, true); err != nil {
		t.Fatal(err)
	}
	if err = s.Renew(ctx, first); err == nil {
		t.Fatal("finished owner renewed")
	}
	next, ok, err := s.ClaimDispatch(ctx)
	if err != nil || !ok {
		t.Fatal("new generation lost", ok, err)
	}
	if next.Lane != first.Lane || next.Token == first.Token || next.Generation <= first.Generation {
		t.Fatalf("bad next: %+v", next)
	}
}
func TestRecordingEventMissingWorkerRecoversWithoutHourlySweep(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	s := NewRecordingEventStore(db, true)
	s.ready = func(context.Context, string) (bool, error) { return true, nil }
	if err := s.Sweep(ctx); err != nil {
		t.Fatal(err)
	}
	e, ok, err := s.ClaimDispatch(ctx)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE recording_event_wakes SET lease_until=now()-interval '1 second' WHERE lane=$1`, e.Lane); err != nil {
		t.Fatal(err)
	}
	next, ok, err := s.ClaimDispatch(ctx)
	if err != nil || !ok || next.Token == e.Token {
		t.Fatal("expired dispatch did not recover", ok, err)
	}
	if active, err := s.Begin(ctx, e); err != nil || active {
		t.Fatal("stale queue message activated", active, err)
	}
}
func TestRecordingEventCommittedWorkRecoversWithoutProducerWake(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	packages := NewRecordingPackageStore(db)
	p := testRecordingPackage(t, "durable-event", "actor", "recording")
	if err := packages.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingEventStore(db, false)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`UPDATE recording_packages SET state='freezing',completed_at=now() WHERE id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	if ready, err := store.workReady(ctx, "processing"); err != nil || ready {
		t.Fatal("uncommitted work visible", ready, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if ready, err := store.workReady(ctx, "processing"); err != nil || ready {
		t.Fatal("rolled back work visible", ready, err)
	}
	// A stopped/old dispatcher needs no producer-side trigger or hourly maintenance.
	if err := packages.Freeze(ctx, p.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	e, ok, err := store.ClaimDispatch(ctx)
	if err != nil || !ok || e.Lane != "processing" {
		t.Fatal("committed work lost", e, ok, err)
	}
}

func TestRecordingEventPreviewUsesFreeSlotAlongsideClaimedValidation(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	packages := NewRecordingPackageStore(db)
	pending := testRecordingPackage(t, "event-package", "event-actor", "event-recording")
	if err := packages.Create(ctx, pending); err != nil {
		t.Fatal(err)
	}
	if err := packages.Freeze(ctx, pending.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	// No required work can be displaced; after it owns one slot, optional work may use the other.
	var priority bool
	if err := db.QueryRow(`SELECT ` + previewWorkWaiting).Scan(&priority); err != nil || priority {
		t.Fatal("required work lost priority", priority, err)
	}
	claim, err := packages.ClaimPackageValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT ` + previewWorkWaiting).Scan(&priority); err != nil || !priority {
		t.Fatal("active validation starved free slot", priority, err)
	}
	if claim.ClaimID == "" {
		t.Fatal("missing media claim")
	}
}

func TestRecordingEventExhaustedCrashSettlesWithoutHourlyMaintenance(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	packages := NewRecordingPackageStore(db)
	p := testRecordingPackage(t, "exhausted-event", "actor", "recording")
	if err := packages.Create(ctx, p); err != nil {
		t.Fatal(err)
	}
	if err := packages.Freeze(ctx, p.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_packages SET state='validating',validation_attempts=3,claimed_until=now()-interval '1 second' WHERE id=$1`, p.ID); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingEventStore(db, true)
	ready, err := store.workReady(ctx, "processing")
	if err != nil || !ready {
		t.Fatal("exhausted worker needs a settlement wake", ready, err)
	}
	if _, err := packages.ClaimPackageValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM recording_packages WHERE id=$1`, p.ID).Scan(&state); err != nil || state != "failed" {
		t.Fatal(state, err)
	}
	ready, err = store.workReady(ctx, "processing")
	if err != nil || ready {
		t.Fatal("settled work woke again", ready, err)
	}
}

func TestRecordingEventMultipleDispatchersShareAdmission(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingEventStore(db, true)
	store.ready = func(context.Context, string) (bool, error) { return true, nil }
	var wg sync.WaitGroup
	events := make(chan recordingqueue.Event, 32)
	errs := make(chan error, 32)
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			e, ok, err := store.ClaimDispatch(ctx)
			if err != nil {
				errs <- err
			}
			if ok {
				events <- e
			}
		}()
	}
	wg.Wait()
	close(events)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if len(events) > 2 {
		t.Fatal("admission exceeded two", len(events))
	}
	for e := range events {
		active, err := store.Begin(ctx, e)
		if err != nil || !active {
			t.Fatal(active, err)
		}
		if err := store.Sent(ctx, e); err != nil {
			t.Fatal(err)
		}
		var state string
		if err := db.QueryRow(`SELECT state FROM recording_event_wakes WHERE lane=$1`, e.Lane).Scan(&state); err != nil || state != "running" {
			t.Fatal("late send acknowledgement downgraded worker", state, err)
		}
	}
}

func TestRecordingEventTriggerCannotInvertMediaSlotLocks(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	// One transaction models deletion's captures→slots order; the other models a
	// heartbeat's slots→source order. Neither may introduce a shared outbox lock.
	deletion, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer deletion.Rollback()
	if _, err = deletion.ExecContext(ctx, `UPDATE recording_captures SET state=state WHERE false`); err != nil {
		t.Fatal(err)
	}
	heartbeat, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer heartbeat.Rollback()
	if _, err = heartbeat.ExecContext(ctx, `SELECT slot FROM recording_processing_slots WHERE slot=1 FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if _, err = heartbeat.ExecContext(ctx, `SET LOCAL lock_timeout='150ms'`); err != nil {
		t.Fatal(err)
	}
	if _, err = heartbeat.ExecContext(ctx, `UPDATE recording_sources SET state=state WHERE false`); err != nil {
		t.Fatal("outbox blocks heartbeat while deletion waits for its slot", err)
	}
	if err = heartbeat.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = deletion.ExecContext(ctx, `SELECT slot FROM recording_processing_slots ORDER BY slot FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	if err = deletion.Commit(); err != nil {
		t.Fatal(err)
	}
}
func TestRecordingEventActualPackagePreviewUsesSecondSlot(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := context.Background()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	packages := NewRecordingPackageStore(db)
	preview := testRecordingPackage(t, "preview-ready", "preview-actor", "preview-recording")
	if err := packages.Create(ctx, preview); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_packages SET state='ready',completed_at=now(),ready_at=now(),final_prefix='recordings/packages/preview-ready/final/test/',media_expires_at=now()+interval '1 hour' WHERE id=$1`, preview.ID); err != nil {
		t.Fatal(err)
	}
	required := testRecordingPackage(t, "required", "required-actor", "required-recording")
	if err := packages.Create(ctx, required); err != nil {
		t.Fatal(err)
	}
	if err := packages.Freeze(ctx, required.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := packages.ClaimPackageValidation(ctx); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingEventStore(db, true)
	ready, err := store.workReady(ctx, "preview")
	if err != nil || !ready {
		t.Fatal("actual preview readiness starved", ready, err)
	}
	c, err := packages.ClaimPackagePreview(ctx)
	if err != nil || c.Package.ID != preview.ID {
		t.Fatal("actual preview claim starved", c.Package.ID, err)
	}
}

func TestLiveDispatchLastConnection(t *testing.T) {
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(t.Context(), db); err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if _, _, err := NewRecordingEventStore(db, false).ClaimDispatch(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestLiveEventTakesOverWithOrphanLock(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	legacy := NewRecordingCaptureStore(db)
	id := sealedLiveCapture(t, legacy, 21)
	_, err := legacy.WithLiveWorker(ctx, func(ctx context.Context, _ func(context.Context) error) error {
		for range 11 {
			if ok, err := legacy.WithLiveWorker(ctx, func(context.Context, func(context.Context) error) error { t.Fatal("double owner"); return nil }); ok || err != nil {
				t.Fatal(ok, err)
			}
		}
		repo := NewLiveEventStore(db)
		first, ok, err := repo.ClaimDispatch(ctx)
		if !ok || err != nil || first.Lane != "live" {
			t.Fatal(ok, err, first.Lane)
		}
		if ok, err := repo.Begin(ctx, first); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if ok, err := repo.Begin(ctx, first); err != nil || ok {
			t.Fatal("duplicate", ok, err)
		}
		store := NewEventLiveStore(db, first)
		acquired, err := store.WithLiveWorker(ctx, func(ctx context.Context, check func(context.Context) error) error {
			if err := check(ctx); err != nil {
				t.Fatal(err)
			}
			c, err := store.ClaimLiveValidation(ctx)
			if err != nil || c.Capture.ID != id {
				t.Fatal(err)
			}
			if err = store.HeartbeatLive(ctx, c); err != nil {
				t.Fatal(err)
			}
			if err = store.CheckLivePublication(ctx, c, c.Snapshot.Revision); err != nil {
				t.Fatal(err)
			}
			var bounded bool
			if err = db.QueryRow(`SELECT l.claimed_until<=w.lease_until AND s.leased_until<=w.lease_until AND w.lease_until<=clock_timestamp()+interval '20 seconds' FROM recording_live l JOIN recording_processing_slots s USING(claim_id) CROSS JOIN recording_event_wakes w WHERE l.capture_id=$1 AND w.lane='live'`, id).Scan(&bounded); err != nil || !bounded {
				t.Fatal("unbounded lease", err)
			}
			if _, err = db.Exec(`UPDATE recording_event_wakes SET lease_until=clock_timestamp()-interval '1 second' WHERE lane='live'`); err != nil {
				t.Fatal(err)
			}
			for _, err := range []error{check(ctx), repo.Renew(ctx, first), repo.Finish(ctx, first, true), store.HeartbeatLive(ctx, c), store.CheckLivePublication(ctx, c, c.Snapshot.Revision), store.FailLiveClaim(ctx, c, false)} {
				if !errors.Is(err, assets.ErrConflict) {
					t.Fatalf("expired owner: %v", err)
				}
			}
			if _, err = db.Exec(`UPDATE recording_live SET claimed_until=now()-interval '1 second'; UPDATE recording_processing_slots SET leased_until=now()-interval '1 second' WHERE claim_id IS NOT NULL`); err != nil {
				t.Fatal(err)
			}
			next, ok, err := repo.ClaimDispatch(ctx)
			if err != nil || !ok || next.Generation <= first.Generation {
				t.Fatal("redispatch", ok, err)
			}
			if ok, err := repo.Begin(ctx, next); err != nil || !ok {
				t.Fatal(ok, err)
			}
			successor := NewEventLiveStore(db, next)
			c2, err := successor.ClaimLiveValidation(ctx)
			if err != nil || c2.Sequence != c.Sequence || c2.ClaimID == c.ClaimID {
				t.Fatal("reclaim", err)
			}
			if !errors.Is(repo.Finish(ctx, first, true), assets.ErrConflict) || !errors.Is(store.HeartbeatLive(ctx, c2), assets.ErrConflict) {
				t.Fatal("stale generation")
			}
			return successor.HeartbeatLive(ctx, c2)
		})
		if !acquired {
			t.Fatal("session blocked event owner")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestLiveLeaseStaleRenewAfterRowWait(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := NewLiveEventStore(db)
	e := recordingqueue.Event{Lane: "live", Generation: 1, Token: "fixture"}
	if _, err := db.Exec(`UPDATE recording_event_wakes SET state='running',dispatch_generation=1,token='fixture',lease_until=clock_timestamp()+interval '400 ms' WHERE lane='live'`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT lane FROM recording_event_wakes WHERE lane='live' FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- repo.Renew(ctx, e) }()
	select {
	case <-time.After(500 * time.Millisecond):
	case err := <-done:
		t.Fatal("renew did not wait", err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err = <-done; !errors.Is(err, assets.ErrConflict) {
		t.Fatal("expired during wait", err)
	}
}

func TestLiveResumeCommittedSnapshotAfterTakeover(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	repo := NewLiveEventStore(db)
	id := sealedLiveCapture(t, NewRecordingCaptureStore(db), 15)
	acquire := func() (*RecordingCaptureStore, RecordingLiveClaim, recordingqueue.Event) {
		t.Helper()
		e, ok, err := repo.ClaimDispatch(ctx)
		if !ok || err != nil || e.Lane != "live" {
			t.Fatal(ok, err, e.Lane)
		}
		if ok, err = repo.Begin(ctx, e); !ok || err != nil {
			t.Fatal(ok, err)
		}
		s := NewEventLiveStore(db, e)
		c, err := s.ClaimLiveValidation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return s, c, e
	}
	a, c, first := acquire()
	batch := map[string]assets.RecordingLiveFragment{}
	for _, r := range assets.LiveRenditions() {
		batch[r.Name] = assets.RecordingLiveFragment{Start: 0, End: 30, FrameRate: 30000.0 / 1001, Codecs: "avc1.64001f,mp4a.40.2"}
	}
	snap, err := a.CommitLiveBatch(ctx, c, batch)
	if err != nil {
		t.Fatal(err)
	}
	if err = a.CheckLivePublication(ctx, c, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE recording_event_wakes SET lease_until=now()-interval '1 second' WHERE lane='live'`); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(a.FinishLivePublication(ctx, c, snap.Revision), assets.ErrConflict) {
		t.Fatal("expired publication settled")
	}
	if _, err = db.Exec(`UPDATE recording_live SET claimed_until=now()-interval '1 second';UPDATE recording_processing_slots SET leased_until=now()-interval '1 second' WHERE claim_id IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	b, next, e := acquire()
	if next.Snapshot.Revision != snap.Revision || next.Snapshot.PublishedRevision != 0 || len(next.Snapshot.Segments) != 1 || len(next.Objects) != 0 {
		t.Fatal("lost unpublished revision")
	}
	if !errors.Is(a.FailLiveClaim(ctx, next, true), assets.ErrConflict) || !errors.Is(a.CheckLivePublication(ctx, next, snap.Revision), assets.ErrConflict) || !errors.Is(repo.Finish(ctx, first, true), assets.ErrConflict) {
		t.Fatal("stale owner affected new claim")
	}
	if err = b.CheckLivePublication(ctx, next, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if err = b.FinishLivePublication(ctx, next, snap.Revision); err != nil {
		t.Fatal(err)
	}
	p, err := b.LiveProgress(ctx, id)
	if err != nil || p.LastSequence != 0 || b.Publications() != 1 || a.Publications() != 0 {
		t.Fatal("incorrect progress", err)
	}
	if err = repo.Finish(ctx, e, true); err != nil {
		t.Fatal(err)
	}
}

func TestLiveSlotsAndTerminalOwnerLoss(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	legacy := NewRecordingCaptureStore(db)
	for _, n := range []int{31, 32, 33} {
		sealedLiveCapture(t, legacy, n)
	}
	repo := NewLiveEventStore(db)
	e, ok, err := repo.ClaimDispatch(ctx)
	if !ok || err != nil || e.Lane != "live" {
		t.Fatal(err)
	}
	if ok, err = repo.Begin(ctx, e); !ok || err != nil {
		t.Fatal(err)
	}
	s := NewEventLiveStore(db, e)
	c, err := s.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Sealing scheduled background validation. Preserve its general slot.
	if _, err = s.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatal("stole general slot", err)
	}
	if _, err = db.Exec(`UPDATE recording_packages SET next_attempt_at=now()+interval '1 hour'`); err != nil {
		t.Fatal(err)
	}
	second, err := s.ClaimLiveValidation(ctx)
	if err != nil || second.Capture.ID == c.Capture.ID {
		t.Fatal(err)
	}
	if _, err = s.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatal("third slot", err)
	}
	if err = repo.Finish(ctx, e, true); err != nil {
		t.Fatal(err)
	}
	if _, ok, err = repo.ClaimDispatch(ctx); err != nil || ok {
		t.Fatal("dispatch while slots busy", err)
	}
	if _, err = db.Exec(`UPDATE recording_captures SET expires_at=now()-interval '1 second' WHERE id=$1`, c.Capture.ID); err != nil {
		t.Fatal(err)
	}
	if released, err := s.FinishTerminalLiveClaim(ctx, c); released || !errors.Is(err, assets.ErrConflict) {
		t.Fatal("stale cleanup", released, err)
	}
	var n int
	if err = db.QueryRow(`SELECT count(*) FROM recording_processing_slots WHERE claim_id IS NOT NULL`).Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if _, err = db.Exec(`UPDATE recording_processing_slots SET leased_until=now()-interval '1 second'`); err != nil {
		t.Fatal(err)
	}
	if next, ok, err := repo.ClaimDispatch(ctx); err != nil || !ok || next.Lane != "live" {
		t.Fatal("third stream unavailable", err)
	}
}

func TestLiveOrphanedWakeRowReleasesAfterIdleTimeout(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	s := NewEventLiveStore(db, recordingqueue.Event{Lane: "live", Generation: 1, Token: "fixture"})
	if _, err := db.Exec(`UPDATE recording_event_wakes SET state='running',dispatch_generation=1,token='fixture',lease_until=clock_timestamp()+interval '40 seconds' WHERE lane='live'`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = s.boundLiveTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err = s.fenceLiveTx(ctx, tx, "idle-fixture", time.Time{}); err != nil {
		t.Fatal(err)
	}
	// Leave the transaction open after taking the wake row. A second
	// connection must eventually be able to renew without manual intervention.
	start := time.Now()
	if err = NewLiveEventStore(db).Renew(ctx, s.liveOwner.event); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 4*time.Second {
		t.Fatal("wake not held")
	}
	if err = tx.Commit(); err == nil {
		t.Fatal("idle session survived")
	}
}

func TestLiveHeartbeatCannotReviveSlotExpiredDuringLockWait(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	sealedLiveCapture(t, NewRecordingCaptureStore(db), 11)
	repo := NewLiveEventStore(db)
	e, ok, err := repo.ClaimDispatch(ctx)
	if err != nil || !ok || e.Lane != "live" {
		t.Fatal("dispatch", err)
	}
	if ok, err = repo.Begin(ctx, e); err != nil || !ok {
		t.Fatal("begin", err)
	}
	store := NewEventLiveStore(db, e)
	c, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The wake can outlive an individual media lease after a successful renewal.
	if _, err = db.ExecContext(ctx, `UPDATE recording_processing_slots SET leased_until=clock_timestamp()+interval '1 second' WHERE claim_id=$1`, c.ClaimID); err != nil {
		t.Fatal(err)
	}
	blocker, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err = blocker.ExecContext(ctx, `SELECT slot FROM recording_processing_slots WHERE claim_id=$1 FOR UPDATE`, c.ClaimID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- store.HeartbeatLive(ctx, c) }()
	select {
	case err := <-done:
		t.Fatalf("expected heartbeat to wait, got %v", err)
	case <-time.After(1100 * time.Millisecond):
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, assets.ErrConflict) {
		t.Fatalf("expired slot renewed: %v", err)
	}
	if err := store.CheckLivePublication(ctx, c, c.Snapshot.Revision); !errors.Is(err, assets.ErrConflict) {
		t.Fatal("expired slot allows publication", err)
	}
}

func TestLiveClaimExpiryBeforeCommitRollsBack(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	id := sealedLiveCapture(t, store, 10)
	c, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE recording_live SET claimed_until=clock_timestamp()+interval '1 second' WHERE capture_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	entered := false
	err = store.liveTransaction(ctx, id, c.ClaimID, func(tx *sql.Tx, _ assets.RecordingCapture, _ RecordingLiveSnapshot) error {
		entered = true
		_, err := tx.ExecContext(ctx, `UPDATE recording_live SET claimed_until=clock_timestamp()+interval '1 minute' WHERE capture_id=$1`, id)
		if err != nil {
			return err
		}
		time.Sleep(1100 * time.Millisecond)
		return nil
	})
	if !entered || !errors.Is(err, assets.ErrConflict) {
		t.Fatal("expired claim committed", err)
	}
	var expired bool
	if err = db.QueryRow(`SELECT claimed_until<=clock_timestamp() FROM recording_live WHERE capture_id=$1`, id).Scan(&expired); err != nil || !expired {
		t.Fatal("renewal not rolled back", err)
	}
}

func TestOrphanedDispatcherReleasesGlobalAdmission(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	orphan := NewRecordingEventStore(db, false)
	other := NewRecordingEventStore(db, false)
	other.ready = func(context.Context, string) (bool, error) { return true, nil }
	orphan.ready = func(ctx context.Context, _ string) (bool, error) {
		if _, ok, err := other.ClaimDispatch(ctx); err != nil || ok {
			t.Fatalf("dispatch lock not held: %v %v", ok, err)
		}
		// Pause the elected API between statements, with the transaction still open.
		time.Sleep(6 * time.Second)
		e, ok, err := other.ClaimDispatch(ctx)
		if err != nil || !ok || e.Lane != "live" {
			t.Fatalf("orphan blocked replacement dispatcher: %v %v", ok, err)
		}
		return true, nil
	}
	if _, ok, err := orphan.ClaimDispatch(ctx); err == nil || ok {
		t.Fatal("orphaned dispatcher committed", ok, err)
	}
}

func TestLiveShortTailDoesNotBlockOptionalMedia(t *testing.T) {
	store, c := threeLiveSegments(t)
	if _, err := store.db.Exec(`DELETE FROM recording_capture_objects WHERE capture_id=$1 AND (path LIKE '%seg-000001.m4s' OR path LIKE '%seg-000002.m4s')`, c.ID); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimLiveValidation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = store.DeferLiveInput(t.Context(), claim, true); err != nil {
		t.Fatal(err)
	}
	if _, err = store.db.Exec(`UPDATE recording_live SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	var allowed bool
	if err := store.db.QueryRow("SELECT " + previewWorkWaiting).Scan(&allowed); err != nil || !allowed {
		t.Fatal("tail suppressed optional media", err)
	}
}

func TestRepairBlockingEndListYieldsEventOwner(t *testing.T) {
	db := isolatedIntegrationDB(t)
	ctx := t.Context()
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	id := sealedLiveCapture(t, NewRecordingCaptureStore(db), 24)
	if _, err := db.Exec(`UPDATE recording_live SET segments='[{}]',published_sequence=0,revision=2,published_revision=1 WHERE capture_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	repo := NewLiveEventStore(db)
	e, ok, err := repo.ClaimDispatch(ctx)
	if err != nil || !ok || e.Lane != "live" {
		t.Fatal("dispatch", ok, err)
	}
	if ok, err = repo.Begin(ctx, e); err != nil || !ok {
		t.Fatal("begin", ok, err)
	}
	store := NewEventLiveStore(db, e)
	for attempt := 1; attempt <= 4; attempt++ {
		if _, err = db.Exec("UPDATE recording_live SET next_attempt_at=now()"); err != nil {
			t.Fatal(err)
		}
		c, err := store.ClaimLiveValidation(ctx)
		if err != nil || !c.EndOnly {
			t.Fatal("missing ENDLIST", err)
		}
		err = store.FailLiveClaim(ctx, c, false)
		if attempt < 4 && err != nil || attempt == 4 && !errors.Is(err, recordingqueue.ErrLiveRetryHandoff) {
			t.Fatalf("attempt %d: wrong handoff: %v", attempt, err)
		}
	}
}
