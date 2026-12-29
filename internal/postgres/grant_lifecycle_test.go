package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"hhc/asset-api/internal/assets"
)

func TestCreateGrantWaitsForAssetLifecycle(t *testing.T) {
	db := integrationDB(t)
	service := assets.NewService(New(db), nil, "", time.Now)
	for _, state := range []string{"deleted", "purged", "rolled-back"} {
		t.Run(state, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			insertAsset(t, db, state, assets.UploadCompleted, assets.ScanClean, assets.ProcessingNotRequired, time.Now(), time.Time{})
			tx, err := db.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// Hold the row as deletion does. The service's initial read still sees a live asset.
			if _, err := tx.ExecContext(ctx, "SELECT id FROM assets WHERE id=$1 FOR UPDATE", state); err != nil {
				t.Fatal(err)
			}
			input := assets.CreateGrantInput{SubjectType: assets.SubjectService, SubjectID: "consumer", Permission: assets.PermissionRead, IdempotencyKey: state}
			done := make(chan error, 1)
			go func() { _, err := service.CreateGrant(ctx, state, input); done <- err }()
			waitForCompletionLock(t, ctx, db, "%INSERT INTO asset_grants%", done)
			if _, err := tx.ExecContext(ctx, `UPDATE assets SET deleted_at=CASE WHEN $1<>'purged' THEN now() END, purged_at=CASE WHEN $1='purged' THEN now() END WHERE id=$1`, state); err != nil {
				t.Fatal(err)
			}
			if state == "rolled-back" {
				if err := tx.Rollback(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; err != nil {
					t.Fatal(err)
				}
				if _, err := service.CreateGrant(ctx, state, input); err != nil {
					t.Fatal(err)
				}
				input.SubjectID = "different"
				if _, err := service.CreateGrant(ctx, state, input); !errors.Is(err, assets.ErrConflict) {
					t.Fatalf("changed request: %v", err)
				}
			} else {
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
				if err := <-done; !errors.Is(err, assets.ErrNotFound) {
					t.Fatalf("grant after %s: %v", state, err)
				}
			}
			var n int
			if err := db.QueryRowContext(ctx, "SELECT count(*) FROM asset_grants WHERE asset_id=$1", state).Scan(&n); err != nil {
				t.Fatal(err)
			}
			if state == "rolled-back" && n != 1 || state != "rolled-back" && n != 0 {
				t.Fatalf("unexpected grant count: %d", n)
			}
		})
	}
}
