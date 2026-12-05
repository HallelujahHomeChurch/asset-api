package httpapi

import (
	"context"
	"net/http"
	"strings"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/auditclient"
)

type RecordingRetentionStore interface {
	RecordingLifecycle(context.Context, []assets.RecordingLifecycleBinding, []assets.RecordingSourceLifecycleBinding, []string) (assets.RecordingLifecycleSnapshot, error)
	SetRecordingRetention(context.Context, string, assets.SetRecordingRetentionInput) (assets.RecordingRetentionState, error)
	GetRetentionPolicy(context.Context) (assets.RecordingRetentionPolicy, error)
	PreviewRetentionPolicy(context.Context, int) (assets.RecordingRetentionPreview, error)
	UpdateRetentionPolicy(context.Context, assets.UpdateRecordingRetentionInput) (assets.RecordingRetentionPolicy, error)
}

const recordingRetentionHeader = "X-HHC-Recording-Retention"

// Legacy CMS requires one lifecycle item per binding and writes terminal states
// back to its database. A nonterminal, undated projection leaves its row intact.
func legacyLifecycle(snapshot *assets.RecordingLifecycleSnapshot) {
	snapshot.RecordingItems = nil
	for i := range snapshot.Items {
		p := &snapshot.Items[i]
		if p.RetentionVersion > 0 || p.PermanentRetention {
			p.State = "validating"
			p.ReadyAt, p.UploadedAt, p.MediaExpiresAt = nil, nil, nil
		}
		p.PermanentRetention, p.RetentionVersion, p.MediaCleaned = false, 0, false
	}
}

func (h *Handler) recordingLifecycle(w http.ResponseWriter, r *http.Request) {
	if !h.recordingRetentionAllowed(w, r, false) {
		return
	}
	var in struct {
		RecordingIDs []string                                 `json:"recordingIds"`
		Items        []assets.RecordingLifecycleBinding       `json:"items"`
		SourceItems  []assets.RecordingSourceLifecycleBinding `json:"sourceItems"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	v, err := h.recordingRetention.RecordingLifecycle(r.Context(), in.Items, in.SourceItems, in.RecordingIDs)
	if err != nil {
		handleError(w, err)
		return
	}
	if r.Header.Get(recordingRetentionHeader) != "1" {
		legacyLifecycle(&v)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, v)
}

func (h *Handler) WithRecordingRetention(store RecordingRetentionStore) *Handler {
	h.recordingRetention = store
	return h
}

func (h *Handler) recordingRetentionAllowed(w http.ResponseWriter, r *http.Request, mutation bool) bool {
	if !h.recordingPackageAllowed(w, r) {
		return false
	}
	if h.recordingRetention == nil {
		writeError(w, http.StatusServiceUnavailable, "AST_UNAVAILABLE", "recording retention is unavailable")
		return false
	}
	if mutation {
		p, ok := auditclient.ProvenanceFromContext(r.Context())
		types := r.Header.Values("X-HHC-Actor-Type")
		if !ok || p.ActorType != "user" || len(types) > 1 || (len(types) == 1 && types[0] != "user") {
			handleError(w, assets.ErrForbidden)
			return false
		}
	}
	return true
}

func (h *Handler) getRecordingRetention(w http.ResponseWriter, r *http.Request) {
	if !h.recordingRetentionAllowed(w, r, false) {
		return
	}
	p, err := h.recordingRetention.GetRetentionPolicy(r.Context())
	if err != nil {
		handleError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) previewRecordingRetention(w http.ResponseWriter, r *http.Request) {
	if !h.recordingRetentionAllowed(w, r, true) {
		return
	}
	var in struct {
		RetentionDays int `json:"retentionDays"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.RetentionDays < 1 || in.RetentionDays > 365 {
		handleError(w, assets.ErrInvalidInput)
		return
	}
	p, err := h.recordingRetention.PreviewRetentionPolicy(r.Context(), in.RetentionDays)
	if err != nil {
		handleError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) updateRecordingRetention(w http.ResponseWriter, r *http.Request) {
	if !h.recordingRetentionAllowed(w, r, true) {
		return
	}
	var in assets.UpdateRecordingRetentionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.IdempotencyKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	p, err := h.recordingRetention.UpdateRetentionPolicy(r.Context(), in)
	if err != nil {
		handleError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, p)
}

func (h *Handler) setRecordingRetention(w http.ResponseWriter, r *http.Request) {
	if !h.recordingRetentionAllowed(w, r, false) {
		return
	}
	if requestService(r) != "hhc-web-api" {
		handleError(w, assets.ErrForbidden)
		return
	}
	actor, ok := auditclient.ProvenanceFromContext(r.Context())
	types := r.Header.Values("X-HHC-Actor-Type")
	if !ok || len(types) != 1 || (types[0] != "service" && types[0] != "user") || !auditclient.ValidUserRequest(actor.ActorID, actor.RequestID) {
		handleError(w, assets.ErrForbidden)
		return
	}
	ctx := auditclient.WithProvenance(r.Context(), types[0], actor.ActorID, actor.RequestID)
	var in assets.SetRecordingRetentionInput
	if !decodeJSON(w, r, &in) {
		return
	}
	v, err := h.recordingRetention.SetRecordingRetention(ctx, r.PathValue("recordingID"), in)
	if err != nil {
		handleError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, v)
}
