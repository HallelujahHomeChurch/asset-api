package privateimage

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"hhc/asset-api/internal/clamav"
)

const (
	PhotoPath = "/priv/assets/passport-photo"
	checkPath = "/priv/account/v1/member-profile/passport-photo/check"
	MaxPhoto  = 2 << 20
	MaxBody   = (MaxPhoto*8+5)/6 + 512
)

var encoding = base64.RawURLEncoding.Strict()

// Exchange shares only the Account wire contract. Storage, checks, scanning
// and key service are supplied by the caller, with no fallback adapters.
type Exchange struct {
	Objects Objects
	Scanner clamav.Scanner
	Keys    Keys
	Check   func(context.Context, []byte) (time.Time, error)
}

func JSONOnly(h http.Header) bool {
	t, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	return len(h.Values("Content-Type")) == 1 && err == nil && t == "application/json" && len(h.Values("Content-Encoding")) == 0
}

// The two messages are flat. Decode exactly one object, rejecting duplicate,
// case-changed or extra keys even when their values would otherwise be ignored.
func readFields[T any](src io.Reader, allowed ...string) (map[string]T, error) {
	d := json.NewDecoder(src)
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return nil, ErrRejected
	}
	fields := map[string]T{}
	for d.More() {
		key, err := d.Token()
		name, ok := key.(string)
		if err != nil || !ok || !slices.Contains(allowed, name) {
			return nil, ErrRejected
		}
		var v *T
		if _, dup := fields[name]; dup || d.Decode(&v) != nil || v == nil {
			return nil, ErrRejected
		}
		fields[name] = *v
	}
	if tok, err := d.Token(); err != nil || tok != json.Delim('}') {
		return nil, ErrRejected
	}
	if _, err := d.Token(); err != io.EOF {
		return nil, ErrRejected
	}
	return fields, nil
}

func parseID(s string) uuid.UUID {
	id, err := uuid.Parse(s)
	if err != nil || id.String() != s {
		return uuid.Nil
	}
	return id
}

func (p Exchange) Execute(ctx context.Context, src io.Reader) ([]byte, error) {
	fields, err := readFields[string](src, "subjectId", "version", "action", "grantId", "imageBase64")
	if err != nil {
		return nil, err
	}
	var ref Ref
	ref.Subject = parseID(fields["subjectId"])
	ref.Version = parseID(fields["version"])
	if ref.Subject == uuid.Nil || ref.Version == uuid.Nil || parseID(fields["grantId"]) == uuid.Nil {
		return nil, ErrRejected
	}
	action := Action(fields["action"])
	image, sent := fields["imageBase64"]
	delete(fields, "imageBase64")
	if sent != (action == Upload) {
		return nil, ErrRejected
	}
	vault, err := New(p.Objects, p.Scanner, p.Keys, p.authority(ref, action, fields["grantId"]))
	if err != nil {
		return nil, err
	}
	return vault.respond(ctx, ref, action, []byte(image), false)
}

func (p Exchange) authority(ref Ref, action Action, grantID string) Authority {
	return func(ctx context.Context, r Ref, a Action) (time.Time, error) {
		if r != ref || a != action || p.Check == nil {
			return time.Time{}, ErrDenied
		}
		grant, err := json.Marshal(map[string]string{"subjectId": ref.Subject.String(), "version": ref.Version.String(), "action": string(action), "grantId": grantID})
		if err != nil {
			return time.Time{}, ErrDenied
		}
		defer clear(grant)
		return p.Check(ctx, grant)
	}
}
func (vault *Vault) respond(ctx context.Context, ref Ref, action Action, image []byte, member bool) ([]byte, error) {
	switch action {
	case Upload:
		if len(image) == 0 || len(image) > encoding.EncodedLen(MaxPhoto) || bytes.ContainsAny(image, "\r\n") {
			return nil, ErrRejected
		}
		raw := make([]byte, encoding.DecodedLen(len(image)))
		n, err := encoding.Decode(raw, image)
		defer clear(raw)
		if err != nil {
			return nil, ErrRejected
		}
		if member {
			return []byte("{}"), vault.storeMember(ctx, ref, raw[:n])
		}
		return []byte("{}"), vault.StoreLimited(ctx, ref, bytes.NewReader(raw[:n]), MaxPhoto)
	case Delete:
		return []byte("{}"), vault.Remove(ctx, ref)
	case View:
		jpeg, err := vault.Preview(ctx, ref)
		defer clear(jpeg)
		if err != nil {
			return nil, err
		}
		if len(jpeg) > MaxPhoto {
			return nil, ErrUnavailable
		}
		const prefix = `{"imageBase64":"`
		out := make([]byte, 0, len(prefix)+encoding.EncodedLen(len(jpeg))+2)
		out = encoding.AppendEncode(append(out, prefix...), jpeg)
		return append(out, '"', '}'), nil
	default:
		return nil, ErrRejected
	}
}

func CheckAccount(ctx context.Context, client *http.Client, origin string, headers http.Header, grant []byte) (time.Time, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", origin+checkPath, bytes.NewReader(grant))
	if err != nil {
		return time.Time{}, ErrDenied
	}
	req.Header = headers.Clone()
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, ErrUnavailable
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 {
		return time.Time{}, ErrUnavailable
	}
	if resp.StatusCode != 200 || !JSONOnly(resp.Header) {
		return time.Time{}, ErrDenied
	}
	fields, err := readFields[int64](http.MaxBytesReader(nil, resp.Body, 256), "expiresAt")
	expires := fields["expiresAt"]
	now := time.Now()
	if err != nil || expires <= now.Unix() || expires > now.Add(5*time.Minute).Unix() {
		return time.Time{}, ErrDenied
	}
	return time.Unix(expires, 0), nil
}
