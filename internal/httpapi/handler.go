package httpapi

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hhc/asset-api/internal/assets"
	"hhc/asset-api/internal/auditclient"
	"hhc/asset-api/internal/auditoutbox"
	"hhc/asset-api/internal/diagnostics"
	"hhc/asset-api/internal/storage/r2"
	"hhc/asset-api/internal/telemetry"
)

type Handler struct {
	passportPhotos       http.Handler
	service              *assets.Service
	db                   *sql.DB
	allowedCallers       map[string]bool
	allowDevCallerHeader bool
	appAPIToken          string
	callerConfig         CallerConfig
	workloadAuth         *workloadVerifier
	localUpload          http.HandlerFunc
	audit                *auditoutbox.Store
	recordingPackages    *assets.RecordingPackageService
	recordingCaptures    *assets.RecordingCaptureService
	recordingRetention   RecordingRetentionStore
	recordingSources     *assets.RecordingSourceService
	recordingSigner      *assets.RecordingSigner
	recordingDeletion    RecordingDeleter
	recordingCovers      RecordingCoverStore
	recordingBroadcasts  assets.RecordingBroadcastRepository
	recordingLiveCovers  RecordingLiveCoverStore
	coverObjects         *r2.Store
}

type CallerConfig struct {
	ReaderCallerAppID string
}

func New(service *assets.Service, db *sql.DB, allowedCallers map[string]bool, allowDevCallerHeader bool, appAPIToken string, callerConfig CallerConfig, localUpload http.HandlerFunc) *Handler {
	return &Handler{service: service, db: db, allowedCallers: allowedCallers, allowDevCallerHeader: allowDevCallerHeader, appAPIToken: appAPIToken, callerConfig: callerConfig, localUpload: localUpload}
}

func (h *Handler) WithPassportPhotos(photos http.Handler) *Handler {
	h.passportPhotos = photos
	return h
}

func (h *Handler) WithAudit(store *auditoutbox.Store) *Handler { h.audit = store; return h }
func (h *Handler) WithRecordingPackages(service *assets.RecordingPackageService) *Handler {
	h.recordingPackages = service
	return h
}
func (h *Handler) WithRecordingSources(service *assets.RecordingSourceService) *Handler {
	h.recordingSources = service
	return h
}
func (h *Handler) WithRecordingSigner(signer *assets.RecordingSigner) *Handler {
	h.recordingSigner = signer
	return h
}

func (h *Handler) recordAccess(ctx context.Context, action, resource string, metadata auditclient.Metadata) error {
	if h.audit == nil {
		return nil
	}
	provenance, ok := auditclient.ProvenanceFromContext(ctx)
	if !ok {
		return assets.ErrAuditUnavailable
	}
	event, err := auditclient.NewEvent(action, resource, provenance.ActorType, provenance.ActorID, provenance.RequestID, time.Now().UTC(), metadata)
	if err != nil {
		return assets.ErrAuditUnavailable
	}
	if err := h.audit.Enqueue(ctx, event, time.Now().UTC()); err != nil {
		return assets.ErrAuditUnavailable
	}
	return nil
}

