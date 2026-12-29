package recordingvalidation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/migrations"
	"hhc/asset-api/internal/postgres"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// A serial Job leaves the second global slot idle while another capture waits.
func TestLiveWorkerDrainsTwoCapturesWithinGlobalSlotsAndJoinsCancellation(t *testing.T) {
	db, store, objects, captures := liveWorkerFixture(t)
	probe := PackageMediaProbe{Objects: objects, FFmpeg: "/usr/bin/false", FFprobe: "/usr/bin/false", ScratchRoot: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := make(chan error, 1)
	go func() { _, err := RunLiveValidation(ctx, store, objects, probe); done <- err; close(done) }()
	defer func() {
		cancel()
		for range done {
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-objects.started:
		case <-ctx.Done():
			t.Fatal("second capture did not start while the first capture was waiting on provider I/O")
		}
	}
	var active int
	if err := db.QueryRow(`SELECT count(*) FROM recording_processing_slots WHERE leased_until>clock_timestamp()`).Scan(&active); err != nil || active != 2 {
		t.Fatalf("global slots: %d %v", active, err)
	}
	select {
	case id := <-objects.started:
		t.Fatalf("third capture exceeded the two-slot budget: %s", id)
	case <-time.After(30 * time.Millisecond):
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
	if objects.active.Load() != 0 || objects.published.Load() != 0 {
		t.Fatal("returned before provider work joined or published cancelled bytes")
	}
	entries, err := os.ReadDir(probe.ScratchRoot)
	if err != nil || len(entries) != 0 {
		t.Fatalf("scratch cleanup: %v %v", entries, err)
	}
	for _, id := range captures {
		progress, err := store.LiveProgress(context.Background(), id)
		if err != nil || progress.LastSequence != -1 {
			t.Fatalf("unverified waterline advanced: %+v %v", progress, err)
		}
	}
}

type liveWorkerObjects struct {
	*packageMemoryObjects
	started     chan string
	mu          sync.Mutex
	seen        map[string]bool
	active      atomic.Int64
	published   atomic.Int64
	passThrough bool
	failCapture string
	release     chan struct{}
}

func (s *liveWorkerObjects) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if s.passThrough {
		return s.packageMemoryObjects.Open(ctx, key)
	}
	s.active.Add(1)
	defer s.active.Add(-1)
	id := strings.Split(key, "/")[2]
	s.mu.Lock()
	if !s.seen[id] {
		s.seen[id] = true
		s.started <- id
	}
	s.mu.Unlock()
	if id == s.failCapture {
		return nil, assets.ErrInvalidUpload
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.release:
		return nil, errors.New("provider temporarily unavailable")
	}
}

func TestLiveWorkerKeepsSiblingCaptureRunningAfterInvalidMedia(t *testing.T) {
	db, store, objects, ids := liveWorkerFixture(t)
	objects.failCapture = ids[0]
	objects.release = make(chan struct{})
	probe := PackageMediaProbe{Objects: objects, FFmpeg: "/usr/bin/false", FFprobe: "/usr/bin/false", ScratchRoot: t.TempDir()}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	done := make(chan error, 1)
	go func() { _, err := RunLiveValidation(ctx, store, objects, probe); done <- err; close(done) }()
	defer func() {
		cancel()
		for range done {
		}
	}()
	for i := 0; i < 2; i++ {
		select {
		case <-objects.started:
		case <-ctx.Done():
			t.Fatal("sibling capture never started")
		}
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var state string
		if err := db.QueryRow(`SELECT state FROM recording_captures WHERE id=$1`, ids[0]).Scan(&state); err != nil {
			t.Fatal(err)
		}
		if state == "failed" {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("invalid capture never failed closed")
		}
	}
	select {
	case err := <-done:
		t.Fatalf("worker abandoned its running sibling: %v", err)
	default:
	}
	close(objects.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var active int
	if err := db.QueryRow(`SELECT count(*) FROM recording_processing_slots WHERE leased_until>clock_timestamp()`).Scan(&active); err != nil || active != 0 {
		t.Fatalf("completed claims leaked slots: %d %v", active, err)
	}
	if objects.published.Load() != 0 || objects.active.Load() != 0 {
		t.Fatal("invalid/transient batch published or provider work was not joined")
	}
	var state string
	if err := db.QueryRow(`SELECT state FROM recording_captures WHERE id=$1`, ids[1]).Scan(&state); err != nil || state != "uploading" {
		t.Fatalf("transient sibling terminalized: %s %v", state, err)
	}
}
func (s *liveWorkerObjects) PublishLiveObject(ctx context.Context, from, to, etag string) (string, error) {
	s.published.Add(1)
	return "etag", s.packageMemoryObjects.CopyPackageObject(ctx, from, to, etag)
}
func (s *liveWorkerObjects) PutLivePlaylist(context.Context, string, int64, string, []byte) error {
	s.published.Add(1)
	return nil
}
func (s *liveWorkerObjects) AdvanceLivePointer(ctx context.Context, _ string, _ int64, _ int, check func(context.Context) error) error {
	if err := check(ctx); err != nil {
		return err
	}
	s.published.Add(1)
	return nil
}

func TestLiveWorkerPublishesTwoFullyDecoded2997Captures(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	probe, pack, bytes, declarations, _ := liveMovingMediaFixture(t)
	_, store, objects, ids := liveWorkerMediaFixture(t, pack, bytes, declarations)
	objects.passThrough = true
	probe.Objects = objects
	started := time.Now()
	processed, err := RunLiveValidation(context.Background(), store, objects, probe)
	if err != nil || !processed {
		t.Fatalf("paired live decode: %t %v", processed, err)
	}
	for _, id := range ids[:2] {
		progress, err := store.LiveProgress(context.Background(), id)
		if err != nil || progress.LastSequence != 0 || progress.MediaEndSeconds < 30 || progress.MediaEndSeconds > 30.04 {
			t.Fatalf("published timeline: %+v %v", progress, err)
		}
		for _, declaration := range declarations {
			key := "recordings/captures/" + id + "/final/" + declaration.Path
			if size, _, err := objects.Head(context.Background(), key); err != nil || size != declaration.SizeBytes {
				t.Fatalf("stable bytes: %d %v", size, err)
			}
		}
	}
	pending, err := store.LiveProgress(context.Background(), ids[2])
	if err != nil || pending.LastSequence != -1 {
		t.Fatalf("third capture exceeded admission bound: %+v %v", pending, err)
	}
	t.Logf("two complete moving-media 29.97fps batches: %s", time.Since(started))
}

// Measure complete three-rendition intake plus thumbnails against 10.01s arrivals.
// The caller must enforce the CPU/memory tier; synthetic storage has no WAN delay.
func TestLiveTenSecondPairsWithPreviews(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	probe, pack, media, declarations, _ := liveMovingMediaFixture(t, 300)
	for round := 0; round < 3; round++ {
		db, store, objects, ids := liveWorkerMediaFixture(t, pack, media, declarations)
		if _, err := db.Exec(`UPDATE recording_captures SET state='failed',terminal_at=now() WHERE id=$1`, ids[2]); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE recording_captures SET segment_frames=300`); err != nil {
			t.Fatal(err)
		}
		objects.passThrough = true
		probe.Objects = objects
		started := time.Now()
		if processed, err := RunLiveValidation(context.Background(), store, objects, probe); err != nil || !processed {
			t.Fatal(processed, err)
		}
		previews := &previewMemoryObjects{packageMemoryObjects: objects.packageMemoryObjects}
		repo := postgres.NewRecordingPackageStore(db)
		for range ids[:2] {
			if processed, err := RunLivePreview(context.Background(), repo, previews, probe); err != nil || !processed {
				t.Fatal("paired preview", processed, err)
			}
		}
		for _, id := range ids[:2] {
			last, vtt, err := repo.LivePreviewProgress(context.Background(), id)
			if err != nil || last != 0 || strings.Count(vtt, " --> ") != 2 {
				t.Fatal("thumbnail backlog", last, vtt, err)
			}
		}
		t.Logf("LIVE_PAIR round=%d media_seconds=10.01 elapsed_seconds=%.3f preview_backlog=0", round, time.Since(started).Seconds())
		// Model the validator's ready commit, then exercise the actual VOD worker.
		id := ids[0]
		renditions := assets.LiveRenditions()
		inventory := assets.RecordingPackageInventory{SchemaVersion: 1, PresetVersion: assets.RecordingTenSecondPreset, Objects: declarations, Renditions: renditions[:]}
		for i := range inventory.Renditions {
			inventory.Renditions[i].SegmentCount = 1
			inventory.Renditions[i].DurationSeconds = 10.01
			inventory.Renditions[i].FrameRate = 30000.0 / 1001
		}
		data, err := json.Marshal(inventory)
		if err != nil {
			t.Fatal(err)
		}
		prefix := "recordings/packages/" + id + "/final/validated/"
		if _, err := db.Exec(`INSERT INTO recording_packages(id,session_id,owner_service,actor_id,recording_id,idempotency_key,state,size_bytes,created_at,expires_at,inventory,completed_at,ready_at,final_prefix,media_expires_at) SELECT id,id,'hhc-web-api',actor_id,recording_id,'seal:'||id,'ready',declared_bytes,created_at,expires_at,$2,now(),now(),$3,now()+interval '1 day' FROM recording_captures WHERE id=$1`, id, data, prefix); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE recording_captures SET state='ready',package_id=id WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
		vodProbe := probe
		vodProbe.FFmpeg, vodProbe.FFprobe = "/missing/ffmpeg", "/missing/ffprobe"
		images := previews.images
		delete(previews.pointers, id)
		if processed, err := RunPackagePreview(context.Background(), repo, previews, vodProbe); err != nil || !processed {
			t.Fatal("VOD failed to finalize completed live receipts without decoding", processed, err)
		}
		var state string
		last, published := previews.pointers[id]
		if err := db.QueryRow(`SELECT preview_state FROM recording_packages WHERE id=$1`, id).Scan(&state); err != nil || state != "ready" || previews.images != images || string(objects.bytes[prefix+"previews/current.json"]) != `{"attempt":"capture"}` || !published || last != 0 {
			t.Fatal("VOD preview pointer/state not finalized", state, err)
		}
	}
}

func liveWorkerFixture(t *testing.T) (*sql.DB, *postgres.RecordingCaptureStore, *liveWorkerObjects, []string) {
	pack, bytes, declarations := liveIntakeFixture()
	return liveWorkerMediaFixture(t, pack, bytes, declarations)
}

func liveWorkerMediaFixture(t testing.TB, pack assets.RecordingPackage, bytes *packageMemoryObjects, declarations []assets.RecordingPackageObject) (*sql.DB, *postgres.RecordingCaptureStore, *liveWorkerObjects, []string) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	admin := stdlib.OpenDB(*config)
	t.Cleanup(func() { admin.Close() })
	schema := fmt.Sprintf("asset_live_worker_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(`DROP SCHEMA ` + schema + ` CASCADE`) })
	config.RuntimeParams["search_path"] = schema
	db := stdlib.OpenDB(*config)
	db.SetMaxOpenConns(3)
	t.Cleanup(func() { db.Close() })
	if err := migrations.Run(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	store := postgres.NewRecordingCaptureStore(db)
	objects := &liveWorkerObjects{packageMemoryObjects: &packageMemoryObjects{bytes: map[string][]byte{}}, started: make(chan string, 3), seen: map[string]bool{}}
	ids := []string{strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)}
	for index, id := range ids {
		now := time.Now().UTC()
		capture := assets.RecordingCapture{ID: id, ActorID: fmt.Sprintf("actor-%d", index), RecordingID: fmt.Sprintf("recording-%d", index), CreateKey: "create-" + id, State: "uploading", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}}
		if _, err := store.CreateCapture(context.Background(), capture); err != nil {
			t.Fatal(err)
		}
		_, err := store.UpdateCapture(context.Background(), id, func(c *assets.RecordingCapture) error {
			for _, declaration := range declarations {
				c.Objects = append(c.Objects, assets.RecordingCaptureObject{RecordingPackageObject: declaration, State: "queued"})
				c.DeclaredBytes += declaration.SizeBytes
				objects.bytes["recordings/packages/"+id+"/staging/"+declaration.Path] = bytes.bytes[pack.StagingKey(declaration.Path)]
			}
			c.DeclaredObjects = len(c.Objects)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return db, store, objects, ids
}

// Exercise actual decode and durable claim snapshots around the producer's seal.
func TestS10LiveWorkerShortTailBeforeAndDuringSeal(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	probe, pack, media, declarations, _ := liveMovingMediaFixture(t, 166)
	for _, timing := range []string{"before_seal", "seal_after_claim", "sealed_short_interior", "delayed_interior_seal"} {
		t.Run(timing, func(t *testing.T) {
			ctx := context.Background()
			inv := assets.RecordingPackageInventory{SchemaVersion: 1, PresetVersion: assets.RecordingTenSecondPreset}
			inv.Objects = append(inv.Objects, declarations...)
			count := 1
			if timing == "sealed_short_interior" || timing == "delayed_interior_seal" {
				count = 2
			}
			for _, r := range assets.LiveRenditions() {
				r.FrameRate, r.SegmentCount, r.DurationSeconds = 30000.0/1001, count, 5.54+float64(count-1)*10.01
				inv.Renditions = append(inv.Renditions, r)
				if count == 2 {
					for _, o := range declarations {
						if o.Path == r.Name+"/seg-000000.m4s" {
							o.Path = r.Name + "/seg-000001.m4s"
							inv.Objects = append(inv.Objects, o)
							media.bytes[pack.StagingKey(o.Path)] = media.bytes[pack.StagingKey(r.Name+"/seg-000000.m4s")]
						}
					}
				}
			}
			for _, name := range []string{"master.m3u8", "1080p/index.m3u8", "720p/index.m3u8", "480p/index.m3u8"} {
				data := []byte("#EXTM3U\n")
				hash := sha256.Sum256(data)
				inv.Objects = append(inv.Objects, assets.RecordingPackageObject{Path: name, SizeBytes: int64(len(data)), SHA256: hex.EncodeToString(hash[:])})
				media.bytes[pack.StagingKey(name)] = data
			}
			inv.InventoryDigest, _ = assets.RecordingInventoryDigest(inv)
			db, store, objects, ids := liveWorkerMediaFixture(t, pack, media, inv.Objects)
			if _, err := db.Exec(`UPDATE recording_captures SET segment_frames=300; UPDATE recording_captures SET state='aborted' WHERE actor_id<>'actor-0'`); err != nil {
				t.Fatal(err)
			}
			objects.passThrough = true
			probe := probe
			probe.Objects = objects
			svc := assets.NewRecordingCaptureService(store, nil, time.Now)
			seal := func() {
				t.Helper()
				if _, err := svc.Seal(ctx, ids[0], "actor-0", "original-seal", true, inv); err != nil {
					t.Fatal(err)
				}
			}
			if timing == "sealed_short_interior" {
				seal()
			}
			claim, err := store.ClaimLiveValidation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if timing == "seal_after_claim" {
				seal()
			}
			if timing == "sealed_short_interior" {
				batch, err := probe.ValidateLiveSegment(ctx, claim.Capture.ID, claim.ClaimID, claim.Sequence, claim.Objects)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := store.CommitLiveBatch(ctx, claim, batch); !errors.Is(err, assets.ErrInvalidUpload) {
					t.Fatalf("sealed short interior accepted by durable commit: %v", err)
				}
			}
			if err := runLiveClaim(ctx, store, objects, probe, claim); err != nil {
				t.Fatal(err)
			}
			got, err := store.GetCapture(ctx, ids[0])
			if err != nil {
				t.Fatal(err)
			}
			if timing == "sealed_short_interior" {
				if got.State != "failed" || got.Progress.LastSequence != -1 || objects.published.Load() != 0 {
					t.Fatalf("short interior published: %+v", got)
				}
				return
			}
			if got.TerminalAt != nil || got.Progress.LastSequence != -1 || objects.published.Load() != 0 {
				t.Fatalf("unsealed tail failed or published: %+v", got)
			}
			if timing == "delayed_interior_seal" {
				if _, err := db.Exec("UPDATE recording_live SET next_attempt_at=now()"); err != nil {
					t.Fatal(err)
				}
				if _, err := store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
					t.Fatalf("unchanged short interior reclaimed: %v", err)
				}
				seal()
			}
			if timing == "before_seal" {
				var waiting bool
				if err := db.QueryRow(`SELECT attempts=0 AND claim_id IS NULL AND waiting_for_seal_sequence=0 FROM recording_live WHERE capture_id=$1`, ids[0]).Scan(&waiting); err != nil || !waiting {
					t.Fatalf("short tail counted as failed work: %v", err)
				}
				if _, err := store.ClaimLiveValidation(ctx); !errors.Is(err, assets.ErrNotFound) {
					t.Fatalf("reclaimed before seal: %v", err)
				}
				seal()
			}
			if _, err := db.Exec(`UPDATE recording_live SET next_attempt_at=clock_timestamp() WHERE capture_id=$1`, ids[0]); err != nil {
				t.Fatal(err)
			}
			next, err := store.ClaimLiveValidation(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if err := runLiveClaim(ctx, store, objects, probe, next); err != nil {
				t.Fatal(err)
			}
			got, err = store.GetCapture(ctx, ids[0])
			if err != nil {
				t.Fatal(err)
			}
			if timing == "delayed_interior_seal" {
				if got.State != "failed" || got.Progress.LastSequence != -1 || objects.published.Load() != 0 {
					t.Fatal("sealed short interior published")
				}
				return
			}
			if got.TerminalAt != nil || !got.Progress.Ended || got.Progress.LastSequence != 0 || got.Receipts["original-seal"].Receipt.Operation != "seal" {
				t.Fatalf("sealed tail did not recover: %+v", got)
			}
		})
	}
}

func TestLiveClaimsServeWaitingCaptureBeforeRecentlyPublished(t *testing.T) {
	db, store, _, ids := liveWorkerFixture(t)
	if _, err := db.Exec(`UPDATE recording_live SET last_advanced_at=now() WHERE capture_id=$1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	claim, err := store.ClaimLiveValidation(context.Background())
	if err != nil || claim.Capture.ID == ids[0] {
		t.Fatalf("waiting capture lost to recently served capture: %s %v", claim.Capture.ID, err)
	}
}

type deadlineLiveObjects struct {
	*liveWorkerObjects
	deadline time.Duration
}

func (o *deadlineLiveObjects) PublishLiveObject(ctx context.Context, from, to, etag string) (string, error) {
	deadline, _ := ctx.Deadline()
	o.mu.Lock()
	o.deadline = time.Until(deadline)
	o.mu.Unlock()
	return "", context.DeadlineExceeded
}
func TestPublicationBudgetLeavesRetryableClaim(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	probe, pack, media, declarations, _ := liveMovingMediaFixture(t, 300)
	db, store, objects, _ := liveWorkerMediaFixture(t, pack, media, declarations)
	if _, err := db.Exec(`UPDATE recording_captures SET segment_frames=300`); err != nil {
		t.Fatal(err)
	}
	objects.passThrough = true
	bounded := &deadlineLiveObjects{liveWorkerObjects: objects}
	probe.Objects = bounded
	ctx := context.Background()
	claim, err := store.ClaimLiveValidation(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err = runLiveClaim(ctx, store, bounded, probe, claim); err != nil {
		t.Fatal(err)
	}
	if bounded.deadline <= 0 || bounded.deadline > 20*time.Second {
		t.Fatalf("stable copy deadline: %v", bounded.deadline)
	}
	var retry bool
	if err = db.QueryRow(`SELECT published_sequence=-1 AND claim_id IS NULL AND attempts=1 AND next_attempt_at>now() FROM recording_live WHERE capture_id=$1`, claim.Capture.ID).Scan(&retry); err != nil || !retry {
		t.Fatalf("retry persisted: %v %v", retry, err)
	}
}

// Collect a bounded pair for fixtures that assert one round of media work.
func RunLiveValidation(ctx context.Context, store *postgres.RecordingCaptureStore, objects LiveObjects, probe PackageMediaProbe) (bool, error) {
	done := make(chan error, 2)
	count := 0
	var result error
	for count < cap(done) {
		work, err := ClaimLiveWork(ctx, store, objects, probe)
		if err != nil || work == nil {
			result = err
			break
		}
		count++
		go func() { done <- work() }()
	}
	for range count {
		result = errors.Join(result, <-done)
	}
	return count > 0, result
}

func TestLiveClaimAdmissionReturnsDuringRowLock(t *testing.T) {
	db, store, objects, _ := liveWorkerFixture(t)
	ctx, cancel := context.WithTimeout(context.Background(), 9*time.Second)
	defer cancel()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.Exec(`SELECT capture_id FROM recording_live FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	work, err := ClaimLiveWork(ctx, store, objects, PackageMediaProbe{})
	if work != nil || ctx.Err() != nil || err != nil {
		t.Fatalf("lock contention must defer admission without losing the worker: err=%v parent=%v", err, ctx.Err())
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	// Allow the provider read to finish with a transient error after admission.
	objects.release = make(chan struct{})
	close(objects.release)
	probe := PackageMediaProbe{Objects: objects, FFmpeg: "/usr/bin/false", FFprobe: "/usr/bin/false", ScratchRoot: t.TempDir()}
	work, err = ClaimLiveWork(ctx, store, objects, probe)
	if err != nil || work == nil {
		t.Fatalf("eligible work was lost after unlock: %v", err)
	}
	if err := work(); err != nil {
		t.Fatal(err)
	}
	var attempts int
	if err := db.QueryRow(`SELECT count(*) FROM recording_live WHERE attempts=1 AND claim_id IS NULL AND published_sequence=-1`).Scan(&attempts); err != nil || attempts != 1 {
		t.Fatalf("expected a released retryable claim without advancing the pointer: %d %v", attempts, err)
	}
}
