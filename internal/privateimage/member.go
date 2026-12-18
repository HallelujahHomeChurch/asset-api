package privateimage

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
)

// Account stores only a wrapped version key. The clear KEK exists in this
// request only. Its envelope authenticates both the subject and photo version.
type memberKeys struct {
	key []byte
	ref Ref
}

func (k memberKeys) Wrap(ctx context.Context, dek []byte) ([]byte, error) {
	aead, err := imageCipher(k.key)
	if err != nil || len(dek) != 32 || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	return aead.Seal(nil, nil, dek, k.ref.binding()), nil
}
func (k memberKeys) Unwrap(ctx context.Context, envelope []byte) ([]byte, error) {
	aead, err := imageCipher(k.key)
	if err != nil || len(envelope) != 32+aead.Overhead() || ctx.Err() != nil {
		return nil, ErrUnavailable
	}
	return aead.Open(nil, nil, envelope, k.ref.binding())
}

// The authenticated wire format is a flat JSON object of unescaped ASCII
// identifiers and base64url values. Keep sensitive fields as slices of the
// caller's clearable buffer instead of materializing immutable key strings.
func memberFields(body []byte) (map[string][]byte, error) {
	body = bytes.TrimSpace(body)
	if len(body) < 2 || body[0] != '{' || !json.Valid(body) {
		return nil, ErrRejected
	}
	fields := make(map[string][]byte, 6)
	for item := range bytes.SplitSeq(body[1:len(body)-1], []byte(",")) {
		name, value, ok := bytes.Cut(item, []byte(":"))
		value = bytes.TrimSpace(value)
		if !ok || len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
			return nil, ErrRejected
		}
		value = value[1 : len(value)-1]
		if bytes.ContainsAny(value, "\"\\") {
			return nil, ErrRejected
		}
		switch name = bytes.TrimSpace(name); string(name) {
		case `"subjectId"`, `"version"`, `"action"`, `"grantId"`, `"imageBase64"`, `"wrappingKey"`:
			key := string(name[1 : len(name)-1])
			if _, dup := fields[key]; dup {
				return nil, ErrRejected
			}
			fields[key] = value
		default:
			return nil, ErrRejected
		}
	}
	return fields, nil
}

func (p Exchange) member(ctx context.Context, body []byte) ([]byte, error) {
	fields, err := memberFields(body)
	if err != nil {
		return nil, err
	}
	ref := Ref{Subject: parseID(string(fields["subjectId"])), Version: parseID(string(fields["version"]))}
	action := Action(fields["action"])
	id := string(fields["grantId"])
	image, hasImage := fields["imageBase64"]
	encoded, hasKey := fields["wrappingKey"]
	if ref.Subject == uuid.Nil || ref.Version == uuid.Nil || parseID(id) == uuid.Nil || hasImage != (action == Upload) || hasKey != (action != Delete) || (action != Upload && action != View && action != Delete) {
		return nil, ErrRejected
	}
	v := &Vault{objects: p.Objects, check: p.authority(ref, action, id)}
	if hasKey {
		if len(encoded) != encoding.EncodedLen(32) {
			return nil, ErrRejected
		}
		key := make([]byte, 32)
		defer clear(key)
		if n, err := encoding.Decode(key, encoded); err != nil || n != 32 {
			return nil, ErrRejected
		}
		v.keys = memberKeys{key, ref}
	}
	return v.respond(ctx, ref, action, image, true)
}

// This member-only path validates and re-encodes pixels. It neither performs
// antivirus scanning nor creates a scan result, asset record or grant.
func (v *Vault) storeMember(ctx context.Context, ref Ref, raw []byte) error {
	if err := v.authorize(ctx, ref, Upload); err != nil {
		return err
	}
	if len(raw) < 1 || len(raw) > MaxPhoto {
		return ErrRejected
	}
	switch http.DetectContentType(raw) {
	case "image/png":
		// Accept only non-interlaced, at most 8 bits per channel.
		if len(raw) < 33 || raw[24] > 8 || raw[28] != 0 {
			return ErrRejected
		}
	case "image/jpeg":
		if !baselineJPEG(raw) {
			return ErrRejected
		}
	default:
		return ErrRejected
	}
	jpeg, err := normalizeMember(raw)
	if err != nil {
		return err
	}
	defer clear(jpeg)
	return v.seal(ctx, ref, jpeg)
}
