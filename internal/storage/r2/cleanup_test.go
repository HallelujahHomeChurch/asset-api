package r2

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

func TestPackageCleanupListsPurgedAttemptsOncePerInvocation(t *testing.T) {
	lists, deletes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == "GET" {
			lists++
			if r.URL.Query().Get("prefix") != "recordings/packages/a/final/" {
				t.Error("wrong listing scope")
			}
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
			return
		}
		deletes++
		fmt.Fprint(w, `<DeleteResult/>`)
	}))
	defer server.Close()
	store := cleanupTestStore(server)
	remove := store.NewPackageCleanup()
	for i := 0; i < 100; i++ {
		if err := remove(context.Background(), []string{fmt.Sprintf("recordings/packages/a/final/attempt-%d/480p/init.mp4", i)}); err != nil {
			t.Fatal(err)
		}
	}
	if lists != 1 || deletes != 0 {
		t.Fatalf("empty retained attempts still cause provider calls: lists=%d deletes=%d", lists, deletes)
	}
}

func TestPackageCleanupPreservesDeclaredScopeAndFreshLateWriteSweep(t *testing.T) {
	const key = "recordings/packages/a/staging/master.m3u8"
	lists, deletes := 0, 0
	present := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == "GET" {
			lists++
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`)
			if present {
				fmt.Fprintf(w, `<Contents><Key>%s</Key></Contents><Contents><Key>recordings/packages/a/staging/undeclared.txt</Key></Contents>`, key)
			}
			fmt.Fprint(w, `</ListBucketResult>`)
			return
		}
		deletes++
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), key) || strings.Contains(string(b), "undeclared") {
			t.Error("deletion escaped declared intersection")
		}
		fmt.Fprint(w, `<DeleteResult/>`)
	}))
	defer server.Close()
	store := cleanupTestStore(server)
	first := store.NewPackageCleanup()
	if err := first(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	present = true
	if err := first(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	if lists != 1 || deletes != 0 {
		t.Fatal("snapshot unexpectedly reused a future write")
	}
	second := store.NewPackageCleanup()
	if err := second(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	if lists != 2 || deletes != 1 {
		t.Fatalf("late write not swept: lists=%d deletes=%d", lists, deletes)
	}
	if err := second(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	if deletes != 1 {
		t.Fatal("successfully removed key deleted again")
	}
}

func TestPackageCleanupFailsClosedOnInvalidScopeAndEscapedList(t *testing.T) {
	calls, deletes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" {
			deletes++
		}
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>recordings/packages/other/staging/master.m3u8</Key></Contents></ListBucketResult>`)
	}))
	defer server.Close()
	remove := cleanupTestStore(server).NewPackageCleanup()
	if err := remove(context.Background(), []string{"recordings/packages/a/staging/master.m3u8", "recordings/packages/b/staging/master.m3u8"}); err == nil || calls != 0 {
		t.Fatal("mixed scope reached provider")
	}
	if err := remove(context.Background(), []string{"recordings/packages/a/staging/master.m3u8"}); err == nil || deletes != 0 {
		t.Fatal("escaped listing accepted")
	}
}