func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "healthy"})
	})
	mux.HandleFunc("GET /ready", h.ready)
	mux.HandleFunc("GET /api/assets/public/{assetID}", h.publicDownload)
	mux.HandleFunc("GET /api/assets/public/{assetID}/{variant}", h.publicDerivativeDownload)
	mux.Handle("POST /api/assets/personal-space/uploads", h.personalReader(http.HandlerFunc(h.createPersonalUpload)))
	mux.Handle("GET /api/assets/personal-space/uploads/{uploadID}", h.personalReader(http.HandlerFunc(h.personalUploadStatus)))
	mux.Handle("PUT /api/assets/personal-space/uploads/{uploadID}/content", h.personalReader(http.HandlerFunc(h.putPersonalUpload)))
	mux.Handle("POST /api/assets/personal-space/uploads/{uploadID}/complete", h.personalReader(http.HandlerFunc(h.completePersonalUpload)))
	mux.Handle("GET /api/assets/personal-space/items/{itemID}/content", h.personalReader(http.HandlerFunc(h.personalContent)))
	mux.Handle("GET /api/assets/personal-space/items/{itemID}/shares", h.personalReader(http.HandlerFunc(h.listPersonalFolderShares)))
	mux.Handle("POST /api/assets/personal-space/items/{itemID}/shares", h.personalReader(http.HandlerFunc(h.createPersonalFolderShare)))
	mux.Handle("DELETE /api/assets/personal-space/items/{itemID}/shares/{grantID}", h.personalReader(http.HandlerFunc(h.revokePersonalFolderShare)))
	mux.Handle("POST /api/assets/personal-space", h.personalReader(http.HandlerFunc(h.ensurePersonalSpace)))
	mux.Handle("GET /api/assets/personal-space/changes", h.personalReader(http.HandlerFunc(h.personalChanges)))
	mux.Handle("POST /api/assets/personal-space/mutations", h.personalReader(http.HandlerFunc(h.personalMutation)))
	mux.Handle("GET /api/assets/personal-space/usage", h.personalReader(http.HandlerFunc(h.personalUsage)))
	mux.Handle("POST /api/assets/personal-space/trash/purge", h.personalReader(http.HandlerFunc(h.purgePersonalTrash)))
	mux.Handle("GET /api/assets/shared-folders", h.personalReader(http.HandlerFunc(h.listSharedFolders)))
	mux.Handle("GET /api/assets/shared-folders/{grantID}/snapshot", h.personalReader(http.HandlerFunc(h.sharedFolderSnapshot)))
	mux.Handle("GET /api/assets/shared-folders/{grantID}/items/{itemID}/content", h.personalReader(http.HandlerFunc(h.sharedFolderContent)))
	mux.Handle("DELETE /api/assets/shared-folders/{grantID}", h.personalReader(http.HandlerFunc(h.leaveSharedFolder)))
	mux.Handle("GET /api/assets/admin/presenter-cloud/users/{userID}/quota", h.adminUserManager(http.HandlerFunc(h.adminPersonalQuota)))
	mux.Handle("PATCH /api/assets/admin/presenter-cloud/users/{userID}/quota", h.adminUserManager(http.HandlerFunc(h.adminPersonalQuota)))
	mux.Handle("GET /api/assets/collections", h.collectionReader(http.HandlerFunc(h.listAuthorizedCollections)))
	mux.Handle("POST /api/assets/sync-receipts", h.collectionReader(http.HandlerFunc(h.recordSyncReceipt)))
	mux.Handle("GET /api/assets/collections/{collectionID}/control", h.collectionReader(http.HandlerFunc(h.collectionControl)))
	mux.Handle("GET /api/assets/collections/{collectionID}/changes", h.collectionReader(http.HandlerFunc(h.collectionChanges)))
	mux.Handle("GET /api/assets/collections/{collectionID}/items/{itemID}", h.collectionReader(http.HandlerFunc(h.getAuthorizedCollectionItem)))
	mux.Handle("POST /api/assets/collections/{collectionID}/items/{itemID}/content-ticket", h.collectionReader(http.HandlerFunc(h.issueCollectionContentTicket)))
	mux.Handle("GET /api/assets/collections/{collectionID}/items/{itemID}/content", h.collectionReader(http.HandlerFunc(h.collectionContent)))
	mux.Handle("GET /api/assets/content", h.collectionTicket(http.HandlerFunc(h.ticketContent)))
	if h.passportPhotos != nil {
		mux.Handle("POST /priv/assets/passport-photo", h.internal(h.accountCaller(h.passportPhotos)))
	}
	mux.Handle("POST /priv/assets/upload-sessions", h.internal(http.HandlerFunc(h.createUpload)))
	mux.Handle("GET /priv/assets/upload-sessions/{operationID}", h.internal(http.HandlerFunc(h.getSourceUpload)))
	mux.Handle("POST /priv/assets/upload-policy", h.internal(http.HandlerFunc(h.uploadPolicy)))
	mux.Handle("POST /priv/recording-captures", h.captureInternal(h.createRecordingCapture))
	mux.Handle("GET /priv/recording-captures/{captureID}", h.captureInternal(h.getRecordingCapture))
	mux.Handle("POST /priv/recording-captures/{captureID}/objects", h.captureInternal(h.declareRecordingCapture))
	mux.Handle("POST /priv/recording-captures/{captureID}/sign", h.captureInternal(h.signRecordingCapture))
	mux.Handle("POST /priv/recording-captures/{captureID}/broadcast-signal", h.captureInternal(h.recordingBroadcastSignal))
	mux.Handle("POST /priv/recording-captures/{captureID}/confirm", h.captureInternal(h.confirmRecordingCapture))
	mux.Handle("POST /priv/recording-captures/{captureID}/seal", h.captureInternal(h.sealRecordingCapture))
	mux.Handle("POST /priv/recording-captures/{captureID}/abort", h.captureInternal(h.abortRecordingCapture))
	mux.Handle("GET /priv/recording-captures/{captureID}/progress", h.captureInternal(h.recordingLiveProgress))
	mux.Handle("POST /priv/recording-captures/{captureID}/grant", h.captureInternal(h.grantRecordingLive))
	mux.Handle("PUT /priv/recording-captures/{captureID}/broadcast-range", h.internal(http.HandlerFunc(h.setRecordingBroadcastRange)))
	mux.Handle("GET /priv/recording-captures/{captureID}/broadcast-projection", h.internal(http.HandlerFunc(h.getRecordingBroadcastProjection)))
	mux.Handle("POST /priv/recording-captures/{captureID}/preview-grant", h.internal(http.HandlerFunc(h.grantRecordingPreview)))
	mux.Handle("POST /priv/recording-packages", h.internal(http.HandlerFunc(h.createRecordingPackage)))
	mux.Handle("PUT /priv/recordings/{recordingID}/retention", h.internal(http.HandlerFunc(h.setRecordingRetention)))
	mux.Handle("GET /priv/recordings/retention-policy", h.internal(http.HandlerFunc(h.getRecordingRetention)))
	mux.Handle("POST /priv/recordings/lifecycle", h.internal(http.HandlerFunc(h.recordingLifecycle)))
	mux.Handle("POST /priv/recordings/retention-policy/preview", h.internal(http.HandlerFunc(h.previewRecordingRetention)))
	mux.Handle("PUT /priv/recordings/retention-policy", h.internal(http.HandlerFunc(h.updateRecordingRetention)))
	mux.Handle("POST /priv/recording-live-covers/{scope}/uploads", h.internal(http.HandlerFunc(h.uploadLiveCover)))
	mux.Handle("POST /priv/recording-live-covers/{scope}/auto", h.internal(http.HandlerFunc(h.generateLiveCover)))
	mux.Handle("POST /priv/recording-live-covers/{scope}/refresh-auto", h.internal(http.HandlerFunc(h.refreshLiveCover)))
	mux.Handle("POST /priv/recording-live-covers/{scope}/uploads/{uploadID}/promote", h.internal(http.HandlerFunc(h.promoteLiveCover)))
	mux.Handle("GET /priv/recording-live-covers/{scope}/uploads/{uploadID}", h.internal(http.HandlerFunc(h.getLiveCover)))
	mux.Handle("GET /priv/recording-live-covers/{scope}/uploads/{uploadID}/content", h.internal(http.HandlerFunc(h.readLiveCover)))
	mux.Handle("POST /priv/recording-live-covers/{scope}/uploads/{uploadID}/retain", h.internal(http.HandlerFunc(h.retainLiveCover)))
	mux.Handle("DELETE /priv/recording-live-covers/{scope}/uploads/{uploadID}/references/{referenceID}", h.internal(http.HandlerFunc(h.releaseLiveCover)))
	mux.Handle("GET /priv/recording-packages/{packageID}/covers", h.internal(http.HandlerFunc(h.listRecordingCovers)))
	mux.Handle("POST /priv/recording-packages/{packageID}/cover-uploads", h.internal(http.HandlerFunc(h.uploadRecordingCover)))
	mux.Handle("GET /priv/recording-packages/{packageID}/covers/{coverID}/content", h.internal(http.HandlerFunc(h.readRecordingCover)))
	mux.Handle("POST /priv/recording-packages/{packageID}/covers/{coverID}/retain", h.internal(http.HandlerFunc(h.retainRecordingCover)))
	mux.Handle("DELETE /priv/recording-packages/{packageID}/covers/{coverID}/references/{referenceID}", h.internal(http.HandlerFunc(h.releaseRecordingCover)))
	mux.Handle("DELETE /priv/recordings/{recordingID}", h.internal(http.HandlerFunc(h.deleteRecording)))
	mux.Handle("POST /priv/recording-sources", h.internal(http.HandlerFunc(h.createRecordingSource)))
	mux.Handle("GET /priv/recording-sources/{sourceID}", h.internal(http.HandlerFunc(h.getRecordingSource)))
	mux.Handle("POST /priv/recording-sources/{sourceID}/sign", h.internal(http.HandlerFunc(h.signRecordingSource)))
	mux.Handle("POST /priv/recording-sources/{sourceID}/complete", h.internal(http.HandlerFunc(h.completeRecordingSource)))
	mux.Handle("POST /priv/recording-sources/{sourceID}/retry-processing", h.internal(http.HandlerFunc(h.retryRecordingSource)))
	mux.Handle("GET /priv/recording-packages/{packageID}", h.internal(http.HandlerFunc(h.getRecordingPackage)))
	mux.Handle("GET /priv/recording-packages/{packageID}/ready", h.internal(http.HandlerFunc(h.getReadyRecordingPackage)))
	mux.Handle("POST /priv/recording-packages/ready-batch", h.internal(http.HandlerFunc(h.readyRecordingPackages)))
	mux.Handle("GET /priv/recording-sources/{sourceID}/ready", h.internal(http.HandlerFunc(h.getReadyRecordingSource)))
	mux.Handle("POST /priv/recording-packages/{packageID}/sign", h.internal(http.HandlerFunc(h.signRecordingPackage)))
	mux.Handle("POST /priv/recording-packages/{packageID}/complete", h.internal(http.HandlerFunc(h.completeRecordingPackage)))
	mux.Handle("POST /priv/recording-packages/{packageID}/grant", h.internal(http.HandlerFunc(h.issueRecordingPackageGrant)))
	mux.Handle("POST /priv/account-cleanup", h.internal(h.accountCaller(http.HandlerFunc(h.cleanupAccount))))
	mux.Handle("GET /priv/assets/operations", h.internal(http.HandlerFunc(h.operations)))
	mux.Handle("GET /priv/assets/collections", h.internal(h.collectionCaller(http.HandlerFunc(h.listManagedCollections))))
	mux.Handle("GET /priv/assets/collections/{collectionID}", h.internal(h.collectionCaller(http.HandlerFunc(h.getManagedCollection))))
	mux.Handle("GET /priv/assets/collections/{collectionID}/items", h.internal(h.collectionCaller(http.HandlerFunc(h.listManagedCollectionItems))))
	mux.Handle("POST /priv/assets/collections/{collectionID}/items/content-tickets", h.internal(h.collectionCaller(http.HandlerFunc(h.issueManagedContentTickets))))
	mux.Handle("POST /priv/assets/collections", h.internal(h.collectionCaller(http.HandlerFunc(h.createCollection))))
	mux.Handle("PATCH /priv/assets/collections/{collectionID}", h.internal(h.collectionCaller(http.HandlerFunc(h.renameCollection))))
	mux.Handle("PATCH /priv/assets/collections/{collectionID}/retention", h.internal(h.collectionCaller(http.HandlerFunc(h.updateCollectionRetention))))
	mux.Handle("DELETE /priv/assets/collections/{collectionID}", h.internal(h.collectionCaller(http.HandlerFunc(h.deleteCollection))))
	mux.Handle("POST /priv/assets/collections/{collectionID}/acl/batch", h.internal(h.collectionCaller(http.HandlerFunc(h.addBatchReaders))))
	mux.Handle("POST /priv/assets/collections/{collectionID}/acl", h.internal(h.collectionCaller(http.HandlerFunc(h.addCollectionACL))))
	mux.Handle("DELETE /priv/assets/collections/{collectionID}/acl/{aclID}", h.internal(h.collectionCaller(http.HandlerFunc(h.revokeCollectionACL))))
	mux.Handle("PUT /priv/assets/collections/{collectionID}/source-binding", h.internal(http.HandlerFunc(h.bindSourceCollection)))
	mux.Handle("POST /priv/assets/collections/{collectionID}/staged-items", h.internal(http.HandlerFunc(h.stageSourceItem)))
	mux.Handle("POST /priv/assets/collections/{collectionID}/items/{itemID}/activate", h.internal(http.HandlerFunc(h.activateSourceItem)))
	mux.Handle("GET /priv/assets/collections/{collectionID}/publications/{operationID}", h.internal(http.HandlerFunc(h.getSourcePublication)))
	mux.Handle("POST /priv/assets/collections/{collectionID}/items", h.internal(h.collectionCaller(http.HandlerFunc(h.addCollectionItem))))
	mux.Handle("POST /priv/assets/collections/{collectionID}/items/retention", h.internal(h.collectionCaller(http.HandlerFunc(h.setCollectionItemsRetention))))
	mux.Handle("POST /priv/assets/collections/{collectionID}/items/delete", h.internal(h.collectionCaller(http.HandlerFunc(h.deleteCollectionItems))))
	mux.Handle("PATCH /priv/assets/collections/{collectionID}/items/{itemID}", h.internal(h.collectionCaller(http.HandlerFunc(h.renameCollectionItem))))
	mux.Handle("DELETE /priv/assets/collections/{collectionID}/items/{itemID}", h.internal(h.collectionCaller(http.HandlerFunc(h.deleteCollectionItem))))
	mux.Handle("GET /priv/assets/{assetID}", h.internal(http.HandlerFunc(h.getAsset)))
	mux.Handle("GET /priv/assets/{assetID}/{action}", h.internal(http.HandlerFunc(h.assetAction)))
	mux.Handle("POST /priv/assets/{assetID}/complete", h.internal(http.HandlerFunc(h.completeUpload)))
	mux.Handle("POST /priv/assets/bulletin-derivatives/{assetID}/complete", h.internal(http.HandlerFunc(h.completeBulletinDerivative)))
	mux.Handle("POST /priv/assets/{assetID}/grants", h.internal(http.HandlerFunc(h.createGrant)))
	mux.Handle("DELETE /priv/assets/{assetID}/grants/{grantID}", h.internal(http.HandlerFunc(h.revokeGrant)))
	mux.Handle("POST /priv/assets/{assetID}/scan/requeue", h.internal(http.HandlerFunc(h.requeueScan)))
	mux.Handle("DELETE /priv/assets/{assetID}", h.internal(http.HandlerFunc(h.deleteAsset)))
	if h.localUpload != nil {
		mux.Handle("/dev/uploads/{token}", localUploadCORS(http.HandlerFunc(h.localUpload)))
	}
	// Only the trusted Gateway caller may enter the protected reader prefix.
	mux.Handle("/_gateway/api/assets/", h.gatewayIngress(http.StripPrefix("/_gateway", mux)))
	return requestID(mux)
}

