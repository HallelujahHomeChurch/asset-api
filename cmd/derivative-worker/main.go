package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"hhc/asset-api/internal/dbphase"
	"hhc/asset-api/internal/derivativequeue"
	"hhc/asset-api/internal/derivatives"
	"hhc/asset-api/internal/jobidentity"
	"hhc/asset-api/internal/logging"
	"hhc/asset-api/internal/postgres"
	azurestorage "hhc/asset-api/internal/storage/azure"
	"hhc/asset-api/internal/telemetry"

	_ "github.com/jackc/pgx/v5/stdlib"
)

func main() {
	if err := logging.Init(); err != nil {
		slog.Error("invalid logging configuration", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		slog.Error("asset derivative worker failed")
		os.Exit(1)
	}
}

func run(ctx context.Context) (result error) {
	ctx, finishTelemetry := telemetry.StartWorker(ctx, "derivative")
	defer func() { finishTelemetry(result) }()
	databaseURL, err := required("DATABASE_URL")
	if err != nil {
		return err
	}
	accountURL, err := required("ASSET_AZURE_ACCOUNT_URL")
	if err != nil {
		return err
	}
	queueURL, err := required("ASSET_DERIVATIVE_QUEUE_URL")
	if err != nil {
		return err
	}
	poisonURL, err := required("ASSET_DERIVATIVE_POISON_QUEUE_URL")
	if err != nil {
		return err
	}
	db, err := dbphase.OpenURL(databaseURL, telemetry.RecordDatabaseOutcome)
	if err != nil {
		return err
	}
	defer db.Close()
	stopPoolStats := dbphase.StartPoolStats(ctx, db.Stats)
	defer stopPoolStats()
	db.SetMaxOpenConns(2)
	db.SetMaxIdleConns(1)
	if err := jobidentity.Check(ctx, db, "asset_jobs", 26); err != nil {
		return err
	}
	blobs, err := azurestorage.New(accountURL, value("ASSET_AZURE_CONTAINER", "assets"))
	if err != nil {
		return err
	}
	queue, err := derivativequeue.NewAzureQueue(queueURL, poisonURL)
	if err != nil {
		return err
	}
	store := postgres.New(db)
	job := derivativequeue.NewJob(derivatives.NewWorker(store, blobs), store, queue)
	processed, err := job.RunOnce(ctx)
	if err == nil {
		slog.Info("asset derivative worker finished", "processed", processed)
	}
	return err
}

func required(key string) (string, error) {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value, nil
	}
	return "", fmt.Errorf("%s is required", key)
}

func value(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