func TestPackageCleanupSweepsOnlyDeclaredAACObjects(t *testing.T) {
	const scope = "recordings/packages/a/final/attempt/"
	const audio = scope + "audio/aac-hls-v1/"
	declared := []string{audio + "current.json", audio + "audio-claim/index.m3u8", audio + "audio-claim/seg-000001.ts"}
	const undeclared = audio + "other-claim/index.m3u8"
	lists, deletes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == http.MethodGet {
			lists++
			if r.URL.Query().Get("prefix") != "recordings/packages/a/final/" {
				t.Error("wrong listing scope")
			}
			fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated>`)
			for _, key := range append(append([]string(nil), declared...), undeclared) {
				fmt.Fprintf(w, `<Contents><Key>%s</Key></Contents>`, key)
			}
			fmt.Fprint(w, `</ListBucketResult>`)
			return
		}
		deletes++
		body, err := io.ReadAll(r.Body)
		if err != nil || r.Method != http.MethodPost || !r.URL.Query().Has("delete") {
			t.Errorf("unexpected delete request: %s %v", r.Method, err)
		}
		for _, key := range declared {
			if !strings.Contains(string(body), "<Key>"+key+"</Key>") {
				t.Errorf("missing declared key %q", key)
			}
		}
		if strings.Contains(string(body), undeclared) || strings.Count(string(body), "<Key>") != len(declared) {
			t.Error("deletion escaped declared intersection")
		}
		fmt.Fprint(w, `<DeleteResult/>`)
	}))
	defer server.Close()

	remove := cleanupTestStore(server).NewPackageCleanup()
	for _, keys := range [][]string{
		{declared[0], "recordings/packages/a/final/other/audio/aac-hls-v1/current.json"},
		{declared[0], "recordings/packages/b/final/attempt/audio/aac-hls-v1/current.json"},
		{audio + "../current.json"},
		{audio + "audio-claim/seg-1.ts"},
	} {
		if err := remove(context.Background(), keys); err == nil {
			t.Fatalf("unsafe delete accepted: %v", keys)
		}
	}
	if lists != 0 || deletes != 0 {
		t.Fatal("unsafe batch reached provider")
	}
	if err := remove(context.Background(), declared); err != nil {
		t.Fatal(err)
	}
	if lists != 1 || deletes != 1 {
		t.Fatalf("lists=%d deletes=%d", lists, deletes)
	}
}

func cleanupTestStore(server *httptest.Server) *Store {
	return &Store{bucket: "test", client: s3.New(s3.Options{BaseEndpoint: aws.String(server.URL), Region: "auto", UsePathStyle: true, Credentials: credentials.NewStaticCredentialsProvider("key", "secret", ""), HTTPClient: server.Client(), RetryMaxAttempts: 1})}
}

func TestPackageCleanupPaginationAndPartialFailureRemainRetryable(t *testing.T) {
	const key = "recordings/packages/a/staging/master.m3u8"
	lists, deletes := 0, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		if r.Method == "GET" {
			lists++
			if r.URL.Query().Get("continuation-token") == "" {
				fmt.Fprint(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>next</NextContinuationToken></ListBucketResult>`)
			} else {
				fmt.Fprintf(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>%s</Key></Contents></ListBucketResult>`, key)
			}
			return
		}
		deletes++
		if deletes == 1 {
			fmt.Fprintf(w, `<DeleteResult><Error><Key>%s</Key><Code>InternalError</Code></Error></DeleteResult>`, key)
		} else {
			fmt.Fprint(w, `<DeleteResult/>`)
		}
	}))
	defer server.Close()
	remove := cleanupTestStore(server).NewPackageCleanup()
	if err := remove(context.Background(), []string{key}); err == nil {
		t.Fatal("partial deletion acknowledged")
	}
	if err := remove(context.Background(), []string{key}); err != nil {
		t.Fatal(err)
	}
	if lists != 2 || deletes != 2 {
		t.Fatalf("failed keys not retained: lists=%d deletes=%d", lists, deletes)
	}
}

func TestPackageCleanupFailedListingIsNotCached(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "GET" {
			t.Error("delete after list failure")
		}
		if calls == 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated></ListBucketResult>`)
	}))
	defer server.Close()
	remove := cleanupTestStore(server).NewPackageCleanup()
	keys := []string{"recordings/packages/a/staging/master.m3u8"}
	if err := remove(context.Background(), keys); err == nil {
		t.Fatal("list error accepted")
	}
	if err := remove(context.Background(), keys); err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatal("failed list cached")
	}
}

