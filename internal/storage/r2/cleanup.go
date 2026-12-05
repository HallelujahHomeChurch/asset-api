package r2

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// NewPackageCleanup is a serial reconciler's invocation-local snapshot. A fresh
// invocation lists again so a late write cannot be hidden by an earlier sweep.
func (s *Store) NewPackageCleanup() func(context.Context, []string) error {
	snapshots := map[string]map[string]bool{}
	return func(ctx context.Context, keys []string) error {
		scope, _, err := packageDeleteBatch(keys)
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		// Share one final listing across an owner's many purged attempt receipts.
		prefix := strings.Join(strings.Split(scope, "/")[:4], "/") + "/"
		existing, ok := snapshots[prefix]
		if !ok {
			started := time.Now()
			existing = map[string]bool{}
			pager := s3.NewListObjectsV2Paginator(s.client, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1000)})
			pages := 0
			for pager.HasMorePages() {
				pages++
				if pages > 100 {
					return errors.New("recording cleanup listing exceeds page limit")
				}
				page, err := pager.NextPage(ctx)
				if err != nil {
					return errors.Join(errors.New("recording cleanup listing failed"), ctx.Err())
				}
				if len(page.Contents) > 1000 {
					return errors.New("recording cleanup listing exceeds page size")
				}
				for _, object := range page.Contents {
					key := aws.ToString(object.Key)
					if !strings.HasPrefix(key, prefix) {
						return errors.New("recording cleanup listing escaped scope")
					}
					existing[key] = true
				}
			}
			snapshots[prefix] = existing
			slog.Info("recording_cleanup_inventory", "objects", len(existing), "pages", pages, "elapsed_ms", time.Since(started).Milliseconds())
		}
		var present []string
		for _, key := range keys {
			if existing[key] {
				present = append(present, key)
			}
		}
		if len(present) == 0 {
			return nil
		}
		// The caller's declared scope still owns deletion; listing never grants it.
		if err := s.DeletePackageObjects(ctx, present); err != nil {
			return err
		}
		for _, key := range present {
			delete(existing, key)
		}
		return nil
	}
}

func validRecordingScope(id string) bool {
	return packageStagingKey.MatchString("recordings/packages/"+id+"/staging/master.m3u8") && id != "defaults" && !strings.HasPrefix(id, "broadcast-")
}

// Live attempts write only to the package and capture namespaces. Covers and
// source originals have separate owners and receipts.
func (s *Store) LiveAttemptStorageEmpty(ctx context.Context, id string) (bool, error) {
	if !validRecordingScope(id) {
		return false, errors.New("invalid live verification scope")
	}
	return s.recordingPrefixesEmpty(ctx, []string{"recordings/packages/" + id + "/", "recordings/captures/" + id + "/"})
}

// Read-only proof after all durable deletion receipts. Unknown objects prevent
// confirmation without expanding the worker's deletion authority.
func (s *Store) RecordingStorageEmpty(ctx context.Context, pkg, recording string, capture bool) (bool, error) {
	if !validRecordingScope(pkg) || !validRecordingScope(recording) {
		return false, errors.New("invalid recording verification scope")
	}
	prefixes := []string{"recordings/packages/" + pkg + "/", "recordings/covers/" + recording + "/"}
	if capture {
		prefixes = append(prefixes, "recordings/captures/"+pkg+"/")
		if pkg != recording {
			prefixes = append(prefixes, "recordings/covers/"+pkg+"/")
		}
	}
	return s.recordingPrefixesEmpty(ctx, prefixes)
}

func (s *Store) recordingPrefixesEmpty(ctx context.Context, prefixes []string) (bool, error) {
	for _, prefix := range prefixes {
		page, err := s.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: aws.String(s.bucket), Prefix: aws.String(prefix), MaxKeys: aws.Int32(1)})
		if err != nil {
			return false, errors.New("recording storage verification listing failed")
		}
		if page.IsTruncated == nil || page.KeyCount == nil || aws.ToString(page.Prefix) != prefix {
			return false, errors.New("recording storage verification listing incomplete")
		}
		if len(page.Contents) > 0 || aws.ToBool(page.IsTruncated) || aws.ToInt32(page.KeyCount) != 0 || len(page.CommonPrefixes) > 0 || aws.ToString(page.NextContinuationToken) != "" {
			return false, nil
		}
	}
	return true, nil
}
