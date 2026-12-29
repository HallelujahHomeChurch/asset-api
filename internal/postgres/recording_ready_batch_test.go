package postgres

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
)

func TestReadyBatchParity(t *testing.T) {
	ctx := t.Context()
	db := integrationDB(t)
	seedHistoricalAudio(t, db, "batch-", 4)
	for _, stmt := range []string{
		`INSERT INTO recording_audio(package_id,version,source_prefix,source_digest,state,attempts) SELECT id,'aac-hls-v1',final_prefix,inventory->>'inventoryDigest','ready',1 FROM recording_packages WHERE id='batch-1'`,
		`INSERT INTO recording_retention_overrides(recording_id,permanent,version) VALUES('batch-2',true,1)`,
		`UPDATE recording_packages SET media_expires_at=recording_unbounded_deadline() WHERE id='batch-2'`,
		`UPDATE recording_packages SET media_expires_at=clock_timestamp()-interval '1 second' WHERE id='batch-3'`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := NewRecordingDeletionStore(db).DeleteRecording(ctx, "batch-4"); err != nil {
		t.Fatal(err)
	}
	store := NewRecordingPackageStore(db)
	service := assets.NewRecordingPackageService(store, nil, time.Now)
	ids := []string{"batch-4", "batch-2", "missing", "batch-1", "batch-3"}
	bindings := make([]assets.RecordingLifecycleBinding, len(ids))
	for i, id := range ids {
		bindings[i] = assets.RecordingLifecycleBinding{PackageID: id, RecordingID: id}
	}
	got, err := service.GetReadyBatch(ctx, bindings)
	if err != nil || len(got) != len(ids) {
		t.Fatalf("items=%d err=%v", len(got), err)
	}
	for i, want := range []error{assets.ErrForbidden, nil, assets.ErrNotFound, nil, assets.ErrForbidden} {
		p, err := service.GetReady(ctx, ids[i], ids[i])
		if !errors.Is(err, want) || !errors.Is(got[i].Err, want) {
			t.Fatalf("%s: single=%v batch=%v", ids[i], err, got[i].Err)
		}
		p.Inventory = assets.RecordingPackageInventory{Renditions: p.Inventory.Renditions}
		if !reflect.DeepEqual(got[i].Package, p) {
			t.Fatalf("%s: batch projection differs from single result", ids[i])
		}
	}
	if _, err := store.GetReadyBatch(ctx, make([]string, 101)); !errors.Is(err, assets.ErrInvalidInput) {
		t.Fatalf("oversize batch: %v", err)
	}
	if _, err := db.Exec(`UPDATE recording_packages SET inventory=jsonb_set(inventory,'{renditions}','{}') WHERE id='batch-1'`); err != nil {
		t.Fatal(err)
	}
	if items, err := service.GetReadyBatch(ctx, bindings); err == nil || items != nil {
		t.Fatal("malformed row was ignored or a partial batch was returned")
	}
}
