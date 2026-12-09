package updates

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"zekumo/internal/repo"
	"zekumo/internal/store"
)

func historyFixture(t testing.TB) (*Handler, *repo.Game, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := "release_history_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop fixture schema: %v", err)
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
	games := repo.Games{DB: db}
	game, err := games.Create(ctx, "Synthetic release catalog")
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{Games: games, Releases: repo.Releases{DB: db}}, game, db
}

func addHistory(ctx context.Context, db *pgxpool.Pool, gameID string, n int) error {
	_, err := db.Exec(ctx, `INSERT INTO releases(game_id,channel,version,changelog,status,published_at)
		SELECT $1,'stable','1.0.'||i,repeat('Synthetic fixture release note. ',8),
			CASE i%5 WHEN 0 THEN 'draft' WHEN 1 THEN 'revoked' WHEN 2 THEN 'deprecated' ELSE 'published' END,
			CASE WHEN i%5>1 THEN now() ELSE NULL END
		FROM generate_series(1,$2::int) AS i`, gameID, n)
	return err
}

func historyMux(h *Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/apps/{app_id}/releases", h.PublicReleases)
	// Fixtures call only the list handler; deployed route registration is unchanged.
	mux.HandleFunc("GET /history/{id}", h.ListReleases)
	return mux
}

type fixtureHistoryPage struct {
	Releases []repo.Release `json:"releases"`
	Next     string         `json:"next_before_id"`
}

// Exact same HTTP request, fixture and digest-free response path on both revisions.
// Before pagination existed the server ignored this query parameter and returned all history.
func BenchmarkPublicReleaseFirstPage(b *testing.B) {
	// Suppress only migrator setup logging in this serial microbenchmark.
	logWriter := log.Writer()
	log.SetOutput(io.Discard)
	b.Cleanup(func() { log.SetOutput(logWriter) })

	h, game, db := historyFixture(b)
	ctx := b.Context()
	if err := addHistory(ctx, db, game.ID, 6000); err != nil {
		b.Fatal(err)
	}
	other, err := h.Games.Create(ctx, "Other synthetic catalog")
	if err != nil {
		b.Fatal(err)
	}
	if err := addHistory(ctx, db, other.ID, 8000); err != nil {
		b.Fatal(err)
	}
	if _, err := db.Exec(ctx, "ANALYZE releases"); err != nil {
		b.Fatal(err)
	}
	r := httptest.NewRequestWithContext(ctx, http.MethodGet, "/v1/apps/"+game.AppID+"/releases?limit=50", nil)
	mux := historyMux(h)
	probe := httptest.NewRecorder()
	mux.ServeHTTP(probe, r.Clone(ctx))
	var out fixtureHistoryPage
	if e := json.Unmarshal(probe.Body.Bytes(), &out); e != nil || probe.Code != 200 || len(out.Releases) < 50 {
		b.Fatalf("invalid first-page response %d/%d/%v", probe.Code, len(out.Releases), e)
	}
	for i, rel := range out.Releases[:50] {
		if rel.Status != "published" && rel.Status != "deprecated" {
			b.Fatal("unexpected historical status")
		}
		if i > 0 && out.Releases[i-1].ID <= rel.ID {
			b.Fatal("wrong established order")
		}
	}
	b.ReportAllocs()
	for b.Loop() {
		resp := httptest.NewRecorder()
		mux.ServeHTTP(resp, r.Clone(ctx))
		if resp.Code != 200 || resp.Body.Len() != probe.Body.Len() {
			b.Fatalf("unstable response size or status")
		}
	}
	b.ReportMetric(float64(probe.Body.Len()), "response_B")
	b.ReportMetric(float64(len(out.Releases)), "release_rows")
}

// Diagnostic uses ordinary fixtures, does not require a fixed planner choice on
// other PostgreSQL versions, and never reads a real deployment.
func TestReleaseHistoryPlanEvidence(t *testing.T) {
	if os.Getenv("ZEKUMO_HISTORY_EXPLAIN") != "1" {
		t.Skip("optional local plan evidence")
	}
	h, game, db := historyFixture(t)
	ctx := t.Context()
	if err := addHistory(ctx, db, game.ID, 6000); err != nil {
		t.Fatal(err)
	}
	other, err := h.Games.Create(ctx, "Additional synthetic catalog")
	if err != nil {
		t.Fatal(err)
	}
	if err := addHistory(ctx, db, other.ID, 8000); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "ANALYZE releases"); err != nil {
		t.Fatal(err)
	}
	const q = `SELECT id, game_id, channel, version, changelog, status, mandatory,
		min_supported_version, rollout_percent, published_at, created_at
		FROM releases WHERE game_id=$1 AND status IN ('published','deprecated') ORDER BY id DESC`
	for _, tail := range []string{"", " LIMIT 51"} {
		var plan []byte
		if err := db.QueryRow(ctx, "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+q+tail, game.ID).Scan(&plan); err != nil {
			t.Fatal(err)
		}
		var nodes []map[string]any
		if err := json.Unmarshal(plan, &nodes); err != nil || len(nodes) != 1 {
			t.Fatalf("bad plan %v", err)
		}
		// Log only node types/row counts, not app identifiers or SQL parameters.
		printPlan := func(m map[string]any) string {
			return fmt.Sprintf("%s actual_rows=%v hit_blocks=%v index=%v", m["Node Type"], m["Actual Rows"], m["Shared Hit Blocks"], m["Index Name"])
		}
		var visit func(any)
		visit = func(x any) {
			if m, ok := x.(map[string]any); ok {
				t.Log(printPlan(m))
				if children, ok := m["Plans"].([]any); ok {
					for _, n := range children {
						visit(n)
					}
				}
			}
		}
		t.Logf("query suffix %q", tail)
		visit(nodes[0]["Plan"])
	}
}
