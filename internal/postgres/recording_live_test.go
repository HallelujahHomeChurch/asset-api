package postgres

import (
	"context"
	"errors"
	"fmt"
	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/migrations"
	"strings"
	"testing"
	"time"
)

func TestLiveProgressFencesUnpublishedAndStaleClaims(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	now := time.Now().UTC()
	c := assets.RecordingCapture{ID: strings.Repeat("a", 32), ActorID: "22222222-2222-4222-8222-222222222222", RecordingID: "11111111-1111-4111-8111-111111111111", CreateKey: "live-create", State: "uploading", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}}
	if _, err := store.CreateCapture(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatalf("claimed missing renditions: %v", err)
	}
	if pending, err := store.LiveInputPending(ctx); err != nil || !pending {
		t.Fatalf("active input was discarded before all renditions arrived: %v", err)
	}
	_, err := store.UpdateCapture(ctx, c.ID, func(c *assets.RecordingCapture) error {
		for _, r := range assets.LiveRenditions() {
			for _, name := range []string{"init.mp4", "seg-000000.m4s", "seg-000001.m4s"} {
				c.Objects = append(c.Objects, assets.RecordingCaptureObject{RecordingPackageObject: assets.RecordingPackageObject{Path: r.Name + "/" + name, SizeBytes: 10, SHA256: strings.Repeat("b", 64)}, State: "queued"})
			}
		}
		c.DeclaredObjects = len(c.Objects)
		c.DeclaredBytes = int64(len(c.Objects) * 10)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// Accepted, unclaimed live segments retain their authority across replay.
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatalf("double claim: %v", err)
	}
	if pending, err := store.LiveInputPending(ctx); err != nil || !pending {
		t.Fatalf("standby worker must wait for the active claim to release: %v", err)
	}
	batch := map[string]assets.RecordingLiveFragment{}
	for _, r := range assets.LiveRenditions() {
		batch[r.Name] = assets.RecordingLiveFragment{Start: 0, End: 30, FrameRate: 30000.0 / 1001, Codecs: "avc1.64001f,mp4a.40.2"}
	}
	withReceipt := batch["1080p"]
	withReceipt.Validation = &assets.RecordingLiveValidation{Version: "live-fragment-v1", Init: claim.Objects[0], Segment: claim.Objects[1]}
	batch["1080p"] = withReceipt
	snapshot, err := store.CommitLiveBatch(ctx, claim, batch)
	if err != nil {
		t.Fatal(err)
	}
	progress, err := store.LiveProgress(ctx, c.ID)
	if err != nil || progress.LastSequence != -1 {
		t.Fatalf("unpublished watermark: %+v %v", progress, err)
	}
	if err := store.FinishLivePublication(ctx, claim, snapshot.Revision); err != nil {
		t.Fatal(err)
	}
	progress, err = store.LiveProgress(ctx, c.ID)
	if err != nil || progress.LastSequence != 0 || progress.MediaEndSeconds != 30 {
		t.Fatalf("published watermark: %+v %v", progress, err)
	}
	next, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := next.Snapshot.Segments[0].Renditions["1080p"].FrameRate; got != 30000.0/1001 {
		t.Fatalf("persisted measured frame rate: %v", got)
	}
	if got := next.Snapshot.Segments[0].Renditions["1080p"].Validation; got == nil || *got != *withReceipt.Validation {
		t.Fatalf("persisted validation evidence changed: %+v", got)
	}
	changed := map[string]assets.RecordingLiveFragment{}
	for name, v := range batch {
		v.Start = 30
		v.End = 60
		v.FrameRate = 30
		changed[name] = v
	}
	if _, err := store.CommitLiveBatch(ctx, next, changed); !errors.Is(err, assets.ErrInvalidUpload) {
		t.Fatalf("changed stored fps: %v", err)
	}
	if err := store.FinishLivePublication(ctx, claim, snapshot.Revision); !errors.Is(err, assets.ErrConflict) {
		t.Fatalf("stale lease: %v", err)
	}
	_, err = store.UpdateCapture(ctx, c.ID, func(c *assets.RecordingCapture) error { c.State = "aborted"; c.TerminalAt = &now; return nil })
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range batch {
		v.Start = 30
		v.End = 60
		batch[name] = v
	}
	if _, err := store.CommitLiveBatch(ctx, next, batch); !errors.Is(err, assets.ErrConflict) {
		t.Fatalf("aborted capture advanced: %v", err)
	}
	if got := fmt.Sprint(next.Sequence); got != "1" {
		t.Fatal(got)
	}
}

