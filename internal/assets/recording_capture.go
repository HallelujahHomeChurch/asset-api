package assets

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"hhc/asset-api/internal/telemetry"
)

var (
	ErrCaptureMissingObjects = errors.New("capture_missing_objects")
	ErrCaptureExpired        = errors.New("capture_expired")
	captureUUID              = regexp.MustCompile(`^[a-fA-F0-9]{8}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{4}-[a-fA-F0-9]{12}$`)
	captureOperationKey      = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)
	captureObjectPath        = regexp.MustCompile(`^(master\.m3u8|(480p|720p|1080p)/(index\.m3u8|init\.mp4|seg-[0-9]{6}\.m4s))$`)
)

type RecordingCaptureObject struct {
	RecordingPackageObject
	State string `json:"state"`
}
type RecordingCaptureReceipt struct {
	OperationKey string    `json:"operationKey"`
	Operation    string    `json:"operation"`
	AcceptedAt   time.Time `json:"acceptedAt"`
	CaptureID    string    `json:"captureId"`
}
type RecordingCaptureStoredReceipt struct {
	Digest  string
	Receipt RecordingCaptureReceipt
}

// Receipts and declarations are persisted together. Queued is upload evidence,
// never immutable hash/media validation or an authorization to play.
type RecordingCapture struct {
	Recovery                                   RecordingCaptureRecovery
	LastMediaConfirmedAt                       *time.Time
	IdleEndSequenceExclusive                   *int
	SegmentFrames                              int
	ID, ActorID, RecordingID, CreateKey, State string
	CreatedAt, ExpiresAt                       time.Time
	DeclaredBytes                              int64
	DeclaredObjects                            int
	Objects                                    []RecordingCaptureObject
	Receipts                                   map[string]RecordingCaptureStoredReceipt
	PackageID                                  *string
	TerminalAt                                 *time.Time
	TerminalReason                             *string
	Progress                                   RecordingLiveProgress
	BroadcastEpoch                             int64
	ReadGrantUntil                             *time.Time
	Inventory                                  *RecordingPackageInventory
}
type RecordingLiveProgress struct {
	Revision        int64      `json:"revision"`
	FirstSequence   int        `json:"firstSequence"`
	LastSequence    int        `json:"lastSequence"`
	MediaEndSeconds float64    `json:"mediaEndSeconds"`
	LastAdvancedAt  *time.Time `json:"lastAdvancedAt"`
	EndedAt         *time.Time `json:"endedAt"`
	Ended           bool       `json:"ended"`
}
type RecordingCaptureStatus struct {
	ID              string                   `json:"captureId"`
	RecordingID     string                   `json:"recordingId"`
	State           string                   `json:"state"`
	CreatedAt       time.Time                `json:"createdAt"`
	ExpiresAt       time.Time                `json:"expiresAt"`
	DeclaredBytes   int64                    `json:"declaredBytes"`
	DeclaredObjects int                      `json:"declaredObjects"`
	Objects         []RecordingCaptureObject `json:"objects"`
	NextCursor      string                   `json:"nextCursor"`
	PackageID       *string                  `json:"packageId"`
	TerminalAt      *time.Time               `json:"terminalAt"`
	TerminalReason  *string                  `json:"terminalReason"`
	Progress        RecordingLiveProgress    `json:"progress"`
}
type RecordingCaptureResult struct {
	Capture RecordingCaptureStatus  `json:"capture"`
	Receipt RecordingCaptureReceipt `json:"receipt"`
}
type RecordingCaptureRepository interface {
	CreateCapture(context.Context, RecordingCapture) (RecordingCapture, error)
	GetCapture(context.Context, string) (RecordingCapture, error)
	// Callback and declarations/receipt/package insertion commit atomically.
	UpdateCapture(context.Context, string, func(*RecordingCapture) error) (RecordingCapture, error)
	// Grant authority reads share the transaction and connection holding the lease.
	// Grant callbacks read authority and may only extend ReadGrantUntil.
	WithCaptureGrant(context.Context, string, func(*RecordingCapture, RecordingBroadcastReader) error) (RecordingCapture, error)
}
type RecordingCaptureService struct {
	repository RecordingCaptureRepository
	objects    RecordingPackageObjectStore
	now        func() time.Time
}

