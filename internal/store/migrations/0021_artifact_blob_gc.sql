-- 产物和快照的删除意图与业务事务一同提交；进程重启或存储暂时不可用不会丢失待办。
CREATE TABLE artifact_blob_gc (
    storage_key TEXT PRIMARY KEY,
    not_before TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX artifact_blob_gc_due ON artifact_blob_gc (not_before,storage_key);

CREATE INDEX artifacts_storage_key ON artifacts (storage_key);

CREATE FUNCTION retire_artifact_blob() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF TG_OP = 'DELETE' OR OLD.storage_key IS DISTINCT FROM NEW.storage_key THEN
        -- 已发出的临时地址仍可使用；留足宽限时间后再清理被替换的字节。
        INSERT INTO artifact_blob_gc(storage_key,not_before)
        VALUES (OLD.storage_key,clock_timestamp()+interval '1 day')
        ON CONFLICT (storage_key) DO UPDATE
        SET not_before=GREATEST(artifact_blob_gc.not_before, EXCLUDED.not_before);
    END IF;
    RETURN NULL;
END;
$$;
CREATE TRIGGER artifact_blob_retire AFTER DELETE OR UPDATE OF storage_key ON artifacts
FOR EACH ROW EXECUTE FUNCTION retire_artifact_blob();