func (h *Handler) recordSyncReceipt(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	var receipt assets.SyncReceipt
	if !decodeJSON(w, r, &receipt) {
		return
	}
	if err := h.service.RecordSyncReceipt(r.Context(), receipt, collectionReaderSubject(r)); err != nil {
		handleError(w, err)
		return
	}
	slog.Info("asset sync receipt", "collection_item_id", receipt.CollectionItemID, "content_version", receipt.ContentVersion, "state", receipt.State, "app_version", receipt.AppVersion, "received_at", time.Now().UTC())
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) assetAction(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("action") {
	case "download":
		h.authorizedDownload(w, r)
	case "bulletin-illustration":
		h.bulletinIllustrationDownload(w, r)
	case "source-content":
		h.sourceContent(w, r)
	case "owner-content":
		h.ownerContent(w, r)
	case "public-url":
		h.publicURL(w, r)
	default:
		http.NotFound(w, r)
	}
}

func localUploadCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "http://127.0.0.1:5175" || origin == "http://localhost:5175" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Methods", "PUT, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Content-Length")
			w.Header().Set("Vary", "Origin")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) internal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, service, err := h.authenticateWorkload(r, h.authenticatedService)
		if err != nil {
			writeWorkloadAuthError(w, err)
			return
		}
		if service == assets.LineHarnessCaller && principal == "" {
			writeWorkloadAuthError(w, assets.ErrForbidden)
			return
		}
		if service == "operations-api" && (principal == "" || !returnPhotoRouteAllowed(r)) {
			writeWorkloadAuthError(w, assets.ErrForbidden)
			return
		}
		caller := service
		if service == extractorCaller {
			if principal == "" || !extractorRouteAllowed(r) {
				writeWorkloadAuthError(w, assets.ErrForbidden)
				return
			}
			caller = "hhc-web-api"
		}
		// The bulletin worker owns no assets of its own; it acts for CMS.
		if caller == "hhc-web-bulletin-worker" {
			caller = "hhc-web-api"
		}
		if !h.allowedCallers[caller] {
			writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "caller is not allowed")
			return
		}
		ctx := context.WithValue(r.Context(), callerContextKey{}, caller)
		ctx = context.WithValue(ctx, serviceContextKey{}, service)
		if principal != "" {
			ctx = context.WithValue(ctx, workloadPrincipalKey{}, principal)
		}
		actor, request := strings.TrimSpace(r.Header.Get("X-HHC-Actor-ID")), strings.TrimSpace(r.Header.Get("X-HHC-Request-ID"))
		if len(r.Header.Values("X-HHC-Actor-ID")) == 1 && len(r.Header.Values("X-HHC-Request-ID")) == 1 && auditclient.ValidUserRequest(actor, request) {
			ctx = auditclient.WithProvenance(ctx, "user", actor, request)
		} else if (caller == "hhc-line-function-bot" || caller == assets.LineHarnessCaller || caller == "account-api") && actor == "" && len(r.Header.Values("X-HHC-Actor-ID")) <= 1 && len(r.Header.Values("X-HHC-Request-ID")) == 1 && auditclient.ValidServiceRequest(request) {
			ctx = auditclient.WithProvenance(ctx, "service", caller, request)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) personalReader(next http.Handler) http.Handler {
	return h.collectionReader(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, scope := range strings.Fields(r.Header.Get("X-HHC-Scopes")) {
			if scope == "presenter:cloud:manage" || scope == "presenter:cloud:use" {
				next.ServeHTTP(w, r)
				return
			}
		}
		writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "personal cloud permission is required")
	}))
}

func (h *Handler) adminUserManager(next http.Handler) http.Handler {
	return h.collectionReader(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, scope := range strings.Fields(r.Header.Get("X-HHC-Scopes")) {
			if scope == "users:manage" || scope == "*" {
				next.ServeHTTP(w, r)
				return
			}
		}
		writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "user management permission is required")
	}))
}

func (h *Handler) collectionReader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := h.gatewayReader(r); err != nil {
			writeWorkloadAuthError(w, err)
			return
		}
		identity, ok := parseCollectionReaderIdentity(r)
		if !ok {
			writeError(w, http.StatusUnauthorized, "AST_UNAUTHORIZED", "authenticated user identity is required")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), collectionReaderIdentityKey{}, identity)))
	})
}

