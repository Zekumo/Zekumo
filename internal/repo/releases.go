package repo

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrConflict = errors.New("already exists")

type Releases struct{ DB *pgxpool.Pool }

const releaseCols = `id, game_id, channel, version, changelog, status, mandatory,
	min_supported_version, rollout_percent, published_at, created_at`

func scanRelease(row pgx.Row) (*Release, error) {
	var rel Release
	err := row.Scan(&rel.ID, &rel.GameID, &rel.Channel, &rel.Version, &rel.Changelog, &rel.Status,
		&rel.Mandatory, &rel.MinSupportedVersion, &rel.RolloutPercent, &rel.PublishedAt, &rel.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &rel, nil
}

func (r Releases) Create(ctx context.Context, rel *Release) error {
	err := r.DB.QueryRow(ctx,
		`INSERT INTO releases (game_id, channel, version, changelog, mandatory, min_supported_version)
		 VALUES ($1, $2, $3, $4, $5, $6) RETURNING id, status, rollout_percent, created_at`,
		rel.GameID, rel.Channel, rel.Version, rel.Changelog, rel.Mandatory, rel.MinSupportedVersion).
		Scan(&rel.ID, &rel.Status, &rel.RolloutPercent, &rel.CreatedAt)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return ErrConflict
	}
	return err
}

func (r Releases) ByVersion(ctx context.Context, gameID, channel, version string) (*Release, error) {
	return scanRelease(r.DB.QueryRow(ctx,
		`SELECT `+releaseCols+` FROM releases WHERE game_id = $1 AND channel = $2 AND version = $3`,
		gameID, channel, version))
}

// Published returns all published releases of a game+channel; semver ordering
// happens in the updates package.
func (r Releases) Published(ctx context.Context, gameID, channel string) ([]Release, error) {
	return r.list(ctx,
		`SELECT `+releaseCols+` FROM releases WHERE game_id = $1 AND channel = $2 AND status = 'published'`,
		gameID, channel)
}

const publicReleaseHistory = ` AND status IN ('published', 'deprecated')`

// ListByGame returns every release of a game; with publicOnly only
// published/deprecated ones (what end users may see).
func (r Releases) ListByGame(ctx context.Context, gameID string, publicOnly bool) ([]Release, error) {
	q := `SELECT ` + releaseCols + ` FROM releases WHERE game_id = $1`
	if publicOnly {
		q += publicReleaseHistory
	}
	return r.list(ctx, q+` ORDER BY id DESC`, gameID)
}

const MaxReleaseHistoryPage = 100

var ErrInvalidReleaseHistoryPage = errors.New("invalid release history page")

type ReleaseHistoryPage struct {
	Releases     []Release
	NextBeforeID int64
}

// ListHistoryPage uses the same newest-first order and visibility as the full
// history. The exclusive cursor survives new releases and removed old rows.
func (r Releases) ListHistoryPage(ctx context.Context, gameID string, publicOnly bool, limit int, beforeID int64) (ReleaseHistoryPage, error) {
	if limit < 1 || limit > MaxReleaseHistoryPage || beforeID < 0 {
		return ReleaseHistoryPage{}, ErrInvalidReleaseHistoryPage
	}
	q := `SELECT ` + releaseCols + ` FROM releases WHERE game_id=$1`
	if publicOnly {
		q += publicReleaseHistory
	}
	// Fetch one probe row without an extra COUNT. The next cursor is the
	// last row delivered, so the probe is the first candidate on the next page.
	var rs []Release
	var err error
	if beforeID == 0 {
		rs, err = r.list(ctx, q+` ORDER BY id DESC LIMIT $2`, gameID, limit+1)
	} else {
		rs, err = r.list(ctx, q+` AND id<$2 ORDER BY id DESC LIMIT $3`, gameID, beforeID, limit+1)
	}
	if err != nil {
		return ReleaseHistoryPage{}, err
	}
	page := ReleaseHistoryPage{Releases: rs}
	if len(rs) > limit {
		page.Releases = rs[:limit]
		page.NextBeforeID = page.Releases[limit-1].ID
	}
	return page, nil
}

func (r Releases) list(ctx context.Context, query string, args ...any) ([]Release, error) {
	rows, err := r.DB.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	releases := []Release{}
	for rows.Next() {
		rel, err := scanRelease(rows)
		if err != nil {
			return nil, err
		}
		releases = append(releases, *rel)
	}
	return releases, rows.Err()
}

var (
	ErrNotDraft         = errors.New("release is not a draft")
	ErrNoArtifacts      = errors.New("release has no ready artifacts")
	ErrPendingArtifacts = errors.New("finish pending artifact uploads before publishing")
)

// 所有草稿内容的写入按相同顺序先锁发布记录，然后再动产物。
// PostgreSQL 在 READ COMMITTED 下等待锁后重查行；后续查询使用新的语句快照。
func lockDraft(ctx context.Context, tx pgx.Tx, releaseID int64) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM releases WHERE id=$1 FOR UPDATE`, releaseID).Scan(&status)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	if status != "draft" {
		return ErrNotDraft
	}
	return nil
}

func (r Releases) Publish(ctx context.Context, releaseID int64) (*Release, error) {
	tx, err := r.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockDraft(ctx, tx, releaseID); err != nil {
		return nil, err
	}
	var ready, pending bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM artifacts WHERE release_id=$1 AND status='ready'),
		EXISTS(SELECT 1 FROM artifacts WHERE release_id=$1 AND status='pending')`, releaseID).Scan(&ready, &pending); err != nil {
		return nil, err
	}
	if !ready {
		return nil, ErrNoArtifacts
	}
	if pending {
		return nil, ErrPendingArtifacts
	}
	rel, err := scanRelease(tx.QueryRow(ctx, `UPDATE releases SET status='published',published_at=clock_timestamp()
		WHERE id=$1 RETURNING `+releaseCols, releaseID))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return rel, nil
}

// Revoke can only remove a previously distributed release.
func (r Releases) Revoke(ctx context.Context, releaseID int64) error {
	tag, err := r.DB.Exec(ctx, `UPDATE releases SET status='revoked' WHERE id=$1 AND status IN ('published','deprecated')`, releaseID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r Releases) SetRollout(ctx context.Context, releaseID int64, percent int) error {
	tag, err := r.DB.Exec(ctx,
		`UPDATE releases SET rollout_percent = $2 WHERE id = $1 AND status = 'published'`,
		releaseID, percent)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (r Releases) DeleteDraft(ctx context.Context, releaseID int64) error {
	tag, err := r.DB.Exec(ctx, `DELETE FROM releases WHERE id = $1 AND status = 'draft'`, releaseID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordCheck bumps the daily update-check counters; best-effort.
func (r Releases) RecordCheck(ctx context.Context, gameID, channel, fromVersion string, updated bool) error {
	upd := 0
	if updated {
		upd = 1
	}
	_, err := r.DB.Exec(ctx,
		`INSERT INTO update_checks_daily (game_id, date, channel, from_version, checks, updates)
		 VALUES ($1, CURRENT_DATE, $2, $3, 1, $4)
		 ON CONFLICT (game_id, date, channel, from_version)
		 DO UPDATE SET checks = update_checks_daily.checks + 1,
		               updates = update_checks_daily.updates + $4`,
		gameID, channel, fromVersion, upd)
	return err
}
