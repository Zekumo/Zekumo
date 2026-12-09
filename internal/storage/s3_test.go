package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Exercise the actual signed SDK operations against an in-process S3 protocol fixture.
// All requests terminate on this loopback server, not on a user's bucket.
func TestS3SnapshotCopiesThenReadsOnlyPrivateKey(t *testing.T) {
	const bucket = "fixture-bucket"
	const etag = "11111111111111111111111111111111"
	const source = "uploads/staging"
	const dest = "releases/private"
	var mu sync.Mutex
	objects := map[string]string{source: "first"}
	copied := false
	readPrivate := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		key := strings.TrimPrefix(r.URL.Path, "/"+bucket+"/")
		if r.Header.Get("Authorization") == "" {
			t.Error("unsigned SDK operation")
		}
		if r.Method == "PUT" && key == dest {
			if strings.TrimPrefix(r.Header.Get("X-Amz-Copy-Source"), "/") != bucket+"/"+source || strings.Trim(r.Header.Get("X-Amz-Copy-Source-If-Match"), "\"") != etag {
				t.Errorf("invalid copy preconditions %q %q", r.Header.Get("X-Amz-Copy-Source"), r.Header.Get("X-Amz-Copy-Source-If-Match"))
				w.WriteHeader(412)
				return
			}
			objects[dest] = objects[source]
			objects[source] = "later"
			copied = true
			w.Header().Set("Content-Type", "application/xml")
			fmt.Fprintf(w, "<CopyObjectResult><ETag>\"%s\"</ETag><LastModified>2026-01-01T00:00:00Z</LastModified></CopyObjectResult>", etag)
			return
		}
		data, found := objects[key]
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("ETag", strconv.Quote(etag))
		w.Header().Set("Last-Modified", time.Unix(1700000000, 0).UTC().Format(http.TimeFormat))
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		switch r.Method {
		case "HEAD":
			w.WriteHeader(200)
		case "GET":
			if key != dest {
				t.Error("read mutable staging key instead of private copy")
			} else {
				readPrivate = true
			}
			io.WriteString(w, data)
		default:
			t.Errorf("unexpected S3 operation %s", r.Method)
			w.WriteHeader(405)
		}
	}))
	defer server.Close()
	s, err := NewS3(strings.TrimPrefix(server.URL, "http://"), "us-east-1", bucket, "fixture-key", "fixture-secret", false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	frozen, err := s.Snapshot(ctx, source, dest)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(frozen)
	closeErr := frozen.Close()
	mu.Lock()
	gotCopy, gotRead := copied, readPrivate
	mu.Unlock()
	if err != nil || closeErr != nil || string(data) != "first" || !gotCopy || !gotRead {
		t.Fatalf("copy=%t read=%t bytes=%q errors=%v/%v", gotCopy, gotRead, data, err, closeErr)
	}
	if _, err := s.Snapshot(ctx, "absent", "unused"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing upload: %v", err)
	}
}
