package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hhc/asset-api/internal/clamav"
	"hhc/asset-api/internal/dbphase"
	"hhc/asset-api/internal/jobidentity"
	"hhc/asset-api/internal/logging"
	"hhc/asset-api/internal/postgres"
	"hhc/asset-api/internal/scanqueue"
	azurestorage "hhc/asset-api/internal/storage/azure"
	"hhc/asset-api/internal/telemetry"

	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azqueue"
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
		slog.Error("asset scan worker failed")
		os.Exit(1)
	}
}

func run(ctx context.Context) (result error) {
	ctx, finishTelemetry := telemetry.StartWorker(ctx, "scan")
	defer func() { finishTelemetry(result) }()
	databaseURL, err := required("DATABASE_URL")
	if err != nil {
		return err
	}
	accountURL, err := required("ASSET_AZURE_ACCOUNT_URL")
	if err != nil {
		return err
	}
	queueURL, err := required("ASSET_SCAN_QUEUE_URL")
	if err != nil {
		return err
	}
	warmQueueURL, err := required("ASSET_SCAN_WARM_QUEUE_URL")
	if err != nil {
		return err
	}
	poisonURL, err := required("ASSET_SCAN_POISON_QUEUE_URL")
	if err != nil {
		return err
	}
	signatureContainer := value("CLAMAV_SIGNATURE_CONTAINER", "asset-signatures")
	timeout, err := positiveDuration("CLAMAV_SCAN_TIMEOUT", 10*time.Minute)
	if err != nil {
		return err
	}
	maxAge, err := positiveDuration("CLAMAV_SIGNATURE_MAX_AGE", 7*24*time.Hour)
	if err != nil {
		return err
	}
	maxSize, err := positiveInt64("ASSET_SCAN_MAX_FILE_SIZE_BYTES", 200<<20)
	if err != nil {
		return err
	}
	maxFileSize, err := positiveInt64("CLAMAV_MAX_FILE_SIZE_BYTES", 200<<20)
	if err != nil {
		return err
	}
	maxScanSize, err := positiveInt64("CLAMAV_MAX_SCAN_SIZE_BYTES", 1<<30)
	if err != nil {
		return err
	}
	maxFiles, err := positiveInt("CLAMAV_MAX_FILES", 10000)
	if err != nil {
		return err
	}
	maxRecursion, err := positiveInt("CLAMAV_MAX_RECURSION", 32)
	if err != nil {
		return err
	}
	maxAttempts, err := positiveInt("CLAMAV_MAX_RETRIES", 5)
	if err != nil {
		return err
	}
	idle, err := positiveDuration("ASSET_SCAN_IDLE_POLL", time.Second)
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
	// The persistent scan App uses the runtime login; only the scan Job uses asset_jobs.
	if err := jobidentity.CheckScan(ctx, db, os.Getenv("CONTAINER_APP_NAME"), os.Getenv("CONTAINER_APP_JOB_NAME")); err != nil {
		return err
	}

	signatures, err := clamav.NewAzureSignatures(accountURL, signatureContainer)
	if err != nil {
		return err
	}
	cache := clamav.NewSignatureCache(signatures)
	defer cache.Close()
	_, _, err = cache.Prepare(ctx, time.Now().UTC(), maxAge)
	if err != nil {
		return err
	}

	blobs, err := azurestorage.New(accountURL, value("ASSET_AZURE_CONTAINER", "assets"))
	if err != nil {
		return err
	}
	queue, err := scanqueue.NewAzureQueue(queueURL, poisonURL)
	if err != nil {
		return err
	}
	credential, err := azidentity.NewDefaultAzureCredential(nil)
	if err != nil {
		return err
	}
	warmQueue, err := azqueue.NewQueueClient(warmQueueURL, credential, nil)
	if err != nil {
		return err
	}
	prepareScanner := func(ctx context.Context) (scanqueue.FileScanner, string, error) {
		manifest, directory, err := cache.Prepare(ctx, time.Now().UTC(), maxAge)
		if err != nil {
			return nil, "", err
		}
		return clamav.NewLocalScanner(directory, timeout, maxFileSize, maxScanSize, maxFiles, maxRecursion), manifest.SignatureVersion, nil
	}
	job := scanqueue.NewScanJob(postgres.New(db), blobs, prepareScanner, queue, maxSize, maxAttempts, timeout)
	return runLoop(ctx, job.RunOnce, warmPulseConsumer(warmQueue), idle)
}

type scanOnce func(context.Context) (bool, error)

func warmPulseConsumer(queue *azqueue.QueueClient) scanOnce {
	return func(ctx context.Context) (bool, error) {
		visibility := int32(30)
		response, err := queue.DequeueMessage(ctx, &azqueue.DequeueMessageOptions{VisibilityTimeout: &visibility})
		if err != nil {
			return false, fmt.Errorf("dequeue warm pulse: %w", err)
		}
		if len(response.Messages) == 0 {
			return false, nil
		}
		message := response.Messages[0]
		if message.MessageID == nil || message.PopReceipt == nil {
			return false, fmt.Errorf("invalid warm pulse")
		}
		if _, err := queue.DeleteMessage(ctx, *message.MessageID, *message.PopReceipt, nil); err != nil {
			return false, fmt.Errorf("delete warm pulse: %w", err)
		}
		return true, nil
	}
}

func runLoop(ctx context.Context, run, consumeWarm scanOnce, idle time.Duration) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		processed, err := run(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		if processed {
			continue
		}
		_, err = consumeWarm(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		timer := time.NewTimer(idle)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}
			return nil
		case <-timer.C:
		}
	}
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
func positiveInt(key string, fallback int) (int, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return parsed, nil
}
func positiveInt64(key string, fallback int64) (int64, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := strconv.ParseInt(value, 10, 64)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return parsed, nil
}
func positiveDuration(key string, fallback time.Duration) (time.Duration, error) {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback, nil
	}
	parsed, err := time.ParseDuration(value)
	if err != nil || parsed <= 0 {
		return 0, fmt.Errorf("invalid %s", key)
	}
	return parsed, nil
}
