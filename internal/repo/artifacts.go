package repo

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Artifacts struct{ DB *pgxpool.Pool }

const artifactCols = `id, release_id, platform, arch, filename, size, storage_key, sha256, status, created_at`

func scanArtifact(row pgx.Row) (*Artifact, error) {
	var a Artifact
	err := row.Scan(&a.ID, &a.ReleaseID, &a.Platform, &a.Arch, &a.Filename, &a.Size,
		&a.StorageKey, &a.SHA256, &a.Status, &a.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

// Create serializes upload registration with publish/delete on the parent row.
// 替换占位时必须分配新的 ID：旧客户端延迟发来的完成通知不能指向新一轮上传。
func (a Artifacts) Create(ctx context.Context, art *Artifact) error {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockDraft(ctx, tx, art.ReleaseID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `DELETE FROM artifacts WHERE release_id=$1 AND platform=$2 AND arch=$3`,
		art.ReleaseID, art.Platform, art.Arch); err != nil {
		return err
	}
	err = tx.QueryRow(ctx, `INSERT INTO artifacts (release_id,platform,arch,filename,size,storage_key,sha256)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING id,status,created_at`,
		art.ReleaseID, art.Platform, art.Arch, art.Filename, art.Size, art.StorageKey, art.SHA256).
		Scan(&art.ID, &art.Status, &art.CreatedAt)
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (a Artifacts) OnRelease(ctx context.Context, releaseID, id int64) (*Artifact, error) {
	return scanArtifact(a.DB.QueryRow(ctx, `SELECT `+artifactCols+` FROM artifacts WHERE release_id=$1 AND id=$2`, releaseID, id))
}

func (a Artifacts) ByRelease(ctx context.Context, releaseID int64) ([]Artifact, error) {
	rows, err := a.DB.Query(ctx,
		`SELECT `+artifactCols+` FROM artifacts WHERE release_id = $1 ORDER BY id`, releaseID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	artifacts := []Artifact{}
	for rows.Next() {
		art, err := scanArtifact(rows)
		if err != nil {
			return nil, err
		}
		artifacts = append(artifacts, *art)
	}
	return artifacts, rows.Err()
}

// Each completion owns a fresh private snapshot. Register its cleanup intent
// before object I/O; only the transaction that publishes the pointer removes it.
func (a Artifacts) ReserveSnapshot(ctx context.Context, key string) error {
	_, err := a.DB.Exec(ctx, `INSERT INTO artifact_blob_gc(storage_key,not_before) VALUES($1,clock_timestamp()+interval '1 day')`, key)
	return err
}

func (a Artifacts) MarkReady(ctx context.Context, expected *Artifact, snapshot string) (*Artifact, error) {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	if err := lockDraft(ctx, tx, expected.ReleaseID); err != nil {
		return nil, err
	}
	art, err := scanArtifact(tx.QueryRow(ctx, `UPDATE artifacts SET status='ready',storage_key=$4
		WHERE release_id=$1 AND id=$2 AND status='pending' AND storage_key=$3 RETURNING `+artifactCols,
		expected.ReleaseID, expected.ID, expected.StorageKey, snapshot))
	if err != nil {
		return nil, err
	}
	// 若快照的回收记录已经被取走，不能提交指向可能已回收对象的引用。
	tag, err := tx.Exec(ctx, `DELETE FROM artifact_blob_gc WHERE storage_key=$1 AND created_at>clock_timestamp()-interval '20 minutes'`, snapshot)
	if err != nil {
		return nil, err
	}
	if tag.RowsAffected() != 1 {
		return nil, ErrNotFound
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return art, nil
}