func (h *Handler) collectionTicket(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		if err := h.gatewayReader(r); err != nil {
			writeWorkloadAuthError(w, err)
			return
		}
		ticket := r.URL.Query().Get("ticket")
		request := r.Clone(context.WithValue(r.Context(), contentTicketKey{}, ticket))
		request.URL.RawQuery = ""
		request.RequestURI = request.URL.Path
		request.Header = make(http.Header)
		for _, name := range []string{"Accept", "Range", "If-None-Match", "If-Range"} {
			request.Header[name] = append([]string(nil), r.Header.Values(name)...)
		}
		next.ServeHTTP(w, request)
	})
}

// authenticatedService accepts the internal caller header or temporary Dapr proof.
func (h *Handler) authenticatedService(r *http.Request) string {
	if _, present := r.Header[http.CanonicalHeaderKey("X-HHC-Caller-App-Id")]; present {
		return h.internalCaller(r)
	}
	if h.allowDevCallerHeader {
		return strings.TrimSpace(r.Header.Get("X-Internal-Caller-App-Id"))
	}
	if caller := h.daprCaller(r); caller != "" {
		return caller
	}
	return ""
}

// ACA terminates HTTPS before forwarding to the app. This identity relies on
// internal-only ingress and trusted workloads in the same environment.
func (h *Handler) internalCaller(r *http.Request) string {
	values := r.Header.Values("X-HHC-Caller-App-Id")
	if len(values) != 1 || values[0] == "" || strings.TrimSpace(values[0]) != values[0] ||
		len(r.Header.Values("Dapr-Caller-App-Id")) != 0 || len(r.Header.Values("dapr-api-token")) != 0 {
		return ""
	}
	caller := values[0]
	if h.allowedCallers[caller] || caller == h.callerConfig.ReaderCallerAppID ||
		(caller == "hhc-web-bulletin-worker" && h.allowedCallers["hhc-web-api"]) {
		return caller
	}
	return ""
}

type gatewayIngressKey struct{}

func (h *Handler) gatewayIngress(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, caller, err := h.authenticateWorkload(r, h.internalCaller)
		if err != nil {
			writeWorkloadAuthError(w, err)
			return
		}
		if caller == extractorCaller || caller != h.callerConfig.ReaderCallerAppID {
			writeWorkloadAuthError(w, assets.ErrForbidden)
			return
		}
		ctx := context.WithValue(r.Context(), gatewayIngressKey{}, true)
		if principal != "" {
			ctx = context.WithValue(ctx, workloadPrincipalKey{}, principal)
		}
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) gatewayReader(r *http.Request) error {
	if ingress, _ := r.Context().Value(gatewayIngressKey{}).(bool); ingress {
		return nil
	}
	if workloadHeaderPresent(r) {
		return assets.ErrUnauthorized
	}
	if _, present := r.Header[http.CanonicalHeaderKey("X-HHC-Caller-App-Id")]; present {
		return assets.ErrForbidden
	}
	reader := h.callerConfig.ReaderCallerAppID
	if reader == "" || !h.legacyWorkloadAllowed(reader) || h.daprCaller(r) != reader {
		return assets.ErrForbidden
	}
	return nil
}

// requestService is the authenticated service before CMS aliasing.
func requestService(r *http.Request) string {
	service, _ := r.Context().Value(serviceContextKey{}).(string)
	return service
}

func (h *Handler) daprCaller(r *http.Request) string {
	if !sameToken(r.Header.Get("dapr-api-token"), h.appAPIToken) {
		return ""
	}
	return strings.TrimSpace(r.Header.Get("Dapr-Caller-App-Id"))
}