func NewRecordingCaptureService(repository RecordingCaptureRepository, objects RecordingPackageObjectStore, now func() time.Time) *RecordingCaptureService {
	return &RecordingCaptureService{repository, objects, now}
}
func captureStatus(c RecordingCapture, cursor string, limit int) (RecordingCaptureStatus, error) {
	objects := slices.Clone(c.Objects)
	slices.SortFunc(objects, func(a, b RecordingCaptureObject) int { return strings.Compare(a.Path, b.Path) })
	start := 0
	if cursor != "" {
		i := slices.IndexFunc(objects, func(o RecordingCaptureObject) bool { return o.Path == cursor })
		if i < 0 {
			return RecordingCaptureStatus{}, ErrInvalidInput
		}
		start = i + 1
	}
	end := min(start+limit, len(objects))
	page := RecordingCaptureStatus{ID: c.ID, RecordingID: c.RecordingID, State: c.State, CreatedAt: c.CreatedAt, ExpiresAt: c.ExpiresAt, DeclaredBytes: c.DeclaredBytes, DeclaredObjects: c.DeclaredObjects, Objects: append([]RecordingCaptureObject{}, objects[start:end]...), PackageID: c.PackageID, TerminalAt: c.TerminalAt, TerminalReason: c.TerminalReason, Progress: c.Progress}
	if end < len(objects) {
		page.NextCursor = objects[end-1].Path
	}
	return page, nil
}
func captureOwner(c RecordingCapture, actor string) error {
	if actor == "" || c.ActorID != actor {
		return ErrForbidden
	}
	return nil
}
func (s *RecordingCaptureService) Create(ctx context.Context, recording, actor, key string) (RecordingCaptureResult, error) {
	return s.create(ctx, recording, actor, key, 0, 900, "")
}
func (s *RecordingCaptureService) CreateBroadcast(ctx context.Context, recording, actor, key string, epoch int64, profile ...int) (RecordingCaptureResult, error) {
	frames := 900
	if len(profile) > 0 && profile[0] != 0 {
		frames = profile[0]
	}
	return s.CreateBroadcastWithRecovery(ctx, recording, actor, key, epoch, frames, "")
}
func (s *RecordingCaptureService) CreateBroadcastWithRecovery(ctx context.Context, recording, actor, key string, epoch int64, frames int, recoveryVersion string) (RecordingCaptureResult, error) {
	if recoveryVersion != "" && recoveryVersion != RecordingRecoveryVersion {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	if frames == 0 {
		frames = 900
	}
	if frames != 300 && frames != 900 {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	if epoch < 1 || epoch > BroadcastMaxRevision {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	return s.create(ctx, recording, actor, key, epoch, frames, recoveryVersion)
}
func (s *RecordingCaptureService) create(ctx context.Context, recording, actor, key string, epoch int64, frames int, recoveryVersion string) (RecordingCaptureResult, error) {
	if !captureUUID.MatchString(recording) || !captureUUID.MatchString(actor) || !captureOperationKey.MatchString(key) {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	c := RecordingCapture{SegmentFrames: frames, BroadcastEpoch: epoch, ID: newID(), RecordingID: recording, ActorID: actor, CreateKey: key, State: "uploading", Progress: RecordingLiveProgress{LastSequence: -1}, CreatedAt: now, ExpiresAt: now.Add(RecordingUploadTTL), Receipts: map[string]RecordingCaptureStoredReceipt{}}
	c.Recovery.Version = recoveryVersion
	digest := captureDigest([]string{recording, actor})
	if epoch > 0 {
		digest = captureDigest([]any{recording, actor, epoch})
	}
	if frames == 300 {
		digest = captureDigest([]any{recording, actor, epoch, frames})
	}
	if recoveryVersion != "" {
		digest = captureDigest([]any{recording, actor, epoch, frames, recoveryVersion})
	}
	c.Receipts[key] = RecordingCaptureStoredReceipt{digest, RecordingCaptureReceipt{key, "create", now, c.ID}}
	got, err := s.repository.CreateCapture(ctx, c)
	if err != nil {
		return RecordingCaptureResult{}, err
	}
	if got.ActorID != actor || got.RecordingID != recording || got.Receipts[key].Digest != digest {
		return RecordingCaptureResult{}, ErrConflict
	}
	page, _ := captureStatus(got, "", 100)
	return RecordingCaptureResult{page, got.Receipts[key].Receipt}, nil
}
func captureDigest(value any) string {
	data, _ := json.Marshal(value)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
func (s *RecordingCaptureService) Get(ctx context.Context, id, actor, cursor string, limit int) (RecordingCaptureStatus, error) {
	if limit < 1 || limit > 1000 {
		return RecordingCaptureStatus{}, ErrInvalidInput
	}
	c, err := s.observeCapture(ctx, id, cursor, limit)
	if err != nil {
		return RecordingCaptureStatus{}, err
	}
	if err = captureOwner(c, actor); err != nil {
		return RecordingCaptureStatus{}, err
	}
	if c.State == "uploading" && !s.now().Before(c.ExpiresAt) {
		c.State = "expired"
		at := c.ExpiresAt
		c.TerminalAt = &at
		reason := "capture_expired"
		c.TerminalReason = &reason
	}
	return captureStatus(c, cursor, limit)
}

func (s *RecordingCaptureService) observeCapture(ctx context.Context, id, cursor string, limit int) (RecordingCapture, error) {
	if observer, ok := s.repository.(interface {
		ObserveCapture(context.Context, string, string, int) (RecordingCapture, error)
	}); ok {
		return observer.ObserveCapture(ctx, id, cursor, limit)
	}
	return s.repository.GetCapture(ctx, id)
}
func (s *RecordingCaptureService) mutate(ctx context.Context, id, actor, key, operation string, input any, fn func(*RecordingCapture) error) (RecordingCaptureResult, error) {
	if !captureOperationKey.MatchString(key) {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	digest := captureDigest(input)
	c, err := s.repository.UpdateCapture(ctx, id, func(c *RecordingCapture) error {
		if err := captureOwner(*c, actor); err != nil {
			return err
		}
		if old, ok := c.Receipts[key]; ok {
			if old.Digest != digest || old.Receipt.Operation != operation {
				return ErrConflict
			}
			return nil
		}
		if c.State == "expired" {
			return ErrCaptureExpired
		}
		if c.State != "uploading" && !(operation == "abort" && (c.State == "freezing" || c.State == "validating")) {
			return ErrConflict
		}
		if !s.now().Before(c.ExpiresAt) {
			return ErrCaptureExpired
		}
		receiptLimit := 2*RecordingPackageMaxObjects + 2 // create, per-object declare/confirm, seal
		if operation == "abort" {
			receiptLimit++ // Keep one bounded emergency control receipt after a full seal.
		}
		if len(c.Receipts) >= receiptLimit {
			return ErrConflict
		}
		if err := fn(c); err != nil {
			return err
		}
		c.Receipts[key] = RecordingCaptureStoredReceipt{digest, RecordingCaptureReceipt{key, operation, s.now().UTC().Truncate(time.Microsecond), c.ID}}
		return nil
	})
	if err != nil {
		return RecordingCaptureResult{}, err
	}
	page, _ := captureStatus(c, "", 100)
	return RecordingCaptureResult{page, c.Receipts[key].Receipt}, nil
}
func validCaptureObject(o RecordingPackageObject) bool {
	hash, err := hex.DecodeString(o.SHA256)
	return captureObjectPath.MatchString(o.Path) && o.SizeBytes > 0 && o.SizeBytes <= RecordingObjectMaxBytes && (!strings.HasSuffix(o.Path, ".m3u8") || o.SizeBytes <= RecordingPlaylistMaxBytes) && err == nil && len(hash) == 32 && strings.ToLower(o.SHA256) == o.SHA256
}
func (s *RecordingCaptureService) Declare(ctx context.Context, id, actor, key string, objects []RecordingPackageObject) (RecordingCaptureResult, error) {
	if len(objects) < 1 || len(objects) > 100 {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	objects = slices.Clone(objects)
	slices.SortFunc(objects, func(a, b RecordingPackageObject) int { return strings.Compare(a.Path, b.Path) })
	for i, o := range objects {
		if !validCaptureObject(o) || (i > 0 && objects[i-1].Path == o.Path) {
			return RecordingCaptureResult{}, ErrInvalidInput
		}
	}
	return s.mutate(ctx, id, actor, key, "declare", objects, func(c *RecordingCapture) error {
		existing := map[string]RecordingPackageObject{}
		for _, o := range c.Objects {
			existing[o.Path] = o.RecordingPackageObject
		}
		for _, o := range objects {
			if old, ok := existing[o.Path]; ok {
				if old != o {
					return ErrConflict
				}
				continue
			}
			if c.DeclaredObjects >= RecordingPackageMaxObjects || o.SizeBytes > RecordingPackageMaxBytes-c.DeclaredBytes {
				return ErrRecordingPackageTooLarge
			}
			c.Objects = append(c.Objects, RecordingCaptureObject{o, "declared"})
			c.DeclaredObjects++
			c.DeclaredBytes += o.SizeBytes
		}
		return nil
	})
}
func capturePaths(c RecordingCapture, paths []string) ([]int, error) {
	if len(paths) < 1 || len(paths) > 100 {
		return nil, ErrInvalidInput
	}
	index := map[string]int{}
	for i, o := range c.Objects {
		index[o.Path] = i
	}
	seen := map[string]bool{}
	indices := []int{}
	for _, p := range paths {
		i, ok := index[p]
		if !ok || seen[p] {
			return nil, ErrInvalidInput
		}
		seen[p] = true
		indices = append(indices, i)
	}
	return indices, nil
}
func (s *RecordingCaptureService) Sign(ctx context.Context, id, actor string, paths []string) ([]SignedRecordingObject, error) {
	signed := []SignedRecordingObject{}
	_, err := s.repository.UpdateCapture(ctx, id, func(c *RecordingCapture) error {
		if err := captureOwner(*c, actor); err != nil {
			return err
		}
		if c.State == "expired" {
			return ErrCaptureExpired
		}
		if c.State != "uploading" {
			return ErrConflict
		}
		if !s.now().Before(c.ExpiresAt) {
			return ErrCaptureExpired
		}
		indices, err := capturePaths(*c, paths)
		if err != nil {
			return err
		}
		for _, i := range indices {
			o := c.Objects[i]
			if o.State != "declared" {
				return ErrConflict
			}
			ttl := min(RecordingPartURLTTL, c.ExpiresAt.Sub(s.now())).Truncate(time.Second)
			if ttl <= 0 {
				return ErrCaptureExpired
			}
			url, err := s.objects.PresignPackageObject(ctx, (RecordingPackage{ID: c.ID}).StagingKey(o.Path), o.SizeBytes, recordingObjectContentType(o.Path), ttl)
			if err != nil {
				return err
			}
			signed = append(signed, SignedRecordingObject{Path: o.Path, PresignedPart: url})
		}
		return nil
	})
	return signed, err
}
func (s *RecordingCaptureService) Confirm(ctx context.Context, id, actor, key string, paths []string) (RecordingCaptureResult, error) {
	paths = slices.Clone(paths)
	slices.Sort(paths)
	// Run the usual authority and receipt checks without committing a new receipt.
	// An accepted replay needs no storage request, including after terminal state.
	needsObjects := errors.New("confirm needs storage evidence")
	var snapshot RecordingCapture
	var declarations []RecordingPackageObject
	started := time.Now()
	result, err := s.mutate(ctx, id, actor, key, "confirm", paths, func(c *RecordingCapture) error {
		indices, err := capturePaths(*c, paths)
		if err != nil {
			return err
		}
		snapshot = *c
		for _, i := range indices {
			declarations = append(declarations, c.Objects[i].RecordingPackageObject)
		}
		return needsObjects
	})
	needsList := errors.Is(err, needsObjects)
	telemetry.RecordPhase(ctx, "confirm_preflight", time.Since(started), err != nil && !needsList)
	if !needsList {
		return result, err
	}
	// No SQL transaction or connection is retained during the remote LIST.
	started = time.Now()
	sizes, listErr := s.objects.ListPackageObjects(ctx, id, RecordingPackageMaxObjects)
	telemetry.RecordPhase(ctx, "confirm_list", time.Since(started), listErr != nil)
	started = time.Now()
	result, err = s.mutate(ctx, id, actor, key, "confirm", paths, func(c *RecordingCapture) error {
		if c.RecordingID != snapshot.RecordingID || c.BroadcastEpoch != snapshot.BroadcastEpoch {
			return ErrConflict
		}
		indices, err := capturePaths(*c, paths)
		if err != nil {
			return err
		}
		for n, i := range indices {
			if c.Objects[i].RecordingPackageObject != declarations[n] {
				return ErrConflict
			}
		}
		// Recheck receipts before reporting a LIST error: a concurrent confirm
		// may already have committed this exact operation successfully.
		if listErr != nil {
			return listErr
		}
		for _, i := range indices {
			o := c.Objects[i]
			if o.State == "failed" {
				return ErrConflict
			}
			if sizes[o.Path] != o.SizeBytes {
				return ErrCaptureMissingObjects
			}
		}
		acceptedAt := s.now().UTC()
		closeExpiredCaptureRecovery(c, acceptedAt)
		for _, i := range indices {
			if c.Objects[i].State == "declared" {
				c.Objects[i].State = "queued"
				if strings.HasSuffix(c.Objects[i].Path, ".m4s") {
					c.LastMediaConfirmedAt = &acceptedAt
				}
			}
		}
		advanceCaptureRecovery(c, acceptedAt)
		return nil
	})
	telemetry.RecordPhase(ctx, "confirm_commit", time.Since(started), err != nil)
	return result, err
}
func (s *RecordingCaptureService) Seal(ctx context.Context, id, actor, key string, normalEnd bool, inv RecordingPackageInventory) (RecordingCaptureResult, error) {
	if !normalEnd || len(inv.Renditions) != 3 || inv.InventoryDigest == "" {
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	if _, err := ValidateRecordingInventory(inv); err != nil {
		return RecordingCaptureResult{}, err
	}
	return s.mutate(ctx, id, actor, key, "seal", struct {
		NormalEnd bool
		Digest    string
	}{normalEnd, inv.InventoryDigest}, func(c *RecordingCapture) error {
		if (c.SegmentFrames == 300) != (inv.PresetVersion == RecordingTenSecondPreset) {
			return ErrInvalidInput
		}
		if len(inv.Objects) != len(c.Objects) {
			return ErrCaptureMissingObjects
		}
		declared := map[string]RecordingCaptureObject{}
		for _, o := range c.Objects {
			declared[o.Path] = o
		}
		for _, o := range inv.Objects {
			old, ok := declared[o.Path]
			if !ok || old.RecordingPackageObject != o {
				return ErrConflict
			}
			if old.State != "queued" && old.State != "verified" {
				return ErrCaptureMissingObjects
			}
		}
		c.State = "freezing"
		packageID := c.ID
		c.PackageID = &packageID
		c.Inventory = &inv
		return nil
	})
}
func (s *RecordingCaptureService) Abort(ctx context.Context, id, actor, key, reason string) (RecordingCaptureResult, error) {
	switch reason {
	case "user_abort", "disk_limit", "encoder_failure", "capture_incomplete":
	default:
		return RecordingCaptureResult{}, ErrInvalidInput
	}
	return s.mutate(ctx, id, actor, key, "abort", reason, func(c *RecordingCapture) error {
		at := s.now().UTC().Truncate(time.Microsecond)
		c.State = "aborted"
		c.TerminalAt = &at
		c.TerminalReason = &reason
		return nil
	})
}
