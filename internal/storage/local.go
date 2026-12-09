package storage

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Local stores objects on disk and serves them through the platform's own
// HTTP server with HMAC-signed URLs, mimicking the presigned-URL flow used
// with S3. Meant for development and small single-node deployments.
type Local struct {
	dir     string
	baseURL string // public base URL of the platform
	secret  []byte
	maxSize int64
}

func NewLocal(dir, baseURL, secret string, maxSize int64) (*Local, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Local{dir: dir, baseURL: strings.TrimRight(baseURL, "/"), secret: []byte(secret), maxSize: maxSize}, nil
}

func (l *Local) PresignUpload(_ context.Context, key string) (string, error) {
	return l.signURL("PUT", key, ""), nil
}

func (l *Local) PresignDownload(_ context.Context, key, filename string) (string, error) {
	return l.signURL("GET", key, filename), nil
}

func (l *Local) Stat(_ context.Context, key string) (int64, error) {
	fi, err := os.Stat(l.path(key))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	return fi.Size(), nil
}

func (l *Local) Delete(_ context.Context, key string) error {
	err := os.Remove(l.path(key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}

// writeAtomic publishes a whole file by replacing its directory entry only after
// copying and closing succeeds. Failed PUTs cannot truncate a concurrent reader.
func (l *Local) writeAtomic(ctx context.Context, key string, body io.Reader, check func(int64) error) error {
	path := l.path(key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".zekumo-upload-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	n, err := io.Copy(f, body)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := check(n); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func (l *Local) Put(ctx context.Context, key string, body io.Reader, size int64) error {
	return l.writeAtomic(ctx, key, body, func(n int64) error {
		if size >= 0 && n != size {
			return io.ErrUnexpectedEOF
		}
		return nil
	})
}

func (l *Local) Snapshot(ctx context.Context, source, destination string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	dst := l.path(destination)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return nil, err
	}
	// 同一存储根使用硬链接固定已经写完的 inode；后续 PUT 的 rename 不会改变它。
	if err := os.Link(l.path(source), dst); err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return os.Open(dst)
}

// Handler serves the signed upload/download endpoints; mount it at /storage.
func (l *Local) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /put", l.handlePut)
	mux.HandleFunc("GET /get", l.handleGet)
	return mux
}

func (l *Local) handlePut(w http.ResponseWriter, r *http.Request) {
	key, ok := l.verify(r, "PUT")
	if !ok {
		http.Error(w, "invalid or expired signature", http.StatusForbidden)
		return
	}
	// MaxBytesReader 会把超出上限作为错误返回。已有文件直到新版本完整落盘才替换。
	err := l.writeAtomic(r.Context(), key, http.MaxBytesReader(w, r.Body, l.maxSize), func(int64) error { return nil })
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "object too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "write failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (l *Local) handleGet(w http.ResponseWriter, r *http.Request) {
	key, ok := l.verify(r, "GET")
	if !ok {
		http.Error(w, "invalid or expired signature", http.StatusForbidden)
		return
	}
	if fn := r.URL.Query().Get("fn"); fn != "" {
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", fn))
	}
	http.ServeFile(w, r, l.path(key))
}

// path maps a storage key to a file path, refusing traversal outside dir.
func (l *Local) path(key string) string {
	clean := filepath.Join(l.dir, filepath.FromSlash(key))
	abs, _ := filepath.Abs(clean)
	root, _ := filepath.Abs(l.dir)
	if !strings.HasPrefix(abs, root+string(filepath.Separator)) {
		return filepath.Join(root, "_invalid")
	}
	return clean
}

func (l *Local) signURL(method, key, filename string) string {
	exp := time.Now().Add(PresignTTL).Unix()
	q := url.Values{}
	q.Set("key", key)
	q.Set("exp", strconv.FormatInt(exp, 10))
	if filename != "" {
		q.Set("fn", filename)
	}
	q.Set("sig", l.sign(method, key, exp))
	verb := "put"
	if method == "GET" {
		verb = "get"
	}
	return fmt.Sprintf("%s/storage/%s?%s", l.baseURL, verb, q.Encode())
}

func (l *Local) verify(r *http.Request, method string) (string, bool) {
	q := r.URL.Query()
	key := q.Get("key")
	exp, err := strconv.ParseInt(q.Get("exp"), 10, 64)
	if err != nil || key == "" || time.Now().Unix() > exp {
		return "", false
	}
	want := l.sign(method, key, exp)
	if !hmac.Equal([]byte(want), []byte(q.Get("sig"))) {
		return "", false
	}
	return key, true
}

func (l *Local) sign(method, key string, exp int64) string {
	mac := hmac.New(sha256.New, l.secret)
	fmt.Fprintf(mac, "%s\n%s\n%d", method, key, exp)
	return hex.EncodeToString(mac.Sum(nil))
}