func (h *Handler) collectionCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticatedCaller(r) != "hhc-line-function-bot" && authenticatedCaller(r) != assets.LineHarnessCaller {
			writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "caller is not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) accountCaller(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if authenticatedCaller(r) != "account-api" {
			writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "caller is not allowed")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func sameToken(got, want string) bool {
	return got != "" && want != "" && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
func (h *Handler) ready(w http.ResponseWriter, _ *http.Request) {
	if h.db == nil {
		writeError(w, http.StatusServiceUnavailable, "AST_NOT_READY", "application not initialized")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (h *Handler) createUpload(w http.ResponseWriter, r *http.Request) {
	var request struct {
		assets.CreateUploadInput
		SecurityProfile   json.RawMessage `json:"securityProfile"`
		ProcessingProfile json.RawMessage `json:"processingProfile"`
	}
	if !decodeJSON(w, r, &request) {
		return
	}
	input := request.CreateUploadInput
	if request.SecurityProfile != nil || request.ProcessingProfile != nil {
		if json.Unmarshal(request.SecurityProfile, &input.SecurityProfile) != nil ||
			json.Unmarshal(request.ProcessingProfile, &input.ProcessingProfile) != nil ||
			input.SecurityProfile == "" || input.ProcessingProfile == "" {
			handleError(w, assets.ErrInvalidInput)
			return
		}
	}
	caller := callerFromRequest(r, h.allowDevCallerHeader)
	if requestService(r) == extractorCaller && !extractorIllustration(input.Namespace, input.OwnerType, input.OwnerID,
		input.Purpose, input.Locale, input.ExpectedMIMEType, input.Visibility) {
		handleError(w, assets.ErrForbidden)
		return
	}
	policy, ok := assets.UploadPolicy(input.Namespace, input.UploadProfiles)
	if input.UploadProfiles != (assets.UploadProfiles{}) {
		if !ok {
			handleError(w, assets.ErrInvalidInput)
			return
		}
		if !h.uploadProfilesAllowed(r, input) {
			handleError(w, assets.ErrForbidden)
			return
		}
	}
	if !ok || input.OwnerService != caller || policy.OwnerService != caller {
		writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "caller cannot use this asset namespace")
		return
	}
	created, err := h.service.CreateUploadSession(r.Context(), input, r.Header.Get("Idempotency-Key"))
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, created)
}

func (h *Handler) cleanupAccount(w http.ResponseWriter, r *http.Request) {
	var request assets.AccountCleanupRequest
	if !decodeJSON(w, r, &request) {
		return
	}
	result, err := h.service.CleanupAccount(r.Context(), request)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
func (h *Handler) getAsset(w http.ResponseWriter, r *http.Request) {
	if asset, ok := h.ownedAsset(w, r); ok {
		writePrivateAsset(w, r, asset)
	}
}
func (h *Handler) createGrant(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwnedAsset(w, r) {
		return
	}
	var input assets.CreateGrantInput
	if !decodeJSON(w, r, &input) {
		return
	}
	if callerFromRequest(r, h.allowDevCallerHeader) == "operations-api" && !(input.SubjectType == assets.SubjectService && input.SubjectID == "operations-api" && input.Permission == assets.PermissionRead) {
		handleError(w, assets.ErrForbidden)
		return
	}
	if requestService(r) == extractorCaller && !extractorGrantAllowed(input, time.Now()) {
		handleError(w, assets.ErrForbidden)
		return
	}
	if input.IdempotencyKey == "" {
		input.IdempotencyKey = r.Header.Get("Idempotency-Key")
	}
	grant, err := h.service.CreateGrant(r.Context(), r.PathValue("assetID"), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, grant)
}
func (h *Handler) revokeGrant(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwnedAsset(w, r) {
		return
	}
	assetID, grantID := r.PathValue("assetID"), r.PathValue("grantID")
	var err error
	if requestService(r) == extractorCaller {
		err = h.service.RevokeServiceReadGrant(r.Context(), assetID, grantID, extractorCaller)
	} else {
		err = h.service.RevokeGrant(r.Context(), assetID, grantID)
	}
	if err != nil {
		handleError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
func (h *Handler) publicURL(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwnedAsset(w, r) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"assetId": r.PathValue("assetID"), "downloadUrl": h.service.PublicURL(r.PathValue("assetID"))})
}

func (h *Handler) authorizedDownload(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwnedAsset(w, r) {
		return
	}
	if requestService(r) == extractorCaller && !extractorDownloadAllowed(r) {
		handleError(w, assets.ErrForbidden)
		return
	}
	metadata, err := h.service.AuthorizedMetadata(
		r.Context(),
		r.PathValue("assetID"),
		assets.SubjectType(r.Header.Get("X-Asset-Subject-Type")),
		r.Header.Get("X-Asset-Subject-Id"),
	)
	if err != nil {
		handleError(w, err)
		return
	}
	h.serveDownload(w, r, metadata)
}

func (h *Handler) deleteAsset(w http.ResponseWriter, r *http.Request) {
	if err := h.service.SoftDelete(r.Context(), r.PathValue("assetID"), callerFromRequest(r, h.allowDevCallerHeader)); err != nil {
		handleError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) requeueScan(w http.ResponseWriter, r *http.Request) {
	if !h.requireOwnedAsset(w, r) {
		return
	}
	if err := h.service.RequeueScan(r.Context(), r.PathValue("assetID"), callerFromRequest(r, h.allowDevCallerHeader)); err != nil {
		handleError(w, err)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func (h *Handler) operations(w http.ResponseWriter, r *http.Request) {
	value, err := h.service.Operations(r.Context())
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) listManagedCollections(w http.ResponseWriter, r *http.Request) {
	limit, ok := collectionListLimit(w, r)
	if !ok {
		return
	}
	page, err := h.service.ListManagedCollections(r.Context(), authenticatedCaller(r), r.URL.Query().Get("cursor"), limit)
	if err != nil {
		handleError(w, err)
		return
	}
	if err := h.recordAccess(r.Context(), "asset.collection.list", "", nil); err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) listAuthorizedCollections(w http.ResponseWriter, r *http.Request) {
	limit, ok := collectionListLimit(w, r)
	if !ok {
		return
	}
	values, scoped := r.URL.Query()["sourcePolicyVersion"]
	var page assets.CollectionPage
	var err error
	if scoped && (len(values) != 1 || (values[0] != "0" && values[0] != "1")) {
		handleError(w, assets.ErrInvalidInput)
		return
	}
	if scoped && values[0] == "1" {
		page, err = h.service.ListSourceCollections(r.Context(), collectionReaderSubject(r), r.URL.Query().Get("cursor"), limit, r.URL.Query().Get("allowPartial") == "true")
	} else {
		page, err = h.service.ListAuthorizedCollections(r.Context(), collectionReaderSubject(r), r.URL.Query().Get("cursor"), limit)
	}
	if err != nil {
		handleError(w, err)
		return
	}
	collections := make([]collectionReaderCollection, len(page.Collections))
	for i, collection := range page.Collections {
		collections[i] = readerCollection(collection)
	}
	writeJSON(w, http.StatusOK, collectionReaderPage{Collections: collections, Cursor: page.Cursor, HasMore: page.HasMore, Incomplete: page.Incomplete})
}

func (h *Handler) collectionChanges(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collectionID")
	if !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	page, err := h.service.CollectionChanges(r.Context(), collectionID, r.URL.Query().Get("cursor"), collectionReaderSubject(r))
	if err != nil {
		handleError(w, err)
		return
	}
	items := make([]collectionReaderItem, len(page.Items))
	for i, item := range page.Items {
		items[i] = readerItem(item)
	}
	writeJSON(w, http.StatusOK, collectionReaderChangePage{
		Collection: readerCollection(page.Collection),
		Items:      items,
		Tombstones: page.Tombstones,
		Cursor:     page.Cursor,
		HasMore:    page.HasMore,
		Reset:      page.Reset,
	})
}

func (h *Handler) getAuthorizedCollectionItem(w http.ResponseWriter, r *http.Request) {
	item, ok := h.authorizedCollectionItem(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, readerItem(item))
}

func (h *Handler) issueCollectionContentTicket(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	collectionID, itemID := r.PathValue("collectionID"), r.PathValue("itemID")
	if !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, itemID, "item ID") {
		return
	}
	identity, _ := r.Context().Value(collectionReaderIdentityKey{}).(collectionReaderIdentity)
	issued, err := h.service.IssueCollectionContentTicket(r.Context(), collectionID, itemID, identity.Subject, identity.TokenExpiresAt)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, issued)
}

func (h *Handler) collectionContent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	collectionID, itemID := r.PathValue("collectionID"), r.PathValue("itemID")
	if !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, itemID, "item ID") {
		return
	}
	metadata, err := h.service.AuthorizedCollectionContentMetadata(r.Context(), collectionID, itemID, collectionReaderSubject(r))
	if err != nil {
		handleError(w, err)
		return
	}
	h.serveCollectionDownload(w, r, metadata)
}

func (h *Handler) ticketContent(w http.ResponseWriter, r *http.Request) {
	ticket, _ := r.Context().Value(contentTicketKey{}).(string)
	identity, _ := parseCollectionReaderIdentity(r)
	metadata, err := h.service.ContentTicketMetadataForSubject(r.Context(), ticket, identity.Subject)
	if err != nil {
		if errors.Is(err, assets.ErrUnauthorized) || errors.Is(err, assets.ErrForbidden) || errors.Is(err, assets.ErrNotFound) || errors.Is(err, assets.ErrInvalidInput) {
			writeError(w, http.StatusUnauthorized, "AST_INVALID_TICKET", "content ticket is invalid")
			return
		}
		handleError(w, err)
		return
	}
	h.serveCollectionDownload(w, r, metadata)
}

func (h *Handler) authorizedCollectionItem(w http.ResponseWriter, r *http.Request) (assets.CollectionItem, bool) {
	collectionID, itemID := r.PathValue("collectionID"), r.PathValue("itemID")
	if !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, itemID, "item ID") {
		return assets.CollectionItem{}, false
	}
	item, err := h.service.GetAuthorizedCollectionItem(r.Context(), collectionID, itemID, collectionReaderSubject(r))
	if err != nil {
		handleError(w, err)
		return assets.CollectionItem{}, false
	}
	return item, true
}

type collectionReaderItem struct {
	SourceExpiresAt time.Time `json:"sourceExpiresAt,omitzero"`
	ID              string    `json:"id"`
	CollectionID    string    `json:"collectionId"`
	RemoteItemID    string    `json:"remoteItemId"`
	DisplayName     string    `json:"displayName"`
	SourceRevision  string    `json:"sourceRevision"`
	CreatedRevision int64     `json:"createdRevision"`
	UpdatedRevision int64     `json:"updatedRevision"`
	DeletedRevision int64     `json:"deletedRevision,omitempty"`
	MIMEType        string    `json:"mimeType,omitempty"`
	SizeBytes       int64     `json:"sizeBytes,omitempty"`
	ETag            string    `json:"etag,omitempty"`
	CreatedAt       time.Time `json:"createdAt"`
	UpdatedAt       time.Time `json:"updatedAt"`
	DeletedAt       time.Time `json:"deletedAt,omitempty"`
}

type collectionReaderCollection struct {
	SourceGroupName     string    `json:"sourceGroupName,omitempty"`
	SourcePolicyVersion int       `json:"sourcePolicyVersion,omitempty"`
	ACLRevision         int64     `json:"aclRevision,omitempty"`
	BindingGeneration   int64     `json:"bindingGeneration,omitempty"`
	ID                  string    `json:"id"`
	Namespace           string    `json:"namespace"`
	Name                string    `json:"name"`
	Revision            int64     `json:"revision"`
	CreatedAt           time.Time `json:"createdAt"`
	UpdatedAt           time.Time `json:"updatedAt"`
}

type collectionReaderPage struct {
	Incomplete  bool                         `json:"incomplete,omitempty"`
	Collections []collectionReaderCollection `json:"collections"`
	Cursor      string                       `json:"cursor,omitempty"`
	HasMore     bool                         `json:"hasMore"`
}

