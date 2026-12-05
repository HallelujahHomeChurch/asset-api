package assets

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"regexp"
	"strings"
	"time"
)

var mediaID = regexp.MustCompile(`^[a-zA-Z0-9-]{1,80}$`)
var recordingFinalPrefix = regexp.MustCompile(`^recordings/packages/[a-zA-Z0-9-]{1,80}/final/[a-zA-Z0-9-]{1,80}/$`)

type RecordingSigner struct {
	key    *ecdsa.PrivateKey
	kid    string
	issuer string
}

type RecordingGrant struct {
	ExchangeCredential string    `json:"exchangeCredential"`
	ExpiresAt          time.Time `json:"expiresAt"`
}

func NewRecordingSigner(privatePEM []byte, kid, issuer string) (*RecordingSigner, error) {
	block, _ := pem.Decode(privatePEM)
	if block == nil || !mediaID.MatchString(kid) || issuer == "" {
		return nil, ErrInvalidInput
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*ecdsa.PrivateKey)
	if err != nil || !ok || key.Curve != elliptic.P256() {
		return nil, ErrInvalidInput
	}
	return &RecordingSigner{key: key, kid: kid, issuer: issuer}, nil
}

func (s *RecordingSigner) IssuePackage(p RecordingPackage, scopeID string, recordingExpiry, now time.Time) (RecordingGrant, error) {
	return s.issuePackage(p, scopeID, recordingExpiry, now, nil)
}
func (s *RecordingSigner) issuePackage(p RecordingPackage, scopeID string, recordingExpiry, now time.Time, policy *RecordingBroadcastRange) (RecordingGrant, error) {
	if !mediaID.MatchString(p.ID) || !mediaID.MatchString(p.RecordingID) || !mediaID.MatchString(scopeID) || p.State != "ready" || p.OwnerService != "hhc-web-api" || p.ReadyAt == nil || (!p.PermanentRetention && p.MediaExpiresAt == nil) || !recordingFinalPrefix.MatchString(p.FinalPrefix) || strings.Split(p.FinalPrefix, "/")[2] != p.ID {
		return RecordingGrant{}, ErrInvalidInput
	}
	if p.MediaExpiresAt != nil && p.MediaExpiresAt.Before(recordingExpiry) {
		recordingExpiry = *p.MediaExpiresAt
	}
	claims := map[string]any{"recordingId": p.RecordingID, "packageId": p.ID, "scopeId": scopeID}
	if policy != nil {
		if err := ValidateBroadcastRangeChange(nil, *policy); err != nil {
			return RecordingGrant{}, err
		}
		if policy.RecordingID != p.RecordingID || policy.StartSequence == nil || policy.EndSequenceExclusive == nil || policy.Revoked || policy.MemberState != "vod" {
			return RecordingGrant{}, ErrConflict
		}
		claims["purpose"] = "member"
		claims["broadcastEpoch"] = policy.Epoch
		claims["rangeRevision"] = policy.RangeRevision
	}
	return s.issue(claims, map[string]any{"prefix": p.FinalPrefix}, recordingExpiry, now)
}

func (s *RecordingSigner) IssueBroadcastPackage(p RecordingPackage, scope string, expiry, now time.Time, policy RecordingBroadcastRange) (RecordingGrant, error) {
	return s.issuePackage(p, scope, expiry, now, &policy)
}

func (s *RecordingSigner) issue(base, resource map[string]any, recordingExpiry, now time.Time) (RecordingGrant, error) {
	now = now.UTC()
	expiry := now.Add(time.Hour)
	if recordingExpiry.Before(expiry) {
		expiry = recordingExpiry.UTC()
	}
	// Return the same deadline enforced by the signed JWT, including retention caps.
	expiry = expiry.Truncate(time.Second)
	if expiry.Unix() <= now.Unix() {
		return RecordingGrant{}, ErrForbidden
	}
	base["iss"], base["aud"], base["nbf"] = s.issuer, "hhc-media", now.Unix()
	playback := cloneClaims(base)
	playback["typ"] = "playback"
	playback["exp"] = expiry.Unix()
	for key, value := range resource {
		playback[key] = value
	}
	playbackToken, err := s.sign(playback)
	if err != nil {
		return RecordingGrant{}, err
	}
	if len(playbackToken) > 3072 {
		return RecordingGrant{}, ErrInvalidInput
	}
	exchangeExpiry := now.Add(time.Minute)
	if expiry.Before(exchangeExpiry) {
		exchangeExpiry = expiry
	}
	exchange := cloneClaims(base)
	exchange["typ"] = "exchange"
	exchange["exp"] = exchangeExpiry.Unix()
	exchange["playback"] = playbackToken
	exchangeToken, err := s.sign(exchange)
	if err != nil {
		return RecordingGrant{}, err
	}
	if len(exchangeToken) > 8192 {
		return RecordingGrant{}, ErrInvalidInput
	}
	return RecordingGrant{ExchangeCredential: exchangeToken, ExpiresAt: expiry}, nil
}

func cloneClaims(source map[string]any) map[string]any {
	copy := make(map[string]any, len(source)+3)
	for key, value := range source {
		copy[key] = value
	}
	return copy
}

