package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"zekumo/internal/auth"
	"zekumo/internal/funcs"
	"zekumo/internal/repo"
	"zekumo/internal/storage"
	"zekumo/internal/store"
	"zekumo/internal/tenant"
	"zekumo/internal/updates"
)

// Each run owns its schema. No system DSN or production configuration is used as a fallback.
func runtimeDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	owner, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(owner.Close)
	schema := "runtime_fixture_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := owner.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := owner.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("schema cleanup: %v", err)
		}
	})
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db
}

type snapshotGate struct {
	storage.Storage
	armed           bool
	mu              sync.Mutex
	entered, resume chan struct{}
}

func (s *snapshotGate) arm() (chan struct{}, chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.armed = true
	s.entered = make(chan struct{})
	s.resume = make(chan struct{})
	return s.entered, s.resume
}
func (s *snapshotGate) Snapshot(ctx context.Context, src, dst string) (io.ReadCloser, error) {
	r, err := s.Storage.Snapshot(ctx, src, dst)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	pause, entered, resume := s.armed, s.entered, s.resume
	s.armed = false
	s.mu.Unlock()
	if pause {
		close(entered)
		select {
		case <-resume:
		case <-ctx.Done():
			r.Close()
			return nil, ctx.Err()
		}
	}
	return r, nil
}

type runtimeFixture struct {
	db    *pgxpool.Pool
	rt    router
	local *storage.Local
	gate  *snapshotGate
	token string
	games [2]*repo.Game
}