type collectionReaderChangePage struct {
	Collection collectionReaderCollection   `json:"collection"`
	Items      []collectionReaderItem       `json:"items"`
	Tombstones []assets.CollectionTombstone `json:"tombstones"`
	Cursor     string                       `json:"cursor"`
	HasMore    bool                         `json:"hasMore"`
	Reset      bool                         `json:"reset"`
}

func readerCollection(collection assets.Collection) collectionReaderCollection {
	value := collectionReaderCollection{
		ID: collection.ID, Namespace: collection.Namespace, Name: collection.Name, Revision: collection.Revision,
		CreatedAt: collection.CreatedAt, UpdatedAt: collection.UpdatedAt,
	}
	if collection.SourcePolicyVersion > 0 {
		value.SourceGroupName = collection.SourceGroupName
		value.SourcePolicyVersion = collection.SourcePolicyVersion
		value.ACLRevision = collection.ACLRevision
		value.BindingGeneration = collection.BindingGeneration
	}
	return value
}

func readerItem(item assets.CollectionItem) collectionReaderItem {
	return collectionReaderItem{
		SourceExpiresAt: item.SourceExpiresAt,
		ID:              item.ID,
		CollectionID:    item.CollectionID,
		RemoteItemID:    item.RemoteItemID,
		DisplayName:     item.DisplayName,
		SourceRevision:  item.SourceRevision,
		CreatedRevision: item.CreatedRevision,
		UpdatedRevision: item.UpdatedRevision,
		DeletedRevision: item.DeletedRevision,
		MIMEType:        item.MIMEType,
		SizeBytes:       item.SizeBytes,
		ETag:            item.ETag,
		CreatedAt:       item.CreatedAt,
		UpdatedAt:       item.UpdatedAt,
		DeletedAt:       item.DeletedAt,
	}
}

func collectionListLimit(w http.ResponseWriter, r *http.Request) (int, bool) {
	value := r.URL.Query().Get("limit")
	if value == "" {
		return 0, true
	}
	limit, err := strconv.Atoi(value)
	if err != nil || limit <= 0 || limit > 100 {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid limit")
		return 0, false
	}
	return limit, true
}

func (h *Handler) getManagedCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	if !validOpaqueID(id) {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid collection ID")
		return
	}
	value, err := h.service.GetManagedCollection(r.Context(), id, authenticatedCaller(r))
	if err != nil {
		handleError(w, err)
		return
	}
	if err := h.recordAccess(r.Context(), "asset.collection.read", id, nil); err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) listManagedCollectionItems(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collectionID")
	if !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	limit, ok := collectionListLimit(w, r)
	if !ok {
		return
	}
	page, err := h.service.ListManagedCollectionItems(r.Context(), collectionID, authenticatedCaller(r), r.URL.Query().Get("q"), r.URL.Query().Get("cursor"), limit, r.URL.Query().Get("sort"), r.URL.Query().Get("direction"))
	if err != nil {
		handleError(w, err)
		return
	}
	if err := h.recordAccess(r.Context(), "asset.collection_items.list", collectionID, nil); err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (h *Handler) issueManagedContentTickets(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	collectionID := r.PathValue("collectionID")
	if !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	var input struct {
		ItemIDs []string `json:"itemIds"`
	}
	if !decodeJSON(w, r, &input) {
		return
	}
	batch, err := h.service.IssueManagedContentTickets(r.Context(), collectionID, authenticatedCaller(r), input.ItemIDs, 5*time.Minute)
	if err != nil {
		handleError(w, err)
		return
	}
	metadata := auditclient.Metadata{"normalizedUniqueItemCount": len(batch.Tickets) + len(batch.UnavailableItemIDs)}
	if err := h.recordAccess(r.Context(), "asset.collection_item.ticket.issue", collectionID, metadata); err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, batch)
}

func (h *Handler) updateCollectionRetention(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	var input assets.UpdateCollectionRetentionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.CollectionID, input.CallerService, input.IdempotencyKey = collectionID, caller, key
	collection, err := h.service.UpdateCollectionRetention(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, collection)
}

func (h *Handler) createCollection(w http.ResponseWriter, r *http.Request) {
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok {
		return
	}
	var input assets.CreateCollectionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if !validBytes(input.Name, 120) {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid collection name")
		return
	}
	input.CallerService, input.IdempotencyKey = caller, key
	value, err := h.service.CreateCollection(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, value)
}

func (h *Handler) renameCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, id, "collection ID") {
		return
	}
	var input assets.RenameCollectionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.Name = strings.TrimSpace(input.Name)
	if !validBytes(input.Name, 120) {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid collection name")
		return
	}
	input.CollectionID, input.CallerService, input.IdempotencyKey = id, caller, key
	value, err := h.service.RenameCollection(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) deleteCollection(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, id, "collection ID") {
		return
	}
	value, err := h.service.DeleteCollection(r.Context(), assets.DeleteCollectionInput{CollectionID: id, CallerService: caller, IdempotencyKey: key})
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) addBatchReaders(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, id, "collection ID") {
		return
	}
	var in assets.BatchReadersInput
	if !decodeJSON(w, r, &in) {
		return
	}
	in.CollectionID, in.CallerService, in.IdempotencyKey = id, caller, key
	in.ActorUserID, in.RequestID = strings.TrimSpace(r.Header.Get("X-HHC-Actor-ID")), strings.TrimSpace(r.Header.Get("X-HHC-Request-ID"))
	revision, err := h.service.AddBatchReaders(r.Context(), in)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int64{"aclRevision": revision})
}

func (h *Handler) addCollectionACL(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, id, "collection ID") {
		return
	}
	var input assets.AddCollectionACLInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.CollectionID, input.CallerService, input.ActorUserID, input.RequestID, input.IdempotencyKey = id, caller, strings.TrimSpace(r.Header.Get("X-HHC-Actor-ID")), strings.TrimSpace(r.Header.Get("X-HHC-Request-ID")), key
	value, err := h.service.AddCollectionACL(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, value)
}

func (h *Handler) revokeCollectionACL(w http.ResponseWriter, r *http.Request) {
	collectionID, aclID := r.PathValue("collectionID"), r.PathValue("aclID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, aclID, "ACL ID") {
		return
	}
	revision, valid := sourceACLRevision(w, r)
	if !valid {
		return
	}
	value, err := h.service.RevokeCollectionACL(r.Context(), assets.RevokeCollectionACLInput{
		CollectionID: collectionID, ACLID: aclID, CallerService: caller, ExpectedACLRevision: revision,
		ActorUserID: strings.TrimSpace(r.Header.Get("X-HHC-Actor-ID")), RequestID: strings.TrimSpace(r.Header.Get("X-HHC-Request-ID")), IdempotencyKey: key,
	})
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) addCollectionItem(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, id, "collection ID") {
		return
	}
	var input assets.AddCollectionItemInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.DisplayName = strings.TrimSpace(input.DisplayName)
	if !validOpaqueID(input.AssetID) || !validBytes(input.RemoteItemID, 255) || !validBytes(input.DisplayName, 255) {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid collection item")
		return
	}
	input.CollectionID, input.CallerService, input.IdempotencyKey = id, caller, key
	value, err := h.service.AddCollectionItem(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, value)
}