func TestPackageCleanupListingIsBoundedAndCancellationIsPreserved(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>page-%d</NextContinuationToken></ListBucketResult>`, calls)
	}))
	defer server.Close()
	remove := cleanupTestStore(server).NewPackageCleanup()
	keys := []string{"recordings/packages/a/staging/master.m3u8"}
	if err := remove(context.Background(), keys); err == nil || calls != 100 {
		t.Fatalf("listing escaped bound: calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := remove(ctx, keys); !errors.Is(err, context.Canceled) || calls != 100 {
		t.Fatal("canceled cleanup reached provider")
	}
}

func TestTerminalRecordingReadbackRequiresFreshEmptyOwnedPrefixes(t *testing.T) {
	pkg := strings.Repeat("a", 32)
	recording := "11111111-1111-4111-8111-111111111111"
	for _, tc := range []struct {
		name, blocked, body string
		empty               bool
	}{
		{"untracked-cover", "recordings/covers/" + recording + "/", "<Contents><Key>unexpected</Key></Contents>", false},
		{"untracked-capture", "recordings/captures/" + pkg + "/", "<Contents><Key>unexpected</Key></Contents>", false},
		{"all-empty", "", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wanted := map[string]bool{"recordings/packages/" + pkg + "/": true, "recordings/captures/" + pkg + "/": true, "recordings/covers/" + pkg + "/": true, "recordings/covers/" + recording + "/": true}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				prefix := r.URL.Query().Get("prefix")
				if r.Method != "GET" || !wanted[prefix] || r.URL.Query().Get("max-keys") != "1" {
					t.Errorf("unexpected readback request %s %s", r.Method, r.URL)
				}
				delete(wanted, prefix)
				fmt.Fprintf(w, "<ListBucketResult><Prefix>%s</Prefix><KeyCount>0</KeyCount><IsTruncated>false</IsTruncated>", prefix)
				if prefix == tc.blocked {
					fmt.Fprint(w, tc.body)
				}
				fmt.Fprint(w, "</ListBucketResult>")
			}))
			defer srv.Close()
			got, err := cleanupTestStore(srv).RecordingStorageEmpty(context.Background(), pkg, recording, true)
			if err != nil || got != tc.empty || tc.empty && len(wanted) > 0 {
				t.Fatalf("empty %t scopes %v err %v", got, wanted, err)
			}
		})
	}
}

func TestTerminalRecordingReadbackRejectsSharedScopesAndIncompleteResponse(t *testing.T) {
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		fmt.Fprint(w, "<ListBucketResult/>")
	}))
	defer srv.Close()
	store := cleanupTestStore(srv)
	for _, recording := range []string{"defaults", "broadcast-shared", "../nested"} {
		if ok, err := store.RecordingStorageEmpty(context.Background(), "package", recording, false); ok || err == nil {
			t.Fatal("shared or unsafe scope accepted", recording)
		}
	}
	if requests != 0 {
		t.Fatal("listed shared scope")
	}
	if ok, err := store.RecordingStorageEmpty(context.Background(), "package", "recording", false); ok || err == nil {
		t.Fatal("missing listing metadata accepted")
	}
}

func TestLiveAttemptReadbackUsesOnlyFreshPackageAndCaptureListings(t *testing.T) {
	var requests atomic.Int32
	prefixes := []string{"recordings/packages/owner/", "recordings/captures/owner/", "recordings/packages/owner/", "recordings/captures/owner/"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		prefix := r.URL.Query().Get("prefix")
		if r.Method != "GET" || r.URL.Query().Get("max-keys") != "1" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		index := int(requests.Add(1)) - 1
		if index >= len(prefixes) || prefix != prefixes[index] {
			t.Errorf("request %d listed %q", index, prefix)
		}
		fmt.Fprintf(w, "<ListBucketResult><Prefix>%s</Prefix><IsTruncated>false</IsTruncated>", prefix)
		if index == 3 {
			fmt.Fprint(w, "<KeyCount>1</KeyCount><Contents><Key>recordings/captures/owner/final/broadcast.json</Key></Contents>")
		} else {
			fmt.Fprint(w, "<KeyCount>0</KeyCount>")
		}
		fmt.Fprint(w, "</ListBucketResult>")
	}))
	defer server.Close()
	store := cleanupTestStore(server)
	for _, id := range []string{"defaults", "broadcast-shared", "../owner"} {
		if ok, err := store.LiveAttemptStorageEmpty(context.Background(), id); ok || err == nil {
			t.Fatal("accepted scope", id)
		}
	}
	for _, blocked := range []bool{false, true} {
		ok, err := store.LiveAttemptStorageEmpty(context.Background(), "owner")
		if err != nil || ok == blocked {
			t.Fatal(ok, err)
		}
	}
	if requests.Load() != int32(len(prefixes)) {
		t.Fatal(requests.Load())
	}
}