func makeRuntimeFixture(t *testing.T) *runtimeFixture {
	t.Helper()
	db := runtimeDB(t)
	ctx := t.Context()
	sets := tenant.Store{DB: db}
	who, err := sets.EnsureBootstrap(ctx, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	second, err := sets.CreateWorkspace(ctx, who.ID, "Fixture B", "fixture-b")
	if err != nil {
		t.Fatal(err)
	}
	g := repo.Games{DB: db}
	a, err := g.CreateForWorkspace(ctx, tenant.LegacyWorkspaceID, "A")
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.CreateForWorkspace(ctx, second.ID, "B")
	if err != nil {
		t.Fatal(err)
	}
	issuer := auth.NewTokenIssuer("synthetic-routes-no-external-services", time.Hour)
	token, err := issuer.IssueAdmin(who.ID, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	local, err := storage.NewLocal(t.TempDir(), "http://storage.invalid", "synthetic", 1024)
	if err != nil {
		t.Fatal(err)
	}
	gate := &snapshotGate{Storage: local}
	h := &updates.Handler{Games: g, Releases: repo.Releases{DB: db}, Artifacts: repo.Artifacts{DB: db}, Storage: gate, MaxArtifactSize: 1024}
	runtime := &funcs.Runtime{GameData: repo.GameData{DB: db}, Games: g}
	rt := router{ServeMux: http.NewServeMux(), d: &deps{tenants: sets, authH: &auth.Handler{Issuer: issuer}, updatesH: h, fnH: &funcs.Handler{Functions: repo.Functions{DB: db}, Runtime: runtime}}}
	registerAdmin(rt)
	registerPlayer(rt)
	return &runtimeFixture{db: db, rt: rt, local: local, gate: gate, token: token, games: [2]*repo.Game{a, b}}
}
func (f *runtimeFixture) call(ctx context.Context, method, path, workspace string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	r := httptest.NewRequestWithContext(ctx, method, path, bytes.NewReader(raw))
	if workspace != "" {
		r.Header.Set(tenant.WorkspaceHeader, workspace)
		r.Header.Set("Authorization", "Bearer "+f.token)
	}
	rec := httptest.NewRecorder()
	f.rt.ServeHTTP(rec, r)
	return rec
}
func expectCode(t *testing.T, r *httptest.ResponseRecorder, want int) {
	t.Helper()
	if r.Code != want {
		t.Fatalf("status %d want %d: %s", r.Code, want, r.Body.String())
	}
}
func digest(v string) string { sum := sha256.Sum256([]byte(v)); return hex.EncodeToString(sum[:]) }

type pendingUpload struct {
	A   repo.Artifact `json:"artifact"`
	URL string        `json:"upload_url"`
}

func (f *runtimeFixture) register(t *testing.T, g *repo.Game, ver, platform, content string) pendingUpload {
	t.Helper()
	r := f.call(t.Context(), "POST", "/admin/api/games/"+g.ID+"/releases/"+ver+"/artifacts", g.WorkspaceID, map[string]any{"platform": platform, "arch": "any", "filename": "fixture.bin", "size": len(content), "sha256": digest(content)})
	expectCode(t, r, 201)
	var out pendingUpload
	if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out
}
func (f *runtimeFixture) blob(t *testing.T, method, signed, body string) *httptest.ResponseRecorder {
	t.Helper()
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(method, strings.TrimPrefix(u.RequestURI(), "/storage"), strings.NewReader(body))
	rec := httptest.NewRecorder()
	f.local.Handler().ServeHTTP(rec, r)
	expectCode(t, rec, 200)
	return rec
}
func base(g *repo.Game) string { return "/admin/api/games/" + g.ID + "/releases" }
func complete(g *repo.Game, v string, id int64) string {
	return fmt.Sprintf("%s/%s/artifacts/%d/complete", base(g), v, id)
}
func (f *runtimeFixture) create(t *testing.T, g *repo.Game, ver string) {
	t.Helper()
	expectCode(t, f.call(t.Context(), "POST", base(g), g.WorkspaceID, map[string]string{"version": ver}), 201)
}

func TestRuntimeTwoWorkspacesKeepIndependentFunctionsAndReleases(t *testing.T) {
	f := makeRuntimeFixture(t)
	ctx := t.Context()
	for i, g := range f.games {
		fn := "/admin/api/games/" + g.ID + "/functions/save"
		name := fmt.Sprintf("workspace-%d", i)
		expectCode(t, f.call(ctx, "PUT", fn, g.WorkspaceID, map[string]any{"code": "mc.kv.set('shared',request.body.value); mc.kv.get('shared')", "enabled": true}), 200)
		r := f.call(ctx, "POST", fn+"/test", g.WorkspaceID, map[string]string{"value": name})
		expectCode(t, r, 200)
		var out funcs.Result
		if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil || out.Result != name {
			t.Fatalf("function %v %v", out, err)
		}
		f.create(t, g, "1.0.0")
		p := f.register(t, g, "1.0.0", "linux", name)
		f.blob(t, "PUT", p.URL, name)
		expectCode(t, f.call(ctx, "POST", complete(g, "1.0.0", p.A.ID), g.WorkspaceID, nil), 200)
		published := f.call(ctx, "POST", base(g)+"/1.0.0/publish", g.WorkspaceID, nil)
		expectCode(t, published, 200)
		var rel repo.Release
		if err := json.Unmarshal(published.Body.Bytes(), &rel); err != nil || rel.PublishedAt == nil {
			t.Fatalf("published timestamp %v %v", rel, err)
		}
		f.blob(t, "PUT", p.URL, strings.Repeat("x", len(name))) // late retry only changes the staging key
	}
	for i, g := range f.games {
		want := fmt.Sprintf("workspace-%d", i)
		raw, err := (repo.GameData{DB: f.db}).Get(ctx, g.ID, "shared")
		if err != nil || string(raw) != fmt.Sprintf("%q", want) {
			t.Fatalf("stored KV %s: %v", raw, err)
		}
		rec := f.call(ctx, "GET", "/v1/apps/"+g.AppID+"/updates/check?version=0.9.0&platform=linux", "", nil)
		expectCode(t, rec, 200)
		var update struct {
			Artifact  struct{ URL, SHA256 string }
			Available bool `json:"update_available"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &update); err != nil || !update.Available || update.Artifact.SHA256 != digest(want) {
			t.Fatalf("update %s: %v", rec.Body.String(), err)
		}
		if got := f.blob(t, "GET", update.Artifact.URL, "").Body.String(); got != want {
			t.Fatalf("download %q want %q", got, want)
		}
	}
}

func TestArtifactReplacementAndDuplicateCompletionAtSnapshotBoundary(t *testing.T) {
	f := makeRuntimeFixture(t)
	g := f.games[0]
	ctx := t.Context()
	v := "2.0.0"
	f.create(t, g, v)
	first := f.register(t, g, v, "linux", "old")
	f.blob(t, "PUT", first.URL, "old")
	entered, resume := f.gate.arm()
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() { done <- f.call(ctx, "POST", complete(g, v, first.A.ID), g.WorkspaceID, nil) }()
	<-entered
	second := f.register(t, g, v, "linux", "new")
	close(resume)
	expectCode(t, <-done, 404)
	if first.A.ID == second.A.ID || first.URL == second.URL {
		t.Fatal("uploads shared generation")
	}
	f.blob(t, "PUT", second.URL, "bad")
	bad := f.call(ctx, "POST", complete(g, v, second.A.ID), g.WorkspaceID, nil)
	expectCode(t, bad, 409)
	if !strings.Contains(bad.Body.String(), "sha256_mismatch") {
		t.Fatalf("wrong failure %s", bad.Body.String())
	}
	f.blob(t, "PUT", second.URL, "new")
	entered, resume = f.gate.arm()
	go func() { done <- f.call(ctx, "POST", complete(g, v, second.A.ID), g.WorkspaceID, nil) }()
	<-entered
	winning := f.call(ctx, "POST", complete(g, v, second.A.ID), g.WorkspaceID, nil)
	expectCode(t, winning, 200)
	close(resume)
	retry := <-done
	expectCode(t, retry, 200)
	if retry.Body.String() != winning.Body.String() {
		t.Fatalf("duplicate completion returned different metadata")
	}
	// One more untouched target keeps the release in draft; a cancelled/new partial set is never published.
	extra := f.register(t, g, v, "windows", "win")
	wait := f.call(ctx, "POST", base(g)+"/"+v+"/publish", g.WorkspaceID, nil)
	expectCode(t, wait, 409)
	if !strings.Contains(wait.Body.String(), "pending_artifacts") {
		t.Fatalf("wrong pending response: %s", wait.Body.String())
	}
	f.blob(t, "PUT", extra.URL, "win")
	expectCode(t, f.call(ctx, "POST", complete(g, v, extra.A.ID), g.WorkspaceID, nil), 200)
	expectCode(t, f.call(ctx, "POST", base(g)+"/"+v+"/publish", g.WorkspaceID, nil), 200)
	// 模拟回收宽限期结束；一个存储故障需要保留工作记录，后续可重试。
	if _, err := f.db.Exec(ctx, "UPDATE artifact_blob_gc SET not_before=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	arts := repo.Artifacts{DB: f.db}
	failed := errors.New("synthetic transient storage outage")
	found, err := arts.ReapOne(ctx, func(context.Context, string) error { return failed })
	if !found || !errors.Is(err, failed) {
		t.Fatalf("reap retry flag %t err %v", found, err)
	}
	if _, err := f.db.Exec(ctx, "UPDATE artifact_blob_gc SET not_before=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	for {
		found, err = arts.ReapOne(ctx, f.local.Delete)
		if err != nil {
			t.Fatal(err)
		}
		if !found {
			break
		}
	}
	var count int
	if err = f.db.QueryRow(ctx, "SELECT count(*) FROM artifact_blob_gc").Scan(&count); err != nil || count != 0 {
		t.Fatalf("queue %d %v", count, err)
	}
	for _, x := range []pendingUpload{first, second, extra} {
		u, err := url.Parse(x.URL)
		if err != nil || u.Query().Get("key") == "" {
			t.Fatalf("missing staging key: %v", err)
		}
		if _, err := f.local.Stat(ctx, u.Query().Get("key")); !errors.Is(err, storage.ErrNotFound) {
			t.Fatalf("retired bytes persist: %v", err)
		}
	}
	ready, err := arts.OnRelease(ctx, second.A.ReleaseID, second.A.ID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := f.local.Stat(ctx, ready.StorageKey); err != nil || n != 3 {
		t.Fatalf("live bytes %d %v", n, err)
	}
}

func TestConcurrentRegisterAndPublishHaveOnlySerialOutcomes(t *testing.T) {
	f := makeRuntimeFixture(t)
	g := f.games[0]
	ctx := t.Context()
	for i := 0; i < 12; i++ {
		v := fmt.Sprintf("3.0.%d", i)
		f.create(t, g, v)
		p := f.register(t, g, v, "linux", "ok")
		f.blob(t, "PUT", p.URL, "ok")
		expectCode(t, f.call(ctx, "POST", complete(g, v, p.A.ID), g.WorkspaceID, nil), 200)
		staged := &repo.Artifact{ReleaseID: p.A.ReleaseID, Platform: "windows", Arch: "any", Filename: "fixture.bin", Size: 2, StorageKey: "uploads/fixture/" + uuid.NewString(), SHA256: digest("ok")}
		start := make(chan struct{})
		created, published := make(chan error, 1), make(chan error, 1)
		go func() { <-start; created <- (repo.Artifacts{DB: f.db}).Create(ctx, staged) }()
		go func() { <-start; _, err := (repo.Releases{DB: f.db}).Publish(ctx, p.A.ReleaseID); published <- err }()
		close(start)
		a, b := <-created, <-published
		rel, err := (repo.Releases{DB: f.db}).ByVersion(ctx, g.ID, "stable", v)
		if err != nil {
			t.Fatal(err)
		}
		arts, err := (repo.Artifacts{DB: f.db}).ByRelease(ctx, p.A.ReleaseID)
		if err != nil {
			t.Fatal(err)
		}
		if !(a == nil && errors.Is(b, repo.ErrPendingArtifacts) && rel.Status == "draft" && len(arts) == 2 || errors.Is(a, repo.ErrNotDraft) && b == nil && rel.Status == "published" && len(arts) == 1) {
			t.Fatalf("register=%v publish=%v state=%s artifacts=%d", a, b, rel.Status, len(arts))
		}
	}
}