func (h *Handler) deleteCollectionItem(w http.ResponseWriter, r *http.Request) {
	collectionID, itemID := r.PathValue("collectionID"), r.PathValue("itemID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, itemID, "item ID") {
		return
	}
	value, err := h.service.DeleteCollectionItem(r.Context(), assets.DeleteCollectionItemInput{CollectionID: collectionID, ItemID: itemID, CallerService: caller, IdempotencyKey: key})
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) setCollectionItemsRetention(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	var input assets.SetCollectionItemsRetentionInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.CollectionID, input.CallerService, input.IdempotencyKey = collectionID, caller, key
	if err := h.service.SetCollectionItemsRetention(r.Context(), input); err != nil {
		handleError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) deleteCollectionItems(w http.ResponseWriter, r *http.Request) {
	collectionID := r.PathValue("collectionID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") {
		return
	}
	var input assets.DeleteCollectionItemsInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.CollectionID, input.CallerService, input.IdempotencyKey = collectionID, caller, key
	value, err := h.service.DeleteCollectionItems(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func (h *Handler) renameCollectionItem(w http.ResponseWriter, r *http.Request) {
	collectionID, itemID := r.PathValue("collectionID"), r.PathValue("itemID")
	caller, key, ok := collectionMutationIdentity(w, r)
	if !ok || !requireOpaqueID(w, collectionID, "collection ID") || !requireOpaqueID(w, itemID, "item ID") {
		return
	}
	var input assets.RenameCollectionItemInput
	if !decodeJSON(w, r, &input) {
		return
	}
	input.CollectionID, input.ItemID, input.CallerService, input.IdempotencyKey = collectionID, itemID, caller, key
	value, err := h.service.RenameCollectionItem(r.Context(), input)
	if err != nil {
		handleError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, value)
}

func collectionMutationIdentity(w http.ResponseWriter, r *http.Request) (string, string, bool) {
	rawKey := r.Header.Get("Idempotency-Key")
	key := strings.TrimSpace(rawKey)
	if key == "" || len(rawKey) > 128 {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid Idempotency-Key")
		return "", "", false
	}
	return authenticatedCaller(r), key, true
}

func requireOpaqueID(w http.ResponseWriter, value, name string) bool {
	if validOpaqueID(value) {
		return true
	}
	writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid "+name)
	return false
}

func validOpaqueID(value string) bool {
	return strings.TrimSpace(value) != "" && len(value) <= 255
}

func validBytes(value string, limit int) bool {
	return value != "" && len(value) <= limit
}

func (h *Handler) requireOwnedAsset(w http.ResponseWriter, r *http.Request) bool {
	_, ok := h.ownedAsset(w, r)
	return ok
}

func (h *Handler) ownedAsset(w http.ResponseWriter, r *http.Request) (assets.Asset, bool) {
	asset, err := h.service.GetAsset(r.Context(), r.PathValue("assetID"))
	if err != nil {
		handleError(w, err)
		return assets.Asset{}, false
	}
	if requestService(r) == extractorCaller && !extractorAssetAllowed(r, asset) {
		handleError(w, assets.ErrNotFound)
		return assets.Asset{}, false
	}
	if asset.OwnerService != callerFromRequest(r, h.allowDevCallerHeader) {
		writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "caller does not own this asset")
		return assets.Asset{}, false
	}
	return asset, true
}

func (h *Handler) publicDownload(w http.ResponseWriter, r *http.Request) {
	h.servePublicDownload(w, r, "")
}

func (h *Handler) publicDerivativeDownload(w http.ResponseWriter, r *http.Request) {
	h.servePublicDownload(w, r, r.PathValue("variant"))
}

func (h *Handler) servePublicDownload(w http.ResponseWriter, r *http.Request, variant string) {
	started := time.Now()
	metadata, err := h.service.PublicMetadata(r.Context(), r.PathValue("assetID"), variant)
	telemetry.RecordPhase(r.Context(), "metadata", time.Since(started), err != nil)
	if err != nil {
		handleError(w, err)
		return
	}
	h.serveDownload(w, r, metadata)
}

func (h *Handler) serveDownload(w http.ResponseWriter, r *http.Request, metadata assets.PublicDownloadMetadata) {
	h.serveBoundDownload(w, r, metadata, h.service.OpenPublicMetadata)
}

func (h *Handler) serveBoundDownload(w http.ResponseWriter, r *http.Request, metadata assets.PublicDownloadMetadata,
	open func(context.Context, assets.PublicDownloadMetadata, assets.ByteRange) (assets.BlobDownload, error),
) {
	if err := h.service.CheckContentDeadline(metadata); err != nil {
		handleError(w, err)
		return
	}
	if matchesETag(r.Header.Get("If-None-Match"), metadata.ETag) {
		setPublicHeaders(w, metadata, -1, requestedDownloadName(r, metadata.FileName))
		w.WriteHeader(http.StatusNotModified)
		return
	}
	rangeValue := r.Header.Get("Range")
	if rangeValue != "" && !matchesIfRange(r.Header.Get("If-Range"), metadata) {
		rangeValue = ""
	}
	requested, partial, err := parseRange(rangeValue)
	if err != nil {
		writeUnsatisfiedRange(w, metadata.Size)
		return
	}
	contentLength := metadata.Size
	contentRange := ""
	if partial {
		requested, contentLength, err = resolveRange(requested, metadata.Size)
		if err != nil {
			writeUnsatisfiedRange(w, metadata.Size)
			return
		}
		end := requested.Offset + contentLength - 1
		contentRange = fmt.Sprintf("bytes %d-%d/%d", requested.Offset, end, metadata.Size)
	}
	if r.Method == http.MethodHead {
		setPublicHeaders(w, metadata, contentLength, requestedDownloadName(r, metadata.FileName))
		if partial {
			w.Header().Set("Content-Range", contentRange)
			w.WriteHeader(http.StatusPartialContent)
		}
		return
	}
	download, err := open(r.Context(), metadata, requested)
	if err != nil {
		handleError(w, err)
		return
	}
	defer download.Body.Close()
	setPublicHeaders(w, metadata, contentLength, requestedDownloadName(r, metadata.FileName))
	if partial {
		w.Header().Set("Content-Range", contentRange)
		w.WriteHeader(http.StatusPartialContent)
	}
	copyStarted := time.Now()
	_, copyErr := io.Copy(w, download.Body)
	telemetry.RecordPhase(r.Context(), "stream_copy", time.Since(copyStarted), copyErr != nil)
}

func (h *Handler) serveCollectionDownload(w http.ResponseWriter, r *http.Request, metadata assets.PublicDownloadMetadata) {
	if !metadata.SourceExpiresAt.IsZero() {
		w.Header().Set("X-HHC-Source-Expires-At", metadata.SourceExpiresAt.UTC().Format(time.RFC3339Nano))
	}
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Accept-Ranges", "bytes")
	if metadata.ETag != "" {
		w.Header().Set("ETag", metadata.ETag)
	}
	h.serveDownload(w, r, metadata)
}

func setPublicHeaders(w http.ResponseWriter, metadata assets.PublicDownloadMetadata, contentLength int64, fileName string) {
	w.Header().Set("Content-Type", metadata.ContentType)
	disposition := "inline"
	if metadata.ContentType == "image/svg+xml" && !metadata.SourceExpiresAt.IsZero() {
		disposition = "attachment"
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")
	}
	if fileName != "" {
		w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": fileName}))
	}
	w.Header().Set("Accept-Ranges", "bytes")
	w.Header().Set("Cache-Control", metadata.CacheControl)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if contentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(contentLength, 10))
	}
	if metadata.ETag != "" {
		w.Header().Set("ETag", metadata.ETag)
	}
	if !metadata.LastModified.IsZero() {
		w.Header().Set("Last-Modified", metadata.LastModified.UTC().Format(http.TimeFormat))
	}
}

func requestedDownloadName(r *http.Request, fallback string) string {
	requested := strings.TrimSpace(r.URL.Query().Get("filename"))
	if requested == "" || !strings.EqualFold(filepath.Ext(requested), filepath.Ext(fallback)) {
		return fallback
	}
	requested = strings.Map(func(value rune) rune {
		if value < 32 || strings.ContainsRune(`<>:"/\|?*`, value) {
			return '-'
		}
		return value
	}, requested)
	requested = strings.Trim(strings.TrimSpace(requested), ".")
	runes := []rune(requested)
	if len(runes) > 180 {
		requested = string(runes[:180-len([]rune(filepath.Ext(requested)))]) + filepath.Ext(requested)
	}
	if requested == "" || requested == filepath.Ext(requested) {
		return fallback
	}
	return requested
}

func writeUnsatisfiedRange(w http.ResponseWriter, total int64) {
	w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	writeError(w, http.StatusRequestedRangeNotSatisfiable, "AST_INVALID_RANGE", "invalid range")
}