func TestLiveCleanupRetainsFailureGrantsAndLeases(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	now := time.Now().UTC()
	c := assets.RecordingCapture{ID: strings.Repeat("c", 32), ActorID: "actor", RecordingID: "recording", CreateKey: "cleanup-live", State: "uploading", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}}
	if _, err := store.CreateCapture(ctx, c); err != nil {
		t.Fatal(err)
	}
	if _, err := store.UpdateCapture(ctx, c.ID, func(c *assets.RecordingCapture) error {
		c.DeclaredBytes = 10
		c.DeclaredObjects = 1
		c.Objects = []assets.RecordingCaptureObject{{RecordingPackageObject: assets.RecordingPackageObject{Path: "720p/init.mp4", SizeBytes: 10, SHA256: strings.Repeat("b", 64)}, State: "queued"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, c.ID); err != nil {
			t.Fatal(err)
		}
	}
	exec(`UPDATE recording_captures SET state='failed',created_at=now()-interval '10 days',expires_at=now()-interval '9 days',terminal_at=now()-interval '6 days' WHERE id=$1`)
	deleted := []string{}
	remove := func(_ context.Context, keys []string) error { deleted = append(deleted, keys...); return nil }
	checkHeld := func() {
		t.Helper()
		if err := store.ReconcileLive(ctx, nil, remove); err != nil {
			t.Fatal(err)
		}
		if len(deleted) != 0 {
			t.Fatalf("protected media removed: %v", deleted)
		}
	}
	checkHeld()
	exec(`UPDATE recording_captures SET terminal_at=now()-interval '8 days' WHERE id=$1`)
	exec(`UPDATE recording_live SET read_grant_until=now()+interval '1 minute' WHERE capture_id=$1`)
	checkHeld()
	exec(`UPDATE recording_live SET read_grant_until=NULL,claim_id='active',claimed_until=now()+interval '1 minute' WHERE capture_id=$1`)
	checkHeld()
	exec(`UPDATE recording_live SET claim_id=NULL,claimed_until=NULL WHERE capture_id=$1`)
	if err := store.ReconcileLive(ctx, nil, remove); err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 3 || !strings.HasSuffix(deleted[2], "current.json") {
		t.Fatalf("cleanup inventory: %v", deleted)
	}
}

func TestLiveNormalSealAfterPublishedFullSegmentAppendsEndOnly(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	now := time.Now().UTC()
	objects := captureObjectStore{sizes: map[string]int64{}}
	svc := assets.NewRecordingCaptureService(store, objects, func() time.Time { return now })
	result, err := svc.Create(ctx, "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222", "end-only")
	if err != nil {
		t.Fatal(err)
	}
	id, actor := result.Capture.ID, "22222222-2222-4222-8222-222222222222"
	inv := assets.RecordingPackageInventory{SchemaVersion: 1, PresetVersion: "hls-v1"}
	names := []string{"master.m3u8"}
	batch := map[string]assets.RecordingLiveFragment{}
	for _, r := range assets.LiveRenditions() {
		r.DurationSeconds = 30
		r.SegmentCount = 1
		inv.Renditions = append(inv.Renditions, r)
		for _, n := range []string{"index.m3u8", "init.mp4", "seg-000000.m4s"} {
			names = append(names, r.Name+"/"+n)
		}
		batch[r.Name] = assets.RecordingLiveFragment{Start: 0, End: 30, FrameRate: 30, Codecs: "avc1.64001f,mp4a.40.2"}
	}
	for _, name := range names {
		inv.Objects = append(inv.Objects, assets.RecordingPackageObject{Path: name, SizeBytes: 10, SHA256: strings.Repeat("a", 64)})
		objects.sizes[name] = 10
	}
	inv.InventoryDigest, _ = assets.RecordingInventoryDigest(inv)
	if _, err = svc.Declare(ctx, id, actor, "declare", inv.Objects); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Confirm(ctx, id, actor, "confirm", names); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := store.CommitLiveBatch(ctx, claim, batch)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.FinishLivePublication(ctx, claim, snapshot.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Seal(ctx, id, actor, "seal", true, inv); err != nil {
		t.Fatal(err)
	}
	end, err := store.ClaimLiveValidation(ctx)
	if err != nil || !end.EndOnly {
		t.Fatalf("end only claim: %+v %v", end, err)
	}
	final, err := store.CommitLiveEnd(ctx, end)
	if err != nil || !final.Ended || final.Revision != 2 || len(final.Segments) != 1 {
		t.Fatalf("end only: %+v %v", final, err)
	}
	if err = store.FinishLivePublication(ctx, end, final.Revision); err != nil {
		t.Fatal(err)
	}
	archive, archiveErr := NewRecordingPackageStore(db).LiveArchiveSnapshot(ctx, id)
	if archiveErr != nil || !archive.Ended || archive.Revision != archive.PublishedRevision || len(archive.Segments) != 1 {
		t.Fatalf("archive evidence: %+v %v", archive, archiveErr)
	}
	progress, err := store.LiveProgress(ctx, id)
	if err != nil || !progress.Ended || progress.LastSequence != 0 || progress.EndedAt == nil {
		t.Fatalf("normal end: %+v %v", progress, err)
	}
	if _, err = store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatalf("ended capture claimed: %v", err)
	}
}

// Seal through the producer service, then let tests exercise worker transitions
// without GetCapture/status synchronizing the cached capture state.
func sealedLiveCapture(t *testing.T, store *RecordingCaptureStore, number int) string {
	t.Helper()
	ctx := context.Background()
	actor := fmt.Sprintf("22222222-2222-4222-8222-%012d", number)
	recording := fmt.Sprintf("11111111-1111-4111-8111-%012d", number)
	now := time.Now().UTC().Add(-time.Hour + time.Duration(number)*time.Minute)
	objects := captureObjectStore{sizes: map[string]int64{}}
	svc := assets.NewRecordingCaptureService(store, objects, func() time.Time { return now })
	result, err := svc.Create(ctx, recording, actor, fmt.Sprintf("sealed-live-%d", number))
	if err != nil {
		t.Fatal(err)
	}
	inv := assets.RecordingPackageInventory{SchemaVersion: 1, PresetVersion: "hls-v1"}
	paths := []string{"master.m3u8"}
	for _, r := range assets.LiveRenditions() {
		r.DurationSeconds, r.SegmentCount = 30, 1
		inv.Renditions = append(inv.Renditions, r)
		for _, name := range []string{"index.m3u8", "init.mp4", "seg-000000.m4s"} {
			paths = append(paths, r.Name+"/"+name)
		}
	}
	for _, path := range paths {
		inv.Objects = append(inv.Objects, assets.RecordingPackageObject{Path: path, SizeBytes: 10, SHA256: strings.Repeat("a", 64)})
		objects.sizes[path] = 10
	}
	inv.InventoryDigest, _ = assets.RecordingInventoryDigest(inv)
	id := result.Capture.ID
	if _, err = svc.Declare(ctx, id, actor, "declare", inv.Objects); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Confirm(ctx, id, actor, "confirm", paths); err != nil {
		t.Fatal(err)
	}
	if _, err = svc.Seal(ctx, id, actor, "seal", true, inv); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestLiveClaimSkipsAndTerminalizesFailedPackageWithoutStatus(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	failed, healthy := sealedLiveCapture(t, store, 1), sealedLiveCapture(t, store, 2)
	packages := NewRecordingPackageStore(db)
	claim, err := packages.ClaimPackageValidation(ctx)
	if err != nil || claim.Package.ID != failed {
		t.Fatalf("oldest package claim: %+v %v", claim, err)
	}
	if err = packages.FinishPackageValidation(ctx, failed, claim.ClaimID, false, "invalid"); err != nil {
		t.Fatal(err)
	}
	live, err := store.ClaimLiveValidation(ctx)
	if err != nil || live.Capture.ID != healthy {
		t.Fatalf("failed package blocked live work: %+v %v", live, err)
	}
	var state, reason string
	var at time.Time
	if err = db.QueryRowContext(ctx, `SELECT state,terminal_reason,terminal_at FROM recording_captures WHERE id=$1`, failed).Scan(&state, &reason, &at); err != nil {
		t.Fatal(err)
	}
	if state != "failed" || reason != "package_failed" || at.IsZero() {
		t.Fatalf("terminal projection missing: %s %s %v", state, reason, at)
	}
	if _, err = store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatalf("failed package remained claimable: %v", err)
	}
}

func TestLiveCleanupRetainsAuthoritativeTerminalPackageWithoutStatus(t *testing.T) {
	for _, state := range []string{"failed", "expired"} {
		t.Run(state, func(t *testing.T) {
			ctx := context.Background()
			db := isolatedIntegrationDB(t)
			if err := migrations.Run(ctx, db); err != nil {
				t.Fatal(err)
			}
			store := NewRecordingCaptureStore(db)
			id := sealedLiveCapture(t, store, 1)
			if _, err := db.ExecContext(ctx, `UPDATE recording_packages SET state=$2 WHERE id=$1`, id, state); err != nil {
				t.Fatal(err)
			}
			if _, err := db.ExecContext(ctx, `UPDATE recording_captures SET created_at=now()-interval '10 days',expires_at=now()-interval '9 days' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
			var deleted []string
			remove := func(_ context.Context, keys []string) error { deleted = append(deleted, keys...); return nil }
			// The independent package sweeper must protect stale capture projections too.
			if err := NewRecordingPackageStore(db).CleanupPackage(ctx, id, remove); err != nil {
				t.Fatal(err)
			}
			if len(deleted) > 0 {
				t.Fatalf("package swept unsynchronized terminal capture: %v", deleted)
			}
			observed := time.Now().UTC().Add(-time.Second)
			if err := store.ReconcileLive(ctx, nil, remove); err != nil {
				t.Fatal(err)
			}
			if len(deleted) > 0 {
				t.Fatalf("terminal live media removed before seven days: %v", deleted)
			}
			var got string
			var at time.Time
			if err := db.QueryRowContext(ctx, `SELECT state,terminal_at FROM recording_captures WHERE id=$1`, id).Scan(&got, &at); err != nil {
				t.Fatal(err)
			}
			if got != state || at.Before(observed) {
				t.Fatalf("background terminal projection: %s %v", got, at)
			}
			if _, err := db.ExecContext(ctx, `UPDATE recording_captures SET terminal_at=now()-interval '6 days' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
			if err := store.ReconcileLive(ctx, nil, remove); err != nil {
				t.Fatal(err)
			}
			if len(deleted) > 0 {
				t.Fatalf("six day failure retention violated: %v", deleted)
			}
			// Reintroduce the stale state to verify authoritative cleanup predicates;
			// the persisted terminal anchor must never be reset during reconciliation.
			if _, err := db.ExecContext(ctx, `UPDATE recording_captures SET state='freezing',terminal_at=now()-interval '8 days' WHERE id=$1`, id); err != nil {
				t.Fatal(err)
			}
			if err := store.ReconcileLive(ctx, nil, remove); err != nil {
				t.Fatal(err)
			}
			if len(deleted) == 0 {
				t.Fatal("expired seven-day hold did not release live objects")
			}
		})
	}
}

func TestIdleLiveInputDoesNotKeepWorkerWarm(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	now := time.Now().UTC()
	c := assets.RecordingCapture{ID: strings.Repeat("e", 32), ActorID: "22222222-2222-4222-8222-222222222222", RecordingID: "11111111-1111-4111-8111-111111111111", CreateKey: "idle", State: "uploading", CreatedAt: now.Add(-3 * time.Minute), ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}}
	if _, err := store.CreateCapture(ctx, c); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.LiveInputPending(ctx); err != nil || pending {
		t.Fatalf("stale input keeps idle worker awake: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE recording_captures SET last_media_confirmed_at=now() WHERE id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE recording_live SET next_attempt_at=now()+interval '30 seconds' WHERE capture_id=$1`, c.ID); err != nil {
		t.Fatal(err)
	}
	if pending, err := store.LiveInputPending(ctx); err != nil || !pending {
		t.Fatalf("incoming media lost its standby worker during retry backoff: %v", err)
	}
}

func TestLiveRepairAdvancesRevisionWithoutReplayingHealthySequences(t *testing.T) {
	testLiveRepair(t, false)
}
func TestOwnerLossDuringRepairWithoutCancel(t *testing.T) {
	testLiveRepair(t, true)
}
func threeLiveSegments(t *testing.T) (*RecordingCaptureStore, assets.RecordingCapture) {
	t.Helper()
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	now := time.Now().UTC()
	c := assets.RecordingCapture{ID: strings.Repeat("a", 32), ActorID: "22222222-2222-4222-8222-222222222222", RecordingID: "11111111-1111-4111-8111-111111111111", CreateKey: "live-repair", State: "uploading", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}}
	if _, err := store.CreateCapture(ctx, c); err != nil {
		t.Fatal(err)
	}
	_, err := store.UpdateCapture(ctx, c.ID, func(c *assets.RecordingCapture) error {
		for _, r := range assets.LiveRenditions() {
			for _, filename := range []string{"init.mp4", "seg-000000.m4s", "seg-000001.m4s", "seg-000002.m4s"} {
				c.Objects = append(c.Objects, assets.RecordingCaptureObject{RecordingPackageObject: assets.RecordingPackageObject{Path: r.Name + "/" + filename, SizeBytes: 10, SHA256: strings.Repeat("b", 64)}, State: "queued"})
			}
		}
		c.DeclaredObjects = len(c.Objects)
		c.DeclaredBytes = int64(len(c.Objects) * 10)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return store, c
}

func TestLivePartialProgressMatchesAdmission(t *testing.T) {
	ctx := t.Context()
	store, c := threeLiveSegments(t)
	db := store.db
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	batch := map[string]assets.RecordingLiveFragment{}
	for _, r := range assets.LiveRenditions() {
		batch[r.Name] = assets.RecordingLiveFragment{Start: 0, End: 30, FrameRate: 30, Codecs: "avc1.64001f,mp4a.40.2"}
	}
	snap, err := store.CommitLiveBatch(ctx, claim, batch)
	if err != nil {
		t.Fatal(err)
	}
	if err = store.FinishLivePublication(ctx, claim, snap.Revision); err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, `DELETE FROM recording_capture_objects WHERE capture_id=$1 AND path='480p/seg-000001.m4s'`, c.ID); err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		rows, err := sampleLive(ctx, db)
		if err != nil || len(rows) != 1 || rows[0].Pending != want {
			t.Fatalf("pending want=%t samples=%v err=%v", want, rows, err)
		}
	}
	check(true)
	for _, state := range []string{"declared", "queued"} {
		if _, err = db.ExecContext(ctx, `UPDATE recording_capture_objects SET state=$2 WHERE capture_id=$1 AND path LIKE '%/seg-000002.m4s'`, c.ID, state); err != nil {
			t.Fatal(err)
		}
		check(state == "queued")
	}
	next, err := store.ClaimLiveValidation(ctx)
	if err != nil || next.Sequence != 1 || len(next.Objects) != 5 {
		t.Fatal(err, next.Sequence, len(next.Objects))
	}
	check(true) // in-flight work stays visible even though it cannot be claimed twice
	if err = store.FailLiveClaim(ctx, next, false); err != nil {
		t.Fatal(err)
	}
	if _, err = store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatal("expected retry backoff", err)
	}
	check(true) // retry delay cannot hide the stalled sequence
}