func (s *RecordingSigner) sign(claims map[string]any) (string, error) {
	header, err := json.Marshal(map[string]string{"alg": "ES256", "kid": s.kid, "typ": "JWT"})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	input := base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload)
	hash := sha256.Sum256([]byte(input))
	r, ss, err := ecdsa.Sign(rand.Reader, s.key, hash[:])
	if err != nil {
		return "", errors.New("sign recording grant")
	}
	signature := make([]byte, 64)
	r.FillBytes(signature[:32])
	ss.FillBytes(signature[32:])
	return input + "." + base64.RawURLEncoding.EncodeToString(signature), nil
}

// GrantLive runs signing and the cleanup fence in the same owner transaction.
// CMS owns membership and stopped-scope policy; Asset independently bounds bytes and time.
func (s *RecordingCaptureService) GrantLive(ctx context.Context, signer *RecordingSigner, id, recording, user, scope string, requested time.Time) (RecordingGrant, error) {
	return s.grantLive(ctx, signer, id, recording, user, scope, 0, false, requested)
}
func (s *RecordingCaptureService) GrantPreview(ctx context.Context, signer *RecordingSigner, id, recording, user, scope string, epoch int64, requested time.Time) (RecordingGrant, error) {
	if epoch < 1 || epoch > BroadcastMaxRevision {
		return RecordingGrant{}, ErrInvalidInput
	}
	return s.grantLive(ctx, signer, id, recording, user, scope, epoch, true, requested)
}
func (s *RecordingCaptureService) grantLive(ctx context.Context, signer *RecordingSigner, id, recording, user, scope string, epoch int64, preview bool, requested time.Time) (RecordingGrant, error) {
	var grant RecordingGrant
	if signer == nil {
		return grant, errors.New("live signer unavailable")
	}
	if !captureUUID.MatchString(recording) || !captureUUID.MatchString(user) || !captureUUID.MatchString(scope) || requested.IsZero() {
		return grant, ErrInvalidInput
	}
	_, err := s.repository.WithCaptureGrant(ctx, id, func(c *RecordingCapture, repo RecordingBroadcastReader) error {
		now := s.now().UTC()
		if c.RecordingID != recording {
			return ErrForbidden
		}
		if !now.Before(c.ExpiresAt) {
			return ErrCaptureExpired
		}
		if c.TerminalAt != nil || (c.State != "uploading" && c.State != "freezing" && c.State != "validating" && c.State != "ready") || c.Progress.LastSequence < 2 {
			return ErrConflict
		}
		expiry := now.Add(5 * time.Minute)
		for _, deadline := range []time.Time{requested, c.ExpiresAt} {
			if deadline.Before(expiry) {
				expiry = deadline
			}
		}
		if c.Progress.Ended {
			if c.Progress.EndedAt == nil {
				return ErrConflict
			}
			replay := c.Progress.EndedAt.Add(time.Duration(c.Progress.MediaEndSeconds*float64(time.Second)) + 30*time.Minute)
			if replay.Before(expiry) {
				expiry = replay
			}
		}
		if expiry.Unix() <= now.Unix() {
			return ErrCaptureExpired
		}
		var err error
		claims := map[string]any{"recordingId": recording, "captureId": c.ID, "scopeId": scope, "userId": user}
		if c.BroadcastEpoch > 0 {
			if repo == nil {
				return errors.New("broadcast ranges unavailable")
			}
			policy, err := repo.GetBroadcastRange(ctx, c.ID)
			if err != nil {
				return err
			}
			if policy == nil {
				return ErrConflict
			}
			if preview {
				if epoch != c.BroadcastEpoch {
					return ErrConflict
				}
				claims["purpose"] = "staff-preview"
			} else {
				projection, err := repo.GetBroadcastProjection(ctx, c.ID)
				if err != nil {
					return err
				}
				verifiedLive := projection.State == "ready" || projection.State == "pending" && policy.StartSequence != nil && *policy.StartSequence <= c.Progress.LastSequence && policy.EndSequenceExclusive != nil && *policy.EndSequenceExclusive > c.Progress.LastSequence+1
				if policy.Revoked || policy.MemberState == "blocked" || !verifiedLive {
					return ErrConflict
				}
				claims["purpose"] = "member"
			}
			claims["broadcastEpoch"] = policy.Epoch
			claims["rangeRevision"] = policy.RangeRevision
		} else if preview {
			return ErrConflict
		}
		grant, err = signer.issue(claims, map[string]any{"prefix": "recordings/captures/" + c.ID + "/final/"}, expiry, now)
		if err != nil {
			return err
		}
		if c.ReadGrantUntil == nil || c.ReadGrantUntil.Before(grant.ExpiresAt) {
			c.ReadGrantUntil = &grant.ExpiresAt
		}
		return nil
	})
	return grant, err
}
func (s *RecordingCaptureService) LiveProgress(ctx context.Context, id, actor string) (RecordingLiveProgress, error) {
	c, err := s.observeCapture(ctx, id, "", 1)
	if err == nil {
		err = captureOwner(c, actor)
	}
	return c.Progress, err
}