func resolveRange(requested assets.ByteRange, total int64) (assets.ByteRange, int64, error) {
	if requested.Suffix > 0 {
		if total <= 0 {
			return assets.ByteRange{}, 0, fmt.Errorf("suffix range for empty content")
		}
		count := min(requested.Suffix, total)
		return assets.ByteRange{Offset: total - count, Count: count}, count, nil
	}
	if requested.Offset >= total {
		return assets.ByteRange{}, 0, fmt.Errorf("range starts beyond content")
	}
	count := requested.Count
	remaining := total - requested.Offset
	if count == 0 || count > remaining {
		count = remaining
	}
	requested.Count = count
	return requested, count, nil
}

func matchesETag(value, current string) bool {
	if value == "" || current == "" {
		return false
	}
	current = strings.TrimPrefix(strings.TrimSpace(current), "W/")
	for _, candidate := range strings.Split(value, ",") {
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || strings.TrimPrefix(candidate, "W/") == current {
			return true
		}
	}
	return false
}

func matchesIfRange(value string, metadata assets.PublicDownloadMetadata) bool {
	value = strings.TrimSpace(value)
	if value == "" {
		return true
	}
	if strings.HasPrefix(value, "W/") {
		return false
	}
	current := strings.TrimSpace(metadata.ETag)
	if strings.HasPrefix(value, `"`) {
		return !strings.HasPrefix(current, "W/") && value == current
	}
	date, err := http.ParseTime(value)
	if err != nil || metadata.LastModified.IsZero() {
		return false
	}
	return !metadata.LastModified.UTC().Truncate(time.Second).After(date.UTC())
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) bool {
	return decodeJSONLimit(w, r, destination, 1<<20)
}
func decodeJSONLimit(w http.ResponseWriter, r *http.Request, destination any, limit int64) bool {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid request body")
		return false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", "invalid request body")
		return false
	}
	return true
}
func handleError(w http.ResponseWriter, err error) {
	var sourceError *assets.SourceAccessError
	if errors.As(err, &sourceError) {
		writeSourceError(w, sourceError)
		return
	}

	switch {
	case errors.Is(err, assets.ErrRecordingSourceTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "source_too_large", "recording source exceeds 50GB")
	case errors.Is(err, assets.ErrRecordingPackageTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "package_too_large", "recording package exceeds 10GB")
	case errors.Is(err, assets.ErrRecordingPackageEstimateTooLarge):
		writeError(w, http.StatusUnprocessableEntity, "package_size_estimate_exceeded", "estimated recording package exceeds 10GB")
	case errors.Is(err, assets.ErrInvalidInput), errors.Is(err, assets.ErrInvalidUpload):
		writeError(w, http.StatusBadRequest, "AST_INVALID_REQUEST", err.Error())
	case errors.Is(err, assets.ErrForbidden):
		writeError(w, http.StatusForbidden, "AST_FORBIDDEN", "operation is not allowed")
	case errors.Is(err, assets.ErrUnauthorized):
		writeError(w, http.StatusUnauthorized, "AST_UNAUTHORIZED", "authentication is invalid")
	case errors.Is(err, assets.ErrConflict):
		writeError(w, http.StatusConflict, "AST_CONFLICT", "idempotency key conflicts with an existing request")
	case errors.Is(err, assets.ErrNotFound):
		writeError(w, http.StatusNotFound, "AST_NOT_FOUND", "asset not found")
	case errors.Is(err, assets.ErrAuditUnavailable):
		writeError(w, http.StatusServiceUnavailable, "AST_AUDIT_UNAVAILABLE", "audit logging is unavailable")
	case errors.Is(err, assets.ErrRecordingStorageUnavailable):
		writeError(w, http.StatusServiceUnavailable, "AST_UNAVAILABLE", "recording source storage is unavailable")
	default:
		writeError(w, http.StatusInternalServerError, "AST_INTERNAL", "internal error")
	}
}
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}
func parseRange(value string) (assets.ByteRange, bool, error) {
	if value == "" {
		return assets.ByteRange{}, false, nil
	}
	if !strings.HasPrefix(value, "bytes=") || strings.Contains(value, ",") {
		return assets.ByteRange{}, false, fmt.Errorf("invalid range")
	}
	parts := strings.Split(strings.TrimPrefix(value, "bytes="), "-")
	if len(parts) != 2 {
		return assets.ByteRange{}, false, fmt.Errorf("invalid range")
	}
	if parts[0] == "" {
		suffix, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || suffix <= 0 {
			return assets.ByteRange{}, false, fmt.Errorf("invalid range")
		}
		return assets.ByteRange{Suffix: suffix}, true, nil
	}
	start, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || start < 0 {
		return assets.ByteRange{}, false, fmt.Errorf("invalid range")
	}
	count := int64(0)
	if parts[1] != "" {
		end, err := strconv.ParseInt(parts[1], 10, 64)
		if err != nil || end < start {
			return assets.ByteRange{}, false, fmt.Errorf("invalid range")
		}
		count = end - start + 1
		if count <= 0 {
			return assets.ByteRange{}, false, fmt.Errorf("invalid range")
		}
	}
	return assets.ByteRange{Offset: start, Count: count}, true, nil
}
func requestID(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, id := diagnostics.HTTPContext(r.Context(), r.Header)
		w.Header().Set("X-HHC-Request-ID", id)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func callerFromRequest(r *http.Request, allowDevelopmentHeader bool) string {
	if caller := authenticatedCaller(r); caller != "" {
		return caller
	}
	if caller := strings.TrimSpace(r.Header.Get("Dapr-Caller-App-Id")); caller != "" {
		return caller
	}
	if allowDevelopmentHeader {
		return strings.TrimSpace(r.Header.Get("X-Internal-Caller-App-Id"))
	}
	return ""
}

func authenticatedCaller(r *http.Request) string {
	caller, _ := r.Context().Value(callerContextKey{}).(string)
	return caller
}

type collectionReaderIdentity struct {
	Subject        assets.CollectionSubject
	TokenID        string
	TokenExpiresAt time.Time
	SessionID      string
	AuthProvider   string
}

type collectionReaderIdentityKey struct{}
type contentTicketKey struct{}

func parseCollectionReaderIdentity(r *http.Request) (collectionReaderIdentity, bool) {
	userID := strings.TrimSpace(r.Header.Get("X-HHC-User-ID"))
	expires, err := strconv.ParseInt(strings.TrimSpace(r.Header.Get("X-HHC-Token-Expires-At")), 10, 64)
	if userID == "" || err != nil || expires <= 0 {
		return collectionReaderIdentity{}, false
	}
	roleIDs := []string{}
	seen := map[string]bool{}
	for _, value := range strings.Split(r.Header.Get("X-HHC-Role-IDs"), ",") {
		value = strings.TrimSpace(value)
		if value != "" && !seen[value] {
			seen[value] = true
			roleIDs = append(roleIDs, value)
		}
	}
	version := 0
	if values := r.Header.Values("X-HHC-Source-Policy-Version"); len(values) == 1 && values[0] == "1" {
		version = 1
	}
	return collectionReaderIdentity{
		Subject: assets.CollectionSubject{UserID: userID, RoleIDs: roleIDs, SourcePolicyVersion: version}, TokenID: strings.TrimSpace(r.Header.Get("X-HHC-Token-ID")),
		TokenExpiresAt: time.Unix(expires, 0).UTC(), SessionID: strings.TrimSpace(r.Header.Get("X-HHC-Session-ID")),
		AuthProvider: strings.TrimSpace(r.Header.Get("X-HHC-Auth-Provider")),
	}, true
}

func collectionReaderSubject(r *http.Request) assets.CollectionSubject {
	identity, _ := r.Context().Value(collectionReaderIdentityKey{}).(collectionReaderIdentity)
	return identity.Subject
}

type callerContextKey struct{}

type serviceContextKey struct{}
