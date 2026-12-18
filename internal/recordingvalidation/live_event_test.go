package recordingvalidation

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/postgres"
	"hhc/asset-api/internal/recordingqueue"
)

func startLiveEvent(t *testing.T, db *sql.DB) (*postgres.RecordingCaptureStore, recordingqueue.Event) {
	t.Helper()
	repo := postgres.NewLiveEventStore(db)
	event, ok, err := repo.ClaimDispatch(t.Context())
	if err != nil || !ok || event.Lane != "live" {
		t.Fatal("dispatch", err)
	}
	if ok, err = repo.Begin(t.Context(), event); err != nil || !ok {
		t.Fatal("begin", err)
	}
	return postgres.NewEventLiveStore(db, event), event
}

func TestLiveEventAdmissionDefersOnlyContestedCaptures(t *testing.T) {
	db, _, objects, ids := liveWorkerFixture(t)
	store, event := startLiveEvent(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("SELECT capture_id FROM recording_live WHERE capture_id<>$1 FOR UPDATE", ids[2]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil || claim.Capture.ID != ids[2] {
		t.Fatalf("contested capture blocked sibling: %v %s", err, claim.Capture.ID)
	}
	if err = store.FailLiveClaim(ctx, claim, false); err != nil {
		t.Fatal(err)
	}
	if _, err = tx.Exec("SELECT capture_id FROM recording_live FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	if work, err := ClaimLiveWork(ctx, store, objects, PackageMediaProbe{}); work != nil || err != nil || ctx.Err() != nil {
		t.Fatalf("contested admission: %v", err)
	}
	if err = postgres.NewLiveEventStore(db).Finish(ctx, event, true); err != nil {
		t.Fatal(err)
	}
	if _, err := ClaimLiveWork(ctx, store, objects, PackageMediaProbe{}); !errors.Is(err, assets.ErrConflict) {
		t.Fatalf("lost authority hidden by lock: %v", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	fresh, _ := startLiveEvent(t, db)
	claim, err = fresh.ClaimLiveValidation(ctx)
	if err != nil || claim.Capture.ID != ids[0] {
		t.Fatalf("missed unlocked capture %s: %v", ids[0], err)
	}
}

func TestLiveEventRetriesYieldWithoutLosingSiblingOrSpinning(t *testing.T) {
	db, _, objects, ids := liveWorkerFixture(t)
	store, event := startLiveEvent(t, db)
	sibling, err := store.ClaimLiveValidation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("DELETE FROM recording_capture_objects WHERE capture_id=$1", ids[2]); err != nil {
		t.Fatal(err)
	}
	objects.release = make(chan struct{})
	close(objects.release)
	probe := PackageMediaProbe{Objects: objects, FFmpeg: "/usr/bin/false", FFprobe: "/usr/bin/false", ScratchRoot: t.TempDir()}
	fail := func(store *postgres.RecordingCaptureStore) error {
		t.Helper()
		if _, err := db.Exec("UPDATE recording_live SET next_attempt_at=now() WHERE capture_id=$1", ids[1]); err != nil {
			t.Fatal(err)
		}
		work, err := ClaimLiveWork(t.Context(), store, objects, probe)
		if work == nil || err != nil {
			t.Fatal("missing retry", err)
		}
		return work()
	}
	for range 3 {
		if err := fail(store); err != nil {
			t.Fatal(err)
		}
	}
	if err := fail(store); !errors.Is(err, recordingqueue.ErrLiveRetryHandoff) {
		t.Fatal("same owner still renewing after four failed claims")
	}
	if err := store.HeartbeatLive(t.Context(), sibling); err != nil {
		t.Fatal("sibling fenced before drain", err)
	}
	if err := store.FailLiveClaim(t.Context(), sibling, false); err != nil {
		t.Fatal(err)
	}
	if err := postgres.NewLiveEventStore(db).Finish(t.Context(), event, true); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE recording_live SET next_attempt_at=now() WHERE capture_id=$1", ids[1]); err != nil {
		t.Fatal(err)
	}
	fresh, _ := startLiveEvent(t, db)
	if _, err := store.ClaimLiveValidation(t.Context()); !errors.Is(err, assets.ErrConflict) {
		t.Fatal("old owner resumed", err)
	}
	for range 5 {
		if err := fail(fresh); err != nil {
			t.Fatal("handoff during cooldown", err)
		}
	}
	var backedOff bool
	if err := db.QueryRow("SELECT attempts=9 AND next_attempt_at>now()+interval '40 seconds' AND claim_id IS NULL AND published_sequence=-1 FROM recording_live WHERE capture_id=$1", ids[1]).Scan(&backedOff); err != nil || !backedOff {
		t.Fatal("lost durable backoff", err)
	}
}

// Model an R2 request accepted before loss of authority but applied after a
// new owner publishes to the same key. Both attempts decode real media.
func TestLiveEventDelayedCopyIsIdenticalAndDeletedMediaIsSwept(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	probe, pack, media, declarations, _ := liveMovingMediaFixture(t, 300)
	db, _, objects, ids := liveWorkerMediaFixture(t, pack, media, declarations)
	if _, err := db.Exec("UPDATE recording_captures SET segment_frames=300; UPDATE recording_captures SET state='aborted' WHERE actor_id<>'actor-0'"); err != nil {
		t.Fatal(err)
	}
	objects.passThrough = true
	probe.Objects = objects
	ctx := t.Context()
	old, _ := startLiveEvent(t, db)
	first, err := old.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := probe.ValidateLiveSegment(ctx, first.Capture.ID, first.ClaimID, 0, first.Objects)
	if err != nil {
		t.Fatal(err)
	}
	if err = old.CheckLivePublication(ctx, first, 0); err != nil {
		t.Fatal(err)
	}
	delayed := &heldLiveCopy{liveWorkerObjects: objects, started: make(chan struct{}), release: make(chan struct{})}
	done := make(chan error, 1)
	go func() { _, err := copyLiveObjects(ctx, delayed, first, batch, &liveCopyTiming{}); done <- err }()
	defer delayed.resume()
	select {
	case <-delayed.started:
	case err := <-done:
		t.Fatal("copy not attempted", err)
	}
	if _, err = db.Exec(`UPDATE recording_event_wakes SET lease_until=now() WHERE lane='live';
 UPDATE recording_live SET claimed_until=now() WHERE claim_id IS NOT NULL;
 UPDATE recording_processing_slots SET leased_until=now() WHERE claim_id IS NOT NULL`); err != nil {
		t.Fatal(err)
	}
	fresh, _ := startLiveEvent(t, db)
	claim, err := fresh.ClaimLiveValidation(ctx)
	if err != nil || claim.Capture.ID != ids[0] {
		t.Fatal("takeover", err)
	}
	if err := runLiveClaim(ctx, fresh, objects, probe, claim); err != nil {
		t.Fatal(err)
	}
	key := "recordings/captures/" + ids[0] + "/final/720p/seg-000000.m4s"
	objects.packageMemoryObjects.mu.Lock()
	successor := bytes.Clone(objects.bytes[key])
	objects.packageMemoryObjects.mu.Unlock()
	delayed.resume()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if len(successor) == 0 || !bytes.Equal(successor, objects.bytes[key]) {
		t.Fatal("late copy changed successor bytes")
	}
	if _, err := old.CommitLiveBatch(ctx, first, batch); !errors.Is(err, assets.ErrConflict) {
		t.Fatal("stale owner committed", err)
	}
	if p, err := fresh.LiveProgress(ctx, ids[0]); err != nil || p.LastSequence != 0 || p.Revision != 1 {
		t.Fatal("pointer changed", p, err)
	}
	if err := postgres.NewRecordingDeletionStore(db).DeleteRecording(ctx, claim.Capture.RecordingID); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatal("deleted capture reclaimed", err)
	}
	if _, err = db.Exec(`UPDATE recording_captures SET created_at=now()-interval '9 days',expires_at=now()-interval '8 days',terminal_at=now()-interval '8 days' WHERE id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		if _, err := db.Exec("UPDATE recording_live SET cleanup_after=now() WHERE capture_id=$1", ids[0]); err != nil {
			t.Fatal(err)
		}
		if err := fresh.ReconcileLive(ctx, nil, func(_ context.Context, keys []string) error {
			for _, k := range keys {
				delete(objects.bytes, k)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, ok := objects.bytes[key]; ok {
			t.Fatal("late final media survived reconciliation")
		}
		// A write lands after the first deletion pass.
		if pass == 0 {
			objects.bytes[key] = successor
		}
	}
}

type heldLiveCopy struct {
	*liveWorkerObjects
	started, release chan struct{}
}

func (s *heldLiveCopy) resume() {
	select {
	case <-s.release:
	default:
		close(s.release)
	}
}
func (s *heldLiveCopy) PublishLiveObject(ctx context.Context, from, to, etag string) (string, error) {
	if strings.HasSuffix(to, "/720p/seg-000000.m4s") {
		close(s.started)
		<-s.release
	}
	return s.liveWorkerObjects.PublishLiveObject(ctx, from, to, etag)
}

func TestLiveRetryAgeSurvivesRepairAndResetsAfterPublication(t *testing.T) {
	db, _, _, ids := liveWorkerFixture(t)
	ctx := t.Context()
	store, _ := startLiveEvent(t, db)
	if _, err := db.Exec("DELETE FROM recording_capture_objects WHERE capture_id<>$1", ids[0]); err != nil {
		t.Fatal(err)
	}
	next := func() postgres.RecordingLiveClaim {
		t.Helper()
		if _, err := db.Exec("UPDATE recording_live SET next_attempt_at=now() WHERE capture_id=$1", ids[0]); err != nil {
			t.Fatal(err)
		}
		c, err := store.ClaimLiveValidation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	// Segment zero is already visible and segment one is available.
	if _, err := db.Exec(`UPDATE recording_live SET segments='[{}]',published_sequence=0,revision=1,published_revision=1;
    UPDATE recording_capture_objects SET path=replace(path,'seg-000000','seg-000001')`); err != nil {
		t.Fatal(err)
	}
	if err := store.FailLiveClaim(ctx, next(), false); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_live SET revision=2,retry_started_at=now()-interval '31 seconds' WHERE capture_id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.FailLiveClaim(ctx, next(), false); err != nil {
		t.Fatal("repair triggered a handoff", err)
	}
	if err := store.FinishLivePublication(ctx, next(), 2); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_live SET segments='[{},{}]',revision=3 WHERE capture_id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := store.FailLiveClaim(ctx, next(), false); !errors.Is(err, recordingqueue.ErrLiveRetryHandoff) {
		t.Fatal("retry age lost across repair", err)
	}
	if err := store.FinishLivePublication(ctx, next(), 3); err != nil {
		t.Fatal(err)
	}
	var reset bool
	if err := db.QueryRow(`SELECT attempts=0 AND retry_started_at IS NULL AND retry_handoff_at IS NULL AND published_sequence=1 FROM recording_live WHERE capture_id=$1`, ids[0]).Scan(&reset); err != nil || !reset {
		t.Fatal("new sequence inherited prior retry debt", err)
	}
}

func TestLiveRepairAfterEndBacksOffWithoutRotation(t *testing.T) {
	db, _, _, ids := liveWorkerFixture(t)
	ctx := t.Context()
	store, _ := startLiveEvent(t, db)
	if _, err := db.Exec("DELETE FROM recording_capture_objects WHERE capture_id<>$1", ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_live SET segments='[{}]',published_sequence=0,revision=3,published_revision=2,ended=true,ended_at=now() WHERE capture_id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if _, err := db.Exec("UPDATE recording_live SET next_attempt_at=now() WHERE capture_id=$1", ids[0]); err != nil {
			t.Fatal(err)
		}
		c, err := store.ClaimLiveValidation(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.FailLiveClaim(ctx, c, false); err != nil {
			t.Fatal("repair rotated the live owner", err)
		}
	}
	var backedOff bool
	if err := db.QueryRow(`SELECT attempts=4 AND next_attempt_at>now()+interval '15 seconds' AND retry_started_at IS NULL FROM recording_live WHERE capture_id=$1`, ids[0]).Scan(&backedOff); err != nil || !backedOff {
		t.Fatal("repair lost its own backoff", err)
	}
}

func TestLiveEventAdmissionSkipsLockedTerminalPackage(t *testing.T) {
	db, _, _, ids := liveWorkerFixture(t)
	if _, err := db.Exec(`INSERT INTO recording_packages(id,session_id,owner_service,actor_id,recording_id,idempotency_key,state,size_bytes,inventory,created_at,expires_at)
 SELECT id,id,'hhc-web-api',actor_id,recording_id,'package:'||id,'failed',declared_bytes,'{}',created_at,expires_at FROM recording_captures WHERE id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("UPDATE recording_captures SET package_id=id WHERE id=$1", ids[0]); err != nil {
		t.Fatal(err)
	}
	store, _ := startLiveEvent(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("SELECT id FROM recording_captures WHERE id=$1 FOR UPDATE", ids[0]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), liveAdmissionTimeout)
	defer cancel()
	c, err := store.ClaimLiveValidation(ctx)
	if err != nil || c.Capture.ID != ids[1] {
		t.Fatalf("terminal reconciliation blocked a healthy capture: %s %v", c.Capture.ID, err)
	}
}

func TestLiveEventRepairSkipsContestedCaptureAndFencesLostOwner(t *testing.T) {
	db, _, _, ids := liveWorkerFixture(t)
	if _, err := db.Exec(`UPDATE recording_live SET segments='[{},{"sequence":1,"renditions":{"720p":{"gap":true}}}]',published_sequence=1,revision=2,published_revision=2;
 UPDATE recording_capture_objects SET path=replace(path,'seg-000000','seg-000001')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO recording_live_repairs(capture_id,sequence,rendition,next_attempt_at) VALUES ($1,1,'720p',now()-interval '2 seconds'),($2,1,'720p',now()-interval '1 second')`, ids[0], ids[1]); err != nil {
		t.Fatal(err)
	}
	store, event := startLiveEvent(t, db)
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec("SELECT capture_id FROM recording_live WHERE capture_id=$1 FOR UPDATE", ids[0]); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), liveAdmissionTimeout)
	defer cancel()
	repair, err := store.ClaimLiveRepair(ctx)
	if err != nil || repair.Capture.ID != ids[1] {
		t.Fatalf("contested repair starved sibling: %s %v", repair.Capture.ID, err)
	}
	if err = store.FinishLiveRepair(ctx, repair, nil); err != nil {
		t.Fatal(err)
	}
	if err = postgres.NewLiveEventStore(db).Finish(ctx, event, true); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ClaimLiveRepair(ctx); !errors.Is(err, assets.ErrConflict) {
		t.Fatalf("contested repair hid owner loss: %v", err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	fresh, _ := startLiveEvent(t, db)
	repair, err = fresh.ClaimLiveRepair(t.Context())
	if err != nil || repair.Capture.ID != ids[0] {
		t.Fatalf("unlocked repair not recoverable: %s %v", repair.Capture.ID, err)
	}
}

type failingLivePlaylist struct{ *liveWorkerObjects }

func (s failingLivePlaylist) PutLivePlaylist(context.Context, string, int64, string, []byte) error {
	return errors.New("transient playlist failure")
}

func TestLiveRepairBlockingMediaYieldsOwner(t *testing.T) {
	db, _, objects, ids := liveWorkerFixture(t)
	store, _ := startLiveEvent(t, db)
	if _, err := db.Exec("DELETE FROM recording_capture_objects WHERE capture_id<>$1", ids[0]); err != nil {
		t.Fatal(err)
	}
	c, err := store.ClaimLiveValidation(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	batch := map[string]assets.RecordingLiveFragment{}
	for _, r := range assets.LiveRenditions() {
		batch[r.Name] = assets.RecordingLiveFragment{Start: 0, End: 30, FrameRate: 30, Codecs: "avc1.64001f,mp4a.40.2"}
	}
	snap, err := store.CommitLiveBatch(t.Context(), c, batch)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.FinishLivePublication(t.Context(), c, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE recording_live SET revision=revision+1 WHERE capture_id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= 8; attempt++ {
		// The first four failures affect only a repair. The next four block new media.
		if attempt == 5 {
			if _, err = db.Exec(`UPDATE recording_capture_objects SET path=replace(path,'seg-000000','seg-000001')`); err != nil {
				t.Fatal(err)
			}
		}
		if _, err = db.Exec("UPDATE recording_live SET next_attempt_at=now()"); err != nil {
			t.Fatal(err)
		}
		c, err := store.ClaimLiveValidation(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		err = runLiveClaim(t.Context(), store, failingLivePlaylist{objects}, PackageMediaProbe{}, c)
		if attempt < 8 && err != nil || attempt == 8 && !errors.Is(err, recordingqueue.ErrLiveRetryHandoff) {
			t.Fatalf("attempt %d: wrong handoff: %v", attempt, err)
		}
	}
}

func TestLiveEventSkipsContestedAdvisoryOwners(t *testing.T) {
	for _, repair := range []bool{false, true} {
		db, _, _, ids := liveWorkerFixture(t)
		if repair {
			if _, err := db.Exec(`UPDATE recording_live SET segments='[{},{"sequence":1,"renditions":{"720p":{"gap":true}}}]',published_sequence=1,revision=2,published_revision=2;
    UPDATE recording_capture_objects SET path=replace(path,'seg-000000','seg-000001');
    INSERT INTO recording_live_repairs(capture_id,sequence,rendition,next_attempt_at) SELECT id,1,'720p',created_at FROM recording_captures`); err != nil {
				t.Fatal(err)
			}
		}
		store, _ := startLiveEvent(t, db)
		tx, err := db.Begin()
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err = tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended('recording-owner:'||recording_id,0)) FROM recording_captures WHERE id<>$1", ids[2]); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), liveAdmissionTimeout)
		var id string
		if repair {
			r, e := store.ClaimLiveRepair(ctx)
			id, err = r.Capture.ID, e
		} else {
			c, e := store.ClaimLiveValidation(ctx)
			id, err = c.Capture.ID, e
		}
		cancel()
		if err != nil || id != ids[2] {
			t.Errorf("repair=%t two held owner locks blocked third capture: %s %v", repair, id, err)
		}
		if err := tx.Rollback(); err != nil {
			t.Fatal(err)
		}
	}
}