func testLiveRepair(t *testing.T, event bool) {
	ctx := t.Context()
	store, c := threeLiveSegments(t)
	db := store.db
	var err error
	for seq := 0; seq < 3; seq++ {
		claim, err := store.ClaimLiveValidation(ctx)
		if err != nil || claim.Sequence != seq {
			t.Fatalf("claim %d: %v", seq, err)
		}
		batch := map[string]assets.RecordingLiveFragment{}
		for _, r := range assets.LiveRenditions() {
			if seq == 1 && r.Name == "480p" {
				continue
			}
			batch[r.Name] = assets.RecordingLiveFragment{Start: float64(seq * 30), End: float64((seq + 1) * 30), FrameRate: 30, Codecs: "avc1.64001f,mp4a.40.2"}
		}
		snapshot, err := store.CommitLiveBatch(ctx, claim, batch)
		if err != nil {
			t.Fatal(err)
		}
		if err = store.FinishLivePublication(ctx, claim, snapshot.Revision); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(ctx, "UPDATE recording_live_repairs SET next_attempt_at=now() WHERE capture_id=$1", c.ID); err != nil {
		t.Fatal(err)
	}
	var repo *RecordingEventStore
	var expire func()
	if event {
		repo = NewLiveEventStore(db)
		e, ok, err := repo.ClaimDispatch(ctx)
		if err != nil || !ok || e.Lane != "live" {
			t.Fatal("no repair wake", e.Lane, err)
		}
		if ok, err = repo.Begin(ctx, e); !ok || err != nil {
			t.Fatal(err)
		}
		store = NewEventLiveStore(db, e)
		expire = func() {
			if err := repo.Finish(ctx, e, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	r, err := store.ClaimLiveRepair(ctx)
	if err != nil || r.Sequence != 1 || r.Rendition != "480p" || len(r.Objects) != 2 {
		t.Fatalf("repair claim: %+v %v", r, err)
	}
	f := r.Snapshot.Segments[1].Renditions["480p"]
	f.Gap = false
	f.Validation = &assets.RecordingLiveValidation{Init: r.Objects[0], Segment: r.Objects[1], InitETag: "init", SegmentETag: "repaired", Version: "live-fragment-v1"}
	if event {
		if err = store.CheckLiveRepair(ctx, r); err != nil {
			t.Fatal(err)
		}
		// Keep the event valid. Only the repair or its slot expires while
		// settlement is blocked, even after the repair row is deleted in-tx.
		for _, table := range []string{"slot", "repair"} {
			deadline := "leased_until"
			target := "recording_processing_slots"
			if table == "repair" {
				deadline = "next_attempt_at"
				target = "recording_live_repairs"
			}
			set := func(interval string) {
				t.Helper()
				if _, err := db.ExecContext(ctx, "UPDATE "+target+" SET "+deadline+"=clock_timestamp()+$2::interval WHERE claim_id=$1", r.ClaimID, interval); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err = tx.ExecContext(ctx, `SELECT 1 FROM recording_live_attempts WHERE claim_id=$1 FOR UPDATE`, r.ClaimID); err != nil {
				t.Fatal(err)
			}
			set("500 milliseconds")
			done := make(chan error, 1)
			go func() { done <- store.FinishLiveRepair(ctx, r, &f) }()
			select {
			case err := <-done:
				t.Fatalf("not blocked %s: %v", table, err)
			case <-time.After(700 * time.Millisecond):
			}
			if err = tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err = <-done; !errors.Is(err, assets.ErrConflict) {
				t.Fatalf("committed after %s expired: %v", table, err)
			}
			set("2 minutes")
			if err = store.CheckLiveRepair(ctx, r); err != nil {
				t.Fatal("lost retry", err)
			}
		}
		expire()
		if !errors.Is(store.CheckLiveRepair(ctx, r), assets.ErrConflict) {
			t.Fatal("stale repair allowed")
		}
		if !errors.Is(store.FinishLiveRepair(context.WithoutCancel(ctx), r, &f), assets.ErrConflict) {
			t.Fatal("stale repair mutated revision")
		}
		var revision int64
		if err = db.QueryRow(`SELECT revision FROM recording_live WHERE capture_id=$1`, c.ID).Scan(&revision); err != nil || revision != 3 {
			t.Fatal(err, revision)
		}
		return
	}
	if err = store.FinishLiveRepair(ctx, r, &f); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	f = claim.Snapshot.Segments[1].Renditions["480p"]
	if claim.Sequence != 3 || claim.Snapshot.Revision != 4 || !f.WasGap || f.Gap || f.Validation.SegmentETag != "repaired" {
		t.Fatalf("repaired snapshot: %+v", claim.Snapshot)
	}
	if err = store.FinishLivePublication(ctx, claim, 4); err != nil {
		t.Fatal(err)
	}
	if count := store.Publications(); count != 3 {
		t.Fatalf("repair counted as new media: %d", count)
	}
	if _, err = store.ClaimLiveRepair(ctx); !errors.Is(err, assets.ErrNotFound) {
		t.Fatalf("duplicate repair: %v", err)
	}
}
