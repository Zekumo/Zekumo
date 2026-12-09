package repo

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// ReapOne handles at most one due object. Different workers skip each other's rows.
func (a Artifacts) ReapOne(ctx context.Context, remove func(context.Context, string) error) (bool, error) {
	tx, err := a.DB.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	var key string
	err = tx.QueryRow(ctx, `SELECT g.storage_key FROM artifact_blob_gc g
		WHERE not_before<=clock_timestamp()
		AND NOT EXISTS(SELECT 1 FROM artifacts a WHERE a.storage_key=g.storage_key)
		ORDER BY not_before,g.storage_key LIMIT 1 FOR UPDATE OF g SKIP LOCKED`).Scan(&key)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	// 存储删除幂等；只有存储确认后才销账。进程崩溃可重做；单个坏对象不能卡住整队。
	removeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	removeErr := remove(removeCtx, key)
	cancel()
	if removeErr == nil {
		_, err = tx.Exec(ctx, `DELETE FROM artifact_blob_gc WHERE storage_key=$1`, key)
	} else {
		_, err = tx.Exec(ctx, `UPDATE artifact_blob_gc SET not_before=clock_timestamp()+interval '5 minutes' WHERE storage_key=$1`, key)
	}
	if err != nil {
		return true, err
	}
	if err := tx.Commit(ctx); err != nil {
		return true, err
	}
	return true, removeErr
}

// No row is inserted: if promotion committed but its response was lost, the
// live snapshot's reservation is already gone and must never be recreated.
func (a Artifacts) ExpediteSnapshot(ctx context.Context, key string) error {
	_, err := a.DB.Exec(ctx, `UPDATE artifact_blob_gc SET not_before=LEAST(not_before,clock_timestamp()) WHERE storage_key=$1`, key)
	return err
}
