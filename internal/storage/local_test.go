package storage

import (
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type splitReader struct {
	entered, resume chan struct{}
	state           int
}

func (r *splitReader) Read(p []byte) (int, error) {
	r.state++
	switch r.state {
	case 1:
		return copy(p, "new"), nil
	case 2:
		close(r.entered)
		<-r.resume
		return 0, errors.New("synthetic write stopped")
	default:
		return 0, io.EOF
	}
}

func TestAtomicPutAndSnapshot(t *testing.T) {
	d := t.TempDir()
	l, err := NewLocal(d, "http://unit.invalid", "fixture", 8)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err = l.Put(ctx, "staging/payload", strings.NewReader("first"), 5); err != nil {
		t.Fatal(err)
	}
	split := &splitReader{entered: make(chan struct{}), resume: make(chan struct{})}
	failed := make(chan error, 1)
	go func() { failed <- l.Put(ctx, "staging/payload", split, 5) }()
	<-split.entered
	frozen, err := l.Snapshot(ctx, "staging/payload", "ready/file")
	close(split.resume)
	if err != nil {
		t.Fatal(err)
	}
	defer frozen.Close()
	if err := <-failed; err == nil {
		t.Fatal("failed reader accepted")
	}
	urlStr, _ := l.PresignUpload(ctx, "staging/payload")
	u, _ := url.Parse(urlStr)
	put := func(body string) int {
		req := httptest.NewRequest("PUT", strings.TrimPrefix(u.RequestURI(), "/storage"), strings.NewReader(body))
		rec := httptest.NewRecorder()
		l.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := put("12345678"); got != 200 {
		t.Fatalf("limit boundary: %d", got)
	}
	if got := put("123456789"); got != 413 {
		t.Fatalf("oversize: %d", got)
	}
	bytes, err := io.ReadAll(frozen)
	if err != nil || string(bytes) != "first" {
		t.Fatalf("snapshot %q, %v", bytes, err)
	}
	staged, err := os.ReadFile(filepath.Join(d, "staging", "payload"))
	if err != nil || string(staged) != "12345678" {
		t.Fatalf("staged %q: %v", staged, err)
	}
	tmp, err := filepath.Glob(filepath.Join(d, "staging", ".zekumo-upload-*"))
	if err != nil || len(tmp) != 0 {
		t.Fatalf("temp files %v, %v", tmp, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := l.Put(cancelled, "staging/payload", strings.NewReader("x"), 1); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}
