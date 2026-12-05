package postgres

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestLiveCoverCleanupServesTerminalOwnerAndOldestSweep(t *testing.T) {
	ctx := context.Background()
	db := integrationDB(t)
	pkg := testRecordingPackage(t, "replay", "actor", "replay-recording")
	if err := NewRecordingPackageStore(db).Create(ctx, pkg); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_packages SET state='expired',ready_at=now()-interval '30 days',completed_at=now()-interval '30 days' WHERE id=$1`, pkg.ID); err != nil {
		t.Fatal(err)
	}
	// More than a full batch of older, unreferenced default covers has never been cleaned.
	if _, err := db.Exec(`INSERT INTO recording_live_covers
		(id,scope,actor_id,idempotency_key,kind,state,created_at,cleanup_after)
		SELECT 'default-'||i,'defaults','actor',i::text,'custom','expired',now()-interval '3 days',now()-interval '2 days'
		FROM generate_series(1,25) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO recording_live_covers
		(id,scope,recording_id,actor_id,idempotency_key,kind,state,created_at,cleanup_after,media_cleaned_at) VALUES
		('repeat','defaults','','actor','repeat','custom','expired',now()-interval '4 days',now()-interval '3 days',now()-interval '4 days'),
		('target',$1,$2,'actor','target','custom','ready',now(),now(),NULL)`, pkg.ID, pkg.RecordingID); err != nil {
		t.Fatal(err)
	}
	s := NewRecordingLiveCoverStore(db)
	target := "recordings/covers/replay/target/input"
	repeat := "recordings/covers/defaults/repeat/input"
	var removed []string
	providerErr := errors.New("provider unavailable")
	err := s.Reconcile(ctx, func(_ context.Context, keys []string) error {
		removed = append(removed, keys...)
		if slices.Contains(keys, target) {
			return providerErr
		}
		return nil
	})
	if !errors.Is(err, providerErr) || len(removed) != 20 || !slices.Contains(removed, repeat) {
		t.Fatalf("cleanup did not attempt terminal owner and oldest late sweep within batch: %v, %v", removed, err)
	}
	var retry bool
	if err := db.QueryRow(`SELECT state='expired' AND media_cleaned_at IS NULL AND cleanup_after BETWEEN now() AND now()+interval '5 minutes' FROM recording_live_covers WHERE id='target'`).Scan(&retry); err != nil || !retry {
		t.Fatalf("provider failure lost retry fence: %v, %v", retry, err)
	}
	if _, err := db.Exec(`UPDATE recording_live_covers SET cleanup_after=now() WHERE id='target'`); err != nil {
		t.Fatal(err)
	}
	if err := s.Reconcile(ctx, func(_ context.Context, keys []string) error {
		if slices.Contains(keys, target) {
			// Another worker has reclaimed this retry while the provider was busy.
			_, err := db.Exec(`UPDATE recording_live_covers SET cleanup_after=now() WHERE id='target'`)
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var stale bool
	if err := db.QueryRow(`SELECT media_cleaned_at IS NULL AND cleanup_after<=now() FROM recording_live_covers WHERE id='target'`).Scan(&stale); err != nil || !stale {
		t.Fatalf("stale worker overwrote the newer cursor: %v, %v", stale, err)
	}
	if err := s.Reconcile(ctx, func(context.Context, []string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var daily bool
	if err := db.QueryRow(`SELECT media_cleaned_at IS NOT NULL AND cleanup_after>now()+interval '23 hours' FROM recording_live_covers WHERE id='target'`).Scan(&daily); err != nil || !daily {
		t.Fatalf("successful retry missing daily sweep: %v, %v", daily, err)
	}
}

func TestVODCoverCleanupServesTerminalOwnerBeforeActiveCovers(t *testing.T) {
	ctx := context.Background()
	db := integrationDB(t)
	for _, id := range []string{"active", "replay"} {
		p := testRecordingPackage(t, id, id, id)
		if err := NewRecordingPackageStore(db).Create(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`UPDATE recording_packages SET state='ready',completed_at=now(),ready_at=now(),final_prefix='recordings/packages/'||id||'/final/one/',media_expires_at=now()+interval '30 days'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE recording_packages SET state='expired' WHERE id='replay'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO recording_covers(id,package_id,recording_id,actor_id,idempotency_key,kind,state,expires_at,cleanup_after)
		SELECT 'active-'||i,'active','active','actor',i::text,'custom','uploading',now()+interval '1 day',now()-interval '2 days' FROM generate_series(1,25) i`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO recording_covers(id,package_id,recording_id,actor_id,idempotency_key,kind,state,expires_at,cleanup_after) VALUES
		('terminal','replay','replay','actor','terminal','custom','ready',now()+interval '1 day',now()),
		('idle','active','active','actor','idle','auto','ready',now()+interval '30 days',now()-interval '3 days')`); err != nil {
		t.Fatal(err)
	}
	if err := NewRecordingCoverStore(db).Reconcile(ctx, func(context.Context, []string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	var terminal, idle bool
	if err := db.QueryRow(`SELECT state='expired' AND media_cleaned_at IS NOT NULL FROM recording_covers WHERE id='terminal'`).Scan(&terminal); err != nil || !terminal {
		t.Fatalf("terminal cover still awaiting first sweep: %v, %v", terminal, err)
	}
	if err := db.QueryRow(`SELECT state='ready' AND media_cleaned_at IS NULL AND cleanup_after>now()+interval '23 hours' FROM recording_covers WHERE id='idle'`).Scan(&idle); err != nil || !idle {
		t.Fatalf("idle ready cover did not move to daily sweep: %v, %v", idle, err)
	}
}
