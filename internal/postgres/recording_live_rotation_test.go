package postgres

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/migrations"
)

func TestLiveAttemptSweepRevisitsEveryPurgedAttempt(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	id := strings.Repeat("d", 32)
	now := time.Now()
	_, err := store.CreateCapture(ctx, assets.RecordingCapture{ID: id, ActorID: "actor", RecordingID: "recording", CreateKey: "rotation", State: "uploading", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Receipts: map[string]assets.RecordingCaptureStoredReceipt{}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`UPDATE recording_captures SET state='failed',created_at=now()-interval '10 days',expires_at=now()-interval '9 days',terminal_at=now()-interval '8 days' WHERE id=$1`, id); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(`INSERT INTO recording_live_attempts(claim_id,capture_id,sequence,created_at,purged) SELECT lpad(n::text,32,'0'),$1,n,now(),true FROM generate_series(1,211) n`, id); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for range 3 {
		err = store.cleanupLive(ctx, id, nil, func(_ context.Context, keys []string) error {
			for _, key := range keys {
				if strings.HasPrefix(key, "recordings/packages/") {
					seen[strings.Split(key, "/")[4]] = true
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(seen) != 211 {
		t.Fatalf("only %d/211 purged claims received another sweep; late objects off page one survive", len(seen))
	}
	if !seen[fmt.Sprintf("%032d", 211)] {
		t.Fatal("missing final claim")
	}
}

func TestExpiredLiveAttemptsBulkReceiptRequiresFreshProviderProof(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	id := sealedLiveCapture(t, store, 1)
	exec := func(q string) {
		t.Helper()
		handoffExec(t, db, q, id)
	}
	exec(`UPDATE recording_packages SET state='expired',ready_at=now()-interval '40 days',media_expires_at=now()-interval '10 days' WHERE id=$1`)
	exec(`UPDATE recording_captures SET state='expired',created_at=now()-interval '12 days',expires_at=now()-interval '11 days',terminal_at=now()-interval '10 days' WHERE id=$1`)
	exec(`INSERT INTO recording_broadcast_ranges(capture_id,recording_id,epoch,range_revision,start_sequence,end_sequence_exclusive,revoked,member_state) SELECT id,recording_id,1,1,0,1,false,'vod' FROM recording_captures WHERE id=$1`)
	exec(`INSERT INTO recording_live_attempts(claim_id,capture_id,sequence) SELECT lpad(n::text,32,'0'),$1,n FROM generate_series(1,1222) n`)
	check := func(expected int, done bool) {
		t.Helper()
		var count int
		var receipt bool
		if err := db.QueryRow(`SELECT (SELECT count(*) FROM recording_live_attempts WHERE capture_id=$1 AND purged AND final_media_cleaned),media_cleaned_at IS NOT NULL FROM recording_live WHERE capture_id=$1`, id).Scan(&count, &receipt); err != nil || count != expected || receipt != done {
			t.Fatalf("receipts=%d done=%t err=%v", count, receipt, err)
		}
	}
	var broadcastDeleted bool
	remove := func(_ context.Context, keys []string) error {
		for _, key := range keys {
			if key == "recordings/captures/"+id+"/final/broadcast.json" {
				broadcastDeleted = true
			}
		}
		return nil
	}
	err := store.cleanupLive(ctx, id, func(context.Context, string) (bool, error) { return false, fmt.Errorf("provider failure") }, remove)
	if err == nil || !broadcastDeleted {
		t.Fatal("expected provider failure after canonical cleanup", err)
	}
	check(0, false)
	sweep := func(proof func(context.Context, string) (bool, error)) {
		t.Helper()
		if err := store.cleanupLive(ctx, id, proof, remove); err != nil {
			t.Fatal(err)
		}
	}
	sweep(func(context.Context, string) (bool, error) { return false, nil })
	check(100, false)
	// Eligibility must still hold when remote verification finishes.
	sweep(func(context.Context, string) (bool, error) {
		exec(`UPDATE recording_live SET read_grant_until=now()+interval '1 hour' WHERE capture_id=$1`)
		return true, nil
	})
	check(100, false)
	exec(`UPDATE recording_live SET read_grant_until=now()-interval '1 hour' WHERE capture_id=$1`)
	proof := func(_ context.Context, owner string) (bool, error) {
		if owner != id {
			t.Fatal(owner)
		}
		return true, nil
	}
	sweep(proof)
	check(1100, false)
	sweep(proof)
	check(1222, true)

	// Once all receipts exist, revisit old attempts to remove late objects
	// without listing the two owner namespaces again.
	noProof := func(context.Context, string) (bool, error) {
		t.Fatal("unexpected fresh owner listing for daily sweep or small tail")
		return false, nil
	}
	lateKey := fmt.Sprintf("recordings/packages/%s/final/%032d/480p/init.mp4", id, 1)
	exec(`UPDATE recording_live_attempts SET last_swept_at=NULL WHERE capture_id=$1 AND sequence=1`)
	lateFound := false
	if err := store.cleanupLive(ctx, id, noProof, func(_ context.Context, keys []string) error {
		for _, key := range keys {
			if key == lateKey {
				lateFound = true
			}
		}
		return nil
	}); err != nil || !lateFound {
		t.Fatal("daily cleanup missed a late write", err)
	}
	exec(`UPDATE recording_live_attempts SET purged=false,final_media_cleaned=false WHERE capture_id=$1 AND sequence=2`)
	sweep(noProof)
	check(1222, true)
}

func TestReconcileLiveContinuesAfterOwnerReadbackFailure(t *testing.T) {
	ctx := context.Background()
	db := isolatedIntegrationDB(t)
	if err := migrations.Run(ctx, db); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingCaptureStore(db)
	var ids []string
	for i := 1; i <= 3; i++ {
		id := sealedLiveCapture(t, store, i)
		ids = append(ids, id)
		handoffExec(t, db, `UPDATE recording_packages SET state='expired',media_expires_at=now()-interval '10 days' WHERE id=$1`, id)
		handoffExec(t, db, `UPDATE recording_captures SET state='expired',created_at=now()-interval '12 days',expires_at=now()-interval '11 days',terminal_at=now()-interval '10 days' WHERE id=$1`, id)
		handoffExec(t, db, `INSERT INTO recording_live_attempts(claim_id,capture_id,sequence) SELECT md5($1||n::text),$1,n FROM generate_series(1,100) n`, id)
		handoffExec(t, db, `UPDATE recording_live SET cleanup_after=now()-interval '1 day'+$2::int*interval '1 hour' WHERE capture_id=$1`, id, i)
	}
	first, second := errors.New("first listing failed"), errors.New("second listing failed")
	var readbacks []string
	err := store.ReconcileLive(ctx, func(_ context.Context, id string) (bool, error) {
		readbacks = append(readbacks, id)
		switch id {
		case ids[0]:
			return false, first
		case ids[1]:
			return false, second
		default:
			return true, nil
		}
	}, func(context.Context, []string) error { return nil })
	if !errors.Is(err, first) || !errors.Is(err, second) || !slices.Equal(readbacks, ids) {
		t.Fatalf("readbacks=%v err=%v", readbacks, err)
	}
	for i, id := range ids {
		var clean bool
		var confirmed int
		if err := db.QueryRowContext(ctx, `SELECT media_cleaned_at IS NOT NULL,(SELECT count(*) FROM recording_live_attempts WHERE capture_id=$1 AND (purged OR final_media_cleaned)) FROM recording_live WHERE capture_id=$1`, id).Scan(&clean, &confirmed); err != nil {
			t.Fatal(err)
		}
		if i < 2 && (clean || confirmed != 0) || i == 2 && (!clean || confirmed != 100) {
			t.Fatalf("owner %d clean=%t confirmed=%d", i, clean, confirmed)
		}
	}
}
