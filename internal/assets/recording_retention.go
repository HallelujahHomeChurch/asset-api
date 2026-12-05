package assets

import "time"

type RecordingRetentionPolicy struct {
	RetentionDays int        `json:"retentionDays"`
	Revision      int64      `json:"revision"`
	ActivatedAt   *time.Time `json:"activatedAt"`
}

type RecordingRetentionPreview struct {
	PreviewID     string    `json:"previewId"`
	RetentionDays int       `json:"retentionDays"`
	Revision      int64     `json:"revision"`
	EvaluatedAt   time.Time `json:"evaluatedAt"`
	AffectedCount int64     `json:"affectedCount"`
	AffectedBytes int64     `json:"affectedBytes"`
}

type UpdateRecordingRetentionInput struct {
	RetentionDays    int    `json:"retentionDays"`
	ExpectedRevision int64  `json:"expectedRevision"`
	PreviewID        string `json:"previewId"`
	IdempotencyKey   string `json:"-"`
}

type RecordingLifecycleBinding struct {
	RecordingID string `json:"recordingId"`
	PackageID   string `json:"packageId"`
}

type RecordingLifecycleSnapshot struct {
	RecordingItems []RecordingRetentionState        `json:"recordingItems,omitempty"`
	Policy         RecordingRetentionPolicy         `json:"policy"`
	Items          []RecordingPackageStatus         `json:"items"`
	SourceItems    []RecordingSourceLifecycleStatus `json:"sourceItems,omitempty"`
}

type RecordingSourceLifecycleBinding struct {
	RecordingID string `json:"recordingId"`
	SourceID    string `json:"sourceId"`
}

// Owner-bound status deliberately excludes uploader identity and upload capabilities.
type RecordingSourceLifecycleStatus struct {
	RecordingID        string                       `json:"recordingId"`
	SourceID           string                       `json:"sourceId"`
	State              string                       `json:"state"`
	ProcessingProgress *RecordingProcessingProgress `json:"processingProgress,omitempty"`
}

type RecordingRetentionState struct {
	RecordingID        string     `json:"recordingId"`
	PermanentRetention bool       `json:"permanentRetention"`
	RetentionVersion   int64      `json:"retentionVersion"`
	MediaCleaned       bool       `json:"mediaCleaned"`
	MediaExpiresAt     *time.Time `json:"mediaExpiresAt,omitempty"`
	RetentionRevision  int64      `json:"retentionRevision,omitempty"`
}

type SetRecordingRetentionInput struct {
	PermanentRetention       *bool  `json:"permanentRetention"`
	ExpectedRetentionVersion *int64 `json:"expectedRetentionVersion,omitempty"`
	PackageID                string `json:"packageId,omitempty"`
	SourceID                 string `json:"sourceId,omitempty"`
}

func ValidRecordingID(id string) bool { return mediaID.MatchString(id) }
